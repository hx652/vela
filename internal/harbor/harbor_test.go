package harbor_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
)

type fakeInfer struct {
	mu          sync.Mutex
	caps        infer.Capabilities
	fingerprint string
	embedFn     func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error)
}

func newBM25Infer() *fakeInfer {
	return &fakeInfer{
		caps: infer.Capabilities{BM25: true},
	}
}

func newEmbedInfer(fp string, embedFn func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error)) *fakeInfer {
	return &fakeInfer{
		caps: infer.Capabilities{
			BM25:      true,
			Embedding: true,
		},
		fingerprint: fp,
		embedFn:     embedFn,
	}
}

func (f *fakeInfer) Capabilities() infer.Capabilities {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.caps
}

func (f *fakeInfer) VectorFingerprint() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fingerprint
}

func (f *fakeInfer) Embed(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
	f.mu.Lock()
	fn := f.embedFn
	enabled := f.caps.Embedding
	f.mu.Unlock()
	if !enabled {
		return nil, infer.ErrDisabled
	}
	if fn != nil {
		return fn(ctx, kind, texts)
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, 0, 0}
	}
	return out, nil
}

func (f *fakeInfer) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	return nil, infer.ErrDisabled
}

func (f *fakeInfer) Health(ctx context.Context) infer.HealthReport {
	return infer.HealthReport{}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeKBsYAML(t *testing.T, path string, entries []config.KBEntry) {
	t.Helper()
	var b string
	if len(entries) == 0 {
		b = "kbs: []\n"
	} else {
		b = "kbs:\n"
		for _, e := range entries {
			b += fmt.Sprintf("  - name: %s\n    path: %s\n    summary: %q\n", e.Name, e.Path, e.Summary)
		}
	}
	writeFile(t, path, b)
}

func TestNewListHealthRoutingAndClose(t *testing.T) {
	base := t.TempDir()
	kbA := filepath.Join(base, "kbs", "alpha")
	kbB := filepath.Join(base, "kbs", "beta")
	writeFile(t, filepath.Join(kbA, "doc.md"), "# Alpha Doc\n\nAlpha content.\n")
	writeFile(t, filepath.Join(kbB, "doc.md"), "# Beta Doc\n\nBeta content.\n")

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "beta", Path: kbB, Summary: "Beta KB"},
		{Name: "alpha", Path: kbA, Summary: "Alpha KB"},
	})

	resolvedKBsDir, err := filepath.EvalSymlinks(filepath.Join(base, "kbs"))
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	h, err := harbor.New(config.ServerConfig{
		IndexDir: indexDir,
		KBsFile:  kbsFile,
		PathMappings: []config.PathMapping{
			{ContainerPrefix: resolvedKBsDir, HostPrefix: "/host/kbs"},
		},
	}, newBM25Infer())
	if err != nil {
		t.Fatalf("harbor.New: %v", err)
	}

	ctx := context.Background()
	health := h.Health(ctx)
	if health.Status != "ok" || health.KBCount != 2 {
		t.Fatalf("unexpected health: %+v", health)
	}

	list := h.ListKBs()
	if len(list) != 2 || list[0].Name != "alpha" || list[1].Name != "beta" {
		t.Fatalf("expected sorted [alpha, beta], got %+v", list)
	}
	if list[0].Summary != "Alpha KB" || list[0].HostPath != "/host/kbs/alpha" {
		t.Fatalf("unexpected alpha summary: %+v", list[0])
	}

	// Sync, List, Search, Get, Status routing.
	if _, err := h.Sync(ctx, "alpha", harbor.SyncOptions{}); err != nil {
		t.Fatalf("sync alpha: %v", err)
	}
	lr, err := h.List(ctx, "alpha", "")
	if err != nil || lr.Count != 1 {
		t.Fatalf("list alpha: res=%+v err=%v", lr, err)
	}
	sr, err := h.Search(ctx, "alpha", harbor.SearchRequest{Question: "Alpha"})
	if err != nil || len(sr.Hits) != 1 {
		t.Fatalf("search alpha: res=%+v err=%v", sr, err)
	}
	gr, err := h.Get(ctx, "alpha", harbor.GetRequest{Path: "doc.md"})
	if err != nil || gr.Title != "Alpha Doc" {
		t.Fatalf("get alpha: res=%+v err=%v", gr, err)
	}
	st, err := h.Status(ctx, "alpha")
	if err != nil || st.Summary != "Alpha KB" || st.DocCount != 1 {
		t.Fatalf("status alpha: res=%+v err=%v", st, err)
	}

	// Unknown KB returns ErrKBNotFound.
	if _, err := h.List(ctx, "missing", ""); !errors.Is(err, harbor.ErrKBNotFound) {
		t.Fatalf("expected ErrKBNotFound, got %v", err)
	}

	// Cancelled ctx on List returns ctx.Err().
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.List(cctx, "alpha", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Close preserves .db files, is idempotent, and makes ErrClosed take precedence.
	if err := h.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := h.Close(ctx); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(indexDir, "alpha.db")); err != nil {
		t.Fatalf("Close must preserve alpha.db: %v", err)
	}
	if h.Health(ctx).Status != "closed" || h.Health(ctx).KBCount != 0 {
		t.Fatalf("unexpected health after close: %+v", h.Health(ctx))
	}
	if kbs := h.ListKBs(); kbs == nil || len(kbs) != 0 {
		t.Fatalf("expected non-nil empty ListKBs after close, got %#v", kbs)
	}
	if _, err := h.List(cctx, "missing", ""); !errors.Is(err, harbor.ErrClosed) {
		t.Fatalf("expected ErrClosed to take precedence over ctx/notfound, got %v", err)
	}
	if _, err := h.Reload(ctx); !errors.Is(err, harbor.ErrClosed) {
		t.Fatalf("expected ErrClosed from Reload, got %v", err)
	}
}

