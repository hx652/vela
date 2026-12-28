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
	"time"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
)

const (
	defaultClientTimeout = 60 * time.Second
	maxErrorBodyBytes    = 1 << 20 // 1 MiB
)

func (e *APIError) formatError() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("vela api error (%d %s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("vela api error (%d): %s", e.StatusCode, e.Message)
}

func newClient(baseURL string, opts ClientOptions) (*Client, error) {
	// Input validation: baseURL must be a valid http:// or https:// origin/base.
	raw := strings.TrimSpace(baseURL)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("transport: invalid base URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("transport: base URL must be http:// or https:// with host, got %q", baseURL)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("transport: base URL must not contain query or fragment: %q", baseURL)
	}
	u.Path = strings.TrimRight(u.Path, "/")

	hc := opts.HTTPClient
	if hc == nil {
		timeout := opts.Timeout
		if timeout < 0 {
			return nil, fmt.Errorf("transport: client timeout must be >= 0, got %s", timeout)
		}
		if timeout == 0 {
			timeout = defaultClientTimeout
		}
		hc = &http.Client{Timeout: timeout}
	}

	return &Client{
		baseURL:    u.String(),
		httpClient: hc,
	}, nil
}

func (c *Client) health(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodGet, "/health", nil, nil)
}

func (c *Client) reload(ctx context.Context) (harbor.ReloadResult, error) {
	var out harbor.ReloadResult
	err := c.doJSON(ctx, http.MethodPost, "/reload", nil, &out)
	return out, err
}

func (c *Client) listKBs(ctx context.Context) (harbor.ListKBsResult, error) {
	var out harbor.ListKBsResult
	err := c.doJSON(ctx, http.MethodGet, "/kbs", nil, &out)
	return out, err
}

func (c *Client) sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	var out kb.SyncResult
	path := "/kbs/" + url.PathEscape(kbName) + "/sync"
	err := c.doJSON(ctx, http.MethodPost, path, opts, &out)
	return out, err
}

func (c *Client) status(ctx context.Context, kbName string) (kb.StatusResult, error) {
	var out kb.StatusResult
	path := "/kbs/" + url.PathEscape(kbName) + "/status"
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) getMeta(ctx context.Context, kbName string) (kb.MetaResult, error) {
	var out kb.MetaResult
	path := "/kbs/" + url.PathEscape(kbName) + "/meta"
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) list(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	q := url.Values{}
	if req.PathPrefix != "" {
		q.Set("path", req.PathPrefix)
	}
	if req.Sort != "" {
		q.Set("sort", string(req.Sort))
	}
	if req.Limit != nil {
		q.Set("limit", strconv.Itoa(*req.Limit))
	}

	path := "/kbs/" + url.PathEscape(kbName) + "/list"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var out kb.ListResult
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	var out retrieval.SearchResult
	path := "/kbs/" + url.PathEscape(kbName) + "/search"
	err := c.doJSON(ctx, http.MethodPost, path, req, &out)
	return out, err
}

func (c *Client) get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	q := url.Values{}
	q.Set("path", req.Path)
	if req.StartLine != nil {
		q.Set("start_line", strconv.Itoa(*req.StartLine))
	}
	if req.EndLine != nil {
		q.Set("end_line", strconv.Itoa(*req.EndLine))
	}

	path := "/kbs/" + url.PathEscape(kbName) + "/get?" + q.Encode()
	var out kb.GetResult
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) error {
	if ctx == nil {
		return errors.New("transport: nil context")
	}

	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("transport: marshal request body: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("transport: build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp)
	}

	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("transport: decode response: %w", err)
	}
	return nil
}

func decodeAPIError(resp *http.Response) *APIError {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	apiErr := &APIError{
		StatusCode: resp.StatusCode,
	}

	var parsed struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &parsed) == nil {
		apiErr.Code = parsed.Code
		if parsed.Message != "" {
			apiErr.Message = parsed.Message
		} else if parsed.Error != "" {
			apiErr.Message = parsed.Error
		}
	}
	if apiErr.Message == "" {
		trimmed := strings.TrimSpace(string(data))
		if trimmed != "" {
			apiErr.Message = trimmed
		} else {
			apiErr.Message = http.StatusText(resp.StatusCode)
		}
	}
	return apiErr
}
