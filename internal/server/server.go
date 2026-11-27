// Package server implements the thin HTTP API and stateless read-only
// Streamable HTTP MCP protocol adapter for vela.
//
// It depends only on the Go standard library and internal/model; callers supply
// an implementation of Service (typically *engine.Engine).
package server

import (
	"context"
	"net/http"

	"github.com/hx652/vela/internal/model"
)

const maxRequestBodyBytes = 1 << 20 // 1 MiB

// Service defines the core knowledge-base operations exposed by the HTTP and
// MCP adapters.
type Service interface {
	List(ctx context.Context, req model.ListRequest) (model.ListResult, error)
	Search(ctx context.Context, req model.SearchRequest) (model.SearchResult, error)
	Get(ctx context.Context, req model.GetRequest) (model.GetResult, error)
	Status(ctx context.Context) (model.StatusResult, error)
	Sync(ctx context.Context) (model.SyncResult, error)
}

type handler struct {
	svc Service
	mux *http.ServeMux
}

// NewHandler builds an http.Handler serving both the local HTTP API
// (/health, /status, /list, /search, /get, /sync) and the stateless read-only
// Streamable HTTP MCP endpoint (POST /mcp).
//
// Panics if svc is nil.
func NewHandler(svc Service) http.Handler {
	if svc == nil {
		panic("server: nil service")
	}

	h := &handler{
		svc: svc,
		mux: http.NewServeMux(),
	}

	h.mux.HandleFunc("/health", h.handleHealth)
	h.mux.HandleFunc("/status", h.handleStatus)
	h.mux.HandleFunc("/list", h.handleList)
	h.mux.HandleFunc("/search", h.handleSearch)
	h.mux.HandleFunc("/get", h.handleGet)
	h.mux.HandleFunc("/sync", h.handleSync)
	h.mux.HandleFunc("/mcp", h.handleMCP)
	h.mux.HandleFunc("/", h.handleNotFound)

	return h.mux
}
