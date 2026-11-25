package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hx652/vela/internal/httpapi"
	"github.com/hx652/vela/internal/model"
)

type mockBackend struct {
	statusFn func(ctx context.Context) (model.StatusResponse, error)
	listFn   func(ctx context.Context, filter string) (model.ListResponse, error)
	searchFn func(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error)
	getFn    func(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error)
	syncFn   func(ctx context.Context) (model.SyncResult, error)
}

func (m *mockBackend) Status(ctx context.Context) (model.StatusResponse, error) {
	return m.statusFn(ctx)
}

func (m *mockBackend) List(ctx context.Context, filter string) (model.ListResponse, error) {
	return m.listFn(ctx, filter)
}

func (m *mockBackend) Search(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
	return m.searchFn(ctx, req)
}

func (m *mockBackend) Get(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
	return m.getFn(ctx, relPath, startLine, endLine)
}

func (m *mockBackend) Sync(ctx context.Context) (model.SyncResult, error) {
	return m.syncFn(ctx)
}

func TestNewClientDefaultsAndNormalization(t *testing.T) {
	if got := NewClient("").baseURL; got != DefaultServerAddr {
		t.Fatalf("empty baseURL = %q, want %q", got, DefaultServerAddr)
	}
	if got := NewClient("127.0.0.1:9000/").baseURL; got != "http://127.0.0.1:9000" {
		t.Fatalf("normalized baseURL = %q, want %q", got, "http://127.0.0.1:9000")
	}
}

func TestClientRoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

	var capturedListFilter string
	var capturedSearchReq model.SearchRequest
	var capturedGetPath string
	var capturedGetStart, capturedGetEnd int

	backend := &mockBackend{
		statusFn: func(ctx context.Context) (model.StatusResponse, error) {
			return model.StatusResponse{
				Root:         "/kb",
				DocCount:     3,
				ChunkCount:   10,
				Capabilities: model.Capabilities{BM25: true},
			}, nil
		},
		listFn: func(ctx context.Context, filter string) (model.ListResponse, error) {
			capturedListFilter = filter
			return model.ListResponse{
				Items: []model.ListItem{{Path: "guides/intro.md", Title: "Intro"}},
			}, nil
		},
		searchFn: func(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
			capturedSearchReq = req
			return model.SearchResponse{
				Hits: []model.SearchHit{{Path: "guides/intro.md", Title: "Intro", Score: 2.5}},
			}, nil
		},
		getFn: func(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
			capturedGetPath, capturedGetStart, capturedGetEnd = relPath, startLine, endLine
			if relPath == "missing.md" {
				return model.GetResult{}, fmt.Errorf("file not found: %w", httpapi.ErrNotFound)
			}
			return model.GetResult{
				Path:       relPath,
				StartLine:  startLine,
				EndLine:    endLine,
				TotalLines: 40,
				Content:    "# Intro\nhello",
			}, nil
		},
		syncFn: func(ctx context.Context) (model.SyncResult, error) {
			return model.SyncResult{Added: 1, Unchanged: 2, SyncedAt: now}, nil
		},
	}

	srv := httptest.NewServer(httpapi.NewHandler(backend))
	defer srv.Close()

	client := NewClient(srv.URL)
	ctx := context.Background()

	statusResp, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if statusResp.DocCount != 3 || !statusResp.Capabilities.BM25 {
		t.Fatalf("unexpected Status: %+v", statusResp)
	}

	listResp, err := client.List(ctx, "guides")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if capturedListFilter != "guides" || len(listResp.Items) != 1 {
		t.Fatalf("unexpected List: filter=%q items=%+v", capturedListFilter, listResp.Items)
	}

	searchResp, err := client.Search(ctx, model.SearchRequest{
		Question: "how to start",
		Keywords: []string{"intro", "setup"},
		Limit:    4,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if capturedSearchReq.Question != "how to start" || capturedSearchReq.Limit != 4 || len(capturedSearchReq.Keywords) != 2 {
		t.Fatalf("unexpected Search request: %+v", capturedSearchReq)
	}
	if len(searchResp.Hits) != 1 || searchResp.Hits[0].Path != "guides/intro.md" {
		t.Fatalf("unexpected Search response: %+v", searchResp)
	}

	getResp, err := client.Get(ctx, "guides/intro.md", 2, 10)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if capturedGetPath != "guides/intro.md" || capturedGetStart != 2 || capturedGetEnd != 10 {
		t.Fatalf("unexpected Get args: (%q, %d, %d)", capturedGetPath, capturedGetStart, capturedGetEnd)
	}
	if getResp.Content != "# Intro\nhello" {
		t.Fatalf("unexpected Get content: %q", getResp.Content)
	}

	syncResp, err := client.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if syncResp.Added != 1 || !syncResp.SyncedAt.Equal(now) {
		t.Fatalf("unexpected Sync: %+v", syncResp)
	}

	// Verify server error decoding into *APIError.
	_, err = client.Get(ctx, "missing.md", 0, 0)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T (%v)", err, err)
	}
	if apiErr.StatusCode != 404 || !strings.Contains(apiErr.Message, "file not found") {
		t.Fatalf("unexpected APIError: %+v", apiErr)
	}
}

