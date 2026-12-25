package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/transport"
)

// fakeService is a concurrency-safe test double implementing transport.Service.
type fakeService struct {
	mu sync.Mutex

	healthFn  func(ctx context.Context) harbor.HealthResult
	listKBsFn func() []harbor.KBSummary
	reloadFn  func(ctx context.Context) (*harbor.ReloadReport, error)
	getMetaFn func(ctx context.Context, kbName string) (harbor.GetMetaResult, error)
	listFn    func(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error)
	searchFn  func(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error)
	getFn     func(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error)
	statusFn  func(ctx context.Context, kbName string) (harbor.StatusResult, error)
	syncFn    func(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error)

	getMetaCalls []string
	syncCalls    []syncCall
	listCalls   []listCall
	searchCalls []searchCall
	getCalls    []getCall
}

type syncCall struct {
	kb   string
	opts harbor.SyncOptions
}

type listCall struct {
	kb  string
	req harbor.ListRequest
}

type searchCall struct {
	kb  string
	req harbor.SearchRequest
}

type getCall struct {
	kb  string
	req harbor.GetRequest
}

func (f *fakeService) Health(ctx context.Context) harbor.HealthResult {
	if f.healthFn != nil {
		return f.healthFn(ctx)
	}
	return harbor.HealthResult{Status: "ok", KBCount: 2}
}

func (f *fakeService) ListKBs() []harbor.KBSummary {
	if f.listKBsFn != nil {
		return f.listKBsFn()
	}
	return []harbor.KBSummary{}
}

func (f *fakeService) Reload(ctx context.Context) (*harbor.ReloadReport, error) {
	if f.reloadFn != nil {
		return f.reloadFn(ctx)
	}
	return &harbor.ReloadReport{
		Added:               []string{},
		Updated:             []string{},
		Removed:             []string{},
		Unchanged:           []string{},
		ContentScopeChanged: []string{},
	}, nil
}

func (f *fakeService) GetMeta(ctx context.Context, kbName string) (harbor.GetMetaResult, error) {
	f.mu.Lock()
	f.getMetaCalls = append(f.getMetaCalls, kbName)
	f.mu.Unlock()
	if f.getMetaFn != nil {
		return f.getMetaFn(ctx, kbName)
	}
	return harbor.GetMetaResult{KB: kbName, Files: []harbor.MetaFile{}}, nil
}

func (f *fakeService) List(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
	f.mu.Lock()
	f.listCalls = append(f.listCalls, listCall{kb: kbName, req: req})
	f.mu.Unlock()
	if f.listFn != nil {
		return f.listFn(ctx, kbName, req)
	}
	return harbor.ListResult{KB: kbName, Items: []harbor.ListItem{}}, nil
}

func (f *fakeService) Search(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
	f.mu.Lock()
	f.searchCalls = append(f.searchCalls, searchCall{kb: kbName, req: req})
	f.mu.Unlock()
	if f.searchFn != nil {
		return f.searchFn(ctx, kbName, req)
	}
	return harbor.SearchResult{KB: kbName, Hits: []harbor.Hit{}}, nil
}

func (f *fakeService) Get(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
	f.mu.Lock()
	f.getCalls = append(f.getCalls, getCall{kb: kbName, req: req})
	f.mu.Unlock()
	if f.getFn != nil {
		return f.getFn(ctx, kbName, req)
	}
	return harbor.GetResult{KB: kbName, Path: req.Path}, nil
}

func (f *fakeService) Status(ctx context.Context, kbName string) (harbor.StatusResult, error) {
	if f.statusFn != nil {
		return f.statusFn(ctx, kbName)
	}
	var res harbor.StatusResult
	res.KB = kbName
	return res, nil
}

func (f *fakeService) Sync(ctx context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
	f.mu.Lock()
	f.syncCalls = append(f.syncCalls, syncCall{kb: kbName, opts: opts})
	f.mu.Unlock()
	if f.syncFn != nil {
		return f.syncFn(ctx, kbName, opts)
	}
	return harbor.SyncResult{KB: kbName}, nil
}

