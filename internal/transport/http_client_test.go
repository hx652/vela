package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/transport"
)

func newTestEnv(t *testing.T, svc transport.Service, clientOpts transport.ClientOptions) (*httptest.Server, *transport.Client) {
	t.Helper()
	srv := transport.NewServer(svc, transport.ServerOptions{})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	client := transport.NewClient(ts.URL, clientOpts)
	return ts, client
}

func TestPlainHTTPAndClientRoundTrip(t *testing.T) {
	var (
		gotSyncKB    string
		gotSyncOpts  harbor.SyncOptions
		gotListKB    string
		gotListReq   harbor.ListRequest
		gotSearchKB  string
		gotSearchReq harbor.SearchRequest
		gotGetKB     string
		gotGetReq    harbor.GetRequest
	)

	svc := &fakeService{
		healthFn: func(ctx context.Context) harbor.HealthResult {
			return harbor.HealthResult{Status: "ok", KBCount: 2}
		},
		listKBsFn: func() []harbor.KBSummary {
			return []harbor.KBSummary{
				{Name: "alpha", Summary: "Alpha KB", DocCount: 10},
				{Name: "beta", Summary: "Beta KB", DocCount: 5},
			}
		},
		reloadFn: func(ctx context.Context) (*harbor.ReloadReport, error) {
			return &harbor.ReloadReport{
				Added:     []string{"gamma"},
				Updated:   []string{},
				Removed:   []string{},
				Unchanged: []string{"alpha", "beta"},
			}, nil
		},
		syncFn: func(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
			gotSyncKB = kbName
			gotSyncOpts = opts
			return harbor.SyncResult{KB: kbName, Added: 3, FullReembed: opts.Full, DurationMS: 42}, nil
		},
		statusFn: func(ctx context.Context, kbName string) (harbor.StatusResult, error) {
			res := harbor.StatusResult{Summary: "Alpha KB"}
			res.KB = kbName
			res.DocCount = 10
			res.ChunkCount = 30
			return res, nil
		},
		listFn: func(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
			gotListKB = kbName
			gotListReq = req
			return harbor.ListResult{KB: kbName, Total: 5, Count: 1, Items: []harbor.ListItem{{Path: "guides/intro.md"}}}, nil
		},
		searchFn: func(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
			gotSearchKB = kbName
			gotSearchReq = req
			return harbor.SearchResult{KB: kbName, Hits: []harbor.Hit{{Path: "guides/intro.md"}}}, nil
		},
		getFn: func(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
			gotGetKB = kbName
			gotGetReq = req
			return harbor.GetResult{KB: kbName, Path: req.Path, Content: "hello", StartLine: 1, EndLine: 5, TotalLines: 10}, nil
		},
	}

	_, client := newTestEnv(t, svc, transport.ClientOptions{})
	ctx := context.Background()

	// Health
	health, err := client.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if health.Status != "ok" || health.KBCount != 2 {
		t.Fatalf("Health unexpected: %+v", health)
	}

	// ListKBs
	kbs, err := client.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs: %v", err)
	}
	if len(kbs) != 2 || kbs[0].Name != "alpha" || kbs[1].Name != "beta" {
		t.Fatalf("ListKBs unexpected: %+v", kbs)
	}

	// Reload
	reloadRep, err := client.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if reloadRep == nil || len(reloadRep.Added) != 1 || reloadRep.Added[0] != "gamma" {
		t.Fatalf("Reload unexpected: %+v", reloadRep)
	}

	// Sync
	syncRes, err := client.Sync(ctx, "alpha", harbor.SyncOptions{Full: true})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if gotSyncKB != "alpha" || !gotSyncOpts.Full || !syncRes.FullReembed || syncRes.Added != 3 {
		t.Fatalf("Sync mismatch: kb=%q opts=%+v res=%+v", gotSyncKB, gotSyncOpts, syncRes)
	}

	// Status
	statusRes, err := client.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if statusRes.KB != "alpha" || statusRes.DocCount != 10 || statusRes.ChunkCount != 30 {
		t.Fatalf("Status unexpected: %+v", statusRes)
	}

	// List with Path, Sort, and explicit Limit (including 0 != nil)
	listRes, err := client.List(ctx, "alpha", harbor.ListRequest{
		Path:  "guides/",
		Sort:  "updated",
		Limit: intPtr(10),
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if gotListKB != "alpha" || gotListReq.Path != "guides/" || gotListReq.Sort != "updated" || gotListReq.Limit == nil || *gotListReq.Limit != 10 {
		t.Fatalf("List mismatch: kb=%q req=%+v", gotListKB, gotListReq)
	}
	if listRes.Total != 5 || listRes.Count != 1 {
		t.Fatalf("List result mismatch: %+v", listRes)
	}

	// List with omitted Limit -> nil; explicit 0 Limit -> non-nil 0.
	if _, err := client.List(ctx, "alpha", harbor.ListRequest{}); err != nil {
		t.Fatalf("List empty req: %v", err)
	}
	if gotListReq.Path != "" || gotListReq.Sort != "" || gotListReq.Limit != nil {
		t.Fatalf("expected empty ListRequest, got %+v", gotListReq)
	}
	if _, err := client.List(ctx, "alpha", harbor.ListRequest{Limit: intPtr(0)}); err != nil {
		t.Fatalf("List zero limit: %v", err)
	}
	if gotListReq.Limit == nil || *gotListReq.Limit != 0 {
		t.Fatalf("expected non-nil 0 Limit, got %v", gotListReq.Limit)
	}

	// Search with explicit 0 limit (0 != nil)
	searchRes, err := client.Search(ctx, "alpha", harbor.SearchRequest{
		Question: "how does it work",
		Keywords: []string{"sync", "harbor"},
		Limit:    intPtr(0),
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotSearchKB != "alpha" || gotSearchReq.Question != "how does it work" || gotSearchReq.Limit == nil || *gotSearchReq.Limit != 0 {
		t.Fatalf("Search mismatch: kb=%q req=%+v", gotSearchKB, gotSearchReq)
	}
	if len(searchRes.Hits) != 1 {
		t.Fatalf("Search hits unexpected: %+v", searchRes)
	}

	// Search with nil limit
	_, err = client.Search(ctx, "alpha", harbor.SearchRequest{Question: "q"})
	if err != nil {
		t.Fatalf("Search nil limit: %v", err)
	}
	if gotSearchReq.Limit != nil {
		t.Fatalf("expected nil Limit when omitted, got %v", *gotSearchReq.Limit)
	}

	// Get with explicit 0 start_line and nil end_line (0 != omitted)
	getRes, err := client.Get(ctx, "alpha", harbor.GetRequest{
		Path:      "guides/intro.md",
		StartLine: intPtr(0),
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotGetKB != "alpha" || gotGetReq.Path != "guides/intro.md" {
		t.Fatalf("Get mismatch: kb=%q req=%+v", gotGetKB, gotGetReq)
	}
	if gotGetReq.StartLine == nil || *gotGetReq.StartLine != 0 || gotGetReq.EndLine != nil {
		t.Fatalf("Get line bounds mismatch: start=%v end=%v", gotGetReq.StartLine, gotGetReq.EndLine)
	}
	if getRes.Content != "hello" {
		t.Fatalf("Get result unexpected: %+v", getRes)
	}
}

func TestPlainHTTPListKBsEmptyNonNil(t *testing.T) {
	svc := &fakeService{
		listKBsFn: func() []harbor.KBSummary { return nil },
	}
	ts, client := newTestEnv(t, svc, transport.ClientOptions{})

	resp, err := http.Get(ts.URL + "/kbs")
	if err != nil {
		t.Fatalf("GET /kbs: %v", err)
	}
	defer resp.Body.Close()

	var raw map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		t.Fatalf("decode /kbs: %v", err)
	}
	if string(raw["kbs"]) != "[]" {
		t.Fatalf("expected [] for empty kbs, got %s", raw["kbs"])
	}

	kbs, err := client.ListKBs(context.Background())
	if err != nil {
		t.Fatalf("client.ListKBs: %v", err)
	}
	if kbs == nil || len(kbs) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", kbs)
	}
}

func TestPlainHTTPErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"kb_not_found", harbor.ErrKBNotFound, http.StatusNotFound, "kb_not_found"},
		{"doc_not_found", harbor.ErrDocNotFound, http.StatusNotFound, "doc_not_found"},
		{"meta_file", harbor.ErrMetaFile, http.StatusForbidden, "meta_file"},
		{"meta_too_large", harbor.ErrMetaTooLarge, http.StatusUnprocessableEntity, "meta_too_large"},
		{"invalid_meta_file", harbor.ErrInvalidMetaFile, http.StatusUnprocessableEntity, "invalid_meta_file"},
		{"path_ignored", harbor.ErrIgnored, http.StatusForbidden, "path_ignored"},
		{"invalid_input", harbor.ErrInvalidInput, http.StatusBadRequest, "invalid_input"},
		{"invalid_config", harbor.ErrInvalidConfig, http.StatusBadRequest, "invalid_config"},
		{"invalid_config_wrapping_doc_not_found", fmt.Errorf("%w: kb %q: %w", harbor.ErrInvalidConfig, "alpha", harbor.ErrDocNotFound), http.StatusBadRequest, "invalid_config"},
		{"invalid_config_wrapping_ignored", fmt.Errorf("%w: kb %q: %w", harbor.ErrInvalidConfig, "alpha", harbor.ErrIgnored), http.StatusBadRequest, "invalid_config"},
		{"invalid_config_wrapping_meta_too_large", fmt.Errorf("%w: kb %q: %w", harbor.ErrInvalidConfig, "alpha", harbor.ErrMetaTooLarge), http.StatusBadRequest, "invalid_config"},
		{"invalid_config_wrapping_invalid_meta_file", fmt.Errorf("%w: kb %q: %w", harbor.ErrInvalidConfig, "alpha", harbor.ErrInvalidMetaFile), http.StatusBadRequest, "invalid_config"},
		{"invalid_ignore", harbor.ErrUnsupportedIgnoreSyntax, http.StatusBadRequest, "invalid_ignore"},
		{"fingerprint_mismatch", harbor.ErrEmbedFingerprintMismatch, http.StatusConflict, "fingerprint_mismatch"},
		{"infer_disabled", harbor.ErrInferDisabled, http.StatusBadRequest, "infer_disabled"},
		{"infer_unavailable", harbor.ErrInferUnavailable, http.StatusServiceUnavailable, "infer_unavailable"},
		{"infer_invalid_response", harbor.ErrInferInvalidResponse, http.StatusBadGateway, "infer_invalid_response"},
		{"harbor_closed", harbor.ErrClosed, http.StatusServiceUnavailable, "harbor_closed"},
		{"timeout", context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout"},
		{"wrapped_sentinel", fmt.Errorf("wrap: %w", harbor.ErrDocNotFound), http.StatusNotFound, "doc_not_found"},
		{"internal_error", errors.New("unexpected disk failure"), http.StatusInternalServerError, "internal_error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeService{
				statusFn: func(ctx context.Context, kbName string) (harbor.StatusResult, error) {
					return harbor.StatusResult{}, tc.err
				},
			}
			_, client := newTestEnv(t, svc, transport.ClientOptions{})

			_, err := client.Status(context.Background(), "kb1")
			if err == nil {
				t.Fatalf("expected error, got nil")
			}

			var apiErr *transport.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %T: %v", err, err)
			}
			if apiErr.StatusCode != tc.wantStatus {
				t.Errorf("StatusCode = %d, want %d", apiErr.StatusCode, tc.wantStatus)
			}
			if apiErr.Code != tc.wantCode {
				t.Errorf("Code = %q, want %q", apiErr.Code, tc.wantCode)
			}
			if apiErr.Message == "" {
				t.Errorf("expected non-empty error message")
			}
			if !strings.Contains(apiErr.Error(), tc.wantCode) {
				t.Errorf("Error() = %q, expected to contain code %q", apiErr.Error(), tc.wantCode)
			}
		})
	}
}

