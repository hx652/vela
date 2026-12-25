package kb_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/ignore"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/store"
)

type fakeInfer struct {
	mu           sync.Mutex
	caps         infer.Capabilities
	fingerprint  string
	embedFn      func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error)
	rerankFn     func(ctx context.Context, query string, docs []string) ([]float64, error)
	healthFn     func(ctx context.Context) infer.HealthReport
	embedCalls   atomic.Int32
	rerankCalls  atomic.Int32
	recordedDocs [][]string
}

func newBM25OnlyInfer() *fakeInfer {
	return &fakeInfer{
		caps: infer.Capabilities{BM25: true},
	}
}

func newHybridInfer(fp string) *fakeInfer {
	f := &fakeInfer{
		caps: infer.Capabilities{
			BM25:                   true,
			Embedding:              true,
			Rerank:                 true,
			RerankCalibrated:       true,
			EmbedModel:             "fake-embed",
			RerankModel:            "fake-rerank",
			LowConfidenceThreshold: 0.25,
		},
		fingerprint: fp,
	}
	f.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}
	f.rerankFn = func(ctx context.Context, query string, docs []string) ([]float64, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := make([]float64, len(docs))
		for i := range docs {
			out[i] = 0.8
		}
		return out, nil
	}
	return f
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

func (f *fakeInfer) SetFingerprint(fp string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fingerprint = fp
}

func (f *fakeInfer) Embed(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
	f.embedCalls.Add(1)
	f.mu.Lock()
	if kind == infer.EmbedDocument {
		cp := append([]string(nil), texts...)
		f.recordedDocs = append(f.recordedDocs, cp)
	}
	fn := f.embedFn
	enabled := f.caps.Embedding
	f.mu.Unlock()
	if !enabled {
		return nil, infer.ErrDisabled
	}
	if fn == nil {
		return nil, infer.ErrUnavailable
	}
	return fn(ctx, kind, texts)
}

func (f *fakeInfer) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	f.rerankCalls.Add(1)
	f.mu.Lock()
	fn := f.rerankFn
	enabled := f.caps.Rerank
	f.mu.Unlock()
	if !enabled {
		return nil, infer.ErrDisabled
	}
	if fn == nil {
		return nil, infer.ErrUnavailable
	}
	return fn(ctx, query, docs)
}

func (f *fakeInfer) Health(ctx context.Context) infer.HealthReport {
	f.mu.Lock()
	fn := f.healthFn
	caps := f.caps
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return infer.HealthReport{
		Embedding: infer.EndpointHealth{Enabled: caps.Embedding, Healthy: caps.Embedding},
		Rerank:    infer.EndpointHealth{Enabled: caps.Rerank, Healthy: caps.Rerank},
	}
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func intPtr(v int) *int { return &v }

func openTestKB(t *testing.T, root, dbPath string, inf infer.Client) *kb.KB {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", root, err)
	}
	k, err := kb.Open(kb.Options{
		Name:         "test-kb",
		RootPath:     resolved,
		HostRootPath: "/host/test-kb",
		DBPath:       dbPath,
		Infer:        inf,
	})
	if err != nil {
		t.Fatalf("kb.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = k.Close(context.Background())
	})
	return k
}

func TestOpenValidationAndRootMismatch(t *testing.T) {
	root1 := t.TempDir()
	root2 := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	inf := newBM25OnlyInfer()

	// Invalid options.
	if _, err := kb.Open(kb.Options{RootPath: root1, DBPath: dbPath, Infer: inf}); err == nil {
		t.Fatal("expected error for empty name")
	}
	if _, err := kb.Open(kb.Options{Name: "a", RootPath: filepath.Join(root1, "missing"), DBPath: dbPath, Infer: inf}); err == nil {
		t.Fatal("expected error for missing root")
	}
	if _, err := kb.Open(kb.Options{Name: "a", RootPath: root1, DBPath: dbPath, Infer: nil}); err == nil {
		t.Fatal("expected error for nil infer")
	}

	// Open with root1, sync, close.
	k1 := openTestKB(t, root1, dbPath, inf)
	if inf.embedCalls.Load() != 0 || inf.rerankCalls.Load() != 0 {
		t.Fatal("Open must not call inference")
	}
	if err := k1.Close(context.Background()); err != nil {
		t.Fatalf("close k1: %v", err)
	}

	// Opening same DB with root2 must fail with store.ErrRootMismatch.
	resolved2, _ := filepath.EvalSymlinks(root2)
	_, err := kb.Open(kb.Options{
		Name:     "test-kb",
		RootPath: resolved2,
		DBPath:   dbPath,
		Infer:    inf,
	})
	if !errors.Is(err, store.ErrRootMismatch) {
		t.Fatalf("expected store.ErrRootMismatch, got %v", err)
	}
}

