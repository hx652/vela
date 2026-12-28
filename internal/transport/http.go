package transport

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
)

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) handleReload(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.Reload(r.Context())
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleListKBs(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.ListKBs(r.Context())
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleSync(w http.ResponseWriter, r *http.Request) {
	kbName, ok := s.kbPathParam(w, r)
	if !ok {
		return
	}

	// Input validation: optional ?full=<bool> query param and/or optional JSON
	// body {"full": bool} or {"full_reembed": bool}.
	var (
		hasQueryFull bool
		queryFull    bool
		hasBodyFull  bool
		bodyFull     bool
	)

	q := r.URL.Query()
	if q.Has("full") {
		parsed, err := strconv.ParseBool(q.Get("full"))
		if err != nil {
			s.writeAPIError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("invalid query parameter full: %q", q.Get("full")))
			return
		}
		hasQueryFull = true
		queryFull = parsed
	}

	body, err := readBoundedBody(r, maxRequestBodyBytes)
	if err != nil {
		s.writeAPIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 {
		var payload struct {
			Full        *bool `json:"full"`
			FullReembed *bool `json:"full_reembed"`
		}
		if err := decodeStrictJSON(trimmed, &payload); err != nil {
			s.writeAPIError(w, http.StatusBadRequest, "invalid_request", "invalid sync request body: "+err.Error())
			return
		}
		if payload.Full != nil && payload.FullReembed != nil && *payload.Full != *payload.FullReembed {
			s.writeAPIError(w, http.StatusBadRequest, "invalid_argument", "conflicting full and full_reembed values")
			return
		}
		if payload.Full != nil {
			hasBodyFull = true
			bodyFull = *payload.Full
		} else if payload.FullReembed != nil {
			hasBodyFull = true
			bodyFull = *payload.FullReembed
		}
	}

	if hasQueryFull && hasBodyFull && queryFull != bodyFull {
		s.writeAPIError(w, http.StatusBadRequest, "invalid_argument", "conflicting full query parameter and request body")
		return
	}

	var opts kb.SyncOptions
	if hasQueryFull {
		opts.Full = queryFull
	} else if hasBodyFull {
		opts.Full = bodyFull
	}

	res, err := s.svc.Sync(r.Context(), kbName, opts)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	kbName, ok := s.kbPathParam(w, r)
	if !ok {
		return
	}
	res, err := s.svc.Status(r.Context(), kbName)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleGetMeta(w http.ResponseWriter, r *http.Request) {
	kbName, ok := s.kbPathParam(w, r)
	if !ok {
		return
	}
	res, err := s.svc.GetMeta(r.Context(), kbName)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleList(w http.ResponseWriter, r *http.Request) {
	kbName, ok := s.kbPathParam(w, r)
	if !ok {
		return
	}

	// Input validation: optional query parameters path, sort, and limit.
	q := r.URL.Query()
	req := kb.ListRequest{
		PathPrefix: q.Get("path"),
		Sort:       kb.ListSort(q.Get("sort")),
	}
	if q.Has("limit") {
		v, err := parseStrictInt(q.Get("limit"))
		if err != nil {
			s.writeAPIError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("invalid query parameter limit: %q", q.Get("limit")))
			return
		}
		req.Limit = &v
	}

	res, err := s.svc.List(r.Context(), kbName, req)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleSearch(w http.ResponseWriter, r *http.Request) {
	kbName, ok := s.kbPathParam(w, r)
	if !ok {
		return
	}

	body, err := readBoundedBody(r, maxRequestBodyBytes)
	if err != nil {
		s.writeAPIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var req retrieval.SearchRequest
	if err := decodeStrictJSON(body, &req); err != nil {
		s.writeAPIError(w, http.StatusBadRequest, "invalid_request", "invalid search request body: "+err.Error())
		return
	}

	res, err := s.svc.Search(r.Context(), kbName, req)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleGet(w http.ResponseWriter, r *http.Request) {
	kbName, ok := s.kbPathParam(w, r)
	if !ok {
		return
	}

	// Input validation: required path and optional 1-based start_line/end_line.
	q := r.URL.Query()
	docPath := q.Get("path")
	if strings.TrimSpace(docPath) == "" {
		s.writeAPIError(w, http.StatusBadRequest, "invalid_argument", "missing required query parameter path")
		return
	}
	req := kb.GetRequest{
		Path: docPath,
	}
	if q.Has("start_line") {
		v, err := parseStrictInt(q.Get("start_line"))
		if err != nil {
			s.writeAPIError(w, http.StatusBadRequest, "invalid_range", fmt.Sprintf("invalid query parameter start_line: %q", q.Get("start_line")))
			return
		}
		req.StartLine = &v
	}
	if q.Has("end_line") {
		v, err := parseStrictInt(q.Get("end_line"))
		if err != nil {
			s.writeAPIError(w, http.StatusBadRequest, "invalid_range", fmt.Sprintf("invalid query parameter end_line: %q", q.Get("end_line")))
			return
		}
		req.EndLine = &v
	}

	res, err := s.svc.Get(r.Context(), kbName, req)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) kbPathParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	kbName := strings.TrimSpace(r.PathValue("kb"))
	if kbName == "" {
		s.writeAPIError(w, http.StatusBadRequest, "invalid_argument", "missing knowledge base name")
		return "", false
	}
	return kbName, true
}

func readBoundedBody(r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("request body too large")
	}
	return data, nil
}

func decodeStrictJSON(data []byte, dst any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("empty JSON body")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func parseStrictInt(s string) (int, error) {
	if !isCanonicalJSONInt(s) {
		return 0, fmt.Errorf("expected integer, got %q", s)
	}
	return strconv.Atoi(s)
}

func isCanonicalJSONInt(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' {
		if len(s) == 1 {
			return false
		}
		i = 1
	}
	if s[i] == '0' {
		return len(s) == i+1
	}
	if s[i] < '1' || s[i] > '9' {
		return false
	}
	for j := i + 1; j < len(s); j++ {
		if s[j] < '0' || s[j] > '9' {
			return false
		}
	}
	return true
}
