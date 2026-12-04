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
	lr, err := h.List(ctx, "alpha", harbor.ListRequest{})
	if err != nil || lr.Total != 1 || lr.Count != 1 {
		t.Fatalf("list alpha: res=%+v err=%v", lr, err)
	}
	limitOne := 1
	lrSorted, err := h.List(ctx, "alpha", harbor.ListRequest{Sort: "updated", Limit: &limitOne})
	if err != nil || lrSorted.Total != 1 || lrSorted.Count != 1 {
		t.Fatalf("list alpha sorted/limited: res=%+v err=%v", lrSorted, err)
	}
	if _, err := h.List(ctx, "alpha", harbor.ListRequest{Sort: "bogus"}); !errors.Is(err, harbor.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid sort, got %v", err)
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
	if _, err := h.List(ctx, "missing", harbor.ListRequest{}); !errors.Is(err, harbor.ErrKBNotFound) {
		t.Fatalf("expected ErrKBNotFound, got %v", err)
	}

	// Cancelled ctx on List returns ctx.Err().
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.List(cctx, "alpha", harbor.ListRequest{}); !errors.Is(err, context.Canceled) {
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
	if _, err := h.List(cctx, "missing", harbor.ListRequest{}); !errors.Is(err, harbor.ErrClosed) {
		t.Fatalf("expected ErrClosed to take precedence over ctx/notfound, got %v", err)
	}
	if rep, err := h.Reload(ctx); !errors.Is(err, harbor.ErrClosed) || rep != nil {
		t.Fatalf("expected (nil, ErrClosed) from Reload, got rep=%+v err=%v", rep, err)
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
	if rep, err := h.Reload(ctx); !errors.Is(err, harbor.ErrInvalidConfig) || rep != nil {
		t.Fatalf("expected (nil, ErrInvalidConfig) on path change, got rep=%+v err=%v", rep, err)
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
	if rep, err := h.Reload(ctx); err == nil || rep != nil {
		t.Fatalf("expected Reload to fail with nil report when staging gamma fails with root mismatch, got rep=%+v err=%v", rep, err)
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
	if err != nil || rep == nil {
		t.Fatalf("valid reload: rep=%+v err=%v", rep, err)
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
	var reloadRep *harbor.ReloadReport
	var reloadErr error
	go func() {
		defer close(reloadDone)
		reloadRep, reloadErr = h.Reload(shortCtx)
	}()

	// Wait briefly so Reload acquires the gate and publishes the new roster.
	time.Sleep(15 * time.Millisecond)

	// A second Reload waiting on the gate with an expired ctx must return (nil, ctx.Err()) promptly.
	gateCtx, cancelGate := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelGate()
	if rep, err := h.Reload(gateCtx); !errors.Is(err, context.DeadlineExceeded) || rep != nil {
		t.Fatalf("expected (nil, DeadlineExceeded) waiting on lifecycle gate, got rep=%+v err=%v", rep, err)
	}

	// First Reload should finish with both non-nil applied report AND cleanup error.
	<-reloadDone
	if reloadRep == nil || !reflect.DeepEqual(reloadRep.Removed, []string{"alpha"}) {
		t.Fatalf("expected non-nil applied report with alpha removed, got %+v", reloadRep)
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

func TestReloadDeferredCleanupReservationProtectsReplacementDB(t *testing.T) {
	base := t.TempDir()
	kbA1 := filepath.Join(base, "alpha1")
	kbA2 := filepath.Join(base, "alpha2")
	writeFile(t, filepath.Join(kbA1, "old.md"), "# Old\n\nOld body.\n")
	writeFile(t, filepath.Join(kbA2, "new.md"), "# New\n\nNew body.\n")

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA1, Summary: "Alpha v1"},
	})

	embedStarted := make(chan struct{})
	releaseEmbed := make(chan struct{})
	var blockOnce sync.Once
	inf := newEmbedInfer("fp-v1", func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		blocked := false
		blockOnce.Do(func() {
			blocked = true
			close(embedStarted)
			<-releaseEmbed
		})
		if blocked {
			return nil, ctx.Err()
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0}
		}
		return out, nil
	})

	h, err := harbor.New(config.ServerConfig{IndexDir: indexDir, KBsFile: kbsFile}, inf)
	if err != nil {
		t.Fatalf("harbor.New: %v", err)
	}

	// Start a blocking sync on alpha (v1).
	syncErrCh := make(chan error, 1)
	go func() {
		_, err := h.Sync(context.Background(), "alpha", harbor.SyncOptions{})
		syncErrCh <- err
	}()
	<-embedStarted

	// 1. Delist alpha with a short timeout so cleanup is deferred and alpha.db is reserved.
	writeKBsYAML(t, kbsFile, nil)
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelShort()
	rep, err := h.Reload(shortCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on deferred removal, got rep=%+v err=%v", rep, err)
	}
	if rep == nil || !reflect.DeepEqual(rep.Removed, []string{"alpha"}) {
		t.Fatalf("expected non-nil report with alpha removed, got %+v", rep)
	}

	// 2. Re-add alpha with a new root while old alpha is still blocked:
	//    Reload must fail cleanly with nil report without opening a colliding handle.
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA2, Summary: "Alpha v2"},
	})
	retryShortCtx, cancelRetryShort := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancelRetryShort()
	if rep, err := h.Reload(retryShortCtx); !errors.Is(err, context.DeadlineExceeded) || rep != nil {
		t.Fatalf("expected (nil, DeadlineExceeded) while pending removal still blocked, got rep=%+v err=%v", rep, err)
	}
	if len(h.ListKBs()) != 0 {
		t.Fatalf("expected roster still empty after failed reopen, got %+v", h.ListKBs())
	}

	// 3. Unblock old alpha; next Reload must finish pending cleanup and open replacement alpha cleanly.
	close(releaseEmbed)
	if err := <-syncErrCh; !errors.Is(err, harbor.ErrKBNotFound) {
		t.Fatalf("expected ErrKBNotFound from old sync, got %v", err)
	}

	ctx := context.Background()
	rep, err = h.Reload(ctx)
	if err != nil {
		t.Fatalf("reopen reload after drain: %v", err)
	}
	if !reflect.DeepEqual(rep.Added, []string{"alpha"}) {
		t.Fatalf("expected alpha added, got %+v", rep)
	}

	// Sync replacement alpha so it persists 1 doc into alpha.db.
	syncRes, err := h.Sync(ctx, "alpha", harbor.SyncOptions{})
	if err != nil {
		t.Fatalf("sync replacement alpha: %v", err)
	}
	if syncRes.Added != 1 {
		t.Fatalf("expected 1 added doc in replacement alpha, got %+v", syncRes)
	}

	// 4. Harbor.Close must NOT delete the replacement alpha.db.
	if err := h.Close(ctx); err != nil {
		t.Fatalf("harbor.Close: %v", err)
	}
	alphaDB := filepath.Join(indexDir, "alpha.db")
	if _, err := os.Stat(alphaDB); err != nil {
		t.Fatalf("expected replacement alpha.db preserved after Close, stat err: %v", err)
	}

	// Reopening Harbor confirms replacement alpha.db is intact with 1 doc.
	h2, err := harbor.New(config.ServerConfig{IndexDir: indexDir, KBsFile: kbsFile}, inf)
	if err != nil {
		t.Fatalf("reopen harbor: %v", err)
	}
	defer func() { _ = h2.Close(ctx) }()
	st, err := h2.Status(ctx, "alpha")
	if err != nil || st.DocCount != 1 {
		t.Fatalf("expected intact replacement alpha with 1 doc, got st=%+v err=%v", st, err)
	}
}