func TestSyncIncrementalTouchDeleteAndIgnore(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newBM25OnlyInfer()

	writeFile(t, root, "a.md", "# Alpha\n\nHello alpha world.\n")
	writeFile(t, root, "sub/b.MD", "---\ntitle: Beta\nsummary: Beta summary\n---\n\nSee [Alpha](../a.md).\n")
	writeFile(t, root, "notes.txt", "not markdown")
	writeFile(t, root, ".hidden.md", "# Hidden\n")
	writeFile(t, root, "node_modules/pkg.md", "# Ignored\n")

	k := openTestKB(t, root, dbPath, inf)
	ctx := context.Background()

	res, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if res.Added != 2 || res.Updated != 0 || res.Touched != 0 || res.Deleted != 0 || res.Skipped != 0 {
		t.Fatalf("unexpected first sync result: %+v", res)
	}

	// Touch mtime without modifying content.
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(filepath.Join(root, "a.md"), future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	res, err = k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("touch sync: %v", err)
	}
	if res.Touched != 1 || res.Updated != 0 || res.Added != 0 {
		t.Fatalf("expected 1 touched, got %+v", res)
	}

	// Modify content of a.md.
	writeFile(t, root, "a.md", "# Alpha\n\nUpdated alpha content.\n")
	future2 := future.Add(10 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "a.md"), future2, future2)
	res, err = k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("update sync: %v", err)
	}
	if res.Updated != 1 || res.Added != 0 || res.Touched != 0 {
		t.Fatalf("expected 1 updated, got %+v", res)
	}

	// Add .velaignore excluding sub/ -> deletes sub/b.MD from index.
	writeFile(t, root, ".velaignore", "sub/\n")
	res, err = k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("ignore sync: %v", err)
	}
	if res.Deleted != 1 {
		t.Fatalf("expected 1 deleted after ignore, got %+v", res)
	}

	// Invalid .velaignore syntax returns ignore.ErrUnsupportedSyntax.
	writeFile(t, root, ".velaignore", "!negation.md\n")
	if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{}); !errors.Is(err, ignore.ErrUnsupportedSyntax) {
		t.Fatalf("expected ErrUnsupportedSyntax, got %v", err)
	}
}

func TestSymlinkConfinementAndBrokenSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newBM25OnlyInfer()

	writeFile(t, root, "real.md", "# Real\n\nBody.\n")
	writeFile(t, outside, "secret.md", "# Secret\n")

	// Valid in-root symlink and broken symlink.
	if err := os.Symlink("real.md", filepath.Join(root, "link_in.md")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := os.Symlink("does_not_exist.md", filepath.Join(root, "broken.md")); err != nil {
		t.Fatalf("symlink broken: %v", err)
	}

	k := openTestKB(t, root, dbPath, inf)
	res, err := k.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("sync with in-root and broken symlink: %v", err)
	}
	if res.Added != 2 {
		t.Fatalf("expected 2 added (real.md + link_in.md), got %+v", res)
	}

	// Escaping symlink must fail Get and abort Sync.
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(root, "escape.md")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	if _, err := k.Get(context.Background(), kb.GetRequest{Path: "escape.md"}, kb.ContentScope{}); err == nil {
		t.Fatal("expected Get to reject escaping symlink")
	}
	if _, err := k.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{}); err == nil {
		t.Fatal("expected Sync to abort on escaping symlink")
	}
}