func TestReloadDiffRollbackAndPathChangeRejection(t *testing.T) {
	base := t.TempDir()
	kbA := filepath.Join(base, "alpha")
	kbB := filepath.Join(base, "beta")
	kbC := filepath.Join(base, "gamma")
	kbA2 := filepath.Join(base, "alpha2")
	for _, d := range []string{kbA, kbB, kbC, kbA2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	writeFile(t, filepath.Join(kbA, "a.md"), "# A\n")
	writeFile(t, filepath.Join(kbB, "b.md"), "# B\n")

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v1"},
		{Name: "beta", Path: kbB, Summary: "Beta v1"},
	})

	h, err := harbor.New(config.ServerConfig{IndexDir: indexDir, KBsFile: kbsFile}, newBM25Infer())
	if err != nil {
		t.Fatalf("harbor.New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	ctx := context.Background()
	if _, err := h.Sync(ctx, "alpha", harbor.SyncOptions{}); err != nil {
		t.Fatalf("sync alpha: %v", err)
	}

	// 1. Same-name path change MUST be rejected with ErrInvalidConfig, leaving roster untouched.
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA2, Summary: "Alpha moved"},
		{Name: "beta", Path: kbB, Summary: "Beta v1"},
	})
	if _, err := h.Reload(ctx); !errors.Is(err, harbor.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig on path change, got %v", err)
	}
	if st, err := h.Status(ctx, "alpha"); err != nil || st.Summary != "Alpha v1" {
		t.Fatalf("live roster should be untouched after rejected reload: st=%+v err=%v", st, err)
	}

	// 2. Staging rollback: pre-create gamma.db owned by kbA2, then try to reload adding gamma -> kbC.
	// Reload must fail and roll back without touching alpha or beta.
	badKB, err := kb.Open(kb.Options{
		Name:     "gamma",
		RootPath: kbA2,
		DBPath:   filepath.Join(indexDir, "gamma.db"),
		Infer:    newBM25Infer(),
	})
	if err != nil {
		t.Fatalf("pre-create gamma.db: %v", err)
	}
	_ = badKB.Close(ctx)

	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v2"},
		{Name: "gamma", Path: kbC, Summary: "Gamma mismatched"},
	})
	if _, err := h.Reload(ctx); err == nil {
		t.Fatal("expected Reload to fail when staging gamma fails with root mismatch")
	}
	// Live roster still has alpha (v1) and beta (v1).
	if len(h.ListKBs()) != 2 {
		t.Fatalf("expected live roster unchanged with 2 KBs, got %+v", h.ListKBs())
	}
	// Clean up mismatched gamma.db so next test can add gamma cleanly.
	_ = os.Remove(filepath.Join(indexDir, "gamma.db"))

	// 3. Valid incremental diff: alpha summary updated, beta removed, gamma added.
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v2"},
		{Name: "gamma", Path: kbC, Summary: "Gamma v1"},
	})
	rep, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("valid reload: %v", err)
	}
	if !reflect.DeepEqual(rep.Added, []string{"gamma"}) ||
		!reflect.DeepEqual(rep.Updated, []string{"alpha"}) ||
		!reflect.DeepEqual(rep.Removed, []string{"beta"}) ||
		!reflect.DeepEqual(rep.Unchanged, []string{}) {
		t.Fatalf("unexpected reload report: %+v", rep)
	}
	// Beta .db must have been deleted synchronously.
	if _, err := os.Stat(filepath.Join(indexDir, "beta.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected beta.db deleted after removal, stat err: %v", err)
	}
	// Alpha retained its indexed doc and updated its summary.
	st, err := h.Status(ctx, "alpha")
	if err != nil || st.Summary != "Alpha v2" || st.DocCount != 1 {
		t.Fatalf("unexpected alpha status after summary reload: st=%+v err=%v", st, err)
	}
}

