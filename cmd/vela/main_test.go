package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/transport"
)

type fakeService struct {
	mu sync.Mutex

	reloadRes harbor.ReloadResult
	reloadErr error
	syncCalls []syncCall
	syncErrOn string
	listReq   kb.ListRequest
	listKB    string
	searchReq retrieval.SearchRequest
	searchKB  string
	getReq    kb.GetRequest
	getKB     string
	statusKB  string
	metaKB    string
	kbsRes    harbor.ListKBsResult
}

type syncCall struct {
	kb   string
	opts kb.SyncOptions
}

func (f *fakeService) ListKBs(_ context.Context) (harbor.ListKBsResult, error) {
	if f.kbsRes.KBs == nil {
		return harbor.ListKBsResult{KBs: []harbor.KBSummary{}}, nil
	}
	return f.kbsRes, nil
}

func (f *fakeService) GetMeta(_ context.Context, kbName string) (kb.MetaResult, error) {
	f.mu.Lock()
	f.metaKB = kbName
	f.mu.Unlock()
	return kb.MetaResult{KB: kbName, Files: []kb.MetaFile{{Path: "AGENTS.md", Content: "# rules"}}}, nil
}

func (f *fakeService) List(_ context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	f.mu.Lock()
	f.listKB = kbName
	f.listReq = req
	f.mu.Unlock()
	return kb.ListResult{KB: kbName, Total: 1, Docs: []kb.DocSummary{{Path: "docs/a.md", Title: "A"}}}, nil
}

func (f *fakeService) Search(_ context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	f.mu.Lock()
	f.searchKB = kbName
	f.searchReq = req
	f.mu.Unlock()
	return retrieval.SearchResult{Hits: []retrieval.SearchHit{}, Mode: "bm25"}, nil
}

func (f *fakeService) Get(_ context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	f.mu.Lock()
	f.getKB = kbName
	f.getReq = req
	f.mu.Unlock()
	return kb.GetResult{KB: kbName, Path: req.Path, Content: "hello"}, nil
}

func (f *fakeService) Status(_ context.Context, kbName string) (kb.StatusResult, error) {
	f.mu.Lock()
	f.statusKB = kbName
	f.mu.Unlock()
	return kb.StatusResult{KB: kbName, RootPath: "/kbs/" + kbName}, nil
}

func (f *fakeService) Sync(_ context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncCalls = append(f.syncCalls, syncCall{kb: kbName, opts: opts})
	if f.syncErrOn == kbName {
		return kb.SyncResult{}, kb.ErrSyncIncomplete
	}
	return kb.SyncResult{KB: kbName, Added: 2}, nil
}

func (f *fakeService) Reload(_ context.Context) (harbor.ReloadResult, error) {
	return f.reloadRes, f.reloadErr
}

func newTestServer(t *testing.T, svc *fakeService) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunUsageAndUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), nil, &stdout, &stderr); err == nil {
		t.Fatal("expected error for missing subcommand")
	}

	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{"nope"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for unknown subcommand")
	}

	stdout.Reset()
	stderr.Reset()
	if err := run(context.Background(), []string{"help"}, &stdout, &stderr); err != nil {
		t.Fatalf("help returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "serve") || !strings.Contains(stdout.String(), "kbs") {
		t.Fatalf("help output missing expected commands: %q", stdout.String())
	}
}