func TestListGetSearchStatus(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newHybridInfer("fp-v1")

	writeFile(t, root, "guide/intro.md", "---\ntitle: Intro Guide\nsummary: Getting started\n---\n\n# Intro Guide\n\nWelcome to vela. See [Arch](../arch.md) and ![diagram](../assets/arch.png) and ![missing](../assets/missing.png).\n")
	writeFile(t, root, "arch.md", "# Architecture\n\nDetails about hybrid retrieval.\n")
	writeFile(t, root, "empty.md", "")
	writeFile(t, root, "assets/arch.png", "PNG")

	k := openTestKB(t, root, dbPath, inf)
	ctx := context.Background()

	// Empty KB search must not call inference.
	sr, err := k.Search(ctx, kb.SearchRequest{Question: "vela"})
	if err != nil {
		t.Fatalf("empty search: %v", err)
	}
	if len(sr.Hits) != 0 {
		t.Fatalf("expected 0 hits on empty KB, got %d", len(sr.Hits))
	}
	if inf.embedCalls.Load() != 0 || inf.rerankCalls.Load() != 0 {
		t.Fatal("empty KB search must not call Embed or Rerank")
	}

	// Status before sync shows 3 pending added.
	st, err := k.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status before sync: %v", err)
	}
	if st.Pending.Added != 3 || !st.EmbedFingerprintMatch {
		t.Fatalf("unexpected pre-sync status: %+v", st)
	}

	// Unindexed Get succeeds with Stale=true.
	gr, err := k.Get(ctx, kb.GetRequest{Path: "arch.md"}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("unindexed get: %v", err)
	}
	if !gr.Stale || gr.Title != "Architecture" || len(gr.Inlinks) != 0 || len(gr.Outlinks) != 0 {
		t.Fatalf("unexpected unindexed get: %+v", gr)
	}

	// Sync all docs.
	if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// List filtering & frontmatter stripping check.
	lr, err := k.List(kb.ListRequest{})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if lr.Total != 3 || lr.Count != 3 || len(lr.Items) != 3 {
		t.Fatalf("expected 3 items, got %+v", lr)
	}
	for _, it := range lr.Items {
		if it.Path == "arch.md" && it.Frontmatter != nil {
			t.Fatalf("expected nil Frontmatter for arch.md, got %s", string(it.Frontmatter))
		}
		if it.Path == "guide/intro.md" && it.Frontmatter != nil {
			t.Fatalf("expected nil Frontmatter when only promoted keys exist, got %s", string(it.Frontmatter))
		}
		if it.Mtime == "" {
			t.Fatalf("expected non-empty RFC3339 Mtime for %s", it.Path)
		}
		if _, err := time.Parse(time.RFC3339, it.Mtime); err != nil {
			t.Fatalf("invalid RFC3339 Mtime %q for %s: %v", it.Mtime, it.Path, err)
		}
	}

	lrDir, err := k.List(kb.ListRequest{Path: "guide/"})
	if err != nil {
		t.Fatalf("list dir: %v", err)
	}
	if lrDir.Total != 1 || lrDir.Count != 1 || lrDir.Items[0].Path != "guide/intro.md" {
		t.Fatalf("unexpected dir list: %+v", lrDir)
	}

	for _, bad := range []string{"/abs", "../up", "a/../b", "C:drive"} {
		if _, err := k.List(kb.ListRequest{Path: bad}); !errors.Is(err, kb.ErrInvalidInput) {
			t.Fatalf("List(%q): expected ErrInvalidInput, got %v", bad, err)
		}
	}

	// Get indexed doc with attachments and links.
	gr, err = k.Get(ctx, kb.GetRequest{Path: "guide/intro.md", StartLine: intPtr(1), EndLine: intPtr(100)}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("get indexed: %v", err)
	}
	if gr.Stale || gr.Title != "Intro Guide" || gr.StartLine != 1 || gr.EndLine != gr.TotalLines {
		t.Fatalf("unexpected indexed get: %+v", gr)
	}
	if len(gr.Outlinks) != 1 || gr.Outlinks[0].Path != "arch.md" {
		t.Fatalf("unexpected outlinks: %+v", gr.Outlinks)
	}
	if len(gr.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %+v", gr.Attachments)
	}
	if gr.Attachments[0].Path != "assets/arch.png" || !gr.Attachments[0].Exists || gr.Attachments[0].HostPath != "/host/test-kb/assets/arch.png" {
		t.Fatalf("unexpected first attachment: %+v", gr.Attachments[0])
	}
	if gr.Attachments[1].Path != "assets/missing.png" || gr.Attachments[1].Exists {
		t.Fatalf("unexpected second attachment: %+v", gr.Attachments[1])
	}

	// Get empty 0-line file.
	grEmpty, err := k.Get(ctx, kb.GetRequest{Path: "empty.md", StartLine: intPtr(1), EndLine: intPtr(5)}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("get empty: %v", err)
	}
	if grEmpty.Content != "" || grEmpty.TotalLines != 0 || grEmpty.StartLine != 0 || grEmpty.EndLine != 0 {
		t.Fatalf("unexpected empty get: %+v", grEmpty)
	}

	// Get invalid line ranges & paths.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "arch.md", StartLine: intPtr(0)}, kb.ContentScope{}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for StartLine=0, got %v", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "arch.md", StartLine: intPtr(5), EndLine: intPtr(2)}, kb.ContentScope{}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for StartLine>EndLine, got %v", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "arch.md", StartLine: intPtr(99)}, kb.ContentScope{}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for StartLine>TotalLines, got %v", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "missing.md"}, kb.ContentScope{}); !errors.Is(err, kb.ErrDocNotFound) {
		t.Fatalf("expected ErrDocNotFound, got %v", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: ".hidden.md"}, kb.ContentScope{}); !errors.Is(err, kb.ErrIgnored) {
		t.Fatalf("expected ErrIgnored, got %v", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "notes.txt"}, kb.ContentScope{}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for non-.md, got %v", err)
	}

	// Search works and returns hits.
	sr, err = k.Search(ctx, kb.SearchRequest{Question: "hybrid retrieval"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(sr.Hits) == 0 || !sr.ConfidenceCalibrated || sr.LowConfidence {
		t.Fatalf("unexpected search result: %+v", sr)
	}

	// Invalid search input.
	if _, err := k.Search(ctx, kb.SearchRequest{Question: "   "}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for blank question, got %v", err)
	}
	if _, err := k.Search(ctx, kb.SearchRequest{Question: "hi", Limit: intPtr(0)}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for limit=0, got %v", err)
	}

	// Fingerprint mismatch blocks Search until re-synced.
	inf.SetFingerprint("fp-v2")
	if _, err := k.Search(ctx, kb.SearchRequest{Question: "hybrid"}); !errors.Is(err, kb.ErrEmbedFingerprintMismatch) {
		t.Fatalf("expected ErrEmbedFingerprintMismatch, got %v", err)
	}
	st2, err := k.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status fp mismatch: %v", err)
	}
	if st2.EmbedFingerprintMatch {
		t.Fatal("expected EmbedFingerprintMatch=false")
	}
}

func TestSyncEmbedDeduplication(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newHybridInfer("fp-v1")

	// Two documents with identical title and body -> identical IndexText chunks.
	content := "# Same Title\n\nIdentical paragraph content across files.\n"
	writeFile(t, root, "one.md", content)
	writeFile(t, root, "two.md", content)

	k := openTestKB(t, root, dbPath, inf)
	if _, err := k.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	inf.mu.Lock()
	batches := inf.recordedDocs
	inf.mu.Unlock()
	if len(batches) != 1 {
		t.Fatalf("expected 1 embed call, got %d", len(batches))
	}
	seen := make(map[string]bool)
	for _, txt := range batches[0] {
		if seen[txt] {
			t.Fatalf("duplicate chunk text sent to Embed: %q", txt)
		}
		seen[txt] = true
	}
}

