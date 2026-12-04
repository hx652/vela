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
	DefaultClientTimeout     = 60 * time.Second
)

// Service is the harbor facade interface consumed by Server.
// *harbor.Harbor satisfies Service directly; tests may inject a fake Service.
type Service interface {
	ListKBs() []harbor.KBSummary
	Health(ctx context.Context) harbor.HealthResult
	Reload(ctx context.Context) (harbor.ReloadReport, error)
	List(ctx context.Context, kbName, filterPath string) (harbor.ListResult, error)
	Search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error)
	Get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error)
	Status(ctx context.Context, kbName string) (harbor.StatusResult, error)
	Sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error)
}

// ServerOptions configures Server.
type ServerOptions struct {
	ListenAddr        string
	ReadHeaderTimeout time.Duration // default DefaultReadHeaderTimeout
}

// Server is an opaque handle to vela's HTTP + Streamable HTTP MCP server.
type Server struct {
	_ struct{}
}

// NewServer constructs a Server bound to svc.
//
// Exposed routes:
//   - POST/GET /mcp: strict read-only Streamable HTTP MCP endpoint registering
//     exactly 5 tools (list_kbs, list, search, get, status). Enforces localhost
//     or empty Origin header, supports 2025-03-26 / 2024-11-05 negotiation,
//     returns 202 Accepted for notifications, implements ping, rejects unknown
//     tool arguments, distinguishes JSON-RPC parse vs structure errors, and
//     uses pointers for optional integer arguments (0 != omitted).
//   - GET  /health
//   - GET  /kbs
//   - POST /reload
//   - POST /kbs/{kb}/sync
//   - GET  /kbs/{kb}/status
//   - GET  /kbs/{kb}/list
//   - POST /kbs/{kb}/search
//   - GET  /kbs/{kb}/get
//
// WriteTimeout is intentionally left unset so long-running /sync requests are
// never cut short by the HTTP server.
func NewServer(svc Service, opts ServerOptions) *Server {
	panic("not implemented: transport.NewServer")
}

// Handler returns the underlying http.Handler for in-process testing.
func (s *Server) Handler() http.Handler {
	panic("not implemented: transport.Server.Handler")
}

// ListenAndServe starts accepting HTTP requests until Shutdown is called.
// Returns nil on graceful Shutdown (http.ErrServerClosed is suppressed).
func (s *Server) ListenAndServe() error {
	panic("not implemented: transport.Server.ListenAndServe")
}

// Shutdown gracefully stops accepting new requests and waits for in-flight
// handlers to finish until ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	panic("not implemented: transport.Server.Shutdown")
}

// APIError represents a structured non-2xx error returned by the plain HTTP API.
type APIError struct {
	StatusCode int    `json:"status_code"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"error"`
}

func (e *APIError) Error() string {
	panic("not implemented: transport.APIError.Error")
}

// ClientOptions configures the thin HTTP Client.
type ClientOptions struct {
	Timeout time.Duration // default DefaultClientTimeout; Sync uses caller ctx
}

// Client is a stateless HTTP client for vela's plain HTTP API, used by the
// thin CLI. Safe for concurrent use.
type Client struct {
	_ struct{}
}

// NewClient constructs a Client targeting baseURL (e.g. "http://127.0.0.1:8180").
func NewClient(baseURL string, opts ClientOptions) *Client {
	panic("not implemented: transport.NewClient")
}

func (c *Client) Health(ctx context.Context) (harbor.HealthResult, error) {
	panic("not implemented: transport.Client.Health")
}

func (c *Client) ListKBs(ctx context.Context) ([]harbor.KBSummary, error) {
	panic("not implemented: transport.Client.ListKBs")
}

func (c *Client) Reload(ctx context.Context) (harbor.ReloadReport, error) {
	panic("not implemented: transport.Client.Reload")
}

func (c *Client) Sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
	panic("not implemented: transport.Client.Sync")
}

func (c *Client) Status(ctx context.Context, kbName string) (harbor.StatusResult, error) {
	panic("not implemented: transport.Client.Status")
}

func (c *Client) List(ctx context.Context, kbName, filterPath string) (harbor.ListResult, error) {
	panic("not implemented: transport.Client.List")
}

func (c *Client) Search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
	panic("not implemented: transport.Client.Search")
}

func (c *Client) Get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
	panic("not implemented: transport.Client.Get")
}