func TestRunServeFlagValidation(t *testing.T) {
	cases := [][]string{
		{"serve"},
		{"serve", "--server-config", "server.yaml"},
		{"serve", "--kbs-config", "kbs.yaml"},
		{"serve", "--server-config", "server.yaml", "--kbs-config", "kbs.yaml", "extra"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if err := run(context.Background(), args, &stdout, &stderr); err == nil {
			t.Errorf("run(%v): expected error, got nil", args)
		}
	}
}

func TestCLISubcommandsDispatch(t *testing.T) {
	svc := &fakeService{
		kbsRes: harbor.ListKBsResult{
			KBs: []harbor.KBSummary{{Name: "notes", Summary: "Notes", DocCount: 3, MetaFiles: []string{}}},
		},
	}
	srv := newTestServer(t, svc)
	t.Setenv("VELA_URL", srv.URL)

	// health (uses VELA_URL)
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"health"}, &stdout, &stderr); err != nil {
		t.Fatalf("health failed: %v", err)
	}
	var healthOut map[string]string
	if err := json.Unmarshal(stdout.Bytes(), &healthOut); err != nil || healthOut["status"] != "ok" {
		t.Fatalf("unexpected health output: %q (err=%v)", stdout.String(), err)
	}

	// kbs
	stdout.Reset()
	if err := run(context.Background(), []string{"kbs"}, &stdout, &stderr); err != nil {
		t.Fatalf("kbs failed: %v", err)
	}
	var kbsOut harbor.ListKBsResult
	if err := json.Unmarshal(stdout.Bytes(), &kbsOut); err != nil || len(kbsOut.KBs) != 1 || kbsOut.KBs[0].Name != "notes" {
		t.Fatalf("unexpected kbs output: %q (err=%v)", stdout.String(), err)
	}

	// status
	stdout.Reset()
	if err := run(context.Background(), []string{"status", "notes"}, &stdout, &stderr); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if svc.statusKB != "notes" {
		t.Fatalf("status kb = %q, want notes", svc.statusKB)
	}

	// meta
	stdout.Reset()
	if err := run(context.Background(), []string{"meta", "notes"}, &stdout, &stderr); err != nil {
		t.Fatalf("meta failed: %v", err)
	}
	if svc.metaKB != "notes" {
		t.Fatalf("meta kb = %q, want notes", svc.metaKB)
	}

	// sync with flag after positional arg
	stdout.Reset()
	if err := run(context.Background(), []string{"sync", "notes", "--full"}, &stdout, &stderr); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if len(svc.syncCalls) != 1 || svc.syncCalls[0].kb != "notes" || !svc.syncCalls[0].opts.Full {
		t.Fatalf("unexpected syncCalls: %+v", svc.syncCalls)
	}

	// list with flags after positional arg
	stdout.Reset()
	if err := run(context.Background(), []string{"list", "notes", "--path", "docs/", "--sort", "updated", "--limit", "5"}, &stdout, &stderr); err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if svc.listKB != "notes" || svc.listReq.PathPrefix != "docs/" || svc.listReq.Sort != kb.SortByUpdated || svc.listReq.Limit == nil || *svc.listReq.Limit != 5 {
		t.Fatalf("unexpected list request: kb=%q req=%+v", svc.listKB, svc.listReq)
	}

	// search with keywords and limit after positional args
	stdout.Reset()
	if err := run(context.Background(), []string{"search", "notes", "how does reload work", "--keywords", " reload , hot , ", "--limit", "7"}, &stdout, &stderr); err != nil {
		t.Fatalf("search failed: %v", err)
	}
	wantKW := []string{"reload", "hot"}
	if svc.searchKB != "notes" || svc.searchReq.Question != "how does reload work" || !reflect.DeepEqual(svc.searchReq.Keywords, wantKW) || svc.searchReq.Limit == nil || *svc.searchReq.Limit != 7 {
		t.Fatalf("unexpected search request: kb=%q req=%+v", svc.searchKB, svc.searchReq)
	}

	// get with line range flags after positional args
	stdout.Reset()
	if err := run(context.Background(), []string{"get", "notes", "docs/a.md", "--start", "2", "--end", "10"}, &stdout, &stderr); err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if svc.getKB != "notes" || svc.getReq.Path != "docs/a.md" || svc.getReq.StartLine == nil || *svc.getReq.StartLine != 2 || svc.getReq.EndLine == nil || *svc.getReq.EndLine != 10 {
		t.Fatalf("unexpected get request: kb=%q req=%+v", svc.getKB, svc.getReq)
	}
}

func TestCLIURLFlagOverridesEnv(t *testing.T) {
	t.Setenv("VELA_URL", "http://127.0.0.1:1")
	srv := newTestServer(t, &fakeService{})

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"health", "--url", srv.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("health with --url failed: %v", err)
	}
}