func TestSyncCoalescingNoPiggybackingFullUpgradeAndWaiterCancel(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newHybridInfer("fp-v1")

	writeFile(t, root, "a.md", "# A\n\nInitial content.\n")

	round1Started := make(chan struct{})
	releaseRound1 := make(chan struct{})
	var callNum atomic.Int32

	inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		if kind == infer.EmbedDocument && callNum.Add(1) == 1 {
			close(round1Started)
			select {
			case <-releaseRound1:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}

	k := openTestKB(t, root, dbPath, inf)

	// Start round 1.
	r1Done := make(chan error, 1)
	go func() {
		_, err := k.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{})
		r1Done <- err
	}()
	<-round1Started

	// Modify disk while round 1 is running; caller B and C must NOT piggyback on round 1.
	writeFile(t, root, "b.md", "# B\n\nAdded during round 1.\n")

	ctxB, cancelB := context.WithCancel(context.Background())
	resBCh := make(chan error, 1)
	go func() {
		_, err := k.Sync(ctxB, kb.SyncOptions{Full: false}, kb.ContentScope{})
		resBCh <- err
	}()

	resCCh := make(chan kb.SyncResult, 1)
	errCCh := make(chan error, 1)
	go func() {
		res, err := k.Sync(context.Background(), kb.SyncOptions{Full: true}, kb.ContentScope{})
		resCCh <- res
		errCCh <- err
	}()

	// Give B and C time to queue into pending round 2.
	time.Sleep(30 * time.Millisecond)

	// Cancel waiter B -> B returns context.Canceled promptly without aborting round 2.
	cancelB()
	select {
	case err := <-resBCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected B context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter B did not return promptly on cancel")
	}

	// Release round 1; round 2 should run with Full: true (from C) and observe b.md.
	close(releaseRound1)
	if err := <-r1Done; err != nil {
		t.Fatalf("round 1 err: %v", err)
	}
	if err := <-errCCh; err != nil {
		t.Fatalf("round 2 err: %v", err)
	}
	resC := <-resCCh
	if !resC.FullReembed {
		t.Fatalf("expected round 2 FullReembed=true from coalesced Full option, got %+v", resC)
	}

	// Verify b.md is now indexed.
	lr, err := k.List(kb.ListRequest{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if lr.Count != 2 {
		t.Fatalf("expected 2 docs after round 2, got %d", lr.Count)
	}
}

func TestSyncAllOrNothingFingerprintTransitionAndNormalSkip(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newHybridInfer("fp-v1")

	writeFile(t, root, "a.md", "# A\n\nVersion 1.\n")
	writeFile(t, root, "b.md", "# B\n\nVersion 1.\n")

	k := openTestKB(t, root, dbPath, inf)
	ctx := context.Background()
	if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// Normal incremental mid-flight edit -> skipped, other file commits.
	writeFile(t, root, "a.md", "# A\n\nVersion 2.\n")
	writeFile(t, root, "b.md", "# B\n\nVersion 2.\n")
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "a.md"), future, future)
	_ = os.Chtimes(filepath.Join(root, "b.md"), future, future)

	var editOnce sync.Once
	inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		editOnce.Do(func() {
			writeFile(t, root, "a.md", "# A\n\nVersion 3 mid-flight!\n")
		})
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}

	res, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("normal incremental sync with mid-flight edit: %v", err)
	}
	if res.Skipped != 1 || res.Updated != 1 {
		t.Fatalf("expected 1 skipped and 1 updated, got %+v", res)
	}

	// Now trigger a fingerprint transition and edit a file mid-flight -> MUST abort all-or-nothing.
	inf.SetFingerprint("fp-v2")
	var editFPOnce sync.Once
	inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		editFPOnce.Do(func() {
			writeFile(t, root, "b.md", "# B\n\nVersion 3 mid-flight during FP!\n")
		})
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{0, 1, 0}
		}
		return out, nil
	}

	if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{}); err == nil {
		t.Fatal("expected fingerprint transition to abort on mid-flight edit")
	}
	// Fingerprint must NOT have been promoted.
	if _, err := k.Search(ctx, kb.SearchRequest{Question: "Version"}); !errors.Is(err, kb.ErrEmbedFingerprintMismatch) {
		t.Fatalf("expected fingerprint still mismatched after aborted transition, got %v", err)
	}

	// Clean retry succeeds and promotes fingerprint.
	inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{0, 1, 0}
		}
		return out, nil
	}
	res, err = k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("clean fp transition sync: %v", err)
	}
	if !res.FullReembed {
		t.Fatalf("expected FullReembed=true, got %+v", res)
	}
	if _, err := k.Search(ctx, kb.SearchRequest{Question: "Version"}); err != nil {
		t.Fatalf("search after clean fp transition: %v", err)
	}
}

func TestCloseDrainTimeoutAndCloseAndRemove(t *testing.T) {
	root := t.TempDir()
	dbDir := t.TempDir()
	dbPath := filepath.Join(dbDir, "kb.db")
	inf := newHybridInfer("fp-v1")

	writeFile(t, root, "a.md", "# A\n\nHello.\n")

	embedStarted := make(chan struct{})
	releaseEmbed := make(chan struct{})
	inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		close(embedStarted)
		// Deliberately ignore ctx until releaseEmbed so we can test Close timeout.
		<-releaseEmbed
		return nil, ctx.Err()
	}

	k := openTestKB(t, root, dbPath, inf)
	syncErrCh := make(chan error, 1)
	go func() {
		_, err := k.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{})
		syncErrCh <- err
	}()
	<-embedStarted

	// Close with very short timeout must return DeadlineExceeded without removing .db.
	shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := k.CloseAndRemove(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded from CloseAndRemove, got %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf(".db must still exist after timed-out CloseAndRemove: %v", err)
	}

	// Release blocked embed and cleanly close + remove.
	close(releaseEmbed)
	if err := <-syncErrCh; !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("expected ErrClosed for interrupted sync, got %v", err)
	}

	if err := k.Close(context.Background()); err != nil {
		t.Fatalf("clean Close: %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("Close must preserve .db: %v", err)
	}

	// CloseAndRemove after earlier Close still deletes .db files.
	if err := k.CloseAndRemove(context.Background()); err != nil {
		t.Fatalf("CloseAndRemove after Close: %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .db removed, stat err: %v", err)
	}

	// Subsequent operations return ErrClosed.
	if _, err := k.List(kb.ListRequest{}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("expected ErrClosed from List, got %v", err)
	}
	if _, err := k.Search(context.Background(), kb.SearchRequest{Question: "x"}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("expected ErrClosed from Search, got %v", err)
	}
	if _, err := k.Get(context.Background(), kb.GetRequest{Path: "a.md"}, kb.ContentScope{}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("expected ErrClosed from Get, got %v", err)
	}
	if _, err := k.Status(context.Background(), kb.ContentScope{}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("expected ErrClosed from Status, got %v", err)
	}
	if _, err := k.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("expected ErrClosed from Sync, got %v", err)
	}
}

