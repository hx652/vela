// Package transport provides vela's HTTP server handlers (Streamable HTTP /mcp
// and plain HTTP control/query API) and the thin stateless HTTP Client used by
// the vela CLI.
//
// Protocol & security boundaries:
//   - The Streamable HTTP /mcp endpoint exposes strictly the 6 read-only MCP
//     tools (list_kbs, get_meta, list, search, get, status) matching the exact
//     parameter schemas defined for vela. Write/control operations (reload,
//     sync) are NEVER exposed on /mcp.
//   - /mcp enforces Origin header validation (DNS rebinding protection),
//     standard JSON-RPC 2.0 error codes (-32700, -32600, -32601, -32602,
//     -32603), and pointer-based decoding for optional integer parameters so
//     omitted fields are distinguished from explicit zero/negative values.
//   - Plain HTTP routes expose control and query endpoints for the CLI,
//     watcher, and operators.
package transport

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
)

// Standard JSON-RPC 2.0 error codes returned by the /mcp endpoint.
const (
	JSONRPCParseError     = -32700
	JSONRPCInvalidRequest = -32600
	JSONRPCMethodNotFound = -32601
	JSONRPCInvalidParams  = -32602
	JSONRPCInternalError  = -32603
)

// Service is the narrow consumer-side interface required by NewHandler.
// *harbor.Harbor implements Service directly; tests may pass fakes to verify
// HTTP and MCP protocol behavior in isolation.
type Service interface {
	ListKBs(ctx context.Context) (harbor.ListKBsResult, error)
	GetMeta(ctx context.Context, kbName string) (kb.MetaResult, error)
	List(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error)
	Search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error)
	Get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error)
	Status(ctx context.Context, kbName string) (kb.StatusResult, error)
	Sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error)
	Reload(ctx context.Context) (harbor.ReloadResult, error)
}

var _ Service = (*harbor.Harbor)(nil)

// ServerOptions configures the HTTP/MCP handler created by NewHandler.
type ServerOptions struct {
	// Logger is an optional structured logger (defaults to slog.Default()).
	Logger *slog.Logger

	// AllowedOrigins optionally specifies additional allowed HTTP Origin values
	// for /mcp requests beyond localhost/127.0.0.1/[::1]. Requests with no
	// Origin header are allowed; requests with a disallowed Origin header are
	// rejected with 403 Forbidden.
	AllowedOrigins []string

	// ServerVersion is reported in the MCP initialize serverInfo response
	// (defaults to "v3" if empty).
	ServerVersion string
}

// NewHandler constructs the combined http.Handler serving both Streamable HTTP
// MCP and the plain HTTP control/query API.
//
// Mounted routes:
//   - POST /mcp (and GET/DELETE /mcp per Streamable HTTP handling):
//     Strictly read-only MCP JSON-RPC 2.0 endpoint registering exactly 6 tools:
//     list_kbs, get_meta, list, search, get, status.
//     Enforces Origin header validation, strict parameter schema validation
//     (with *int pointer distinction for optional limit/start_line/end_line),
//     JSON-RPC protocol error codes, and tool-level isError responses for
//     domain errors (e.g. ErrUnknownKB, ErrMetaFile, ErrIgnored, ErrNotFound).
//   - GET  /health           : liveness check returning 200 OK JSON.
//   - POST /reload           : hot-reloads kbs.yaml via Service.Reload.
//   - GET  /kbs              : lists KBs via Service.ListKBs.
//   - POST /kbs/{kb}/sync    : triggers Service.Sync (optional JSON body
//                              {"full": true} or query ?full=true).
//   - GET  /kbs/{kb}/status  : returns Service.Status.
//   - GET  /kbs/{kb}/meta    : returns Service.GetMeta.
//   - GET  /kbs/{kb}/list    : returns Service.List (?path=...&sort=...&limit=...).
//   - POST /kbs/{kb}/search  : executes Service.Search (JSON SearchRequest body).
//   - GET  /kbs/{kb}/get     : returns Service.Get (?path=...&start_line=...&end_line=...).
//
// The returned http.Handler is safe for concurrent use by net/http.Server.
// Panics if svc is nil.
func NewHandler(svc Service, opts ServerOptions) http.Handler {
	panic("not implemented: transport.NewHandler")
}

// APIError represents a non-2xx error response returned by a vela HTTP server.
// Callers of Client methods may inspect it with errors.As.
type APIError struct {
	// StatusCode is the HTTP response status code (e.g. 400, 404, 409, 500).
	StatusCode int `json:"status_code"`

	// Code is a machine-readable error code when provided by the server.
	Code string `json:"code,omitempty"`

	// Message is the human-readable error description.
	Message string `json:"message"`
}

// Error implements the error interface.
func (e *APIError) Error() string {
	panic("not implemented: APIError.Error")
}

// ClientOptions configures the thin stateless HTTP Client used by the CLI.
type ClientOptions struct {
	// HTTPClient is an optional custom *http.Client. If nil, a default client
	// with Timeout (or 60s if Timeout == 0) is created.
	HTTPClient *http.Client

	// Timeout sets the default request timeout when HTTPClient is nil.
	Timeout time.Duration
}

// Client is a thin, stateless HTTP client for talking to a running vela
// server's plain HTTP control and query endpoints.
//
// Client holds no server-side session state and is safe for concurrent use by
// multiple goroutines. No Close method is required. All methods accepting ctx
// require ctx != nil and preserve caller context.Canceled /
// context.DeadlineExceeded. Non-2xx HTTP responses are returned as *APIError.
type Client struct {
	impl any
}

// NewClient validates baseURL (must be a valid http:// or https:// URL) and
// returns a new stateless *Client.
func NewClient(baseURL string, opts ClientOptions) (*Client, error) {
	panic("not implemented: transport.NewClient")
}

// Health calls GET /health and returns nil if the server responds 200 OK.
func (c *Client) Health(ctx context.Context) error {
	panic("not implemented: Client.Health")
}

// Reload calls POST /reload and returns the roster reload diff.
func (c *Client) Reload(ctx context.Context) (harbor.ReloadResult, error) {
	panic("not implemented: Client.Reload")
}

// Sync calls POST /kbs/{kbName}/sync with opts.
func (c *Client) Sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	panic("not implemented: Client.Sync")
}

// Status calls GET /kbs/{kbName}/status.
func (c *Client) Status(ctx context.Context, kbName string) (kb.StatusResult, error) {
	panic("not implemented: Client.Status")
}

// GetMeta calls GET /kbs/{kbName}/meta.
func (c *Client) GetMeta(ctx context.Context, kbName string) (kb.MetaResult, error) {
	panic("not implemented: Client.GetMeta")
}

// List calls GET /kbs/{kbName}/list with req parameters.
func (c *Client) List(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	panic("not implemented: Client.List")
}

// Search calls POST /kbs/{kbName}/search with req.
func (c *Client) Search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	panic("not implemented: Client.Search")
}

// Get calls GET /kbs/{kbName}/get with req parameters.
func (c *Client) Get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	panic("not implemented: Client.Get")
}

// ListKBs calls GET /kbs.
func (c *Client) ListKBs(ctx context.Context) (harbor.ListKBsResult, error) {
	panic("not implemented: Client.ListKBs")
}
