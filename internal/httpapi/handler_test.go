package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hx652/vela/internal/httpapi"
	"github.com/hx652/vela/internal/model"
)

type stubBackend struct {
	statusFn func(ctx context.Context) (model.StatusResponse, error)
	listFn   func(ctx context.Context, filter string) (model.ListResponse, error)
	searchFn func(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error)
	getFn    func(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error)
	syncFn   func(ctx context.Context) (model.SyncResult, error)
}

func (s *stubBackend) Status(ctx context.Context) (model.StatusResponse, error) {
	if s.statusFn != nil {
		return s.statusFn(ctx)
	}
	return model.StatusResponse{}, nil
}

func (s *stubBackend) List(ctx context.Context, filter string) (model.ListResponse, error) {
	if s.listFn != nil {
		return s.listFn(ctx, filter)
	}
	return model.ListResponse{}, nil
}

func (s *stubBackend) Search(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
	if s.searchFn != nil {
		return s.searchFn(ctx, req)
	}
	return model.SearchResponse{}, nil
}

func (s *stubBackend) Get(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
	if s.getFn != nil {
		return s.getFn(ctx, relPath, startLine, endLine)
	}
	return model.GetResult{}, nil
}

func (s *stubBackend) Sync(ctx context.Context) (model.SyncResult, error) {
	if s.syncFn != nil {
		return s.syncFn(ctx)
	}
	return model.SyncResult{}, nil
}

func decodeErrorBody(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("expected JSON error body, got %q: %v", string(body), err)
	}
	if payload.Error == "" {
		t.Fatalf("expected non-empty error field in %q", string(body))
	}
	return payload.Error
}

func TestNewHandlerNilBackendPanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic when backend is nil")
		}
	}()
	_ = httpapi.NewHandler(nil)
}