func TestGetPathValidationEdgeCases(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	k := openTestKB(t, root, dbPath, newBM25OnlyInfer())

	badPaths := []string{
		"",
		"/abs.md",
		"../escape.md",
		"a/../b.md",
		"C:win.md",
		"doc.txt",
		"dir/",
		strings.Repeat("a", 5) + "\x00.md",
	}
	for _, p := range badPaths {
		if _, err := k.Get(context.Background(), kb.GetRequest{Path: p}, kb.ContentScope{}); !errors.Is(err, kb.ErrInvalidInput) {
			t.Errorf("Get(%q): expected ErrInvalidInput, got %v", p, err)
		}
	}
}

func TestSyncAllWaitersCancelAbortsRunningRound(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newHybridInfer("fp-v1")
	writeFile(t, root, "a.md", "# A\n\nContent.\n")

	embedStarted := make(chan struct{})
	embedCancelled := make(chan struct{})
	inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
		close(embedStarted)
		<-ctx.Done()
		close(embedCancelled)
		return nil, ctx.Err()
	}

	k := openTestKB(t, root, dbPath, inf)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
		errCh <- err
	}()
	<-embedStarted
	cancel()

	select {
	case <-embedCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected running round ctx to cancel when sole waiter cancelled")
	}
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestReopenLoadsPersistedSnapshotAndConcurrentReads(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newBM25OnlyInfer()
	writeFile(t, root, "a.md", "# Alpha\n\nPersistent knowledge.\n")

	k1 := openTestKB(t, root, dbPath, inf)
	if _, err := k1.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if err := k1.Close(context.Background()); err != nil {
		t.Fatalf("close k1: %v", err)
	}

	// Re-open without syncing: snapshot must already contain a.md.
	k2 := openTestKB(t, root, dbPath, inf)
	meta := k2.Meta()
	if meta.DocCount != 1 || meta.LastSync == "" {
		t.Fatalf("unexpected reopened meta: %+v", meta)
	}
	if _, err := time.Parse(time.RFC3339, meta.LastSync); err != nil {
		t.Fatalf("expected RFC3339 LastSync, got %q: %v", meta.LastSync, err)
	}

	// Concurrent reads + sync under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			_, _ = k2.List(kb.ListRequest{})
			_, _ = k2.Search(ctx, kb.SearchRequest{Question: "Persistent"})
			_, _ = k2.Get(ctx, kb.GetRequest{Path: "a.md"}, kb.ContentScope{})
			_, _ = k2.Status(ctx, kb.ContentScope{})
			_ = k2.Meta()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = k2.Sync(context.Background(), kb.SyncOptions{}, kb.ContentScope{})
	}()
	wg.Wait()
}

