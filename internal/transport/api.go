// Package transport implements vela's single-port HTTP server (exposing both
// the read-only /mcp Streamable HTTP endpoint and the plain HTTP management +
// query API) and the matching thin HTTP client used by the CLI.
//
// Transport depends solely on internal/harbor (via the Service interface) and
// contains zero retrieval, parsing, or SQLite logic.
package transport

import (
	"context"
	"net/http"
	"time"

	"github.com/hx652/vela/internal/harbor"
)

// Protocol limits and defaults.
const (
	MaxRequestBodyBytes      = 1 << 20 // 1 MiB
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultReadBodyTimeout   = 15 * time.Second
	DefaultIdleTimeout       = 60 * time.Second
	DefaultClientTimeout     = 60 * time.Second
)

// Service is the harbor facade interface consumed by Server.
// *harbor.Harbor satisfies Service directly; tests may inject a fake Service.
type Service interface {
	ListKBs() []harbor.KBSummary
	Health(ctx context.Context) harbor.HealthResult
	Reload(ctx context.Context) (*harbor.ReloadReport, error)
	GetMeta(ctx context.Context, kbName string) (harbor.GetMetaResult, error)
	List(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error)
	Search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error)
	Get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error)
	Status(ctx context.Context, kbName string) (harbor.StatusResult, error)
	Sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error)
}

// ServerOptions configures Server.
type ServerOptions struct {
	ListenAddr        string
	ReadHeaderTimeout time.Duration // default DefaultReadHeaderTimeout
	ReadBodyTimeout   time.Duration // default DefaultReadBodyTimeout
	IdleTimeout       time.Duration // default DefaultIdleTimeout
}

// Server is an opaque handle to vela's HTTP + Streamable HTTP MCP server.
type Server struct {
	svc             Service
	handler         http.Handler
	httpServer      *http.Server
	readBodyTimeout time.Duration
}

// NewServer constructs a Server bound to svc.
//
// Security and timeouts:
//   - All routes (both /mcp and plain HTTP) enforce an empty or localhost /
//     loopback Origin header, rejecting cross-origin browser requests with 403
//     (code: "forbidden_origin").
//   - ReadHeaderTimeout defaults to DefaultReadHeaderTimeout (10s), IdleTimeout
//     defaults to DefaultIdleTimeout (60s), and JSON request body reads enforce
//     ReadBodyTimeout (default DefaultReadBodyTimeout, 15s) via
//     for JSON request bodies before clearing the read deadline prior
//     to handler execution.
//   - WriteTimeout is intentionally left unset so long-running /sync requests
//     are never cut short by the HTTP server.
//
// Exposed routes:
//   - POST /mcp: strict read-only Streamable HTTP MCP endpoint registering
//     exactly 6 tools (list_kbs, get_meta, list, search, get, status). Supports
//     2025-03-26 / 2024-11-05 negotiation, returns 202 Accepted for
//     notifications, implements ping, rejects unknown tool arguments,
//     distinguishes JSON-RPC parse vs structure errors (-32602 for invalid tool
//     arguments), returns domain errors as tool results with isError: true, and
//     uses pointers for optional integer arguments (0 != omitted).
//     Tool `get_meta` takes {"kb": "<string>"} (required, additionalProperties:
//     false) and returns harbor.GetMetaResult JSON in content[0].text (with
//     files: [] when empty). Tool descriptions on list_kbs, get_meta, list,
//     search, and get guide agents to read get_meta before working with a KB.
//     GET /mcp returns 405 Method Not Allowed (stateless Streamable HTTP).
//   - GET  /health                   -> 200 harbor.HealthResult
//   - GET  /kbs                      -> 200 {"kbs": []harbor.KBSummary}
//   - POST /reload                   -> 200 harbor.ReloadReport
//   - GET  /kbs/{kb}/meta            -> 200 harbor.GetMetaResult
//   - POST /kbs/{kb}/sync            -> optional JSON body harbor.SyncOptions -> 200 harbor.SyncResult
//   - GET  /kbs/{kb}/status          -> 200 harbor.StatusResult
//   - GET  /kbs/{kb}/list            -> optional query ?path=...&sort=...&limit=... -> 200 harbor.ListResult
//   - POST /kbs/{kb}/search          -> JSON body harbor.SearchRequest -> 200 harbor.SearchResult
//   - GET  /kbs/{kb}/get             -> query ?path=...&start_line=...&end_line=... -> 200 harbor.GetResult
//
// Plain HTTP error mapping (JSON body: APIError; ErrInvalidConfig takes
// precedence over wrapped lower-layer errors such as ErrDocNotFound/ErrIgnored):
//   - disallowed Origin                 -> 403 (code: "forbidden_origin")
//   - request body read timeout         -> 408 (code: "request_timeout")
//   - harbor.ErrInvalidConfig           -> 400 (code: "invalid_config")
//   - harbor.ErrKBNotFound              -> 404 (code: "kb_not_found")
//   - harbor.ErrDocNotFound             -> 404 (code: "doc_not_found")
//   - harbor.ErrMetaFile                -> 403 (code: "meta_file")
//   - harbor.ErrMetaTooLarge            -> 422 (code: "meta_too_large")
//   - harbor.ErrInvalidMetaFile         -> 422 (code: "invalid_meta_file")
//   - harbor.ErrIgnored                 -> 403 (code: "path_ignored")
//   - harbor.ErrInvalidInput            -> 400 (code: "invalid_input")
//   - harbor.ErrUnsupportedIgnoreSyntax -> 400 (code: "invalid_ignore")
//   - harbor.ErrEmbedFingerprintMismatch-> 409 (code: "fingerprint_mismatch")
//   - harbor.ErrInferDisabled           -> 400 (code: "infer_disabled")
//   - harbor.ErrInferUnavailable        -> 503 (code: "infer_unavailable")
//   - harbor.ErrInferInvalidResponse    -> 502 (code: "infer_invalid_response")
//   - harbor.ErrClosed                  -> 503 (code: "harbor_closed")
//   - context.DeadlineExceeded          -> 504 (code: "timeout")
//   - body > MaxRequestBodyBytes        -> 413 (code: "body_too_large")
//   - other errors                      -> 500 (code: "internal_error")
func NewServer(svc Service, opts ServerOptions) *Server {
	return newServer(svc, opts)
}