func TestPlainHTTPBodyValidationAndLimits(t *testing.T) {
	var syncCalled bool
	svc := &fakeService{
		syncFn: func(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
			syncCalled = true
			return harbor.SyncResult{KB: kbName, FullReembed: opts.Full}, nil
		},
	}
	ts, _ := newTestEnv(t, svc, transport.ClientOptions{})

	// 1. Optional empty body on /sync succeeds.
	resp, err := http.Post(ts.URL+"/kbs/docs/sync", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /sync empty: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !syncCalled {
		t.Fatalf("expected 200 on empty /sync body, got status=%d called=%v", resp.StatusCode, syncCalled)
	}

	// 2. Trailing JSON rejected with 400.
	resp, err = http.Post(ts.URL+"/kbs/docs/search", "application/json", strings.NewReader(`{"question":"a"}{"extra":1}`))
	if err != nil {
		t.Fatalf("POST /search trailing: %v", err)
	}
	var apiErr transport.APIError
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_input" {
		t.Fatalf("expected 400 invalid_input for trailing JSON, got %d %+v", resp.StatusCode, apiErr)
	}

	// 3. Unknown field rejected with 400.
	resp, err = http.Post(ts.URL+"/kbs/docs/search", "application/json", strings.NewReader(`{"question":"a","bogus":true}`))
	if err != nil {
		t.Fatalf("POST /search unknown: %v", err)
	}
	apiErr = transport.APIError{}
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_input" {
		t.Fatalf("expected 400 invalid_input for unknown field, got %d %+v", resp.StatusCode, apiErr)
	}

	// 4. Body exceeding MaxRequestBodyBytes rejected with 413 body_too_large.
	huge := `{"question":"` + strings.Repeat("a", transport.MaxRequestBodyBytes+100) + `"}`
	resp, err = http.Post(ts.URL+"/kbs/docs/search", "application/json", bytes.NewBufferString(huge))
	if err != nil {
		t.Fatalf("POST /search huge: %v", err)
	}
	apiErr = transport.APIError{}
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || apiErr.Code != "body_too_large" {
		t.Fatalf("expected 413 body_too_large, got %d %+v", resp.StatusCode, apiErr)
	}

	// 5. Invalid start_line query param on /get returns 400 invalid_input.
	resp, err = http.Get(ts.URL + "/kbs/docs/get?path=a.md&start_line=notanint")
	if err != nil {
		t.Fatalf("GET /get invalid start_line: %v", err)
	}
	apiErr = transport.APIError{}
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_input" {
		t.Fatalf("expected 400 invalid_input for bad start_line, got %d %+v", resp.StatusCode, apiErr)
	}

	// 6. Invalid limit query param on /list returns 400 invalid_input.
	resp, err = http.Get(ts.URL + "/kbs/docs/list?limit=notanint")
	if err != nil {
		t.Fatalf("GET /list invalid limit: %v", err)
	}
	apiErr = transport.APIError{}
	_ = json.NewDecoder(resp.Body).Decode(&apiErr)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || apiErr.Code != "invalid_input" {
		t.Fatalf("expected 400 invalid_input for bad limit, got %d %+v", resp.StatusCode, apiErr)
	}
}

