package transport

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/scope"
)

const (
	defaultServerVersion = "v3"
	maxRequestBodyBytes  = 4 << 20 // 4 MiB
)

type server struct {
	svc            Service
	logger         *slog.Logger
	allowedOrigins map[string]struct{}
	serverVersion  string
}

func newHandler(svc Service, opts ServerOptions) http.Handler {
	if svc == nil {
		panic("transport.NewHandler: nil Service")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	version := strings.TrimSpace(opts.ServerVersion)
	if version == "" {
		version = defaultServerVersion
	}

	allowed := make(map[string]struct{}, len(opts.AllowedOrigins))
	for _, o := range opts.AllowedOrigins {
		norm := normalizeOrigin(o)
		if norm != "" {
			allowed[norm] = struct{}{}
		}
	}

	s := &server{
		svc:            svc,
		logger:         logger,
		allowedOrigins: allowed,
		serverVersion:  version,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)

	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /reload", s.handleReload)
	mux.HandleFunc("GET /kbs", s.handleListKBs)
	mux.HandleFunc("POST /kbs/{kb}/sync", s.handleSync)
	mux.HandleFunc("GET /kbs/{kb}/status", s.handleStatus)
	mux.HandleFunc("GET /kbs/{kb}/meta", s.handleGetMeta)
	mux.HandleFunc("GET /kbs/{kb}/list", s.handleList)
	mux.HandleFunc("POST /kbs/{kb}/search", s.handleSearch)
	mux.HandleFunc("GET /kbs/{kb}/get", s.handleGet)

	return mux
}

// isOriginAllowed validates the HTTP Origin header for /mcp DNS rebinding
// protection. Missing Origin is permitted; present Origin must be localhost,
// 127.0.0.1, [::1], or explicitly configured in AllowedOrigins.
func (s *server) isOriginAllowed(r *http.Request) bool {
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true
	}
	// Reject multiple or malformed Origin headers strictly.
	if len(values) > 1 {
		return false
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		return true
	}
	if _, ok := s.allowedOrigins[normalizeOrigin(raw)]; ok {
		return true
	}

	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.ToLower(raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"status_code":500,"code":"internal_error","message":"failed to encode response"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (s *server) writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, APIError{
		StatusCode: status,
		Code:       code,
		Message:    msg,
	})
}

func (s *server) writeServiceError(w http.ResponseWriter, err error) {
	status, code := mapServiceError(err)
	if status >= 500 {
		s.logger.Error("request failed", "status", status, "code", code, "error", err)
	}
	s.writeAPIError(w, status, code, err.Error())
}

// mapServiceError maps domain sentinel errors to HTTP status codes and
// machine-readable error codes.
func mapServiceError(err error) (int, string) {
	switch {
	case errors.Is(err, harbor.ErrUnknownKB):
		return http.StatusNotFound, "unknown_kb"
	case errors.Is(err, kb.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, kb.ErrMetaFile):
		return http.StatusForbidden, "meta_file"
	case errors.Is(err, kb.ErrIgnored):
		return http.StatusForbidden, "ignored"
	case errors.Is(err, kb.ErrPathEscape), errors.Is(err, scope.ErrPathEscape):
		return http.StatusBadRequest, "path_escape"
	case errors.Is(err, kb.ErrInvalidArgument):
		return http.StatusBadRequest, "invalid_argument"
	case errors.Is(err, kb.ErrInvalidRange):
		return http.StatusBadRequest, "invalid_range"
	case errors.Is(err, retrieval.ErrInvalidRequest):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, scope.ErrInvalidIgnoreRule):
		return http.StatusBadRequest, "invalid_ignore_rule"
	case errors.Is(err, config.ErrInvalidConfig):
		return http.StatusBadRequest, "invalid_config"
	case errors.Is(err, scope.ErrMetaIgnoredConflict):
		return http.StatusConflict, "meta_ignored_conflict"
	case errors.Is(err, kb.ErrNotSynced):
		return http.StatusConflict, "not_synced"
	case errors.Is(err, kb.ErrNeedsFullReembed):
		return http.StatusConflict, "needs_full_reembed"
	case errors.Is(err, kb.ErrRootMismatch):
		return http.StatusConflict, "root_mismatch"
	case errors.Is(err, harbor.ErrClosed), errors.Is(err, kb.ErrClosed):
		return http.StatusServiceUnavailable, "closed"
	case errors.Is(err, infer.ErrUnavailable), errors.Is(err, infer.ErrDisabled):
		return http.StatusServiceUnavailable, "unavailable"
	case errors.Is(err, infer.ErrInvalidResponse):
		return http.StatusBadGateway, "invalid_upstream_response"
	case errors.Is(err, infer.ErrInvalidConfig):
		return http.StatusInternalServerError, "infer_invalid_config"
	case errors.Is(err, kb.ErrSyncIncomplete):
		return http.StatusInternalServerError, "sync_incomplete"
	case errors.Is(err, kb.ErrRefreshAfterCommit):
		return http.StatusInternalServerError, "refresh_after_commit"
	case errors.Is(err, harbor.ErrReloadCleanup):
		return http.StatusInternalServerError, "reload_cleanup"
	case errors.Is(err, harbor.ErrReloadReplace):
		return http.StatusInternalServerError, "reload_replace"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "timeout"
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, "canceled"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}
