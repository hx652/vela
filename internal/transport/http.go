package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/hx652/vela/internal/harbor"
)

type listKBsResponse struct {
	KBs []harbor.KBSummary `json:"kbs"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.svc.Health(r.Context()))
}

func (s *Server) handleListKBs(w http.ResponseWriter, _ *http.Request) {
	kbs := s.svc.ListKBs()
	if kbs == nil {
		kbs = []harbor.KBSummary{}
	}
	writeJSON(w, http.StatusOK, listKBsResponse{KBs: kbs})
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	report, err := s.svc.Reload(r.Context())
	if err != nil {
		apiErr := mapServiceError(err)
		if report != nil {
			apiErr.Report = report
		}
		writeAPIError(w, apiErr)
		return
	}
	if report == nil {
		report = &harbor.ReloadReport{
			Added:               []string{},
			Updated:             []string{},
			Removed:             []string{},
			Unchanged:           []string{},
			ContentScopeChanged: []string{},
		}
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleGetMeta(w http.ResponseWriter, r *http.Request) {
	kb := r.PathValue("kb")
	res, err := s.svc.GetMeta(r.Context(), kb)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if res.Files == nil {
		res.Files = []harbor.MetaFile{}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	kb := r.PathValue("kb")
	var opts harbor.SyncOptions
	if apiErr := s.decodeJSONBody(w, r, &opts, true); apiErr != nil {
		writeAPIError(w, *apiErr)
		return
	}

	res, err := s.svc.Sync(r.Context(), kb, opts)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	kb := r.PathValue("kb")
	res, err := s.svc.Status(r.Context(), kb)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	kb := r.PathValue("kb")
	q := r.URL.Query()

	// Validate optional integer query parameter (0 != omitted).
	limit, err := parseOptionalIntQuery(q, "limit")
	if err != nil {
		writeAPIError(w, APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    err.Error(),
		})
		return
	}

	req := harbor.ListRequest{
		Path:  q.Get("path"),
		Sort:  q.Get("sort"),
		Limit: limit,
	}

	res, err := s.svc.List(r.Context(), kb, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	kb := r.PathValue("kb")
	var req harbor.SearchRequest
	if apiErr := s.decodeJSONBody(w, r, &req, false); apiErr != nil {
		writeAPIError(w, *apiErr)
		return
	}

	res, err := s.svc.Search(r.Context(), kb, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	kb := r.PathValue("kb")
	q := r.URL.Query()

	// Validate optional integer query parameters (0 != omitted).
	startLine, err := parseOptionalIntQuery(q, "start_line")
	if err != nil {
		writeAPIError(w, APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    err.Error(),
		})
		return
	}
	endLine, err := parseOptionalIntQuery(q, "end_line")
	if err != nil {
		writeAPIError(w, APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    err.Error(),
		})
		return
	}

	req := harbor.GetRequest{
		Path:      q.Get("path"),
		StartLine: startLine,
		EndLine:   endLine,
	}

	res, err := s.svc.Get(r.Context(), kb, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Input validation: parse an optional integer query parameter, returning nil
// only when the key is absent.
func parseOptionalIntQuery(q url.Values, key string) (*int, error) {
	if !q.Has(key) {
		return nil, nil
	}
	raw := q.Get(key)
	v, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s query parameter: %q", key, raw)
	}
	return &v, nil
}

// Input validation: read a bounded request body under a per-request read
// deadline, then clear the deadline before handler execution (so long /sync
// calls never inherit a body-read deadline).
func (s *Server) readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if s.readBodyTimeout > 0 {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(s.readBodyTimeout)); err == nil {
			defer func() {
				_ = rc.SetReadDeadline(time.Time{})
			}()
		}
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes))
}

func isReadTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// Input validation: read and strictly decode a bounded JSON object body.
func (s *Server) decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, optional bool) *APIError {
	raw, err := s.readRequestBody(w, r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return &APIError{
				StatusCode: http.StatusRequestEntityTooLarge,
				Code:       "body_too_large",
				Message:    "request body exceeds maximum allowed size",
			}
		}
		if isReadTimeoutError(err) {
			return &APIError{
				StatusCode: http.StatusRequestTimeout,
				Code:       "request_timeout",
				Message:    "timed out reading request body",
			}
		}
		return &APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    fmt.Sprintf("failed to read request body: %v", err),
		}
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if optional {
			return nil
		}
		return &APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    "request body is required",
		}
	}

	if trimmed[0] != '{' {
		return &APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    "request body must be a JSON object",
		}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    fmt.Sprintf("invalid JSON body: %v", err),
		}
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return &APIError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_input",
			Message:    "unexpected trailing data in JSON body",
		}
	}

	return nil
}

func mapServiceError(err error) APIError {
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr):
		return APIError{StatusCode: http.StatusRequestEntityTooLarge, Code: "body_too_large", Message: err.Error()}
	case errors.Is(err, harbor.ErrInvalidConfig):
		return APIError{StatusCode: http.StatusBadRequest, Code: "invalid_config", Message: err.Error()}
	case errors.Is(err, harbor.ErrKBNotFound):
		return APIError{StatusCode: http.StatusNotFound, Code: "kb_not_found", Message: err.Error()}
	case errors.Is(err, harbor.ErrDocNotFound):
		return APIError{StatusCode: http.StatusNotFound, Code: "doc_not_found", Message: err.Error()}
	case errors.Is(err, harbor.ErrMetaFile):
		return APIError{StatusCode: http.StatusForbidden, Code: "meta_file", Message: err.Error()}
	case errors.Is(err, harbor.ErrMetaTooLarge):
		return APIError{StatusCode: http.StatusUnprocessableEntity, Code: "meta_too_large", Message: err.Error()}
	case errors.Is(err, harbor.ErrInvalidMetaFile):
		return APIError{StatusCode: http.StatusUnprocessableEntity, Code: "invalid_meta_file", Message: err.Error()}
	case errors.Is(err, harbor.ErrIgnored):
		return APIError{StatusCode: http.StatusForbidden, Code: "path_ignored", Message: err.Error()}
	case errors.Is(err, harbor.ErrInvalidInput):
		return APIError{StatusCode: http.StatusBadRequest, Code: "invalid_input", Message: err.Error()}
	case errors.Is(err, harbor.ErrUnsupportedIgnoreSyntax):
		return APIError{StatusCode: http.StatusBadRequest, Code: "invalid_ignore", Message: err.Error()}
	case errors.Is(err, harbor.ErrEmbedFingerprintMismatch):
		return APIError{StatusCode: http.StatusConflict, Code: "fingerprint_mismatch", Message: err.Error()}
	case errors.Is(err, harbor.ErrInferDisabled):
		return APIError{StatusCode: http.StatusBadRequest, Code: "infer_disabled", Message: err.Error()}
	case errors.Is(err, harbor.ErrInferUnavailable):
		return APIError{StatusCode: http.StatusServiceUnavailable, Code: "infer_unavailable", Message: err.Error()}
	case errors.Is(err, harbor.ErrInferInvalidResponse):
		return APIError{StatusCode: http.StatusBadGateway, Code: "infer_invalid_response", Message: err.Error()}
	case errors.Is(err, harbor.ErrClosed):
		return APIError{StatusCode: http.StatusServiceUnavailable, Code: "harbor_closed", Message: err.Error()}
	case errors.Is(err, context.DeadlineExceeded):
		return APIError{StatusCode: http.StatusGatewayTimeout, Code: "timeout", Message: err.Error()}
	default:
		return APIError{StatusCode: http.StatusInternalServerError, Code: "internal_error", Message: err.Error()}
	}
}

func writeServiceError(w http.ResponseWriter, err error) {
	writeAPIError(w, mapServiceError(err))
}

func writeAPIError(w http.ResponseWriter, apiErr APIError) {
	writeJSON(w, apiErr.StatusCode, apiErr)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"status_code":500,"code":"internal_error","error":"failed to encode JSON response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
