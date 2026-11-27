package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/server"
)

type mockService struct {
	listFn   func(ctx context.Context, req model.ListRequest) (model.ListResult, error)
	searchFn func(ctx context.Context, req model.SearchRequest) (model.SearchResult, error)
	getFn    func(ctx context.Context, req model.GetRequest) (model.GetResult, error)
	statusFn func(ctx context.Context) (model.StatusResult, error)
	syncFn   func(ctx context.Context) (model.SyncResult, error)
}

func (m *mockService) List(ctx context.Context, req model.ListRequest) (model.ListResult, error) {
	if m.listFn != nil {
		return m.listFn(ctx, req)
	}
	return model.ListResult{}, nil
}

func (m *mockService) Search(ctx context.Context, req model.SearchRequest) (model.SearchResult, error) {
	if m.searchFn != nil {
		return m.searchFn(ctx, req)
	}
	return model.SearchResult{}, nil
}

func (m *mockService) Get(ctx context.Context, req model.GetRequest) (model.GetResult, error) {
	if m.getFn != nil {
		return m.getFn(ctx, req)
	}
	return model.GetResult{}, nil
}

func (m *mockService) Status(ctx context.Context) (model.StatusResult, error) {
	if m.statusFn != nil {
		return m.statusFn(ctx)
	}
	return model.StatusResult{}, nil
}

func (m *mockService) Sync(ctx context.Context) (model.SyncResult, error) {
	if m.syncFn != nil {
		return m.syncFn(ctx)
	}
	return model.SyncResult{}, nil
}

