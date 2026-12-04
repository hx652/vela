package infer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultEmbedBatchSize         = 32
	defaultRequestTimeout         = 30 * time.Second
	defaultRerankScoreMode        = "sigmoid"
	defaultLowConfidenceThreshold = 0.25
	healthProbeTimeout            = 500 * time.Millisecond

	maxResponseBodyBytes = 64 << 20 // 64 MiB
	maxErrorBodyBytes    = 4096

	vectorNormScheme = "l2-float32"
)

type httpClient struct {
	httpClient *http.Client

	embedEnabled   bool
	embedBaseURL   string
	embedModel     string
	embedAPIKey    string
	embedQueryPfx  string
	embedDocPfx    string
	embedBatchSize int
	embedTimeout   time.Duration

	rerankEnabled          bool
	rerankBaseURL          string
	rerankModel            string
	rerankAPIKey           string
	rerankScoreMode        string
	lowConfidenceThreshold float64
	rerankTimeout          time.Duration

	caps        Capabilities
	fingerprint string
}

func newHTTPClient(opts Options) (Client, error) {
	c := &httpClient{
		httpClient: &http.Client{
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
		},
		embedEnabled:  opts.EmbedEnabled,
		rerankEnabled: opts.RerankEnabled,
	}

	// Input validation for embedding options when enabled.
	if opts.EmbedEnabled {
		baseURL, err := validateBaseURL(opts.EmbedBaseURL, "embed_base_url")
		if err != nil {
			return nil, err
		}
		model := strings.TrimSpace(opts.EmbedModel)
		if model == "" {
			return nil, fmt.Errorf("%w: embed_model is required", ErrInvalidOptions)
		}
		batchSize := opts.EmbedBatchSize
		if batchSize < 0 {
			return nil, fmt.Errorf("%w: embed_batch_size must be >= 0", ErrInvalidOptions)
		}
		if batchSize == 0 {
			batchSize = defaultEmbedBatchSize
		}
		timeout := opts.EmbedTimeout
		if timeout < 0 {
			return nil, fmt.Errorf("%w: embed_timeout must be >= 0", ErrInvalidOptions)
		}
		if timeout == 0 {
			timeout = defaultRequestTimeout
		}

		c.embedBaseURL = baseURL
		c.embedModel = model
		c.embedAPIKey = opts.EmbedAPIKey
		c.embedQueryPfx = opts.EmbedQueryPrefix
		c.embedDocPfx = opts.EmbedDocumentPrefix
		c.embedBatchSize = batchSize
		c.embedTimeout = timeout
		c.fingerprint = encodeVectorFingerprint(model, opts.EmbedQueryPrefix, opts.EmbedDocumentPrefix, vectorNormScheme)
	}

	// Input validation for rerank options when enabled.
	if opts.RerankEnabled {
		baseURL, err := validateBaseURL(opts.RerankBaseURL, "rerank_base_url")
		if err != nil {
			return nil, err
		}
		model := strings.TrimSpace(opts.RerankModel)
		if model == "" {
			return nil, fmt.Errorf("%w: rerank_model is required", ErrInvalidOptions)
		}
		scoreMode := opts.RerankScoreMode
		if scoreMode == "" {
			scoreMode = defaultRerankScoreMode
		}
		if scoreMode != "sigmoid" && scoreMode != "raw" {
			return nil, fmt.Errorf("%w: rerank_score_mode must be \"sigmoid\" or \"raw\"", ErrInvalidOptions)
		}
		threshold := opts.LowConfidenceThreshold
		if threshold == 0 {
			threshold = defaultLowConfidenceThreshold
		}
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold > 1 {
			return nil, fmt.Errorf("%w: low_confidence_threshold must be finite in (0, 1]", ErrInvalidOptions)
		}
		timeout := opts.RerankTimeout
		if timeout < 0 {
			return nil, fmt.Errorf("%w: rerank_timeout must be >= 0", ErrInvalidOptions)
		}
		if timeout == 0 {
			timeout = defaultRequestTimeout
		}

		c.rerankBaseURL = baseURL
		c.rerankModel = model
		c.rerankAPIKey = opts.RerankAPIKey
		c.rerankScoreMode = scoreMode
		c.lowConfidenceThreshold = threshold
		c.rerankTimeout = timeout
	}

	c.caps = Capabilities{
		BM25:                   true,
		Embedding:              c.embedEnabled,
		Rerank:                 c.rerankEnabled,
		RerankCalibrated:       c.rerankEnabled && c.rerankScoreMode == "sigmoid",
		EmbedModel:             c.embedModel,
		RerankModel:            c.rerankModel,
		LowConfidenceThreshold: c.lowConfidenceThreshold,
	}

	return c, nil
}

