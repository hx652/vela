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
	readBodyTimeout := opts.ReadBodyTimeout
	if readBodyTimeout <= 0 {
		readBodyTimeout = DefaultReadBodyTimeout
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}

	s := &Server{
		svc:             svc,
		readBodyTimeout: readBodyTimeout,
	}

	mux := http.NewServeMux()

	// Streamable HTTP MCP endpoint (POST only; other methods automatically
	// receive 405 Method Not Allowed with Allow: POST from ServeMux).
	mux.HandleFunc("POST /mcp", s.handleMCP)

	// Plain HTTP management and query API.
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /kbs", s.handleListKBs)
	mux.HandleFunc("POST /reload", s.handleReload)
	mux.HandleFunc("GET /kbs/{kb}/meta", s.handleGetMeta)
	mux.HandleFunc("POST /kbs/{kb}/sync", s.handleSync)
	mux.HandleFunc("GET /kbs/{kb}/status", s.handleStatus)
	mux.HandleFunc("GET /kbs/{kb}/list", s.handleList)
	mux.HandleFunc("POST /kbs/{kb}/search", s.handleSearch)
	mux.HandleFunc("GET /kbs/{kb}/get", s.handleGet)

	handler := originMiddleware(mux)
	s.handler = handler
	s.httpServer = &http.Server{
		Addr:              opts.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		// WriteTimeout is intentionally left unset so long-running /sync
		// requests are never cut short by the HTTP server.
	}

	return s
}

func originMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Input validation: enforce empty or localhost-only Origin header across all routes.
		if !isAllowedOrigin(r.Header.Get("Origin")) {
			writeAPIError(w, APIError{
				StatusCode: http.StatusForbidden,
				Code:       "forbidden_origin",
				Message:    "origin is not allowed",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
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