func TestHTTPEndpoints(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	var gotListReq model.ListRequest
	var gotSearchReq model.SearchRequest
	var gotGetReq model.GetRequest

	svc := &mockService{
		listFn: func(_ context.Context, req model.ListRequest) (model.ListResult, error) {
			gotListReq = req
			return model.ListResult{
				Root:  "/kb",
				Count: 1,
				Items: []model.ListItem{{Path: "notes/a.md", Title: "Note A"}},
			}, nil
		},
		searchFn: func(_ context.Context, req model.SearchRequest) (model.SearchResult, error) {
			gotSearchReq = req
			return model.SearchResult{
				Hits: []model.SearchHit{{
					Path:      "notes/a.md",
					Title:     "Note A",
					StartLine: 1,
					EndLine:   10,
					Snippet:   "hello",
					Score:     0.9,
					MatchedBy: []string{"bm25"},
				}},
				Capabilities: model.Capabilities{BM25: true},
			}, nil
		},
		getFn: func(_ context.Context, req model.GetRequest) (model.GetResult, error) {
			gotGetReq = req
			return model.GetResult{
				Path:       req.Path,
				Title:      "Note A",
				Content:    "# Note A\nhello\n",
				TotalLines: 2,
				StartLine:  1,
				EndLine:    2,
			}, nil
		},
		statusFn: func(_ context.Context) (model.StatusResult, error) {
			return model.StatusResult{
				Root:       "/kb",
				DocCount:   3,
				ChunkCount: 12,
				LinkCount:  4,
				LastSyncAt: &now,
				Capabilities: model.Capabilities{
					BM25: true,
				},
			}, nil
		},
		syncFn: func(_ context.Context) (model.SyncResult, error) {
			return model.SyncResult{
				Added:       2,
				Unchanged:   1,
				ChunksTotal: 12,
				DurationMs:  42,
			}, nil
		},
	}

	h := server.NewHandler(svc)

	t.Run("GET /health", func(t *testing.T) {
		rec := doRequest(h, http.MethodGet, "/health", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var body map[string]string
		decodeBody(t, rec, &body)
		if body["status"] != "ok" {
			t.Fatalf("body = %v, want status=ok", body)
		}
	})

	t.Run("GET /status", func(t *testing.T) {
		rec := doRequest(h, http.MethodGet, "/status", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var res model.StatusResult
		decodeBody(t, rec, &res)
		if res.DocCount != 3 || res.ChunkCount != 12 || !res.Capabilities.BM25 {
			t.Fatalf("unexpected status result: %+v", res)
		}
	})

	t.Run("GET /list", func(t *testing.T) {
		rec := doRequest(h, http.MethodGet, "/list?path=notes/", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if gotListReq.Path != "notes/" {
			t.Fatalf("ListRequest.Path = %q, want %q", gotListReq.Path, "notes/")
		}
		var res model.ListResult
		decodeBody(t, rec, &res)
		if res.Count != 1 || len(res.Items) != 1 || res.Items[0].Path != "notes/a.md" {
			t.Fatalf("unexpected list result: %+v", res)
		}
	})

	t.Run("POST /search", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/search", `{"question":"how does sync work","keywords":["sync"],"limit":5}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if gotSearchReq.Question != "how does sync work" || len(gotSearchReq.Keywords) != 1 || gotSearchReq.Limit != 5 {
			t.Fatalf("unexpected SearchRequest: %+v", gotSearchReq)
		}
		var res model.SearchResult
		decodeBody(t, rec, &res)
		if len(res.Hits) != 1 || res.Hits[0].Path != "notes/a.md" {
			t.Fatalf("unexpected search result: %+v", res)
		}
	})

	t.Run("GET /get", func(t *testing.T) {
		rec := doRequest(h, http.MethodGet, "/get?path=notes/a.md&start_line=1&end_line=2", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if gotGetReq.Path != "notes/a.md" || gotGetReq.StartLine != 1 || gotGetReq.EndLine != 2 {
			t.Fatalf("unexpected GetRequest: %+v", gotGetReq)
		}
		var res model.GetResult
		decodeBody(t, rec, &res)
		if res.Path != "notes/a.md" || res.TotalLines != 2 {
			t.Fatalf("unexpected get result: %+v", res)
		}
	})

	t.Run("POST /sync", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/sync", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var res model.SyncResult
		decodeBody(t, rec, &res)
		if res.Added != 2 || res.ChunksTotal != 12 {
			t.Fatalf("unexpected sync result: %+v", res)
		}
	})
}

func TestHTTPErrors(t *testing.T) {
	svc := &mockService{
		getFn: func(_ context.Context, req model.GetRequest) (model.GetResult, error) {
			if req.Path == "missing.md" {
				return model.GetResult{}, fs.ErrNotExist
			}
			return model.GetResult{}, errors.New("disk read failed")
		},
		searchFn: func(_ context.Context, _ model.SearchRequest) (model.SearchResult, error) {
			return model.SearchResult{}, errors.New("embedder unavailable")
		},
	}
	h := server.NewHandler(svc)

	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantStatus int
		wantErrSub string
	}{
		{
			name:       "unknown path returns 404",
			method:     http.MethodGet,
			target:     "/nope",
			wantStatus: http.StatusNotFound,
			wantErrSub: "not found",
		},
		{
			name:       "wrong method on health returns 405",
			method:     http.MethodPost,
			target:     "/health",
			wantStatus: http.StatusMethodNotAllowed,
			wantErrSub: "method not allowed",
		},
		{
			name:       "GET on sync returns 405",
			method:     http.MethodGet,
			target:     "/sync",
			wantStatus: http.StatusMethodNotAllowed,
			wantErrSub: "method not allowed",
		},
		{
			name:       "GET on search returns 405",
			method:     http.MethodGet,
			target:     "/search",
			wantStatus: http.StatusMethodNotAllowed,
			wantErrSub: "method not allowed",
		},
		{
			name:       "POST /search invalid JSON returns 400",
			method:     http.MethodPost,
			target:     "/search",
			body:       "{bad",
			wantStatus: http.StatusBadRequest,
			wantErrSub: "invalid JSON",
		},
		{
			name:       "POST /search empty query returns 400",
			method:     http.MethodPost,
			target:     "/search",
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantErrSub: "question or keywords",
		},
		{
			name:       "GET /get missing path returns 400",
			method:     http.MethodGet,
			target:     "/get",
			wantStatus: http.StatusBadRequest,
			wantErrSub: "path is required",
		},
		{
			name:       "GET /get invalid start_line returns 400",
			method:     http.MethodGet,
			target:     "/get?path=a.md&start_line=abc",
			wantStatus: http.StatusBadRequest,
			wantErrSub: "start_line",
		},
		{
			name:       "GET /get end_line < start_line returns 400",
			method:     http.MethodGet,
			target:     "/get?path=a.md&start_line=10&end_line=5",
			wantStatus: http.StatusBadRequest,
			wantErrSub: "end_line",
		},
		{
			name:       "GET /get not found maps to 404",
			method:     http.MethodGet,
			target:     "/get?path=missing.md",
			wantStatus: http.StatusNotFound,
			wantErrSub: "file does not exist",
		},
		{
			name:       "POST /search service error maps to 500",
			method:     http.MethodPost,
			target:     "/search",
			body:       `{"question":"hello"}`,
			wantStatus: http.StatusInternalServerError,
			wantErrSub: "embedder unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(h, tc.method, tc.target, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var env struct {
				Error string `json:"error"`
			}
			decodeBody(t, rec, &env)
			if !strings.Contains(env.Error, tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", env.Error, tc.wantErrSub)
			}
		})
	}
}