func validateBaseURL(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s is required", ErrInvalidOptions, field)
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: %s must be a valid http or https base URL", ErrInvalidOptions, field)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

func encodeVectorFingerprint(model, queryPrefix, docPrefix, norm string) string {
	return fmt.Sprintf("v1:%d:%s|%d:%s|%d:%s|%d:%s",
		len(model), model,
		len(queryPrefix), queryPrefix,
		len(docPrefix), docPrefix,
		len(norm), norm,
	)
}

func (c *httpClient) Capabilities() Capabilities {
	return c.caps
}

func (c *httpClient) VectorFingerprint() string {
	return c.fingerprint
}

func (c *httpClient) postJSON(ctx context.Context, endpointURL, apiKey string, timeout time.Duration, reqBody any, respOut any) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("infer: marshal request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpointURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("%w: build request: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, readErr := readTruncatedErrorBody(resp.Body)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if readErr != nil {
			return fmt.Errorf("%w: status %d (failed to read error body: %v)", ErrUnavailable, resp.StatusCode, readErr)
		}
		if errBody == "" {
			return fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
		}
		return fmt.Errorf("%w: status %d: %s", ErrUnavailable, resp.StatusCode, errBody)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: read response body: %v", ErrUnavailable, err)
	}
	if len(body) > maxResponseBodyBytes {
		return fmt.Errorf("%w: response body exceeds %d bytes", ErrInvalidResponse, maxResponseBodyBytes)
	}

	return decodeStrictJSON(body, respOut)
}

func readTruncatedErrorBody(r io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func decodeStrictJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: decode json: %v", ErrInvalidResponse, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing data after JSON payload", ErrInvalidResponse)
	}
	return nil
}

func (c *httpClient) Health(ctx context.Context) HealthReport {
	var report HealthReport
	var wg sync.WaitGroup

	if c.embedEnabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report.Embedding = c.probeEndpoint(ctx, c.embedBaseURL, c.embedAPIKey)
		}()
	}

	if c.rerankEnabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report.Rerank = c.probeEndpoint(ctx, c.rerankBaseURL, c.rerankAPIKey)
		}()
	}

	wg.Wait()
	return report
}

func (c *httpClient) probeEndpoint(ctx context.Context, baseURL, apiKey string) EndpointHealth {
	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()

	status, body, err := c.doHealthGET(probeCtx, baseURL+"/health", apiKey)
	if err != nil {
		return EndpointHealth{
			Enabled:   true,
			Healthy:   false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}
	if status >= 200 && status < 300 {
		return EndpointHealth{
			Enabled:   true,
			Healthy:   true,
			LatencyMS: time.Since(start).Milliseconds(),
		}
	}

	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		status, body, err = c.doHealthGET(probeCtx, baseURL+"/v1/models", apiKey)
		if err != nil {
			return EndpointHealth{
				Enabled:   true,
				Healthy:   false,
				LatencyMS: time.Since(start).Milliseconds(),
				Error:     err.Error(),
			}
		}
		if status >= 200 && status < 300 {
			return EndpointHealth{
				Enabled:   true,
				Healthy:   true,
				LatencyMS: time.Since(start).Milliseconds(),
			}
		}
	}

	errMsg := fmt.Sprintf("status %d", status)
	if trimmed := strings.TrimSpace(body); trimmed != "" {
		errMsg = fmt.Sprintf("status %d: %s", status, trimmed)
	}
	return EndpointHealth{
		Enabled:   true,
		Healthy:   false,
		LatencyMS: time.Since(start).Milliseconds(),
		Error:     errMsg,
	}
}

func (c *httpClient) doHealthGET(ctx context.Context, endpointURL, apiKey string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointURL, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return resp.StatusCode, "", nil
	}

	errBody, _ := readTruncatedErrorBody(resp.Body)
	return resp.StatusCode, errBody, nil
}