func TestReloadWithSyncSequentialAndDeduped(t *testing.T) {
	svc := &fakeService{
		reloadRes: harbor.ReloadResult{
			Added:               []string{"alpha", "beta"},
			Removed:             []string{"old"},
			Updated:             []string{"beta", "gamma"},
			ContentScopeChanged: []string{"beta", "gamma"},
		},
	}
	srv := newTestServer(t, svc)

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"reload", "--sync", "--url", srv.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("reload --sync failed: %v", err)
	}

	wantOrder := []string{"alpha", "beta", "gamma"}
	gotOrder := make([]string, len(svc.syncCalls))
	for i, c := range svc.syncCalls {
		gotOrder[i] = c.kb
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("sync order = %v, want %v", gotOrder, wantOrder)
	}

	var out reloadWithSyncResult
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid reload --sync JSON: %v (%q)", err, stdout.String())
	}
	if len(out.Synced) != 3 {
		t.Fatalf("synced len = %d, want 3", len(out.Synced))
	}
}

func TestReloadWithSyncEmptyTargetsAndError(t *testing.T) {
	svc := &fakeService{
		reloadRes: harbor.ReloadResult{
			Added:               []string{},
			Removed:             []string{},
			Updated:             []string{"summary-only"},
			ContentScopeChanged: []string{},
		},
	}
	srv := newTestServer(t, svc)

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"reload", "--sync", "--url", srv.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("reload --sync (empty) failed: %v", err)
	}
	if len(svc.syncCalls) != 0 {
		t.Fatalf("expected 0 sync calls, got %+v", svc.syncCalls)
	}
	if !strings.Contains(stdout.String(), `"synced": []`) {
		t.Fatalf("expected non-nil empty synced array in %q", stdout.String())
	}

	svc.reloadRes = harbor.ReloadResult{
		Added:               []string{"kb1"},
		Removed:             []string{},
		Updated:             []string{},
		ContentScopeChanged: []string{"kb2"},
	}
	svc.syncErrOn = "kb1"
	stdout.Reset()
	err := run(context.Background(), []string{"reload", "--sync", "--url", srv.URL}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "kb1") {
		t.Fatalf("expected error mentioning kb1, got %v", err)
	}
}

func TestReloadWithoutSyncReturnsReloadResult(t *testing.T) {
	svc := &fakeService{
		reloadRes: harbor.ReloadResult{
			Added:               []string{"alpha"},
			Removed:             []string{},
			Updated:             []string{},
			ContentScopeChanged: []string{},
		},
	}
	srv := newTestServer(t, svc)

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"reload", "--url", srv.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if len(svc.syncCalls) != 0 {
		t.Fatalf("expected no sync calls without --sync, got %+v", svc.syncCalls)
	}
	var out harbor.ReloadResult
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || !reflect.DeepEqual(out.Added, []string{"alpha"}) {
		t.Fatalf("unexpected reload JSON: %q (err=%v)", stdout.String(), err)
	}
}

func TestExplicitZeroLimitSentToServer(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kbs/notes/list":
			if got := r.URL.Query().Get("limit"); got != "0" {
				t.Errorf("list limit query = %q, want \"0\"", got)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid_argument","message":"limit must be >= 1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/kbs/notes/search":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid_argument","message":"limit must be >= 1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"list", "notes", "--limit", "0", "--url", srv.URL}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for list --limit 0")
	}
	if err := run(context.Background(), []string{"search", "notes", "q", "--limit", "0", "--url", srv.URL}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for search --limit 0")
	}
	if v, ok := gotBody["limit"]; !ok || v != float64(0) {
		t.Fatalf("search request limit = %v (present=%v), want 0", v, ok)
	}
}

func TestFlagSeparatorWithDashPrefixedPositional(t *testing.T) {
	svc := &fakeService{}
	srv := newTestServer(t, svc)

	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"search", "--url", srv.URL, "notes", "--", "-flag-like-query"}, &stdout, &stderr); err != nil {
		t.Fatalf("search with -- failed: %v", err)
	}
	if svc.searchKB != "notes" || svc.searchReq.Question != "-flag-like-query" {
		t.Fatalf("unexpected search call: kb=%q q=%q", svc.searchKB, svc.searchReq.Question)
	}
}
