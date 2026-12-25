package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/harbor"
)

func newClient(baseURL string, opts ClientOptions) *Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultClientTimeout
	}

	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{
			Timeout: timeout,
		},
		// Sync relies on caller ctx instead of a fixed client timeout.
		syncClient: &http.Client{},
	}
}

func (c *Client) health(ctx context.Context) (harbor.HealthResult, error) {
	var res harbor.HealthResult
	if err := c.doJSON(ctx, c.httpClient, http.MethodGet, "/health", nil, &res); err != nil {
		return harbor.HealthResult{}, err
	}
	return res, nil
}

func (c *Client) listKBs(ctx context.Context) ([]harbor.KBSummary, error) {
	var res listKBsResponse
	if err := c.doJSON(ctx, c.httpClient, http.MethodGet, "/kbs", nil, &res); err != nil {
		return nil, err
	}
	if res.KBs == nil {
		return []harbor.KBSummary{}, nil
	}
	return res.KBs, nil
}

func (c *Client) reload(ctx context.Context) (*harbor.ReloadReport, error) {
	var res harbor.ReloadReport
	if err := c.doJSON(ctx, c.httpClient, http.MethodPost, "/reload", nil, &res); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Report != nil {
			return apiErr.Report, err
		}
		return nil, err
	}
	return &res, nil
}

func (c *Client) getMeta(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
	var res harbor.GetMetaResult
	path := fmt.Sprintf("/kbs/%s/meta", url.PathEscape(kbName))
	if err := c.doJSON(ctx, c.httpClient, http.MethodGet, path, nil, &res); err != nil {
		return harbor.GetMetaResult{}, err
	}
	if res.Files == nil {
		res.Files = []harbor.MetaFile{}
	}
	return res, nil
}

func (c *Client) sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
	var res harbor.SyncResult
	path := fmt.Sprintf("/kbs/%s/sync", url.PathEscape(kbName))
	if err := c.doJSON(ctx, c.syncClient, http.MethodPost, path, opts, &res); err != nil {
		return harbor.SyncResult{}, err
	}
	return res, nil
}

func (c *Client) status(ctx context.Context, kbName string) (harbor.StatusResult, error) {
	var res harbor.StatusResult
	path := fmt.Sprintf("/kbs/%s/status", url.PathEscape(kbName))
	if err := c.doJSON(ctx, c.httpClient, http.MethodGet, path, nil, &res); err != nil {
		return harbor.StatusResult{}, err
	}
	return res, nil
}

func (c *Client) list(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
	var res harbor.ListResult
	q := url.Values{}
	if req.Path != "" {
		q.Set("path", req.Path)
	}
	if req.Sort != "" {
		q.Set("sort", req.Sort)
	}
	if req.Limit != nil {
		q.Set("limit", strconv.Itoa(*req.Limit))
	}

	path := fmt.Sprintf("/kbs/%s/list", url.PathEscape(kbName))
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	if err := c.doJSON(ctx, c.httpClient, http.MethodGet, path, nil, &res); err != nil {
		return harbor.ListResult{}, err
	}
	return res, nil
}

func (c *Client) search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
	var res harbor.SearchResult
	path := fmt.Sprintf("/kbs/%s/search", url.PathEscape(kbName))
	if err := c.doJSON(ctx, c.httpClient, http.MethodPost, path, req, &res); err != nil {
		return harbor.SearchResult{}, err
	}
	return res, nil
}

func (c *Client) get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
	var res harbor.GetResult
	q := url.Values{}
	if req.Path != "" {
		q.Set("path", req.Path)
	}
	if req.StartLine != nil {
		q.Set("start_line", strconv.Itoa(*req.StartLine))
	}
	if req.EndLine != nil {
		q.Set("end_line", strconv.Itoa(*req.EndLine))
	}

	path := fmt.Sprintf("/kbs/%s/get", url.PathEscape(kbName))
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	if err := c.doJSON(ctx, c.httpClient, http.MethodGet, path, nil, &res); err != nil {
		return harbor.GetResult{}, err
	}
	return res, nil
}

func (c *Client) doJSON(ctx context.Context, hc *http.Client, method, path string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("transport client: encode request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("transport client: build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, MaxRequestBodyBytes))
		var apiErr APIError
		_ = json.Unmarshal(raw, &apiErr)
		apiErr.StatusCode = resp.StatusCode
		if apiErr.Message == "" {
			if msg := strings.TrimSpace(string(raw)); msg != "" {
				apiErr.Message = msg
			} else {
				apiErr.Message = http.StatusText(resp.StatusCode)
			}
		}
		return &apiErr
	}

	if respOut != nil {
		if err := json.NewDecoder(resp.Body).Decode(respOut); err != nil {
			return fmt.Errorf("transport client: decode response: %w", err)
		}
	}
	return nil
}