func TestReloadStagingRollbackRemovesNewlyCreatedDBsAndPreservesExisting(t *testing.T) {
	base := t.TempDir()
	kbA := filepath.Join(base, "alpha")
	kbExisting := filepath.Join(base, "existing")
	kbFresh1 := filepath.Join(base, "fresh1")
	kbFresh2 := filepath.Join(base, "fresh2")
	kbBroken := filepath.Join(base, "broken")
	kbWrong := filepath.Join(base, "wrong")
	for _, dir := range []string{kbA, kbExisting, kbFresh1, kbFresh2, kbBroken, kbWrong} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha"},
	})

	ctx := context.Background()
	h, err := harbor.New(config.ServerConfig{IndexDir: indexDir, KBsFile: kbsFile}, newBM25Infer())
	if err != nil {
		t.Fatalf("harbor.New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(ctx) })

	// Pre-create existing.db (valid) and broken.db (mismatched root).
	existingDB := filepath.Join(indexDir, "existing.db")
	exKB, err := kb.Open(kb.Options{Name: "existing", RootPath: kbExisting, DBPath: existingDB, Infer: newBM25Infer()})
	if err != nil {
		t.Fatalf("pre-create existing.db: %v", err)
	}
	_ = exKB.Close(ctx)

	brokenDB := filepath.Join(indexDir, "broken.db")
	brKB, err := kb.Open(kb.Options{Name: "broken", RootPath: kbWrong, DBPath: brokenDB, Infer: newBM25Infer()})
	if err != nil {
		t.Fatalf("pre-create broken.db: %v", err)
	}
	_ = brKB.Close(ctx)

	// Reload stages existing (pre-existing DB) and fresh (newly created DB), then fails on broken.
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha"},
		{Name: "existing", Path: kbExisting, Summary: "Existing"},
		{Name: "fresh", Path: kbFresh1, Summary: "Fresh v1"},
		{Name: "broken", Path: kbBroken, Summary: "Broken"},
	})
	if rep, err := h.Reload(ctx); err == nil || rep != nil {
		t.Fatalf("expected Reload to fail with nil report on broken root mismatch, got rep=%+v err=%v", rep, err)
	}

	// Newly created fresh.db must have been removed during rollback.
	freshDB := filepath.Join(indexDir, "fresh.db")
	if _, err := os.Stat(freshDB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected newly created fresh.db removed on rollback, stat err: %v", err)
	}
	// Pre-existing existing.db must be preserved.
	if _, err := os.Stat(existingDB); err != nil {
		t.Fatalf("expected pre-existing existing.db preserved on rollback, stat err: %v", err)
	}
	// Live roster remains untouched.
	if len(h.ListKBs()) != 1 || h.ListKBs()[0].Name != "alpha" {
		t.Fatalf("expected live roster unchanged with only alpha, got %+v", h.ListKBs())
	}

	// Adding fresh with a different root path kbFresh2 must now succeed cleanly.
	writeKBsYAML(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha"},
		{Name: "fresh", Path: kbFresh2, Summary: "Fresh v2"},
	})
	rep, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("reload fresh with kbFresh2: %v", err)
	}
	if !reflect.DeepEqual(rep.Added, []string{"fresh"}) {
		t.Fatalf("expected fresh added, got %+v", rep)
	}
}
