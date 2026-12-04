package transport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

func newServer(svc Service, opts ServerOptions) *Server {
	readHeaderTimeout := opts.ReadHeaderTimeout
	if readHeaderTimeout <= 0 {
		readHeaderTimeout = DefaultReadHeaderTimeout
	}

	s := &Server{
		svc: svc,
	}

	mux := http.NewServeMux()

	// Streamable HTTP MCP endpoint (POST only; other methods automatically
	// receive 405 Method Not Allowed with Allow: POST from ServeMux).
	mux.HandleFunc("POST /mcp", s.handleMCP)

	// Plain HTTP management and query API.
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /kbs", s.handleListKBs)
	mux.HandleFunc("POST /reload", s.handleReload)
	mux.HandleFunc("POST /kbs/{kb}/sync", s.handleSync)
	mux.HandleFunc("GET /kbs/{kb}/status", s.handleStatus)
	mux.HandleFunc("GET /kbs/{kb}/list", s.handleList)
	mux.HandleFunc("POST /kbs/{kb}/search", s.handleSearch)
	mux.HandleFunc("GET /kbs/{kb}/get", s.handleGet)

	s.handler = mux
	s.httpServer = &http.Server{
		Addr:              opts.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		// WriteTimeout is intentionally left unset so long-running /sync
		// requests are never cut short by the HTTP server.
	}

	return s
}

func (s *Server) listenAndServe() error {
	err := s.httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

func (e *APIError) formatError() string {
	if e.Code != "" {
		return fmt.Sprintf("http %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("http %d: %s", e.StatusCode, e.Message)
}
