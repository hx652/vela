package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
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

		got := make(map[string]bool)
		for _, tool := range resp.Result.Tools {
			got[tool.Name] = true
			if tool.Description == "" {
				t.Errorf("tool %q has empty description", tool.Name)
			}
			if tool.InputSchema["type"] != "object" {
				t.Errorf("tool %q inputSchema.type = %v, want object", tool.Name, tool.InputSchema["type"])
			}
		}
		if got["sync"] {
			t.Fatalf("tools/list must never expose sync")
		}
		for _, want := range []string{"list", "search", "get", "status"} {
			if !got[want] {
				t.Errorf("tools/list missing expected tool %q", want)
			}
		}
		if len(got) != 4 {
			t.Fatalf("tools/list count = %d, want 4 (%v)", len(got), got)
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
