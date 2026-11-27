// Package inference implements strict fail-fast HTTP clients for external
// OpenAI-compatible /v1/embeddings and /v1/rerank services (such as llama-server).
package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hx652/vela/internal/model"
)

const (
	defaultTimeout       = 30 * time.Second
	defaultHealthTimeout = 500 * time.Millisecond
	maxErrorBodyBytes    = 4096
	maxResponseBodyBytes = 64 << 20 // 64 MiB
)

func validateBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("base URL must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid base URL %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("base URL %q must include http or https scheme and host", raw)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

func postJSON(ctx context.Context, client *http.Client, endpoint, apiKey string, reqBody any, respBody any) error {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := readErrorSnippet(resp.Body)
		if msg != "" {
			return fmt.Errorf("request %s returned HTTP %d: %s", endpoint, resp.StatusCode, msg)
		}
		return fmt.Errorf("request %s returned HTTP %d", endpoint, resp.StatusCode)
	}

	lr := &io.LimitedReader{R: resp.Body, N: maxResponseBodyBytes + 1}
	dec := json.NewDecoder(lr)
	if err := dec.Decode(respBody); err != nil {
		if lr.N == 0 {
			return fmt.Errorf("decode response from %s: body exceeds %d bytes", endpoint, maxResponseBodyBytes)
		}
		return fmt.Errorf("decode response from %s: %w", endpoint, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return fmt.Errorf("decode response from %s: unexpected trailing JSON data", endpoint)
		}
		return fmt.Errorf("decode response from %s: trailing data: %w", endpoint, err)
	}
	if lr.N == 0 {
		return fmt.Errorf("decode response from %s: body exceeds %d bytes", endpoint, maxResponseBodyBytes)
	}
	return nil
}

func checkHealth(ctx context.Context, client *http.Client, baseURL, apiKey string, clientTimeout time.Duration) model.HealthState {
	timeout := defaultHealthTimeout
	if clientTimeout > 0 && clientTimeout < timeout {
		timeout = clientTimeout
	}
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	status, err := probeEndpoint(hctx, client, baseURL+"/health", apiKey)
	if err == nil {
		return model.HealthState{Enabled: true, Healthy: true}
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		if _, fallbackErr := probeEndpoint(hctx, client, baseURL+"/v1/models", apiKey); fallbackErr == nil {
			return model.HealthState{Enabled: true, Healthy: true}
		} else {
			return model.HealthState{Enabled: true, Healthy: false, Error: fallbackErr.Error()}
		}
	}
	return model.HealthState{Enabled: true, Healthy: false, Error: err.Error()}
}

func probeEndpoint(ctx context.Context, client *http.Client, endpoint, apiKey string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("create health request: %w", err)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return resp.StatusCode, nil
	}

	msg := readErrorSnippet(resp.Body)
	if msg != "" {
		return resp.StatusCode, fmt.Errorf("GET %s returned HTTP %d: %s", endpoint, resp.StatusCode, msg)
	}
	return resp.StatusCode, fmt.Errorf("GET %s returned HTTP %d", endpoint, resp.StatusCode)
}

func readErrorSnippet(r io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