func TestClientSyncUsesCallerContextNotClientTimeout(t *testing.T) {
	svc := &fakeService{
		syncFn: func(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
			select {
			case <-time.After(120 * time.Millisecond):
				return harbor.SyncResult{KB: kbName, Added: 1}, nil
			case <-ctx.Done():
				return harbor.SyncResult{}, ctx.Err()
			}
		},
		statusFn: func(ctx context.Context, kbName string) (harbor.StatusResult, error) {
			select {
			case <-time.After(120 * time.Millisecond):
				var res harbor.StatusResult
				res.KB = kbName
				return res, nil
			case <-ctx.Done():
				return harbor.StatusResult{}, ctx.Err()
			}
		},
	}

	_, client := newTestEnv(t, svc, transport.ClientOptions{
		Timeout: 40 * time.Millisecond,
	})

	// Sync should succeed despite ClientOptions.Timeout being 40ms.
	res, err := client.Sync(context.Background(), "docs", harbor.SyncOptions{})
	if err != nil {
		t.Fatalf("Sync should not be cut short by ClientOptions.Timeout: %v", err)
	}
	if res.Added != 1 {
		t.Fatalf("unexpected Sync result: %+v", res)
	}

	// Status should time out under ClientOptions.Timeout (40ms < 120ms).
	if _, err := client.Status(context.Background(), "docs"); err == nil {
		t.Fatalf("expected Status to time out under 40ms client timeout")
	}
}