func TestSyncVectorlessUpsertsClearEmbedFingerprint(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	ctx := context.Background()

	writeFile(t, root, "a.md", "# Alpha\n\nInitial embedded document.\n")
	writeFile(t, root, "b.md", "# Beta\n\nSecond embedded document.\n")

	// 1. Sync with embedding enabled under fp-v1.
	inf1 := newHybridInfer("fp-v1")
	k1 := openTestKB(t, root, dbPath, inf1)
	if _, err := k1.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	st, err := k1.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status 1: %v", err)
	}
	if st.EmbedFingerprint != "fp-v1" || !st.EmbedFingerprintMatch {
		t.Fatalf("expected fp-v1 match, got %+v", st)
	}
	if err := k1.Close(ctx); err != nil {
		t.Fatalf("close k1: %v", err)
	}

	// 2. Reopen with embedding disabled. Delete-only sync must keep fp-v1.
	k2 := openTestKB(t, root, dbPath, newBM25OnlyInfer())
	if err := os.Remove(filepath.Join(root, "b.md")); err != nil {
		t.Fatalf("remove b.md: %v", err)
	}
	res, err := k2.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("delete-only sync: %v", err)
	}
	if res.Deleted != 1 || res.Added != 0 || res.Updated != 0 {
		t.Fatalf("unexpected delete-only sync result: %+v", res)
	}
	st, err = k2.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status after delete: %v", err)
	}
	if st.EmbedFingerprint != "fp-v1" {
		t.Fatalf("expected fp-v1 preserved after delete-only sync, got %q", st.EmbedFingerprint)
	}

	// 3. Commit a vectorless upsert while embedding is disabled: fingerprint must clear to "".
	writeFile(t, root, "c.md", "# Gamma\n\nVectorless document.\n")
	res, err = k2.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("vectorless upsert sync: %v", err)
	}
	if res.Added != 1 {
		t.Fatalf("expected 1 added, got %+v", res)
	}
	st, err = k2.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status after vectorless upsert: %v", err)
	}
	if st.EmbedFingerprint != "" {
		t.Fatalf("expected cleared embed fingerprint after vectorless upsert, got %q", st.EmbedFingerprint)
	}
	if err := k2.Close(ctx); err != nil {
		t.Fatalf("close k2: %v", err)
	}

	// 4. Re-enable the original fp-v1 embedding model: Search must fail with mismatch,
	//    and Sync must trigger a full re-embed of all documents.
	infRe := newHybridInfer("fp-v1")
	k3 := openTestKB(t, root, dbPath, infRe)
	st, err = k3.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status after reopen: %v", err)
	}
	if st.EmbedFingerprintMatch {
		t.Fatalf("expected EmbedFingerprintMatch=false after vectorless upsert, got %+v", st)
	}
	if _, err := k3.Search(ctx, kb.SearchRequest{Question: "Gamma"}); !errors.Is(err, kb.ErrEmbedFingerprintMismatch) {
		t.Fatalf("expected ErrEmbedFingerprintMismatch, got %v", err)
	}
	res, err = k3.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("re-embed sync: %v", err)
	}
	if !res.FullReembed {
		t.Fatalf("expected FullReembed=true, got %+v", res)
	}
	if infRe.embedCalls.Load() == 0 {
		t.Fatal("expected embed calls during full re-embed")
	}
	st, err = k3.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status after re-embed: %v", err)
	}
	if st.EmbedFingerprint != "fp-v1" || !st.EmbedFingerprintMatch {
		t.Fatalf("expected fp-v1 restored after re-embed, got %+v", st)
	}
	searchRes, err := k3.Search(ctx, kb.SearchRequest{Question: "Gamma"})
	if err != nil {
		t.Fatalf("search after re-embed: %v", err)
	}
	if len(searchRes.Hits) == 0 {
		t.Fatal("expected hits after full re-embed")
	}
}

func TestSearchEmptyKBConfidenceAlignment(t *testing.T) {
	ctx := context.Background()

	t.Run("calibrated rerank sets ConfidenceCalibrated and LowConfidence true", func(t *testing.T) {
		inf := newHybridInfer("fp-v1")
		k := openTestKB(t, t.TempDir(), filepath.Join(t.TempDir(), "kb.db"), inf)
		res, err := k.Search(ctx, kb.SearchRequest{Question: "anything"})
		if err != nil {
			t.Fatalf("empty search: %v", err)
		}
		if len(res.Hits) != 0 {
			t.Fatalf("expected 0 hits, got %d", len(res.Hits))
		}
		if !res.ConfidenceCalibrated || !res.LowConfidence {
			t.Fatalf("expected ConfidenceCalibrated=true and LowConfidence=true, got (%v, %v)", res.ConfidenceCalibrated, res.LowConfidence)
		}
		if inf.embedCalls.Load() != 0 || inf.rerankCalls.Load() != 0 {
			t.Fatal("empty KB search must not invoke embed or rerank")
		}
	})

	t.Run("uncalibrated rerank leaves both false", func(t *testing.T) {
		inf := newHybridInfer("fp-v1")
		inf.caps.RerankCalibrated = false
		k := openTestKB(t, t.TempDir(), filepath.Join(t.TempDir(), "kb.db"), inf)
		res, err := k.Search(ctx, kb.SearchRequest{Question: "anything"})
		if err != nil {
			t.Fatalf("empty search: %v", err)
		}
		if res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("expected ConfidenceCalibrated=false and LowConfidence=false, got (%v, %v)", res.ConfidenceCalibrated, res.LowConfidence)
		}
	})

	t.Run("bm25-only leaves both false", func(t *testing.T) {
		k := openTestKB(t, t.TempDir(), filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())
		res, err := k.Search(ctx, kb.SearchRequest{Question: "anything"})
		if err != nil {
			t.Fatalf("empty search: %v", err)
		}
		if res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("expected ConfidenceCalibrated=false and LowConfidence=false, got (%v, %v)", res.ConfidenceCalibrated, res.LowConfidence)
		}
	})
}