func TestStatusEndpoint(t *testing.T) {
	want := model.StatusResponse{
		Root:       "/kb",
		DocCount:   12,
		ChunkCount: 48,
		LastSyncAt: "2026-11-25T10:00:00Z",
		Capabilities: model.Capabilities{
			BM25: true,
		},
		Pending: model.PendingChanges{
			Added: 1,
			Stale: true,
		},
	}

	h := httpapi.NewHandler(&stubBackend{
		statusFn: func(ctx context.Context) (model.StatusResponse, error) {
			return want, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}

	var got model.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestListEndpoint(t *testing.T) {
	var gotFilter string
	want := model.ListResponse{
		Items: []model.ListItem{
			{
				Path:     "notes/design.md",
				Title:    "Design",
				Summary:  "Architecture notes",
				OutLinks: []string{"notes/api.md"},
			},
		},
	}

	h := httpapi.NewHandler(&stubBackend{
		listFn: func(ctx context.Context, filter string) (model.ListResponse, error) {
			gotFilter = filter
			return want, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/list?path=notes", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if gotFilter != "notes" {
		t.Fatalf("filter = %q, want %q", gotFilter, "notes")
	}

	var got model.ListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].Path != "notes/design.md" {
		t.Fatalf("unexpected items: %+v", got.Items)
	}

	t.Run("malformed query encoding returns 400", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/list?path=%ZZ", nil)
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
		decodeErrorBody(t, rec.Body.Bytes())
	})
}

func TestSearchEndpointSuccess(t *testing.T) {
	var gotReq model.SearchRequest
	want := model.SearchResponse{
		Hits: []model.SearchHit{
			{
				Path:        "notes/search.md",
				Title:       "Search",
				HeadingPath: "Search > BM25",
				StartLine:   10,
				EndLine:     24,
				Snippet:     "BM25 scoring <details>",
				Score:       3.14,
			},
		},
		SyncCoverage: model.SyncCoverage{
			LastSyncAt: "2026-11-25T10:00:00Z",
		},
	}

	h := httpapi.NewHandler(&stubBackend{
		searchFn: func(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
			gotReq = req
			return want, nil
		},
	})

	body := `{"question":"how does BM25 work","keywords":["bm25","tokenizer"],"limit":5}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(body))
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if gotReq.Question != "how does BM25 work" || gotReq.Limit != 5 || len(gotReq.Keywords) != 2 {
		t.Fatalf("unexpected backend request: %+v", gotReq)
	}

	// Ensure HTML characters are not unnecessarily escaped.
	if strings.Contains(rec.Body.String(), `\u003c`) {
		t.Fatalf("expected unescaped HTML in JSON body: %s", rec.Body.String())
	}

	var got model.SearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(got.Hits) != 1 || got.Hits[0].Snippet != "BM25 scoring <details>" {
		t.Fatalf("unexpected response: %+v", got)
	}
}

func TestSearchEndpointValidation(t *testing.T) {
	h := httpapi.NewHandler(&stubBackend{
		searchFn: func(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
			return model.SearchResponse{}, nil
		},
	})

	tests := []struct {
		name       string
		body       io.Reader
		wantStatus int
	}{
		{
			name:       "empty body",
			body:       strings.NewReader(""),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed JSON",
			body:       strings.NewReader(`{"question":`),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "trailing JSON data",
			body:       strings.NewReader(`{"question":"ok"}{"extra":1}`),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty question and keywords",
			body:       strings.NewReader(`{"question":"   ","keywords":["  "]}`),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "negative limit",
			body:       strings.NewReader(`{"question":"ok","limit":-1}`),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "keywords only is allowed",
			body:       strings.NewReader(`{"keywords":["sqlite"]}`),
			wantStatus: http.StatusOK,
		},
		{
			name:       "body exceeds 1 MiB limit",
			body:       bytes.NewReader([]byte(`{"question":"` + strings.Repeat("a", (1<<20)+64) + `"}`)),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name:       "oversized trailing whitespace exceeds 1 MiB limit",
			body:       bytes.NewReader([]byte(`{"question":"ok"}` + strings.Repeat(" ", (1<<20)+64))),
			wantStatus: http.StatusRequestEntityTooLarge,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/search", tc.body)
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus >= 400 {
				decodeErrorBody(t, rec.Body.Bytes())
			}
		})
	}
}

func TestGetEndpoint(t *testing.T) {
	var gotPath string
	var gotStart, gotEnd int

	h := httpapi.NewHandler(&stubBackend{
		getFn: func(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
			gotPath, gotStart, gotEnd = relPath, startLine, endLine
			return model.GetResult{
				Path:       relPath,
				StartLine:  startLine,
				EndLine:    endLine,
				TotalLines: 100,
				Content:    "line content",
			}, nil
		},
	})

	t.Run("valid range", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/get?path=docs/a.md&start_line=5&end_line=15", nil)
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotPath != "docs/a.md" || gotStart != 5 || gotEnd != 15 {
			t.Fatalf("got (%q, %d, %d), want (%q, 5, 15)", gotPath, gotStart, gotEnd, "docs/a.md")
		}
	})

	t.Run("valid start_line without end_line", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/get?path=docs/a.md&start_line=10", nil)
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotStart != 10 || gotEnd != 0 {
			t.Fatalf("got (%d, %d), want (10, 0)", gotStart, gotEnd)
		}
	})

	invalidQueries := []string{
		"/get",
		"/get?path=%ZZ",
		"/get?path=%20%20",
		"/get?path=a.md&start_line=abc",
		"/get?path=a.md&end_line=xyz",
		"/get?path=a.md&start_line=-1",
		"/get?path=a.md&end_line=-2",
		"/get?path=a.md&start_line=20&end_line=10",
	}
	for _, target := range invalidQueries {
		t.Run("invalid "+target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, target, nil)
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			decodeErrorBody(t, rec.Body.Bytes())
		})
	}
}

func TestSyncEndpoint(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	want := model.SyncResult{
		Added:     2,
		Updated:   1,
		Deleted:   0,
		Unchanged: 9,
		SyncedAt:  now,
	}

	h := httpapi.NewHandler(&stubBackend{
		syncFn: func(ctx context.Context) (model.SyncResult, error) {
			return want, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sync", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var got model.SyncResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !got.SyncedAt.Equal(want.SyncedAt) || got.Added != want.Added || got.Updated != want.Updated || got.Unchanged != want.Unchanged {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestBackendErrorMapping(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{
			name:       "ErrInvalidInput maps to 400",
			err:        fmt.Errorf("path escapes root: %w", httpapi.ErrInvalidInput),
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "ErrNotFound maps to 404",
			err:        fmt.Errorf("doc missing: %w", httpapi.ErrNotFound),
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "os.ErrNotExist maps to 500",
			err:        fmt.Errorf("open file: %w", os.ErrNotExist),
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "other error maps to 500",
			err:        errors.New("sqlite busy"),
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := httpapi.NewHandler(&stubBackend{
				getFn: func(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
					return model.GetResult{}, tc.err
				},
			})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/get?path=missing.md", nil)
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			msg := decodeErrorBody(t, rec.Body.Bytes())
			if !strings.Contains(msg, tc.err.Error()) {
				t.Fatalf("error message = %q, want substring %q", msg, tc.err.Error())
			}
		})
	}
}

func TestRoutingErrorsReturnJSON(t *testing.T) {
	h := httpapi.NewHandler(&stubBackend{})

	t.Run("unknown path returns 404 JSON", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/unknown", nil)
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		decodeErrorBody(t, rec.Body.Bytes())
	})

	wrongMethods := []struct {
		method string
		path   string
		allow  string
	}{
		{http.MethodPost, "/status", http.MethodGet},
		{http.MethodPost, "/list", http.MethodGet},
		{http.MethodGet, "/search", http.MethodPost},
		{http.MethodPost, "/get?path=a.md", http.MethodGet},
		{http.MethodGet, "/sync", http.MethodPost},
	}
	for _, tc := range wrongMethods {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Fatalf("Allow = %q, want %q", got, tc.allow)
			}
			decodeErrorBody(t, rec.Body.Bytes())
		})
	}
}