func TestReloadConcurrentRemovalErrorTranslationAndGateTimeout(t *testing.T) {
	base := t.TempDir()
	kbA := filepath.Join(base, "alpha")
	writeFile(t, filepath.Join(kbA, "a.md"), "# A\n\nBody.\n")

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha"},
	})

	embedStarted := make(chan struct{})
	releaseEmbed := make(chan struct{})
	inf := newEmbedInfer("fp-v1", func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		close(embedStarted)
		<-releaseEmbed
		return nil, ctx.Err()
	})

	h, err := harbor.New(config.ServerConfig{IndexDir: indexDir, KBsFile: kbsFile}, inf)
	if err != nil {
		t.Fatalf("harbor.New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })

	// Start blocking Sync on alpha.
	syncErrCh := make(chan error, 1)
	go func() {
		_, err := h.Sync(context.Background(), "alpha", harbor.SyncOptions{})
		syncErrCh <- err
	}()
	<-embedStarted

	// Remove alpha in kbs.yaml and trigger Reload with a short timeout.
	writeKBsYAML(t, kbsFile, nil)
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()

	reloadDone := make(chan struct{})
	var reloadRep harbor.ReloadReport
	var reloadErr error
	go func() {
		defer close(reloadDone)
		reloadRep, reloadErr = h.Reload(shortCtx)
	}()

	// Wait briefly so Reload acquires the gate and publishes the new roster.
	time.Sleep(15 * time.Millisecond)

	// A second Reload waiting on the gate with an expired ctx must return ctx.Err() promptly.
	gateCtx, cancelGate := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelGate()
	if _, err := h.Reload(gateCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded waiting on lifecycle gate, got %v", err)
	}

	// First Reload should finish with both applied report AND cleanup error.
	<-reloadDone
	if !reflect.DeepEqual(reloadRep.Removed, []string{"alpha"}) {
		t.Fatalf("expected applied report with alpha removed, got %+v", reloadRep)
	}
	if !errors.Is(reloadErr, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded cleanup error, got %v", reloadErr)
	}

	// Release blocked embed -> in-flight Sync receives harbor.ErrKBNotFound (translated from kb.ErrClosed).
	close(releaseEmbed)
	if err := <-syncErrCh; !errors.Is(err, harbor.ErrKBNotFound) {
		t.Fatalf("expected harbor.ErrKBNotFound for removed KB sync, got %v", err)
	}
}

func TestCloseTranslatesInFlightSyncToErrClosed(t *testing.T) {
	base := t.TempDir()
	kbA := filepath.Join(base, "alpha")
	writeFile(t, filepath.Join(kbA, "a.md"), "# A\n\nBody.\n")

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha"},
	})

	embedStarted := make(chan struct{})
	inf := newEmbedInfer("fp-v1", func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		close(embedStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	h, err := harbor.New(config.ServerConfig{IndexDir: indexDir, KBsFile: kbsFile}, inf)
	if err != nil {
		t.Fatalf("harbor.New: %v", err)
	}

	syncErrCh := make(chan error, 1)
	go func() {
		_, err := h.Sync(context.Background(), "alpha", harbor.SyncOptions{})
		syncErrCh <- err
	}()
	<-embedStarted

	if err := h.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := <-syncErrCh; !errors.Is(err, harbor.ErrClosed) {
		t.Fatalf("expected harbor.ErrClosed for sync interrupted by Harbor.Close, got %v", err)
	}
}