func newTestServer(t *testing.T, svc transport.Service) *httptest.Server {
	t.Helper()
	srv := transport.NewServer(svc, transport.ServerOptions{})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func execCLI(t *testing.T, args []string, envMap map[string]string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithEnv(context.Background(), args, cliEnv{
		stdout: &stdout,
		stderr: &stderr,
		getenv: func(k string) string {
			if envMap == nil {
				return ""
			}
			return envMap[k]
		},
	})
	return code, stdout.String(), stderr.String()
}

func TestHealth(t *testing.T) {
	svc := &fakeService{
		healthFn: func(context.Context) harbor.HealthResult {
			return harbor.HealthResult{Status: "ok", KBCount: 3}
		},
	}
	ts := newTestServer(t, svc)

	t.Run("human via VELA_ADDR", func(t *testing.T) {
		code, out, errOut := execCLI(t, []string{"health"}, map[string]string{"VELA_ADDR": ts.URL})
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if !strings.Contains(out, "status: ok") || !strings.Contains(out, "kb_count: 3") {
			t.Fatalf("unexpected stdout: %q", out)
		}
	})

	t.Run("json via global flags", func(t *testing.T) {
		code, out, errOut := execCLI(t, []string{"--addr", ts.URL, "--json", "health"}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		var got harbor.HealthResult
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", out, err)
		}
		if got.Status != "ok" || got.KBCount != 3 {
			t.Fatalf("got %+v, want ok/3", got)
		}
	})

	t.Run("subcommand --addr overrides VELA_ADDR", func(t *testing.T) {
		code, out, errOut := execCLI(t, []string{"health", "--addr", ts.URL, "--json"}, map[string]string{
			"VELA_ADDR": "http://127.0.0.1:1",
		})
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if !strings.Contains(out, `"kb_count": 3`) {
			t.Fatalf("unexpected stdout: %q", out)
		}
	})

	t.Run("unexpected positional arg", func(t *testing.T) {
		code, _, errOut := execCLI(t, []string{"health", "extra"}, map[string]string{"VELA_ADDR": ts.URL})
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
		if !strings.Contains(errOut, "unexpected arguments") {
			t.Fatalf("unexpected stderr: %q", errOut)
		}
	})
}

func TestKBs(t *testing.T) {
	t.Run("populated", func(t *testing.T) {
		svc := &fakeService{
			listKBsFn: func() []harbor.KBSummary {
				return []harbor.KBSummary{
					{Name: "alpha", Summary: "Alpha notes", DocCount: 12, HostPath: "/home/u/alpha"},
					{Name: "beta", Summary: "Beta docs", DocCount: 0},
				}
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"kbs", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		for _, want := range []string{"NAME", "DOCS", "HOST_PATH", "SUMMARY", "alpha", "12", "/home/u/alpha", "Alpha notes", "beta", "Beta docs"} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}

		code, out, errOut = execCLI(t, []string{"kbs", "--addr", ts.URL, "--json"}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		var got []harbor.KBSummary
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "beta" {
			t.Fatalf("unexpected json: %+v", got)
		}
	})

	t.Run("empty", func(t *testing.T) {
		svc := &fakeService{}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"kbs", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if !strings.Contains(out, "No knowledge bases") {
			t.Fatalf("unexpected stdout: %q", out)
		}

		code, out, errOut = execCLI(t, []string{"kbs", "--addr", ts.URL, "--json"}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if strings.TrimSpace(out) != "[]" {
			t.Fatalf("expected [], got %q", out)
		}
	})
}

func TestReload(t *testing.T) {
	t.Run("without sync", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:               []string{"kb-new"},
					Updated:             []string{"kb-upd"},
					Removed:             []string{"kb-old"},
					Unchanged:           []string{"kb-same"},
					ContentScopeChanged: []string{"kb-upd"},
				}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"reload", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		for _, want := range []string{"added: kb-new", "updated: kb-upd", "removed: kb-old", "unchanged: kb-same", "content_scope_changed: kb-upd"} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}
		if len(svc.syncCalls) != 0 {
			t.Fatalf("expected 0 sync calls, got %d", len(svc.syncCalls))
		}

		code, out, errOut = execCLI(t, []string{"reload", "--addr", ts.URL, "--json"}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		var rep harbor.ReloadReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !reflect.DeepEqual(rep.Added, []string{"kb-new"}) {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("with --sync succeeds for all added KBs", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:     []string{"kb-a", "kb-b"},
					Updated:   []string{},
					Removed:   []string{},
					Unchanged: []string{"kb-existing"},
				}, nil
			},
			syncFn: func(_ context.Context, kbName string, _ harbor.SyncOptions) (harbor.SyncResult, error) {
				return harbor.SyncResult{KB: kbName, Added: 5, DurationMS: 42}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"reload", "--sync", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if len(svc.syncCalls) != 2 || svc.syncCalls[0].kb != "kb-a" || svc.syncCalls[1].kb != "kb-b" {
			t.Fatalf("unexpected sync calls: %+v", svc.syncCalls)
		}
		if svc.syncCalls[0].opts.Full || svc.syncCalls[1].opts.Full {
			t.Fatalf("expected Full=false for reload --sync, got %+v", svc.syncCalls)
		}
		for _, want := range []string{"added: kb-a, kb-b", "synced:", "kb-a: added=5", "kb-b: added=5"} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}

		// JSON mode with --sync
		svc.syncCalls = nil
		code, out, errOut = execCLI(t, []string{"reload", "--sync", "--json", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		var payload reloadSyncOutput
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(payload.Reload.Added) != 2 || len(payload.Synced) != 2 || len(payload.Errors) != 0 {
			t.Fatalf("unexpected json payload: %+v", payload)
		}
	})

	t.Run("with --sync partial failure continues and exits non-zero", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:     []string{"kb-fail", "kb-ok"},
					Updated:   []string{},
					Removed:   []string{},
					Unchanged: []string{},
				}, nil
			},
			syncFn: func(_ context.Context, kbName string, _ harbor.SyncOptions) (harbor.SyncResult, error) {
				if kbName == "kb-fail" {
					return harbor.SyncResult{}, harbor.ErrInferUnavailable
				}
				return harbor.SyncResult{KB: kbName, Added: 3, DurationMS: 10}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"reload", "--sync", "--json", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		if len(svc.syncCalls) != 2 {
			t.Fatalf("expected both KBs to be synced, got %+v", svc.syncCalls)
		}
		var payload reloadSyncOutput
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(payload.Synced) != 1 || payload.Synced[0].KB != "kb-ok" {
			t.Fatalf("unexpected synced: %+v", payload.Synced)
		}
		if len(payload.Errors) != 1 || payload.Errors[0].KB != "kb-fail" {
			t.Fatalf("unexpected errors: %+v", payload.Errors)
		}
		if !strings.Contains(errOut, "kb-fail") {
			t.Fatalf("expected stderr to mention kb-fail, got %q", errOut)
		}
	})

	t.Run("with --sync syncs newly added KBs despite post-publication cleanup error", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:     []string{"kb-new"},
					Updated:   []string{},
					Removed:   []string{"kb-old"},
					Unchanged: []string{"kb-keep"},
				}, errors.New("remove kb-old.db: permission denied")
			},
			syncFn: func(_ context.Context, kbName string, _ harbor.SyncOptions) (harbor.SyncResult, error) {
				return harbor.SyncResult{KB: kbName, Added: 4, DurationMS: 15}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"reload", "--sync", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		if len(svc.syncCalls) != 1 || svc.syncCalls[0].kb != "kb-new" {
			t.Fatalf("expected kb-new to be synced, got %+v", svc.syncCalls)
		}
		for _, want := range []string{"added: kb-new", "removed: kb-old", "kb-new: added=4"} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}
		if !strings.Contains(errOut, "permission denied") {
			t.Fatalf("expected stderr to include cleanup error, got %q", errOut)
		}

		// JSON mode with --sync
		svc.syncCalls = nil
		code, out, errOut = execCLI(t, []string{"reload", "--sync", "--json", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("json code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		var payload reloadSyncOutput
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("unmarshal: %v; stdout=%q", err, out)
		}
		if !reflect.DeepEqual(payload.Reload.Added, []string{"kb-new"}) || len(payload.Synced) != 1 || payload.Synced[0].KB != "kb-new" {
			t.Fatalf("unexpected json payload: %+v", payload)
		}
		if !strings.Contains(errOut, "permission denied") {
			t.Fatalf("expected stderr to include cleanup error in json mode, got %q", errOut)
		}

		// Without --sync: still prints applied report and exits non-zero.
		svc.syncCalls = nil
		code, out, errOut = execCLI(t, []string{"reload", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("without --sync code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		if len(svc.syncCalls) != 0 {
			t.Fatalf("expected 0 sync calls without --sync, got %+v", svc.syncCalls)
		}
		if !strings.Contains(out, "added: kb-new") || !strings.Contains(errOut, "permission denied") {
			t.Fatalf("unexpected output without --sync: stdout=%q stderr=%q", out, errOut)
		}
	})

	t.Run("with --sync syncs Added union ContentScopeChanged in sorted order and skips Updated-only", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:               []string{"kb-z", "kb-b"},
					Updated:             []string{"kb-b", "kb-m", "kb-summary-only"},
					Removed:             []string{"kb-del"},
					Unchanged:           []string{"kb-same"},
					ContentScopeChanged: []string{"kb-m", "kb-b", "kb-a"},
				}, nil
			},
			syncFn: func(_ context.Context, kbName string, _ harbor.SyncOptions) (harbor.SyncResult, error) {
				return harbor.SyncResult{KB: kbName, Added: 1, DurationMS: 5}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"reload", "--sync", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		gotOrder := make([]string, len(svc.syncCalls))
		for i, c := range svc.syncCalls {
			gotOrder[i] = c.kb
		}
		wantOrder := []string{"kb-a", "kb-b", "kb-m", "kb-z"}
		if !reflect.DeepEqual(gotOrder, wantOrder) {
			t.Fatalf("sync order = %v, want %v", gotOrder, wantOrder)
		}
		if !strings.Contains(out, "content_scope_changed:") {
			t.Errorf("expected content_scope_changed in stdout:\n%s", out)
		}
	})

	t.Run("with --sync failure prints retry hint vela sync <kb>", func(t *testing.T) {
		svc := &fakeService{
			reloadFn: func(context.Context) (*harbor.ReloadReport, error) {
				return &harbor.ReloadReport{
					Added:               []string{"kb-new"},
					Updated:             []string{"kb-scope", "-leading-dash"},
					Removed:             []string{},
					Unchanged:           []string{},
					ContentScopeChanged: []string{"kb-scope", "-leading-dash"},
				}, nil
			},
			syncFn: func(_ context.Context, kbName string, _ harbor.SyncOptions) (harbor.SyncResult, error) {
				if kbName == "kb-scope" || kbName == "-leading-dash" {
					return harbor.SyncResult{}, harbor.ErrInferUnavailable
				}
				return harbor.SyncResult{KB: kbName, Added: 2}, nil
			},
		}
		ts := newTestServer(t, svc)

		// Explicit --addr is preserved in the retry hint (text mode).
		wantExplicit := "vela sync --addr " + ts.URL + " kb-scope"
		wantDashExplicit := "vela sync --addr " + ts.URL + " -- -leading-dash"
		code, out, errOut := execCLI(t, []string{"reload", "--sync", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("text code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		for _, want := range []string{wantExplicit, wantDashExplicit} {
			if !strings.Contains(out, want) {
				t.Errorf("expected text stdout to contain retry hint %q:\n%s", want, out)
			}
			if !strings.Contains(errOut, want) {
				t.Errorf("expected stderr to contain retry hint %q:\n%s", want, errOut)
			}
		}

		// Explicit --addr is preserved in the retry hint (JSON mode).
		svc.syncCalls = nil
		code, out, errOut = execCLI(t, []string{"reload", "--sync", "--json", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("json code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		for _, want := range []string{wantExplicit, wantDashExplicit} {
			if !strings.Contains(out, want) {
				t.Errorf("expected json stdout to contain retry hint %q:\n%s", want, out)
			}
			if !strings.Contains(errOut, want) {
				t.Errorf("expected json stderr to contain retry hint %q:\n%s", want, errOut)
			}
		}

		// Without explicit --addr (using VELA_ADDR), retry hint omits --addr.
		svc.syncCalls = nil
		code, out, errOut = execCLI(t, []string{"reload", "--sync"}, map[string]string{"VELA_ADDR": ts.URL})
		if code != exitError {
			t.Fatalf("env code=%d, want %d; stdout=%q stderr=%q", code, exitError, out, errOut)
		}
		for _, want := range []string{"vela sync kb-scope", "vela sync -- -leading-dash"} {
			if !strings.Contains(out, want) {
				t.Errorf("expected env text stdout to contain retry hint %q:\n%s", want, out)
			}
			if !strings.Contains(errOut, want) {
				t.Errorf("expected env stderr to contain retry hint %q:\n%s", want, errOut)
			}
		}
	})
}

func TestMeta(t *testing.T) {
	t.Run("non_empty_text_and_json", func(t *testing.T) {
		svc := &fakeService{
			getMetaFn: func(_ context.Context, kbName string) (harbor.GetMetaResult, error) {
				return harbor.GetMetaResult{
					KB: kbName,
					Files: []harbor.MetaFile{
						{Path: "AGENTS.md", HostPath: "/host/eng/AGENTS.md", Content: "Always read conventions.\n"},
						{Path: "rules/style.md", Content: "Keep it concise.\n"},
					},
				}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"meta", "eng", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		for _, want := range []string{"AGENTS.md", "/host/eng/AGENTS.md", "Always read conventions.", "rules/style.md", "Keep it concise."} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}

		code, out, errOut = execCLI(t, []string{"meta", "eng", "--json", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("json code=%d, stderr=%q", code, errOut)
		}
		var got harbor.GetMetaResult
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal: %v (out=%q)", err, out)
		}
		if got.KB != "eng" || len(got.Files) != 2 || got.Files[0].Path != "AGENTS.md" || got.Files[1].Path != "rules/style.md" {
			t.Fatalf("unexpected json: %+v", got)
		}
	})

	t.Run("empty_text_and_json", func(t *testing.T) {
		svc := &fakeService{
			getMetaFn: func(_ context.Context, kbName string) (harbor.GetMetaResult, error) {
				return harbor.GetMetaResult{KB: kbName, Files: nil}, nil
			},
		}
		ts := newTestServer(t, svc)

		code, out, errOut := execCLI(t, []string{"meta", "empty", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if !strings.Contains(strings.ToLower(out), "no metadata") {
			t.Fatalf("expected message about no metadata files, got %q", out)
		}

		code, out, errOut = execCLI(t, []string{"meta", "empty", "--json", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("json code=%d, stderr=%q", code, errOut)
		}
		var got harbor.GetMetaResult
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal: %v (out=%q)", err, out)
		}
		if got.Files == nil || len(got.Files) != 0 {
			t.Fatalf("expected non-nil empty files slice, got %#v", got.Files)
		}
	})

	t.Run("errors_and_usage", func(t *testing.T) {
		svc := &fakeService{
			getMetaFn: func(_ context.Context, kbName string) (harbor.GetMetaResult, error) {
				return harbor.GetMetaResult{}, harbor.ErrKBNotFound
			},
		}
		ts := newTestServer(t, svc)

		code, _, errOut := execCLI(t, []string{"meta", "missing", "--addr", ts.URL}, nil)
		if code != exitError || !strings.Contains(errOut, "error:") {
			t.Fatalf("code=%d stderr=%q", code, errOut)
		}
		code, _, _ = execCLI(t, []string{"meta", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("missing kb: code=%d, want %d", code, exitUsage)
		}
		code, _, _ = execCLI(t, []string{"meta", "a", "b", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("extra arg: code=%d, want %d", code, exitUsage)
		}
	})
}

func TestSync(t *testing.T) {
	svc := &fakeService{
		syncFn: func(_ context.Context, kbName string, opts harbor.SyncOptions) (harbor.SyncResult, error) {
			return harbor.SyncResult{
				KB:          kbName,
				Added:       2,
				Updated:     1,
				Touched:     3,
				Deleted:     0,
				Skipped:     4,
				FullReembed: opts.Full,
				DurationMS:  123,
			}, nil
		},
	}
	ts := newTestServer(t, svc)

	t.Run("interleaved --full after positional kb", func(t *testing.T) {
		code, out, errOut := execCLI(t, []string{"sync", "personal", "--full", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if len(svc.syncCalls) != 1 || svc.syncCalls[0].kb != "personal" || !svc.syncCalls[0].opts.Full {
			t.Fatalf("unexpected syncCalls: %+v", svc.syncCalls)
		}
		if !strings.Contains(out, "full_reembed: true") || !strings.Contains(out, "duration_ms: 123") {
			t.Fatalf("unexpected stdout: %q", out)
		}
	})

	t.Run("incremental json", func(t *testing.T) {
		svc.syncCalls = nil
		code, out, errOut := execCLI(t, []string{"sync", "--json", "work", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if len(svc.syncCalls) != 1 || svc.syncCalls[0].kb != "work" || svc.syncCalls[0].opts.Full {
			t.Fatalf("unexpected syncCalls: %+v", svc.syncCalls)
		}
		var res harbor.SyncResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.KB != "work" || res.Added != 2 || res.FullReembed {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("missing kb argument", func(t *testing.T) {
		code, _, errOut := execCLI(t, []string{"sync", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
		if !strings.Contains(errOut, "Usage: vela sync") {
			t.Fatalf("unexpected stderr: %q", errOut)
		}
	})
}

func TestStatus(t *testing.T) {
	svc := &fakeService{
		statusFn: func(_ context.Context, kbName string) (harbor.StatusResult, error) {
			res := harbor.StatusResult{Summary: "Engineering wiki"}
			res.KB = kbName
			res.HostPath = "/data/eng"
			res.DocCount = 40
			res.ChunkCount = 210
			res.LinkCount = 15
			res.LastSync = "2026-05-01T12:00:00Z"
			res.EmbedFingerprint = "fp-v1"
			res.EmbedFingerprintMatch = true
			res.Pending = harbor.PendingChanges{Added: 1, Modified: 2, Deleted: 0}
			res.Capabilities = harbor.Capabilities{BM25: true, Embedding: true, Rerank: true}
			res.InferenceHealth = harbor.HealthReport{
				Embedding: harbor.EndpointHealth{Enabled: true, Healthy: true, LatencyMS: 12},
				Rerank:    harbor.EndpointHealth{Enabled: true, Healthy: false, Error: "connection refused"},
			}
			return res, nil
		},
	}
	ts := newTestServer(t, svc)

	code, out, errOut := execCLI(t, []string{"status", "eng", "--addr", ts.URL}, nil)
	if code != exitOK {
		t.Fatalf("code=%d, stderr=%q", code, errOut)
	}
	for _, want := range []string{
		"kb: eng",
		"summary: Engineering wiki",
		"host_path: /data/eng",
		"docs: 40  chunks: 210  links: 15",
		"2026-05-01T12:00:00Z",
		"pending: added=1 modified=2 deleted=0",
		"embed_fingerprint: fp-v1 (match=true)",
		"embedding_health: healthy=true",
		"rerank_health: healthy=false",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}

	code, out, errOut = execCLI(t, []string{"status", "eng", "--json", "--addr", ts.URL}, nil)
	if code != exitOK {
		t.Fatalf("code=%d, stderr=%q", code, errOut)
	}
	var got harbor.StatusResult
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.KB != "eng" || got.DocCount != 40 || !got.EmbedFingerprintMatch {
		t.Fatalf("unexpected json: %+v", got)
	}
}

func TestList(t *testing.T) {
	svc := &fakeService{
		listFn: func(_ context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
			return harbor.ListResult{
				KB:    kbName,
				Total: 5,
				Count: 2,
				Items: []harbor.ListItem{
					{
						Path:       "notes/design.md",
						Title:      "Design Doc",
						Created:    "2026-01-10",
						Updated:    "2026-03-04T15:30:00Z",
						Mtime:      "2026-03-04T16:00:00Z",
						TotalLines: 88,
					},
					{
						Path:       "notes/raw.md",
						Title:      "Raw Note",
						Mtime:      "2026-02-20T09:15:00Z",
						TotalLines: 12,
					},
				},
			}, nil
		},
	}
	ts := newTestServer(t, svc)

	code, out, errOut := execCLI(t, []string{"list", "eng", "--path", "notes/", "--sort", "updated", "--limit", "2", "--addr", ts.URL}, nil)
	if code != exitOK {
		t.Fatalf("code=%d, stderr=%q", code, errOut)
	}
	if len(svc.listCalls) != 1 || svc.listCalls[0].kb != "eng" ||
		svc.listCalls[0].req.Path != "notes/" || svc.listCalls[0].req.Sort != "updated" ||
		svc.listCalls[0].req.Limit == nil || *svc.listCalls[0].req.Limit != 2 {
		t.Fatalf("unexpected listCalls: %+v", svc.listCalls)
	}
	for _, want := range []string{"UPDATED", "notes/design.md", "2026-03-04", "Design Doc", "notes/raw.md", "2026-02-20", "Showing 2 of 5 documents."} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}

	// Sort by created uses CREATED header and created date.
	code, out, errOut = execCLI(t, []string{"list", "eng", "--sort", "created", "--addr", ts.URL}, nil)
	if code != exitOK {
		t.Fatalf("code=%d, stderr=%q", code, errOut)
	}
	if !strings.Contains(out, "CREATED") || !strings.Contains(out, "2026-01-10") {
		t.Fatalf("unexpected sort=created stdout:\n%s", out)
	}

	code, out, errOut = execCLI(t, []string{"list", "eng", "--json", "--addr", ts.URL}, nil)
	if code != exitOK {
		t.Fatalf("code=%d, stderr=%q", code, errOut)
	}
	var got harbor.ListResult
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Total != 5 || got.Count != 2 || len(got.Items) != 2 || got.Items[0].Path != "notes/design.md" {
		t.Fatalf("unexpected json: %+v", got)
	}
}

func TestSearch(t *testing.T) {
	svc := &fakeService{
		searchFn: func(_ context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
			return harbor.SearchResult{
				KB:                   kbName,
				ConfidenceCalibrated: true,
				LowConfidence:        true,
				Hits: []harbor.Hit{
					{
						Path:         "auth/jwt.md",
						Title:        "JWT Auth",
						TotalLines:   100,
						HeadingChain: "Auth > Tokens",
						StartLine:    10,
						EndLine:      25,
						Snippet:      "Tokens expire after 15 minutes.",
						Score:        0.18,
						MatchedBy:    []string{"bm25", "vector"},
					},
				},
			}, nil
		},
	}
	ts := newTestServer(t, svc)

	t.Run("with keywords and limit after positional args", func(t *testing.T) {
		code, out, errOut := execCLI(t, []string{
			"search", "eng", "how do tokens expire?", "--keywords", "jwt, token , ", "--limit", "5", "--addr", ts.URL,
		}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if len(svc.searchCalls) != 1 {
			t.Fatalf("expected 1 search call, got %d", len(svc.searchCalls))
		}
		gotReq := svc.searchCalls[0].req
		if gotReq.Question != "how do tokens expire?" {
			t.Errorf("question=%q", gotReq.Question)
		}
		if !reflect.DeepEqual(gotReq.Keywords, []string{"jwt", "token"}) {
			t.Errorf("keywords=%v", gotReq.Keywords)
		}
		if gotReq.Limit == nil || *gotReq.Limit != 5 {
			t.Errorf("limit=%v, want 5", gotReq.Limit)
		}
		for _, want := range []string{"[low confidence]", "auth/jwt.md", "JWT Auth", "Auth > Tokens", "Tokens expire after 15 minutes."} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("omitted limit stays nil while explicit 0 is non-nil", func(t *testing.T) {
		svc.searchCalls = nil
		code, _, errOut := execCLI(t, []string{"search", "eng", "q1", "--json", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if svc.searchCalls[0].req.Limit != nil {
			t.Fatalf("expected nil Limit when omitted, got %d", *svc.searchCalls[0].req.Limit)
		}

		code, _, errOut = execCLI(t, []string{"search", "eng", "q2", "--limit=0", "--json", "--addr", ts.URL}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if svc.searchCalls[1].req.Limit == nil || *svc.searchCalls[1].req.Limit != 0 {
			t.Fatalf("expected Limit=0 when explicitly set, got %v", svc.searchCalls[1].req.Limit)
		}
	})

	t.Run("invalid limit or arg count", func(t *testing.T) {
		code, _, _ := execCLI(t, []string{"search", "eng", "q", "--limit", "abc", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
		code, _, _ = execCLI(t, []string{"search", "eng", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
	})
}

func TestGet(t *testing.T) {
	svc := &fakeService{
		getFn: func(_ context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
			start := 1
			if req.StartLine != nil {
				start = *req.StartLine
			}
			end := 20
			if req.EndLine != nil {
				end = *req.EndLine
			}
			return harbor.GetResult{
				KB:          kbName,
				Path:        req.Path,
				Title:       "Doc",
				Content:     "line 1\nline 2",
				TotalLines:  20,
				StartLine:   start,
				EndLine:     end,
				Stale:       true,
				Inlinks:     []harbor.LinkRef{{Path: "index.md"}},
				Outlinks:    []harbor.LinkRef{{Path: "other.md"}},
				Attachments: []harbor.AttachmentRef{{Path: "img/arch.png", Exists: true}},
			}, nil
		},
	}
	ts := newTestServer(t, svc)

	t.Run("with line range", func(t *testing.T) {
		code, out, errOut := execCLI(t, []string{
			"get", "eng", "notes/a.md", "--start-line", "5", "--end-line", "15", "--addr", ts.URL,
		}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if len(svc.getCalls) != 1 {
			t.Fatalf("expected 1 get call, got %d", len(svc.getCalls))
		}
		req := svc.getCalls[0].req
		if req.Path != "notes/a.md" || req.StartLine == nil || *req.StartLine != 5 || req.EndLine == nil || *req.EndLine != 15 {
			t.Fatalf("unexpected get req: %+v", req)
		}
		for _, want := range []string{"# notes/a.md (5-15/20) [stale]", "line 1\nline 2", "inlinks: index.md", "outlinks: other.md", "attachments: img/arch.png"} {
			if !strings.Contains(out, want) {
				t.Errorf("stdout missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("omitted line range and double-dash path", func(t *testing.T) {
		svc.getCalls = nil
		code, out, errOut := execCLI(t, []string{"get", "--json", "--addr", ts.URL, "eng", "--", "-dash.md"}, nil)
		if code != exitOK {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		if len(svc.getCalls) != 1 || svc.getCalls[0].req.Path != "-dash.md" {
			t.Fatalf("unexpected getCalls: %+v", svc.getCalls)
		}
		if svc.getCalls[0].req.StartLine != nil || svc.getCalls[0].req.EndLine != nil {
			t.Fatalf("expected nil line bounds, got %+v", svc.getCalls[0].req)
		}
		var got harbor.GetResult
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.Path != "-dash.md" {
			t.Fatalf("unexpected json: %+v", got)
		}
	})

	t.Run("invalid flags or arg count", func(t *testing.T) {
		code, _, _ := execCLI(t, []string{"get", "eng", "a.md", "--start-line", "nope", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
		code, _, _ = execCLI(t, []string{"get", "eng", "--addr", ts.URL}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
	})

	t.Run("propagates stdout write error", func(t *testing.T) {
		var stderr bytes.Buffer
		code := runWithEnv(context.Background(), []string{"get", "eng", "notes/a.md", "--addr", ts.URL}, cliEnv{
			stdout: failingWriter{err: errors.New("broken pipe")},
			stderr: &stderr,
		})
		if code != exitError {
			t.Fatalf("code=%d, want %d; stderr=%q", code, exitError, stderr.String())
		}
		if !strings.Contains(stderr.String(), "broken pipe") {
			t.Fatalf("expected stderr to contain write error, got %q", stderr.String())
		}
	})
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestErrorExitCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		args []string
	}{
		{name: "kb_not_found", err: harbor.ErrKBNotFound, args: []string{"status", "missing"}},
		{name: "doc_not_found", err: harbor.ErrDocNotFound, args: []string{"get", "eng", "missing.md"}},
		{name: "invalid_input", err: harbor.ErrInvalidInput, args: []string{"search", "eng", "q"}},
		{name: "fingerprint_mismatch", err: harbor.ErrEmbedFingerprintMismatch, args: []string{"sync", "eng"}},
		{name: "infer_unavailable", err: harbor.ErrInferUnavailable, args: []string{"sync", "eng"}},
		{name: "generic_error", err: errors.New("boom"), args: []string{"reload"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeService{
				statusFn: func(context.Context, string) (harbor.StatusResult, error) { return harbor.StatusResult{}, tc.err },
				getFn:    func(context.Context, string, harbor.GetRequest) (harbor.GetResult, error) { return harbor.GetResult{}, tc.err },
				searchFn: func(context.Context, string, harbor.SearchRequest) (harbor.SearchResult, error) { return harbor.SearchResult{}, tc.err },
				syncFn:   func(context.Context, string, harbor.SyncOptions) (harbor.SyncResult, error) { return harbor.SyncResult{}, tc.err },
				reloadFn: func(context.Context) (*harbor.ReloadReport, error) { return nil, tc.err },
			}
			ts := newTestServer(t, svc)

			args := append([]string{"--addr", ts.URL}, tc.args...)
			code, _, errOut := execCLI(t, args, nil)
			if code != exitError {
				t.Fatalf("code=%d, want %d; stderr=%q", code, exitError, errOut)
			}
			if !strings.Contains(errOut, "error:") {
				t.Fatalf("expected error message on stderr, got %q", errOut)
			}
		})
	}

	t.Run("unreachable server", func(t *testing.T) {
		// Create and immediately close a test server to guarantee an unused port.
		ts := newTestServer(t, &fakeService{})
		ts.Close()
		code, _, errOut := execCLI(t, []string{"health", "--addr", ts.URL}, nil)
		if code != exitError {
			t.Fatalf("code=%d, want %d", code, exitError)
		}
		if errOut == "" {
			t.Fatal("expected non-empty stderr on connection failure")
		}
	})
}

func TestUsageAndHelp(t *testing.T) {
	t.Run("no args", func(t *testing.T) {
		code, _, errOut := execCLI(t, nil, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
		if !strings.Contains(errOut, "Usage:") {
			t.Fatalf("expected usage on stderr, got %q", errOut)
		}
	})

	t.Run("root help", func(t *testing.T) {
		for _, arg := range []string{"help", "-h", "--help"} {
			code, out, errOut := execCLI(t, []string{arg}, nil)
			if code != exitOK {
				t.Fatalf("arg=%q: code=%d, stderr=%q", arg, code, errOut)
			}
			if !strings.Contains(out, "Commands:") {
				t.Fatalf("arg=%q: expected usage on stdout, got %q", arg, out)
			}
		}
	})

	t.Run("subcommand help", func(t *testing.T) {
		for _, sub := range []string{"serve", "health", "kbs", "reload", "meta", "sync", "status", "list", "search", "get"} {
			code, out, errOut := execCLI(t, []string{sub, "--help"}, nil)
			if code != exitOK {
				t.Fatalf("sub=%q: code=%d, stderr=%q", sub, code, errOut)
			}
			if !strings.Contains(out, "Usage: vela "+sub) {
				t.Fatalf("sub=%q: unexpected help output %q", sub, out)
			}
		}
	})

	t.Run("unknown command and flags", func(t *testing.T) {
		code, _, errOut := execCLI(t, []string{"bogus"}, nil)
		if code != exitUsage || !strings.Contains(errOut, "unknown command") {
			t.Fatalf("code=%d, stderr=%q", code, errOut)
		}
		code, _, _ = execCLI(t, []string{"--bogus", "health"}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
		code, _, _ = execCLI(t, []string{"health", "--bogus"}, nil)
		if code != exitUsage {
			t.Fatalf("code=%d, want %d", code, exitUsage)
		}
	})
}

func TestServeInvalidConfig(t *testing.T) {
	code, _, errOut := execCLI(t, []string{"serve", "--config", "/nonexistent/vela-server.yaml"}, nil)
	if code != exitError {
		t.Fatalf("code=%d, want %d", code, exitError)
	}
	if !strings.Contains(errOut, "load server config") {
		t.Fatalf("unexpected stderr: %q", errOut)
	}

	code, _, _ = execCLI(t, []string{"serve", "extra"}, nil)
	if code != exitUsage {
		t.Fatalf("code=%d, want %d", code, exitUsage)
	}
}