func TestInRootSymlinkTargetValidation(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	ctx := context.Background()

	writeFile(t, root, ".velaignore", "secret/\nprivate.md\n")
	writeFile(t, root, "secret/note.md", "# Secret\n\nDo not expose.\n")
	writeFile(t, root, "private.md", "# Private\n\nHidden file.\n")
	writeFile(t, root, ".git/config", "[core]\n")
	writeFile(t, root, "notes.txt", "plain text\n")
	writeFile(t, root, "public/UPPER.MD", "# Upper\n\nAllowed markdown.\n")

	links := [][2]string{
		{"secret/note.md", "visible_ignored_dir.md"},
		{"private.md", "visible_ignored_file.md"},
		{"visible_ignored_file.md", "visible_chain.md"},
		{".git/config", "visible_git.md"},
		{"notes.txt", "visible_txt.md"},
		{"public", "visible_dir.md"},
		{"secret", "alias_dir"},
		{"public/UPPER.MD", "visible_upper.md"},
	}
	for _, pair := range links {
		if err := os.Symlink(pair[0], filepath.Join(root, pair[1])); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
	}

	k := openTestKB(t, root, dbPath, newBM25OnlyInfer())

	// Status and Sync must only see public/UPPER.MD and visible_upper.md.
	st, err := k.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Pending.Added != 2 {
		t.Fatalf("expected 2 pending added (public/UPPER.MD + visible_upper.md), got %+v", st.Pending)
	}

	res, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if res.Added != 2 {
		t.Fatalf("expected 2 added, got %+v", res)
	}

	listRes, err := k.List(kb.ListRequest{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if listRes.Count != 2 {
		t.Fatalf("expected 2 indexed docs, got %+v", listRes.Items)
	}

	// Get must reject symlinks targeting ignored files/dirs with ErrIgnored.
	for _, p := range []string{
		"visible_ignored_dir.md",
		"visible_ignored_file.md",
		"visible_chain.md",
		"visible_git.md",
		"alias_dir/note.md",
	} {
		if _, err := k.Get(ctx, kb.GetRequest{Path: p}, kb.ContentScope{}); !errors.Is(err, kb.ErrIgnored) {
			t.Errorf("Get(%q): expected ErrIgnored, got %v", p, err)
		}
	}

	// Get must reject symlink targeting non-Markdown file with ErrInvalidInput.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "visible_txt.md"}, kb.ContentScope{}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Errorf("Get(visible_txt.md): expected ErrInvalidInput, got %v", err)
	}

	// Get must reject symlink targeting a directory with ErrDocNotFound.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "visible_dir.md"}, kb.ContentScope{}); !errors.Is(err, kb.ErrDocNotFound) {
		t.Errorf("Get(visible_dir.md): expected ErrDocNotFound, got %v", err)
	}

	// Get must allow symlink targeting a non-ignored case-insensitive .MD file.
	got, err := k.Get(ctx, kb.GetRequest{Path: "visible_upper.md"}, kb.ContentScope{})
	if err != nil {
		t.Fatalf("Get(visible_upper.md): %v", err)
	}
	if got.Path != "visible_upper.md" || got.Title != "Upper" || got.Stale {
		t.Fatalf("unexpected Get(visible_upper.md): %+v", got)
	}
}

func setFileMtime(t *testing.T, root, rel string, ts time.Time) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.Chtimes(full, ts, ts); err != nil {
		t.Fatalf("chtimes %s: %v", rel, err)
	}
}

