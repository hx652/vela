package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/model"
)

var errRequestBodyTooLarge = errors.New("request body too large")

type errorEnvelope struct {
	Error string `json:"error"`
}

func (h *handler) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "not found")
}

func (h *handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	res, err := h.svc.Status(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *handler) handleList(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	req := model.ListRequest{
		Path: r.URL.Query().Get("path"),
	}
	res, err := h.svc.List(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	// Input validation: decode and check search payload.
	var req model.SearchRequest
	if err := decodeJSONBody(w, r.Body, &req); err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateSearchRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := h.svc.Search(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *handler) handleGet(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	// Input validation: parse path and optional 1-based inclusive line bounds.
	q := r.URL.Query()
	req := model.GetRequest{
		Path: strings.TrimSpace(q.Get("path")),
	}
	if raw := strings.TrimSpace(q.Get("start_line")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, http.StatusBadRequest, "start_line must be a positive integer")
			return
		}
		req.StartLine = v
	}
	if raw := strings.TrimSpace(q.Get("end_line")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, http.StatusBadRequest, "end_line must be a positive integer")
			return
		}
		req.EndLine = v
	}
	if err := validateGetRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	res, err := h.svc.Get(r.Context(), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *handler) handleSync(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	res, err := h.svc.Sync(r.Context())
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func requireMethod(w http.ResponseWriter, r *http.Request, allowed string) bool {
	if r.Method == allowed {
		return true
	}
	w.Header().Set("Allow", allowed)
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

func decodeJSONBody(w http.ResponseWriter, body io.ReadCloser, dst any) error {
	limited := http.MaxBytesReader(w, body, maxRequestBodyBytes)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestBodyTooLarge
		}
		if errors.Is(err, io.EOF) {
			return errors.New("request body is empty")
		}
		return errors.New("invalid JSON body: " + err.Error())
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestBodyTooLarge
		}
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func validateSearchRequest(req model.SearchRequest) error {
	if strings.TrimSpace(req.Question) == "" && len(req.Keywords) == 0 {
		return errors.New("question or keywords is required")
	}
	if req.Limit < 0 {
		return errors.New("limit must be non-negative")
	}
	return nil
}

func validateGetRequest(req model.GetRequest) error {
	if strings.TrimSpace(req.Path) == "" {
		return errors.New("path is required")
	}
	if req.StartLine < 0 {
		return errors.New("start_line must be non-negative")
	}
	if req.EndLine < 0 {
		return errors.New("end_line must be non-negative")
	}
	if req.StartLine > 0 && req.EndLine > 0 && req.EndLine < req.StartLine {
		return errors.New("end_line must be greater than or equal to start_line")
	}
	return nil
}

func writeServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, fs.ErrInvalid) || isClientInputError(err):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func isClientInputError(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"invalid get path",
		"invalid list path",
		"invalid path",
		"absolute path",
		"escapes root",
		"is a directory",
		"exceeds total lines",
		"exceeds end_line",
		"invalid line range",
		"start_line",
		"end_line",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorEnvelope{Error: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"failed to encode response"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
