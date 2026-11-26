package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hx652/vela/internal/model"
)

// DefaultServerAddr is the default base URL of a local `vela serve` instance.
const DefaultServerAddr = "http://127.0.0.1:8182"

// APIError represents a non-2xx HTTP error response returned by the Vela server.
type APIError struct {
	StatusCode int
	Message    string
}

// Error formats the HTTP status code and server error message.
func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("server returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("server returned HTTP %d: %s", e.StatusCode, e.Message)
}

// Client is a thin HTTP client for talking to a running `vela serve` instance.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// NewClient creates a Client targeting baseURL.
// If baseURL is empty, DefaultServerAddr is used. A missing URL scheme defaults to "http://".
func NewClient(baseURL string) *Client {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = DefaultServerAddr
	}
	if !strings.Contains(baseURL, "://") {
		baseURL = "http://" + baseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

// Status fetches index status and capabilities from GET /status.
func (c *Client) Status(ctx context.Context) (model.StatusResponse, error) {
	var resp model.StatusResponse
	err := c.doJSON(ctx, http.MethodGet, "/status", nil, nil, &resp)
	return resp, err
}

// List fetches the document overview from GET /list, optionally filtered by path.
func (c *Client) List(ctx context.Context, filter string) (model.ListResponse, error) {
	var query url.Values
	if filter != "" {
		query = url.Values{"path": []string{filter}}
	}
	var resp model.ListResponse
	err := c.doJSON(ctx, http.MethodGet, "/list", query, nil, &resp)
	return resp, err
}

// Search executes a search query via POST /search.
func (c *Client) Search(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
	var resp model.SearchResponse
	err := c.doJSON(ctx, http.MethodPost, "/search", nil, req, &resp)
	return resp, err
}

// Get fetches raw lines of a document from GET /get.
// Positive startLine and endLine values are sent as query parameters.
func (c *Client) Get(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
	query := url.Values{"path": []string{relPath}}
	if startLine > 0 {
		query.Set("start_line", strconv.Itoa(startLine))
	}
	if endLine > 0 {
		query.Set("end_line", strconv.Itoa(endLine))
	}
	var resp model.GetResult
	err := c.doJSON(ctx, http.MethodGet, "/get", query, nil, &resp)
	return resp, err
}

// Sync triggers an index synchronization pass via POST /sync.
func (c *Client) Sync(ctx context.Context) (model.SyncResult, error) {
	var resp model.SyncResult
	err := c.doJSON(ctx, http.MethodPost, "/sync", nil, nil, &resp)
	return resp, err
}

func (c *Client) doJSON(ctx context.Context, method, endpoint string, query url.Values, body any, out any) error {
	fullURL := c.baseURL + endpoint
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var reqBody io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		reqBody = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		msg := ""
		if json.Unmarshal(raw, &errPayload) == nil && errPayload.Error != "" {
			msg = errPayload.Error
		} else {
			msg = strings.TrimSpace(string(raw))
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Message:    msg,
		}
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// runClientCommand parses CLI flags for a client subcommand ("status", "sync",
// "list", "search", or "get"), calls the corresponding HTTP endpoint on the Vela
// server using ctx, and writes indented JSON to stdout.
// If ctx is nil, context.Background() is used. If defaultAddr is empty, DefaultServerAddr is used.
func runClientCommand(ctx context.Context, cmd string, args []string, defaultAddr string, stdout io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(defaultAddr) == "" {
		defaultAddr = DefaultServerAddr
	}

	switch cmd {
	case "status":
		fs := newFlagSet(cmd)
		addr := fs.String("addr", defaultAddr, "vela server address")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("status takes no positional arguments")
		}
		res, err := NewClient(*addr).Status(ctx)
		if err != nil {
			return err
		}
		return writeIndentedJSON(stdout, res)

	case "sync":
		fs := newFlagSet(cmd)
		addr := fs.String("addr", defaultAddr, "vela server address")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("sync takes no positional arguments")
		}
		res, err := NewClient(*addr).Sync(ctx)
		if err != nil {
			return err
		}
		return writeIndentedJSON(stdout, res)

	case "list":
		fs := newFlagSet(cmd)
		addr := fs.String("addr", defaultAddr, "vela server address")
		pathFilter := fs.String("path", "", "optional path prefix filter")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("list takes no positional arguments (use --path)")
		}
		res, err := NewClient(*addr).List(ctx, *pathFilter)
		if err != nil {
			return err
		}
		return writeIndentedJSON(stdout, res)

	case "search":
		fs := newFlagSet(cmd)
		addr := fs.String("addr", defaultAddr, "vela server address")
		limit := fs.Int("limit", 0, "maximum number of results")
		var keywords stringSliceFlag
		fs.Var(&keywords, "keyword", "search keyword (repeatable)")
		if err := fs.Parse(args); err != nil {
			return err
		}

		// Input validation: require non-negative limit and at least a question or keyword.
		if *limit < 0 {
			return errors.New("limit must be >= 0")
		}
		question := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if question == "" && !hasNonEmpty(keywords) {
			return errors.New("search requires a question or at least one --keyword")
		}

		res, err := NewClient(*addr).Search(ctx, model.SearchRequest{
			Question: question,
			Keywords: keywords,
			Limit:    *limit,
		})
		if err != nil {
			return err
		}
		return writeIndentedJSON(stdout, res)

	case "get":
		fs := newFlagSet(cmd)
		addr := fs.String("addr", defaultAddr, "vela server address")
		startLine := fs.Int("start", 0, "1-based start line")
		endLine := fs.Int("end", 0, "1-based end line")
		if err := fs.Parse(args); err != nil {
			return err
		}

		// Input validation: require a single path argument and valid line bounds.
		if fs.NArg() != 1 {
			return errors.New("get requires exactly one <path> argument")
		}
		if *startLine < 0 || *endLine < 0 {
			return errors.New("start and end line must be >= 0")
		}
		if *endLine > 0 && *startLine > *endLine {
			return errors.New("start line must be <= end line")
		}

		res, err := NewClient(*addr).Get(ctx, fs.Arg(0), *startLine, *endLine)
		if err != nil {
			return err
		}
		return writeIndentedJSON(stdout, res)

	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func newFlagSet(cmd string) *flag.FlagSet {
	fs := flag.NewFlagSet("vela "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func hasNonEmpty(items []string) bool {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}
