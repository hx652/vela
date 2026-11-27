package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/model"
)

const defaultAddr = "http://127.0.0.1:8182"

type apiErrorEnvelope struct {
	Error string `json:"error"`
}

// Client is a thin HTTP client for a running vela serve instance.
// It never opens SQLite directly.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// resolveAddr returns the server address from --addr, VELA_ADDR, or defaultAddr.
func resolveAddr(flagAddr string) string {
	if v := strings.TrimSpace(flagAddr); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("VELA_ADDR")); v != "" {
		return v
	}
	return defaultAddr
}

// newClient validates addr and constructs a thin HTTP Client.
func newClient(addr string, hc *http.Client) (*Client, error) {
	// Input validation.
	raw := strings.TrimSpace(addr)
	if raw == "" {
		return nil, errors.New("server address must not be empty")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid server address %q: %w", addr, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported address scheme %q (want http or https)", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid server address %q: missing host", addr)
	}

	if hc == nil {
		hc = &http.Client{}
	}

	return &Client{
		baseURL:    strings.TrimRight(u.String(), "/"),
		httpClient: hc,
	}, nil
}

// Sync triggers POST /sync and returns the decoded result alongside the raw JSON payload.
func (c *Client) Sync(ctx context.Context) (model.SyncResult, []byte, error) {
	var res model.SyncResult
	raw, err := c.doJSON(ctx, http.MethodPost, "/sync", nil, &res)
	return res, raw, err
}

// Status calls GET /status and returns the decoded result alongside the raw JSON payload.
func (c *Client) Status(ctx context.Context) (model.StatusResult, []byte, error) {
	var res model.StatusResult
	raw, err := c.doJSON(ctx, http.MethodGet, "/status", nil, &res)
	return res, raw, err
}

// List calls GET /list with an optional path filter.
func (c *Client) List(ctx context.Context, req model.ListRequest) (model.ListResult, []byte, error) {
	endpoint := "/list"
	if p := strings.TrimSpace(req.Path); p != "" {
		q := url.Values{}
		q.Set("path", p)
		endpoint += "?" + q.Encode()
	}
	var res model.ListResult
	raw, err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &res)
	return res, raw, err
}

// Search calls POST /search with req encoded as JSON.
func (c *Client) Search(ctx context.Context, req model.SearchRequest) (model.SearchResult, []byte, error) {
	var res model.SearchResult
	raw, err := c.doJSON(ctx, http.MethodPost, "/search", req, &res)
	return res, raw, err
}

// Get calls GET /get with path and optional 1-based inclusive line bounds.
func (c *Client) Get(ctx context.Context, req model.GetRequest) (model.GetResult, []byte, error) {
	q := url.Values{}
	q.Set("path", req.Path)
	if req.StartLine > 0 {
		q.Set("start_line", strconv.Itoa(req.StartLine))
	}
	if req.EndLine > 0 {
		q.Set("end_line", strconv.Itoa(req.EndLine))
	}
	var res model.GetResult
	raw, err := c.doJSON(ctx, http.MethodGet, "/get?"+q.Encode(), nil, &res)
	return res, raw, err
}

func (c *Client) doJSON(ctx context.Context, method, pathAndQuery string, reqBody any, dst any) ([]byte, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+pathAndQuery, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	if reqBody != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request %s %s: %w", method, c.baseURL+pathAndQuery, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response from %s %s: %w", method, pathAndQuery, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var env apiErrorEnvelope
		if json.Unmarshal(raw, &env) == nil && strings.TrimSpace(env.Error) != "" {
			return nil, fmt.Errorf("server error (%d): %s", resp.StatusCode, env.Error)
		}
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("server error (%d): %s", resp.StatusCode, msg)
	}

	if dst != nil {
		if err := json.Unmarshal(raw, dst); err != nil {
			return nil, fmt.Errorf("decode response from %s %s: %w", method, pathAndQuery, err)
		}
	}
	return raw, nil
}