func TestMCPLifecycleAndTools(t *testing.T) {
	syncCalled := false
	svc := &mockService{
		listFn: func(_ context.Context, req model.ListRequest) (model.ListResult, error) {
			return model.ListResult{
				Root:  "/kb",
				Count: 1,
				Items: []model.ListItem{{Path: req.Path + "doc.md", Title: "Doc"}},
			}, nil
		},
		searchFn: func(_ context.Context, req model.SearchRequest) (model.SearchResult, error) {
			if req.Question == "fail-fast" {
				return model.SearchResult{}, errors.New("reranker HTTP 503")
			}
			return model.SearchResult{
				Hits: []model.SearchHit{{Path: "doc.md", Title: "Doc", Score: 0.88}},
			}, nil
		},
		getFn: func(_ context.Context, req model.GetRequest) (model.GetResult, error) {
			return model.GetResult{
				Path:       req.Path,
				Content:    "line 1\n",
				TotalLines: 1,
				StartLine:  1,
				EndLine:    1,
			}, nil
		},
		statusFn: func(_ context.Context) (model.StatusResult, error) {
			return model.StatusResult{
				Root:     "/kb",
				DocCount: 5,
			}, nil
		},
		syncFn: func(_ context.Context) (model.SyncResult, error) {
			syncCalled = true
			return model.SyncResult{}, nil
		},
	}

	h := server.NewHandler(svc)

	t.Run("GET /mcp returns 405", func(t *testing.T) {
		rec := doRequest(h, http.MethodGet, "/mcp", "")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
			t.Fatalf("Allow = %q, want POST", allow)
		}
	})

	t.Run("initialize", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp struct {
			JSONRPC string `json:"jsonrpc"`
			ID      int    `json:"id"`
			Result  struct {
				ProtocolVersion string         `json:"protocolVersion"`
				Capabilities    map[string]any `json:"capabilities"`
				ServerInfo      struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"serverInfo"`
			} `json:"result"`
		}
		decodeBody(t, rec, &resp)
		if resp.JSONRPC != "2.0" || resp.ID != 1 {
			t.Fatalf("unexpected envelope: %+v", resp)
		}
		if resp.Result.ProtocolVersion != "2025-03-26" {
			t.Fatalf("protocolVersion = %q", resp.Result.ProtocolVersion)
		}
		if resp.Result.ServerInfo.Name != "vela" || resp.Result.ServerInfo.Version != "2.0.0" {
			t.Fatalf("serverInfo = %+v", resp.Result.ServerInfo)
		}
		if _, ok := resp.Result.Capabilities["tools"]; !ok {
			t.Fatalf("missing tools capability: %+v", resp.Result.Capabilities)
		}
	})

	t.Run("notifications/initialized returns 202 empty body", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("expected empty body, got %q", rec.Body.String())
		}
	})

	t.Run("ping", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":"p1","method":"ping"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp struct {
			ID     string         `json:"id"`
			Result map[string]any `json:"result"`
		}
		decodeBody(t, rec, &resp)
		if resp.ID != "p1" || len(resp.Result) != 0 {
			t.Fatalf("unexpected ping response: %+v", resp)
		}
	})

	t.Run("tools/list exposes only the 4 read-only tools and never sync", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp struct {
			Result struct {
				Tools []struct {
					Name        string         `json:"name"`
					Description string         `json:"description"`
					InputSchema map[string]any `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		decodeBody(t, rec, &resp)

		got := make(map[string]string)
		for _, tool := range resp.Result.Tools {
			got[tool.Name] = tool.Description
			if tool.Description == "" {
				t.Errorf("tool %q has empty description", tool.Name)
			}
			if tool.InputSchema["type"] != "object" {
				t.Errorf("tool %q inputSchema.type = %v, want object", tool.Name, tool.InputSchema["type"])
			}
		}
		if _, ok := got["sync"]; ok {
			t.Fatalf("tools/list must never expose sync")
		}
		for _, want := range []string{"list", "search", "get", "status"} {
			if _, ok := got[want]; !ok {
				t.Errorf("tools/list missing expected tool %q", want)
			}
		}
		if len(got) != 4 {
			t.Fatalf("tools/list count = %d, want 4 (%v)", len(got), got)
		}

		searchDescLower := strings.ToLower(got["search"])
		for _, phrase := range []string{
			"summary",
			"total_lines",
			"snippet",
			"other_locations",
			"not exhaustive",
			"get",
			"confidence_calibrated",
			"reranker",
		} {
			if !strings.Contains(searchDescLower, phrase) {
				t.Errorf("search tool description missing %q: %q", phrase, got["search"])
			}
		}
	})

	t.Run("tools/call list, search, get, status", func(t *testing.T) {
		toolCalls := []struct {
			name    string
			body    string
			wantSub string
		}{
			{
				name:    "list",
				body:    `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"list","arguments":{"path":"sub/"}}}`,
				wantSub: `"path":"sub/doc.md"`,
			},
			{
				name:    "search",
				body:    `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"search","arguments":{"question":"architecture","limit":3}}}`,
				wantSub: `"score":0.88`,
			},
			{
				name:    "get",
				body:    `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"get","arguments":{"path":"doc.md","start_line":1,"end_line":1}}}`,
				wantSub: `"content":"line 1\n"`,
			},
			{
				name:    "status",
				body:    `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"status","arguments":{}}}`,
				wantSub: `"doc_count":5`,
			},
		}

		for _, tc := range toolCalls {
			t.Run(tc.name, func(t *testing.T) {
				rec := doRequest(h, http.MethodPost, "/mcp", tc.body)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
				if !strings.Contains(rec.Body.String(), `"isError":false`) {
					t.Fatalf("expected explicit isError:false in response, got %s", rec.Body.String())
				}
				var resp struct {
					Result struct {
						Content []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"content"`
						IsError bool `json:"isError"`
					} `json:"result"`
				}
				decodeBody(t, rec, &resp)
				if resp.Result.IsError {
					t.Fatalf("expected isError=false")
				}
				if len(resp.Result.Content) != 1 || resp.Result.Content[0].Type != "text" {
					t.Fatalf("unexpected content: %+v", resp.Result.Content)
				}
				if !strings.Contains(resp.Result.Content[0].Text, tc.wantSub) {
					t.Fatalf("tool text = %q, want substring %q", resp.Result.Content[0].Text, tc.wantSub)
				}
			})
		}
	})

	t.Run("tools/call fail-fast service error returns isError=true", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":20,"method":"tools/call","params":{"name":"search","arguments":{"question":"fail-fast"}}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp struct {
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		decodeBody(t, rec, &resp)
		if !resp.Result.IsError {
			t.Fatalf("expected isError=true")
		}
		if len(resp.Result.Content) != 1 || !strings.Contains(resp.Result.Content[0].Text, "reranker HTTP 503") {
			t.Fatalf("unexpected error content: %+v", resp.Result.Content)
		}
	})

	t.Run("tools/call sync is rejected and never invokes Service.Sync", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"sync","arguments":{}}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		decodeBody(t, rec, &resp)
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Fatalf("expected JSON-RPC -32602 error, got %+v", resp.Error)
		}
		if syncCalled {
			t.Fatalf("Service.Sync must never be invoked via MCP")
		}
	})

	t.Run("invalid JSON, invalid method, and invalid params", func(t *testing.T) {
		rec := doRequest(h, http.MethodPost, "/mcp", `{not-json`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid JSON status = %d, want 400", rec.Code)
		}
		var parseResp struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		decodeBody(t, rec, &parseResp)
		if parseResp.Error == nil || parseResp.Error.Code != -32700 {
			t.Fatalf("expected -32700 parse error, got %+v", parseResp.Error)
		}

		rec = doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":30,"method":"unknown/method"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("unknown method status = %d, want 200", rec.Code)
		}
		var methodResp struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		decodeBody(t, rec, &methodResp)
		if methodResp.Error == nil || methodResp.Error.Code != -32601 {
			t.Fatalf("expected -32601 method not found, got %+v", methodResp.Error)
		}

		rec = doRequest(h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"get","arguments":{}}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("invalid tool args status = %d, want 200", rec.Code)
		}
		var paramResp struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		decodeBody(t, rec, &paramResp)
		if paramResp.Error == nil || paramResp.Error.Code != -32602 {
			t.Fatalf("expected -32602 invalid params, got %+v", paramResp.Error)
		}
	})
}

func TestHTTPBodyLimitAndGetErrorMapping(t *testing.T) {
	svc := &mockService{
		getFn: func(_ context.Context, req model.GetRequest) (model.GetResult, error) {
			switch req.Path {
			case "missing.md":
				return model.GetResult{}, fmt.Errorf("engine: resolve %q: %w", req.Path, os.ErrNotExist)
			case "bad-invalid.md":
				return model.GetResult{}, fmt.Errorf("engine: invalid path: %w", fs.ErrInvalid)
			case "../secret.md":
				return model.GetResult{}, errors.New(`engine: invalid get path: path "../secret.md" escapes root directory`)
			case "short.md":
				return model.GetResult{}, errors.New("engine: start_line 99 exceeds total lines 5")
			default:
				return model.GetResult{}, errors.New("disk read failed")
			}
		},
	}
	h := server.NewHandler(svc)

	t.Run("POST /search body > 1 MiB returns 413", func(t *testing.T) {
		oversized := `{"question":"` + strings.Repeat("a", (1<<20)+16) + `"}`
		rec := doRequest(h, http.MethodPost, "/search", oversized)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413, body = %s", rec.Code, rec.Body.String())
		}
	})

	getCases := []struct {
		name       string
		target     string
		wantStatus int
	}{
		{
			name:       "missing file returns 404",
			target:     "/get?path=missing.md",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "fs.ErrInvalid returns 400",
			target:     "/get?path=bad-invalid.md",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid path escapes root returns 400",
			target:     "/get?path=../secret.md",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid line range exceeds total lines returns 400",
			target:     "/get?path=short.md&start_line=99",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unexpected disk failure returns 500",
			target:     "/get?path=other.md",
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tc := range getCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(h, http.MethodGet, tc.target, "")
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestMCPOriginValidation(t *testing.T) {
	h := server.NewHandler(&mockService{})
	pingBody := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	cases := []struct {
		name       string
		origin     string
		setOrigin  bool
		wantStatus int
	}{
		{name: "absent origin allowed", setOrigin: false, wantStatus: http.StatusOK},
		{name: "http localhost with port allowed", origin: "http://localhost:3000", setOrigin: true, wantStatus: http.StatusOK},
		{name: "https localhost without port allowed", origin: "https://localhost", setOrigin: true, wantStatus: http.StatusOK},
		{name: "http 127.0.0.1 with port allowed", origin: "http://127.0.0.1:8080", setOrigin: true, wantStatus: http.StatusOK},
		{name: "http ipv6 loopback with port allowed", origin: "http://[::1]:3000", setOrigin: true, wantStatus: http.StatusOK},
		{name: "external origin rejected", origin: "https://evil.example", setOrigin: true, wantStatus: http.StatusForbidden},
		{name: "localhost subdomain spoofing rejected", origin: "http://localhost.evil.example", setOrigin: true, wantStatus: http.StatusForbidden},
		{name: "null origin rejected", origin: "null", setOrigin: true, wantStatus: http.StatusForbidden},
		{name: "origin with path rejected", origin: "http://localhost:3000/mcp", setOrigin: true, wantStatus: http.StatusForbidden},
		{name: "non-http scheme rejected", origin: "ftp://localhost:3000", setOrigin: true, wantStatus: http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(pingBody))
			req.Header.Set("Content-Type", "application/json")
			if tc.setOrigin {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("Origin=%q (set=%v): status = %d, want %d, body = %s", tc.origin, tc.setOrigin, rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestMCPStrictJSONRPCValidation(t *testing.T) {
	h := server.NewHandler(&mockService{})

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   int
	}{
		{
			name:       "malformed JSON returns -32700",
			body:       `{"jsonrpc":"2.0"`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32700,
		},
		{
			name:       "JSON array returns -32600 not -32700",
			body:       `[]`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "JSON string returns -32600",
			body:       `"hello"`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "wrong jsonrpc field type returns -32600",
			body:       `{"jsonrpc":2.0,"id":1,"method":"ping"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "null id rejected with -32600",
			body:       `{"jsonrpc":"2.0","id":null,"method":"ping"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "object id rejected with -32600",
			body:       `{"jsonrpc":"2.0","id":{},"method":"ping"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "array id rejected with -32600",
			body:       `{"jsonrpc":"2.0","id":[1],"method":"ping"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "boolean id rejected with -32600",
			body:       `{"jsonrpc":"2.0","id":true,"method":"ping"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   -32600,
		},
		{
			name:       "initialize without params returns -32602",
			body:       `{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
			wantStatus: http.StatusOK,
			wantCode:   -32602,
		},
		{
			name:       "initialize with null params returns -32602",
			body:       `{"jsonrpc":"2.0","id":1,"method":"initialize","params":null}`,
			wantStatus: http.StatusOK,
			wantCode:   -32602,
		},
		{
			name:       "initialize without protocolVersion returns -32602",
			body:       `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
			wantStatus: http.StatusOK,
			wantCode:   -32602,
		},
		{
			name:       "initialize with empty protocolVersion returns -32602",
			body:       `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"   "}}`,
			wantStatus: http.StatusOK,
			wantCode:   -32602,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(h, http.MethodPost, "/mcp", tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			var resp struct {
				Error *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			decodeBody(t, rec, &resp)
			if resp.Error == nil || resp.Error.Code != tc.wantCode {
				t.Fatalf("error = %+v, want code %d, body = %s", resp.Error, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestMCPToolCallStrictArgs(t *testing.T) {
	h := server.NewHandler(&mockService{})

	rejectCases := []struct {
		name string
		body string
	}{
		{
			name: "list unknown field rejected",
			body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list","arguments":{"path":"notes/","extra":true}}}`,
		},
		{
			name: "search unknown field rejected",
			body: `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"question":"hello","unknown":1}}}`,
		},
		{
			name: "get unknown field rejected",
			body: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get","arguments":{"path":"a.md","foo":"bar"}}}`,
		},
		{
			name: "status unknown field rejected",
			body: `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"status","arguments":{"verbose":true}}}`,
		},
		{
			name: "search explicit limit 0 rejected",
			body: `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"search","arguments":{"question":"hello","limit":0}}}`,
		},
		{
			name: "search negative limit rejected",
			body: `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"search","arguments":{"question":"hello","limit":-2}}}`,
		},
		{
			name: "get explicit start_line 0 rejected",
			body: `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get","arguments":{"path":"a.md","start_line":0}}}`,
		},
		{
			name: "get explicit end_line 0 rejected",
			body: `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"get","arguments":{"path":"a.md","end_line":0}}}`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(h, http.MethodPost, "/mcp", tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Error *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			decodeBody(t, rec, &resp)
			if resp.Error == nil || resp.Error.Code != -32602 {
				t.Fatalf("error = %+v, want -32602, body = %s", resp.Error, rec.Body.String())
			}
		})
	}

	acceptCases := []struct {
		name string
		body string
	}{
		{
			name: "search with omitted limit accepted",
			body: `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"search","arguments":{"question":"hello"}}}`,
		},
		{
			name: "get with omitted line bounds accepted",
			body: `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"get","arguments":{"path":"a.md"}}}`,
		},
		{
			name: "status with omitted arguments accepted",
			body: `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"status"}}`,
		},
		{
			name: "status with null arguments accepted",
			body: `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"status","arguments":null}}`,
		},
		{
			name: "status with empty object arguments accepted",
			body: `{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"status","arguments":{}}}`,
		},
	}

	for _, tc := range acceptCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(h, http.MethodPost, "/mcp", tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Error  *struct{ Code int } `json:"error"`
				Result *struct {
					IsError bool `json:"isError"`
				} `json:"result"`
			}
			decodeBody(t, rec, &resp)
			if resp.Error != nil || resp.Result == nil || resp.Result.IsError {
				t.Fatalf("unexpected response: %s", rec.Body.String())
			}
		})
	}
}

func doRequest(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("failed to decode JSON response %q: %v", rec.Body.String(), err)
	}
}