func TestClientTransportAndDecodeErrors(t *testing.T) {
	// Closed server -> transport error (not *APIError).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	ts.Close()

	client := transport.NewClient(ts.URL, transport.ClientOptions{})
	_, err := client.Health(context.Background())
	if err == nil {
		t.Fatalf("expected transport error on closed server")
	}
	var apiErr *transport.APIError
	if errors.As(err, &apiErr) {
		t.Fatalf("expected standard Go error, not *APIError: %v", err)
	}

	// Invalid JSON on 200 -> decode error (not *APIError).
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-json"))
	}))
	defer badServer.Close()

	badClient := transport.NewClient(badServer.URL, transport.ClientOptions{})
	_, err = badClient.Health(context.Background())
	if err == nil {
		t.Fatalf("expected JSON decode error")
	}
	if errors.As(err, &apiErr) {
		t.Fatalf("expected standard Go error on bad JSON, not *APIError: %v", err)
	}
}

func TestClientConcurrency(t *testing.T) {
	svc := &fakeService{}
	_, client := newTestEnv(t, svc, transport.ClientOptions{})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ctx := context.Background()
			if _, err := client.Health(ctx); err != nil {
				t.Errorf("Health(%d): %v", n, err)
			}
			if _, err := client.ListKBs(ctx); err != nil {
				t.Errorf("ListKBs(%d): %v", n, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestServerListenAndShutdown(t *testing.T) {
	srv := transport.NewServer(&fakeService{}, transport.ServerOptions{
		ListenAddr: "127.0.0.1:0",
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()

	// Give ListenAndServe a brief moment to bind, then gracefully shut down.
	time.Sleep(30 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if err := <-errCh; err != nil {
		t.Fatalf("ListenAndServe returned error after graceful Shutdown: %v", err)
	}
}

func TestPlainHTTPOriginEnforcement(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/health", ""},
		{http.MethodGet, "/kbs", ""},
		{http.MethodPost, "/reload", ""},
		{http.MethodGet, "/kbs/docs/meta", ""},
		{http.MethodPost, "/kbs/docs/sync", `{}`},
		{http.MethodGet, "/kbs/docs/status", ""},
		{http.MethodGet, "/kbs/docs/list", ""},
		{http.MethodPost, "/kbs/docs/search", `{"question":"hello"}`},
		{http.MethodGet, "/kbs/docs/get?path=a.md", ""},
	}

	for _, rt := range routes {
		t.Run("reject_cross_origin_"+rt.method+"_"+rt.path, func(t *testing.T) {
			req, err := http.NewRequest(rt.method, ts.URL+rt.path, strings.NewReader(rt.body))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Origin", "https://evil.example.com")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			var apiErr transport.APIError
			if err := json.NewDecoder(resp.Body).Decode(&apiErr); err != nil {
				t.Fatalf("decode error: %v", err)
			}
			if apiErr.Code != "forbidden_origin" {
				t.Fatalf("code = %q, want forbidden_origin", apiErr.Code)
			}
		})

		t.Run("allow_localhost_"+rt.method+"_"+rt.path, func(t *testing.T) {
			req, err := http.NewRequest(rt.method, ts.URL+rt.path, strings.NewReader(rt.body))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Origin", "http://localhost:3000")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
		})
	}
}

func TestReadBodyTimeoutAndSyncDeadlineClearance(t *testing.T) {
	svc := &fakeService{
		syncFn: func(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
			select {
			case <-time.After(220 * time.Millisecond):
				return harbor.SyncResult{KB: kbName, Added: 2}, nil
			case <-ctx.Done():
				return harbor.SyncResult{}, ctx.Err()
			}
		},
	}

	srv := transport.NewServer(svc, transport.ServerOptions{
		ReadBodyTimeout: 80 * time.Millisecond,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	t.Run("slow_plain_http_body_times_out", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		go func() {
			_, _ = pw.Write([]byte(`{"question":"`))
			// Stall without closing so the server's ReadBodyTimeout fires.
		}()

		req, err := http.NewRequest(http.MethodPost, ts.URL+"/kbs/docs/search", pr)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", resp.StatusCode)
		}
		var apiErr transport.APIError
		if err := json.NewDecoder(resp.Body).Decode(&apiErr); err != nil {
			t.Fatalf("decode error: %v", err)
		}
		if apiErr.Code != "request_timeout" {
			t.Fatalf("code = %q, want request_timeout", apiErr.Code)
		}
	})

	t.Run("slow_mcp_body_times_out", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		go func() {
			_, _ = pw.Write([]byte(`{"jsonrpc":"2.0",`))
		}()

		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", pr)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", resp.StatusCode)
		}
	})

	t.Run("sync_clears_read_deadline_before_execution", func(t *testing.T) {
		client := transport.NewClient(ts.URL, transport.ClientOptions{})
		res, err := client.Sync(context.Background(), "docs", harbor.SyncOptions{Full: true})
		if err != nil {
			t.Fatalf("Sync failed despite prompt body delivery: %v", err)
		}
		if res.Added != 2 {
			t.Fatalf("unexpected Sync result: %+v", res)
		}
	})
}

func TestReloadPreservesPartialReportOnCleanupError(t *testing.T) {
	t.Run("non_nil_report_with_error_preserved", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(ctx context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:     []string{"kb-new"},
					Updated:   []string{},
					Removed:   []string{"kb-old"},
					Unchanged: []string{"kb-keep"},
				}, errors.New("remove kb-old.db: permission denied")
			},
		}
		_, client := newTestEnv(t, svc, transport.ClientOptions{})

		rep, err := client.Reload(context.Background())
		if err == nil {
			t.Fatalf("expected error from Reload, got nil")
		}
		var apiErr *transport.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T (%v)", err, err)
		}
		if apiErr.StatusCode != http.StatusInternalServerError || apiErr.Code != "internal_error" {
			t.Fatalf("unexpected APIError status/code: %+v", apiErr)
		}
		if apiErr.Report == nil || rep == nil {
			t.Fatalf("expected non-nil report and APIError.Report, got rep=%+v apiErr=%+v", rep, apiErr)
		}
		if len(rep.Added) != 1 || rep.Added[0] != "kb-new" || len(rep.Removed) != 1 || rep.Removed[0] != "kb-old" {
			t.Fatalf("unexpected returned report: %+v", rep)
		}
		if len(apiErr.Report.Unchanged) != 1 || apiErr.Report.Unchanged[0] != "kb-keep" {
			t.Fatalf("unexpected APIError.Report: %+v", apiErr.Report)
		}
	})

	t.Run("nil_report_with_error_omits_report", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(ctx context.Context) (*harbor.ReloadReport, error) {
				return nil, fmt.Errorf("%w: bad yaml", harbor.ErrInvalidConfig)
			},
		}
		_, client := newTestEnv(t, svc, transport.ClientOptions{})

		rep, err := client.Reload(context.Background())
		if err == nil {
			t.Fatalf("expected error from Reload, got nil")
		}
		var apiErr *transport.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T (%v)", err, err)
		}
		if apiErr.StatusCode != http.StatusBadRequest || apiErr.Report != nil {
			t.Fatalf("expected 400 with nil Report, got %+v", apiErr)
		}
		if rep != nil {
			t.Fatalf("expected nil report on pre-publication failure, got %+v", rep)
		}
	})
}