// Handler returns the underlying http.Handler for in-process testing.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// ListenAndServe starts accepting HTTP requests until Shutdown is called.
// Returns nil on graceful Shutdown (http.ErrServerClosed is suppressed).
func (s *Server) ListenAndServe() error {
	return s.listenAndServe()
}

// Shutdown gracefully stops accepting new requests and waits for in-flight
// handlers to finish until ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.shutdown(ctx)
}

// APIError represents a structured non-2xx error returned by the plain HTTP API.
// All Client methods return *APIError (extractable via errors.As) on non-2xx
// HTTP responses from the server.
//
// When POST /reload applies a roster diff and then encounters a post-publication
// cleanup error, Report carries the applied harbor.ReloadReport alongside the
// error details so callers can inspect (and optionally sync) applied changes.
type APIError struct {
	StatusCode int                  `json:"status_code"`
	Code       string               `json:"code,omitempty"`
	Message    string               `json:"error"`
	Report     *harbor.ReloadReport `json:"report,omitempty"`
}

func (e *APIError) Error() string {
	return e.formatError()
}

// ClientOptions configures the thin HTTP Client.
type ClientOptions struct {
	Timeout time.Duration // default DefaultClientTimeout; Sync relies on caller ctx
}

// Client is a stateless HTTP client for vela's plain HTTP API, used by the
// thin CLI. Safe for concurrent use.
//
// Error contract:
//   - Non-2xx server responses return *APIError (matchable via errors.As).
//   - Transport / network / JSON decode failures return standard Go errors.
type Client struct {
	baseURL    string
	httpClient *http.Client
	syncClient *http.Client
}

// NewClient constructs a Client targeting baseURL (e.g. "http://127.0.0.1:8180").
func NewClient(baseURL string, opts ClientOptions) *Client {
	return newClient(baseURL, opts)
}

// Health calls GET /health.
func (c *Client) Health(ctx context.Context) (harbor.HealthResult, error) {
	return c.health(ctx)
}

// ListKBs calls GET /kbs and returns the KB summary slice.
func (c *Client) ListKBs(ctx context.Context) ([]harbor.KBSummary, error) {
	return c.listKBs(ctx)
}

// Reload calls POST /reload.
//
// Return semantics:
//   - (non-nil, nil): reload succeeded and the new roster was published.
//   - (non-nil, *APIError): the server published the new roster before
//     encountering a post-publication cleanup error; the returned report
//     contains the applied diff.
//   - (nil, *APIError): the server rejected the reload before publishing.
//   - (nil, other err): transport, timeout, or response-decode error; server
//     publication state is unknown.
func (c *Client) Reload(ctx context.Context) (*harbor.ReloadReport, error) {
	return c.reload(ctx)
}

// GetMeta calls GET /kbs/{kbName}/meta.
func (c *Client) GetMeta(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
	panic("not implemented: Client.GetMeta")
}

// Sync calls POST /kbs/{kbName}/sync with opts.
func (c *Client) Sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
	return c.sync(ctx, kbName, opts)
}

// Status calls GET /kbs/{kbName}/status.
func (c *Client) Status(ctx context.Context, kbName string) (harbor.StatusResult, error) {
	return c.status(ctx, kbName)
}

// List calls GET /kbs/{kbName}/list.
func (c *Client) List(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
	return c.list(ctx, kbName, req)
}

// Search calls POST /kbs/{kbName}/search.
func (c *Client) Search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
	return c.search(ctx, kbName, req)
}

// Get calls GET /kbs/{kbName}/get.
func (c *Client) Get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
	return c.get(ctx, kbName, req)
}
