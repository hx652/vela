// Package httpapi implements the JSON HTTP transport layer for Vela.
// It exposes a thin http.Handler over a transport-agnostic Backend interface
// and maps domain/validation errors to structured JSON HTTP error responses.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/model"
)

// Sentinel errors returned by Backend implementations to signal HTTP error classes.
var (
	// ErrInvalidInput indicates a malformed or out-of-range caller input (HTTP 400).
	ErrInvalidInput = errors.New("invalid input")
	// ErrNotFound indicates the requested resource does not exist (HTTP 404).
	ErrNotFound = errors.New("not found")
)

const maxSearchBodyBytes = 1 << 20 // 1 MiB

// Backend defines the transport-agnostic operations exposed over HTTP.
// Implementations should wrap ErrInvalidInput or ErrNotFound when callers supply
// bad input or request missing files; all other errors map to HTTP 500.
type Backend interface {
	Status(ctx context.Context) (model.StatusResponse, error)
	List(ctx context.Context, filter string) (model.ListResponse, error)
	Search(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error)
	Get(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error)
	Sync(ctx context.Context) (model.SyncResult, error)
}

type errorResponse struct {
	Error string `json:"error"`
}

// NewHandler returns an http.Handler serving Vela's JSON API endpoints:
//   - GET  /status
//   - GET  /list[?path=...]
//   - POST /search
//   - GET  /get?path=...[&start_line=N&end_line=M]
//   - POST /sync
//
// All error responses (including 400, 404, 405, 413, and 500) are encoded as
// JSON objects of the form {"error": "..."}. Panics if backend is nil.
func NewHandler(backend Backend) http.Handler {
	if backend == nil {
		panic("httpapi: backend must not be nil")
	}

	h := &handler{backend: backend}
	return http.HandlerFunc(h.serveHTTP)
}

type handler struct {
	backend Backend
}

func (h *handler) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/status":
		h.handleStatus(w, r)
	case "/list":
		h.handleList(w, r)
	case "/search":
		h.handleSearch(w, r)
	case "/get":
		h.handleGet(w, r)
	case "/sync":
		h.handleSync(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (h *handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	resp, err := h.backend.Status(r.Context())
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) handleList(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	// Input validation: reject malformed query encoding.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid query parameters: %v", err))
		return
	}
	filter := q.Get("path")
	resp, err := h.backend.List(r.Context(), filter)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	// Input validation: enforce body size limit, decode strict single JSON object,
	// and require at least a question or one non-empty keyword.
	r.Body = http.MaxBytesReader(w, r.Body, maxSearchBodyBytes)
	dec := json.NewDecoder(r.Body)

	var req model.SearchRequest
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body: trailing data")
		return
	}
	if req.Limit < 0 {
		writeError(w, http.StatusBadRequest, "limit must be >= 0")
		return
	}
	if !hasSearchQuery(req) {
		writeError(w, http.StatusBadRequest, "question or keywords must be provided")
		return
	}

	resp, err := h.backend.Search(r.Context(), req)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) handleGet(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	// Input validation: parse query parameters, require non-empty path, and validate optional line bounds.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid query parameters: %v", err))
		return
	}
	relPath := strings.TrimSpace(q.Get("path"))
	if relPath == "" {
		writeError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}

	startLine, err := parseOptionalNonNegInt(q.Get("start_line"), "start_line")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	endLine, err := parseOptionalNonNegInt(q.Get("end_line"), "end_line")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if endLine > 0 && startLine > endLine {
		writeError(w, http.StatusBadRequest, "start_line must be <= end_line")
		return
	}

	resp, err := h.backend.Get(r.Context(), relPath, startLine, endLine)
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) handleSync(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	resp, err := h.backend.Sync(r.Context())
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func hasSearchQuery(req model.SearchRequest) bool {
	if strings.TrimSpace(req.Question) != "" {
		return true
	}
	for _, kw := range req.Keywords {
		if strings.TrimSpace(kw) != "" {
			return true
		}
	}
	return false
}

func parseOptionalNonNegInt(raw, name string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s must be >= 0", name)
	}
	return n, nil
}

func requireMethod(w http.ResponseWriter, r *http.Request, allowed string) bool {
	if r.Method == allowed {
		return true
	}
	w.Header().Set("Allow", allowed)
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

func writeBackendError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