func TestListFormattingSortingAndLimit(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	ctx := context.Background()

	// 1. YAML date-only created/updated (midnight UTC -> "YYYY-MM-DD") + custom frontmatter key + mixed-case promoted keys.
	writeFile(t, root, "a-same-day-older.md", strings.Join([]string{
		"---",
		"Title: Alpha Same Day Older",
		"Summary: Promoted summary",
		"Created: 2026-01-10",
		"Updated: 2026-03-01",
		"tags: [go, design]",
		"---",
		"",
		"# Alpha Same Day Older",
	}, "\n"))
	setFileMtime(t, root, "a-same-day-older.md", time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC))

	// 2. Same updated date as #1, but newer file mtime -> should tie-break before #1.
	writeFile(t, root, "b-same-day-newer.md", strings.Join([]string{
		"---",
		"title: Beta Same Day Newer",
		"created: 2026-01-05",
		"updated: 2026-03-01",
		"---",
		"",
		"# Beta Same Day Newer",
	}, "\n"))
	setFileMtime(t, root, "b-same-day-newer.md", time.Date(2026, 3, 1, 18, 30, 0, 0, time.UTC))

	// 3. Explicit RFC3339 updated timestamp with time-of-day preserved.
	writeFile(t, root, "c-rfc3339.md", strings.Join([]string{
		"---",
		"title: Gamma RFC3339",
		"created: 2026-02-01T12:30:00Z",
		"updated: 2026-03-05T15:45:00Z",
		"---",
		"",
		"# Gamma RFC3339",
	}, "\n"))
	setFileMtime(t, root, "c-rfc3339.md", time.Date(2026, 3, 5, 16, 0, 0, 0, time.UTC))

	// 4. Only created (no updated) -> sort=updated falls back to created.
	writeFile(t, root, "d-created-only.md", strings.Join([]string{
		"---",
		"title: Delta Created Only",
		"created: 2026-03-03",
		"---",
		"",
		"# Delta Created Only",
	}, "\n"))
	setFileMtime(t, root, "d-created-only.md", time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC))

	// 5. No frontmatter dates -> both sort=updated and sort=created fall back to file mtime.
	writeFile(t, root, "e-mtime-only.md", "# Echo Mtime Only\n\nBody.\n")
	setFileMtime(t, root, "e-mtime-only.md", time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC))

	k := openTestKB(t, root, dbPath, newBM25OnlyInfer())

	// Pre-sync LastSync must be empty (omitted in JSON).
	preMeta := k.Meta()
	if preMeta.LastSync != "" {
		t.Fatalf("expected empty pre-sync Meta.LastSync, got %q", preMeta.LastSync)
	}
	preStatus, err := k.Status(ctx, kb.ContentScope{})
	if err != nil {
		t.Fatalf("pre-sync status: %v", err)
	}
	if preStatus.LastSync != "" {
		t.Fatalf("expected empty pre-sync Status.LastSync, got %q", preStatus.LastSync)
	}

	if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{}); err != nil {
		t.Fatalf("sync: %v", err)
	}

	// Post-sync LastSync on Meta and Status must be valid RFC3339 UTC.
	postMeta := k.Meta()
	if _, err := time.Parse(time.RFC3339, postMeta.LastSync); err != nil {
		t.Fatalf("expected RFC3339 Meta.LastSync, got %q: %v", postMeta.LastSync, err)
	}
	postStatus, err := k.Status(ctx, kb.ContentScope{})
	if _, err := time.Parse(time.RFC3339, postStatus.LastSync); err != nil {
		t.Fatalf("expected RFC3339 Status.LastSync, got %q: %v", postStatus.LastSync, err)
	}

	// Default sort (path ascending) + formatting + slim JSON verification.
	byPath, err := k.List(kb.ListRequest{})
	if err != nil {
		t.Fatalf("list default: %v", err)
	}
	if byPath.Total != 5 || byPath.Count != 5 {
		t.Fatalf("unexpected total/count: %+v", byPath)
	}
	wantPathOrder := []string{
		"a-same-day-older.md",
		"b-same-day-newer.md",
		"c-rfc3339.md",
		"d-created-only.md",
		"e-mtime-only.md",
	}
	var gotPaths []string
	for _, it := range byPath.Items {
		gotPaths = append(gotPaths, it.Path)
	}
	if !reflect.DeepEqual(gotPaths, wantPathOrder) {
		t.Fatalf("path order = %v, want %v", gotPaths, wantPathOrder)
	}

	// Verify promoted dates, stripped frontmatter, and slim JSON keys.
	a := byPath.Items[0]
	if a.Created != "2026-01-10" || a.Updated != "2026-03-01" || a.Mtime != "2026-03-01T09:00:00Z" {
		t.Fatalf("unexpected dates for a: %+v", a)
	}
	if a.Frontmatter == nil {
		t.Fatal("expected custom frontmatter 'tags' to be preserved for a")
	}
	var aFM map[string]any
	if err := json.Unmarshal(a.Frontmatter, &aFM); err != nil {
		t.Fatalf("unmarshal a.Frontmatter: %v", err)
	}
	if len(aFM) != 1 || aFM["tags"] == nil {
		t.Fatalf("expected only 'tags' in a.Frontmatter, got %v", aFM)
	}

	b := byPath.Items[1]
	if b.Frontmatter != nil {
		t.Fatalf("expected nil Frontmatter when only promoted keys exist, got %s", string(b.Frontmatter))
	}
	rawB, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal b: %v", err)
	}
	var rawBMap map[string]any
	if err := json.Unmarshal(rawB, &rawBMap); err != nil {
		t.Fatalf("unmarshal rawB: %v", err)
	}
	for _, forbidden := range []string{"size", "mtime_unix_nano", "frontmatter"} {
		if _, exists := rawBMap[forbidden]; exists {
			t.Fatalf("expected %q to be absent from ListItem JSON, got %s", forbidden, string(rawB))
		}
	}

	c := byPath.Items[2]
	if c.Created != "2026-02-01T12:30:00Z" || c.Updated != "2026-03-05T15:45:00Z" {
		t.Fatalf("expected non-midnight RFC3339 preserved for c, got created=%q updated=%q", c.Created, c.Updated)
	}

	// Sort by "updated": c (Mar 5) > d (fallback created Mar 3) > e (fallback mtime Mar 2) > b (Mar 1, mtime 18:30) > a (Mar 1, mtime 09:00).
	byUpdated, err := k.List(kb.ListRequest{Sort: "updated"})
	if err != nil {
		t.Fatalf("list sort=updated: %v", err)
	}
	wantUpdatedOrder := []string{
		"c-rfc3339.md",
		"d-created-only.md",
		"e-mtime-only.md",
		"b-same-day-newer.md",
		"a-same-day-older.md",
	}
	gotPaths = nil
	for _, it := range byUpdated.Items {
		gotPaths = append(gotPaths, it.Path)
	}
	if !reflect.DeepEqual(gotPaths, wantUpdatedOrder) {
		t.Fatalf("sort=updated order = %v, want %v", gotPaths, wantUpdatedOrder)
	}

	// Sort by "created": d (Mar 3) > e (fallback mtime Mar 2) > c (Feb 1) > a (Jan 10) > b (Jan 5).
	byCreated, err := k.List(kb.ListRequest{Sort: "created"})
	if err != nil {
		t.Fatalf("list sort=created: %v", err)
	}
	wantCreatedOrder := []string{
		"d-created-only.md",
		"e-mtime-only.md",
		"c-rfc3339.md",
		"a-same-day-older.md",
		"b-same-day-newer.md",
	}
	gotPaths = nil
	for _, it := range byCreated.Items {
		gotPaths = append(gotPaths, it.Path)
	}
	if !reflect.DeepEqual(gotPaths, wantCreatedOrder) {
		t.Fatalf("sort=created order = %v, want %v", gotPaths, wantCreatedOrder)
	}

	// Limit caps Count while preserving Total.
	limited, err := k.List(kb.ListRequest{Sort: "updated", Limit: intPtr(2)})
	if err != nil {
		t.Fatalf("list with limit: %v", err)
	}
	if limited.Total != 5 || limited.Count != 2 || len(limited.Items) != 2 {
		t.Fatalf("unexpected limited result: total=%d count=%d len=%d", limited.Total, limited.Count, len(limited.Items))
	}
	if limited.Items[0].Path != "c-rfc3339.md" || limited.Items[1].Path != "d-created-only.md" {
		t.Fatalf("unexpected limited items: %+v", limited.Items)
	}

	// Validation: invalid sort and non-positive limit return ErrInvalidInput.
	if _, err := k.List(kb.ListRequest{Sort: "size"}); !errors.Is(err, kb.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid sort, got %v", err)
	}
	for _, badLimit := range []int{0, -1, -100} {
		if _, err := k.List(kb.ListRequest{Limit: intPtr(badLimit)}); !errors.Is(err, kb.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for limit=%d, got %v", badLimit, err)
		}
	}
}
