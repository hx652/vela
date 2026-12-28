package infer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTimeout            = 30 * time.Second
	defaultMaxBatchSize       = 32
	defaultMaxSyncConcurrency = 2
	maxResponseBytes          = 64 << 20 // 64 MiB
	maxErrorBodyBytes         = 4096
)

func coordinateFingerprint(parts ...string) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(strconv.Itoa(len(part)))
		b.WriteByte(':')
		b.WriteString(part)
	}
	return b.String()
}

type httpClient struct {
	baseURL   string
	healthURL string
	model     string
	apiKey    string
	client    *http.Client
}

func newHTTPClient(rawBaseURL, rawModel, rawAPIKey string, timeout time.Duration) (httpClient, error) {
	baseURL, err := normalizeBaseURL(rawBaseURL)
	if err != nil {
		return httpClient{}, err
	}
	model := strings.TrimSpace(rawModel)
	if model == "" {
		return httpClient{}, fmt.Errorf("%w: model is required", ErrInvalidConfig)
	}
	if timeout < 0 {
		return httpClient{}, fmt.Errorf("%w: timeout must not be negative", ErrInvalidConfig)
	}
	if timeout == 0 {
		timeout = defaultTimeout
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 16

	healthBase := strings.TrimSuffix(baseURL, "/v1")
	return httpClient{
		baseURL:   baseURL,
		healthURL: healthBase + "/health",
		model:     model,
		apiKey:    strings.TrimSpace(rawAPIKey),
		client: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
	}, nil
}

// normalizeBaseURL validates and canonicalizes an inference service base URL.
func normalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: base_url is required", ErrInvalidConfig)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid base_url: %v", ErrInvalidConfig, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: base_url scheme must be http or https", ErrInvalidConfig)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%w: base_url host is required", ErrInvalidConfig)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: base_url must not contain query or fragment", ErrInvalidConfig)
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u.String(), nil
}

// v1Endpoint joins a v1 API suffix (e.g. "/embeddings" or "/rerank") onto
// baseURL without duplicating "/v1" when baseURL already ends with "/v1".
func (c *httpClient) v1Endpoint(suffix string) string {
	if strings.HasSuffix(c.baseURL, "/v1") {
		return c.baseURL + suffix
	}
	return c.baseURL + "/v1" + suffix
}

func (c *httpClient) postJSON(ctx context.Context, targetURL string, payload any) ([]byte, error) {
	reqBody, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal request: %v", ErrInvalidConfig, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %v", ErrInvalidConfig, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if msg := strings.TrimSpace(string(errBody)); msg != "" {
			return nil, fmt.Errorf("%w: upstream returned HTTP %d: %s", ErrUnavailable, resp.StatusCode, msg)
		}
		return nil, fmt.Errorf("%w: upstream returned HTTP %d", ErrUnavailable, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: read response: %v", ErrUnavailable, err)
	}
	if int64(len(body)) > maxResponseBytes {
		return nil, fmt.Errorf("%w: response body exceeds %d bytes", ErrInvalidResponse, maxResponseBytes)
	}
	return body, nil
}

// decodeStrictJSON decodes exactly one JSON value from body into dst,
// rejecting empty payloads and trailing tokens.
func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: malformed JSON: %v", ErrInvalidResponse, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("%w: unexpected trailing data after JSON payload", ErrInvalidResponse)
	}
	return nil
}

func (c *httpClient) health(ctx context.Context) HealthStatus {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.healthURL, nil)
	if err != nil {
		return HealthStatus{
			Enabled:   true,
			Healthy:   false,
			Model:     c.model,
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return HealthStatus{
			Enabled:   true,
			Healthy:   false,
			Model:     c.model,
			LatencyMs: latencyMs,
			Error:     err.Error(),
		}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if snippet := strings.TrimSpace(string(body)); snippet != "" {
			msg = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, snippet)
		}
		return HealthStatus{
			Enabled:   true,
			Healthy:   false,
			Model:     c.model,
			LatencyMs: latencyMs,
			Error:     msg,
		}
	}

	return HealthStatus{
		Enabled:   true,
		Healthy:   true,
		Model:     c.model,
		LatencyMs: latencyMs,
	}
}