func TestRunClientCommand(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

	var lastSearch model.SearchRequest
	var lastListFilter string
	var lastGetPath string
	var lastGetStart, lastGetEnd int

	backend := &mockBackend{
		statusFn: func(ctx context.Context) (model.StatusResponse, error) {
			return model.StatusResponse{Root: "/kb", DocCount: 7}, nil
		},
		listFn: func(ctx context.Context, filter string) (model.ListResponse, error) {
			lastListFilter = filter
			return model.ListResponse{Items: []model.ListItem{{Path: "a.md", Title: "A"}}}, nil
		},
		searchFn: func(ctx context.Context, req model.SearchRequest) (model.SearchResponse, error) {
			lastSearch = req
			return model.SearchResponse{
				Hits: []model.SearchHit{{Path: "a.md", Title: "A", Score: 1.5}},
			}, nil
		},
		getFn: func(ctx context.Context, relPath string, startLine, endLine int) (model.GetResult, error) {
			lastGetPath, lastGetStart, lastGetEnd = relPath, startLine, endLine
			return model.GetResult{Path: relPath, StartLine: startLine, EndLine: endLine, Content: "hello"}, nil
		},
		syncFn: func(ctx context.Context) (model.SyncResult, error) {
			return model.SyncResult{Updated: 2, SyncedAt: now}, nil
		},
	}

	srv := httptest.NewServer(httpapi.NewHandler(backend))
	defer srv.Close()

	t.Run("status with --addr override", func(t *testing.T) {
		var out bytes.Buffer
		if err := runClientCommand(context.Background(), "status", []string{"--addr", srv.URL}, "http://127.0.0.1:1", &out); err != nil {
			t.Fatalf("status failed: %v", err)
		}
		if !strings.Contains(out.String(), "\n  \"doc_count\": 7") {
			t.Fatalf("expected indented JSON output, got:\n%s", out.String())
		}
	})

	t.Run("sync with defaultAddr and nil ctx fallback", func(t *testing.T) {
		var out bytes.Buffer
		if err := runClientCommand(nil, "sync", nil, srv.URL, &out); err != nil {
			t.Fatalf("sync failed: %v", err)
		}
		var got model.SyncResult
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal stdout: %v", err)
		}
		if got.Updated != 2 {
			t.Fatalf("got %+v, want Updated=2", got)
		}
	})

	t.Run("list with --path", func(t *testing.T) {
		var out bytes.Buffer
		if err := runClientCommand(context.Background(), "list", []string{"--path", "docs/sub"}, srv.URL, &out); err != nil {
			t.Fatalf("list failed: %v", err)
		}
		if lastListFilter != "docs/sub" {
			t.Fatalf("filter = %q, want %q", lastListFilter, "docs/sub")
		}
	})

	t.Run("search with repeatable --keyword and multi-word question", func(t *testing.T) {
		var out bytes.Buffer
		args := []string{"--limit", "3", "--keyword", "sqlite", "--keyword", "bm25", "how", "does", "indexing", "work"}
		if err := runClientCommand(context.Background(), "search", args, srv.URL, &out); err != nil {
			t.Fatalf("search failed: %v", err)
		}
		if lastSearch.Question != "how does indexing work" || lastSearch.Limit != 3 {
			t.Fatalf("unexpected search req: %+v", lastSearch)
		}
		if len(lastSearch.Keywords) != 2 || lastSearch.Keywords[0] != "sqlite" || lastSearch.Keywords[1] != "bm25" {
			t.Fatalf("unexpected keywords: %+v", lastSearch.Keywords)
		}
	})

	t.Run("get with --start and --end", func(t *testing.T) {
		var out bytes.Buffer
		args := []string{"--start", "5", "--end", "12", "notes/arch.md"}
		if err := runClientCommand(context.Background(), "get", args, srv.URL, &out); err != nil {
			t.Fatalf("get failed: %v", err)
		}
		if lastGetPath != "notes/arch.md" || lastGetStart != 5 || lastGetEnd != 12 {
			t.Fatalf("unexpected get args: (%q, %d, %d)", lastGetPath, lastGetStart, lastGetEnd)
		}
	})

	t.Run("canceled context aborts request", func(t *testing.T) {
		blockCh := make(chan struct{})
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-blockCh:
			case <-r.Context().Done():
			}
		}))
		defer close(blockCh)
		defer slowSrv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var out bytes.Buffer
		err := runClientCommand(ctx, "status", nil, slowSrv.URL, &out)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		cases := []struct {
			cmd  string
			args []string
		}{
			{"unknown", nil},
			{"status", []string{"extra"}},
			{"sync", []string{"extra"}},
			{"list", []string{"extra"}},
			{"search", nil},
			{"search", []string{"--limit", "-1", "q"}},
			{"get", nil},
			{"get", []string{"a.md", "b.md"}},
			{"get", []string{"--start", "10", "--end", "5", "a.md"}},
			{"get", []string{"--start", "-1", "a.md"}},
		}
		for _, tc := range cases {
			var out bytes.Buffer
			if err := runClientCommand(context.Background(), tc.cmd, tc.args, srv.URL, &out); err == nil {
				t.Errorf("expected error for %s %v, got nil", tc.cmd, tc.args)
			}
		}
	})
}