func TestPlainHTTPGetMetaAndClient(t *testing.T) {
	t.Run("non_empty_round_trip_preserves_order_and_host_path", func(t *testing.T) {
		var gotKB string
		svc := &fakeService{
			getMetaFn: func(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
				gotKB = kbName
				return harbor.GetMetaResult{
					KB: kbName,
					Files: []harbor.MetaFile{
						{Path: "AGENTS.md", HostPath: "/host/alpha/AGENTS.md", Content: "# Agents\n"},
						{Path: "rules/style.md", Content: "# Style\n"},
					},
				}, nil
			},
		}
		ts, client := newTestEnv(t, svc, transport.ClientOptions{})

		resp, err := http.Get(ts.URL + "/kbs/alpha/meta")
		if err != nil {
			t.Fatalf("GET /kbs/alpha/meta: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		var wire harbor.GetMetaResult
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("decode wire json: %v (raw=%s)", err, raw)
		}
		if wire.KB != "alpha" || len(wire.Files) != 2 ||
			wire.Files[0].Path != "AGENTS.md" || wire.Files[0].HostPath != "/host/alpha/AGENTS.md" || wire.Files[0].Content != "# Agents\n" ||
			wire.Files[1].Path != "rules/style.md" || wire.Files[1].HostPath != "" || wire.Files[1].Content != "# Style\n" {
			t.Fatalf("unexpected wire result: %+v", wire)
		}

		res, err := client.GetMeta(context.Background(), "alpha")
		if err != nil {
			t.Fatalf("client.GetMeta: %v", err)
		}
		if gotKB != "alpha" || res.KB != "alpha" || len(res.Files) != 2 || res.Files[1].Path != "rules/style.md" {
			t.Fatalf("unexpected client.GetMeta result: kb=%q res=%+v", gotKB, res)
		}
	})

	t.Run("empty_files_encoded_as_empty_array", func(t *testing.T) {
		svc := &fakeService{
			getMetaFn: func(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
				return harbor.GetMetaResult{KB: kbName, Files: nil}, nil
			},
		}
		ts, client := newTestEnv(t, svc, transport.ClientOptions{})

		resp, err := http.Get(ts.URL + "/kbs/empty/meta")
		if err != nil {
			t.Fatalf("GET /kbs/empty/meta: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if string(raw["files"]) != "[]" {
			t.Fatalf("expected files: [], got %s", raw["files"])
		}

		res, err := client.GetMeta(context.Background(), "empty")
		if err != nil {
			t.Fatalf("client.GetMeta: %v", err)
		}
		if res.Files == nil || len(res.Files) != 0 {
			t.Fatalf("expected non-nil empty Files slice, got %#v", res.Files)
		}
	})

	t.Run("error_mappings_and_api_error", func(t *testing.T) {
		cases := []struct {
			name       string
			err        error
			wantStatus int
			wantCode   string
		}{
			{"kb_not_found", harbor.ErrKBNotFound, http.StatusNotFound, "kb_not_found"},
			{"meta_file", harbor.ErrMetaFile, http.StatusForbidden, "meta_file"},
			{"meta_too_large", harbor.ErrMetaTooLarge, http.StatusUnprocessableEntity, "meta_too_large"},
			{"invalid_meta_file", harbor.ErrInvalidMetaFile, http.StatusUnprocessableEntity, "invalid_meta_file"},
			{"invalid_config_wrapping_doc_not_found", fmt.Errorf("%w: kb %q: %w", harbor.ErrInvalidConfig, "alpha", harbor.ErrDocNotFound), http.StatusBadRequest, "invalid_config"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc := &fakeService{
					getMetaFn: func(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
						return harbor.GetMetaResult{}, tc.err
					},
				}
				_, client := newTestEnv(t, svc, transport.ClientOptions{})

				_, err := client.GetMeta(context.Background(), "alpha")
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				var apiErr *transport.APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("expected *APIError, got %T: %v", err, err)
				}
				if apiErr.StatusCode != tc.wantStatus || apiErr.Code != tc.wantCode {
					t.Fatalf("got status=%d code=%q, want status=%d code=%q", apiErr.StatusCode, apiErr.Code, tc.wantStatus, tc.wantCode)
				}
			})
		}
	})

	t.Run("get_meta_file_returns_403_meta_file", func(t *testing.T) {
		svc := &fakeService{
			getFn: func(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
				return harbor.GetResult{}, harbor.ErrMetaFile
			},
		}
		_, client := newTestEnv(t, svc, transport.ClientOptions{})

		_, err := client.Get(context.Background(), "alpha", harbor.GetRequest{Path: "AGENTS.md"})
		var apiErr *transport.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T: %v", err, err)
		}
		if apiErr.StatusCode != http.StatusForbidden || apiErr.Code != "meta_file" {
			t.Fatalf("got status=%d code=%q, want 403 meta_file", apiErr.StatusCode, apiErr.Code)
		}
	})
}
