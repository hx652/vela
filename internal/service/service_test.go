package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hx652/vela/internal/httpapi"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func openTestService(t *testing.T, root string) (*Service, *store.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "vela.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	svc, err := New(root, st, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	return svc, st
}

func TestNewValidationAndInitialIndex(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := New("", st, markdown.DefaultOptions()); err == nil {
		t.Fatal("expected error for empty rootDir")
	}
	if _, err := New(t.TempDir(), nil, markdown.DefaultOptions()); err == nil {
		t.Fatal("expected error for nil store")
	}
	if _, err := New(filepath.Join(t.TempDir(), "missing"), st, markdown.DefaultOptions()); err == nil {
		t.Fatal("expected error for missing rootDir")
	}

	filePath := filepath.Join(t.TempDir(), "file.md")
	writeFile(t, filePath, "# hello")
	if _, err := New(filePath, st, markdown.DefaultOptions()); err == nil {
		t.Fatal("expected error when rootDir is a file")
	}

	// Pre-populate store via one service, then verify a fresh Service loads the BM25 index on startup.
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "guide.md"), "# Startup Guide\n\nPreloaded BM25 token xylophone.")
	dbPath := filepath.Join(t.TempDir(), "vela.db")

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	svc1, err := New(root, st1, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("New 1: %v", err)
	}
	if _, err := svc1.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	_ = st1.Close()

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open 2: %v", err)
	}
	defer st2.Close()

	svc2, err := New(root, st2, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("New 2: %v", err)
	}
	res, err := svc2.Search(context.Background(), model.SearchRequest{Question: "xylophone"})
	if err != nil {
		t.Fatalf("Search on reloaded service: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Path != "guide.md" {
		t.Fatalf("expected guide.md hit from preloaded index, got %+v", res.Hits)
	}
}

func TestSyncIncrementalStatusListSearchAndFiltering(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.md")
	writeFile(t, outsideFile, "# Secret\n\nShould never be indexed.")

	writeFile(t, filepath.Join(root, "a.md"), "# Alpha\n\nAlpha content links to [Beta](docs/beta.md).")
	writeFile(t, filepath.Join(root, "docs", "beta.md"), "---\nsummary: Beta summary\n---\n# Beta\n\nBeta body with nebula.")
	writeFile(t, filepath.Join(root, "notes.txt"), "Not markdown.")
	writeFile(t, filepath.Join(root, ".hidden.md"), "# Hidden file")
	writeFile(t, filepath.Join(root, ".git", "config.md"), "# Hidden dir file")

	// Valid internal symlink and escaping external symlink.
	if err := os.Symlink(filepath.Join(root, "a.md"), filepath.Join(root, "alias.md")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.md")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	svc, _ := openTestService(t, root)
	ctx := context.Background()

	// Initial status before sync.
	stBefore, err := svc.Status(ctx)
	if err != nil {
		t.Fatalf("Status before sync: %v", err)
	}
	if stBefore.DocCount != 0 || !stBefore.Pending.Stale || stBefore.Pending.Added != 3 {
		t.Fatalf("unexpected initial status: %+v", stBefore)
	}
	if !stBefore.Capabilities.BM25 || stBefore.Capabilities.Embedding || stBefore.Capabilities.Rerank {
		t.Fatalf("unexpected capabilities: %+v", stBefore.Capabilities)
	}

	// First sync: a.md, alias.md, docs/beta.md.
	sync1, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if sync1.Added != 3 || sync1.Updated != 0 || sync1.Deleted != 0 || sync1.Unchanged != 0 {
		t.Fatalf("unexpected sync1 result: %+v", sync1)
	}

	stAfter, err := svc.Status(ctx)
	if err != nil {
		t.Fatalf("Status after sync: %v", err)
	}
	if stAfter.DocCount != 3 || stAfter.Pending.Stale || stAfter.LastSyncAt == "" {
		t.Fatalf("unexpected status after sync: %+v", stAfter)
	}

	// Incremental changes: modify a.md, add docs/gamma.md, delete docs/beta.md.
	writeFile(t, filepath.Join(root, "a.md"), "# Alpha Updated\n\nFresh pulsar keyword.")
	writeFile(t, filepath.Join(root, "docs", "gamma.md"), "# Gamma\n\nGamma notes.")
	if err := os.Remove(filepath.Join(root, "docs", "beta.md")); err != nil {
		t.Fatalf("remove beta.md: %v", err)
	}

	stDirty, err := svc.Status(ctx)
	if err != nil {
		t.Fatalf("Status dirty: %v", err)
	}
	// Note: alias.md points to a.md, so both a.md and alias.md are modified.
	if !stDirty.Pending.Stale || stDirty.Pending.Added != 1 || stDirty.Pending.Modified != 2 || stDirty.Pending.Deleted != 1 {
		t.Fatalf("unexpected dirty pending changes: %+v", stDirty.Pending)
	}

	sync2, err := svc.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if sync2.Added != 1 || sync2.Updated != 2 || sync2.Deleted != 1 || sync2.Unchanged != 0 {
		t.Fatalf("unexpected sync2 result: %+v", sync2)
	}

	// Verify List reflects changes and prefix filtering.
	listAll, err := svc.List(ctx, "")
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(listAll.Items) != 3 {
		t.Fatalf("expected 3 listed items, got %+v", listAll.Items)
	}
	listDocs, err := svc.List(ctx, "docs")
	if err != nil {
		t.Fatalf("List docs: %v", err)
	}
	if len(listDocs.Items) != 1 || listDocs.Items[0].Path != "docs/gamma.md" {
		t.Fatalf("expected only docs/gamma.md, got %+v", listDocs.Items)
	}

	// Verify Search no longer returns deleted nebula and finds pulsar.
	searchDeleted, err := svc.Search(ctx, model.SearchRequest{Question: "nebula"})
	if err != nil {
		t.Fatalf("Search deleted: %v", err)
	}
	if len(searchDeleted.Hits) != 0 || !searchDeleted.LowConfidence {
		t.Fatalf("expected 0 hits with LowConfidence for deleted term, got %+v", searchDeleted)
	}

	searchUpdated, err := svc.Search(ctx, model.SearchRequest{Keywords: []string{"pulsar"}})
	if err != nil {
		t.Fatalf("Search updated: %v", err)
	}
	if len(searchUpdated.Hits) == 0 || searchUpdated.Hits[0].Title != "Alpha Updated" {
		t.Fatalf("expected Alpha Updated hit, got %+v", searchUpdated)
	}
}

func TestSyncRequestCoalescingAndContextCancellation(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "first.md"), "# First\n\nInitial document.")

	svc, _ := openTestService(t, root)

	var passCount atomic.Int32
	inPass1 := make(chan struct{})
	releasePass1 := make(chan struct{})
	var closeOnce sync.Once

	svc.beforeCommitHook = func() {
		n := passCount.Add(1)
		if n == 1 {
			closeOnce.Do(func() { close(inPass1) })
			<-releasePass1
		}
	}

	type syncOutcome struct {
		res model.SyncResult
		err error
	}
	ch1 := make(chan syncOutcome, 1)
	go func() {
		res, err := svc.Sync(context.Background())
		ch1 <- syncOutcome{res: res, err: err}
	}()

	<-inPass1

	// Write a second file AFTER Pass 1 has already parsed disk, before Pass 2 starts.
	writeFile(t, filepath.Join(root, "second.md"), "# Second\n\nArrived while Pass 1 was running.")

	// Launch three concurrent waiters that must coalesce into a single Pass 2,
	// plus one waiter whose context cancels while waiting.
	const numWaiters = 3
	waiterChs := make([]chan syncOutcome, numWaiters)
	for i := 0; i < numWaiters; i++ {
		waiterChs[i] = make(chan syncOutcome, 1)
		go func(out chan<- syncOutcome) {
			res, err := svc.Sync(context.Background())
			out <- syncOutcome{res: res, err: err}
		}(waiterChs[i])
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelledCh := make(chan error, 1)
	go func() {
		_, err := svc.Sync(cancelCtx)
		cancelledCh <- err
	}()

	// Wait until all 4 waiters have registered in nextBatch before releasing Pass 1.
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.syncMu.Lock()
		waiters := 0
		if svc.nextBatch != nil {
			waiters = svc.nextBatch.waiters
		}
		svc.syncMu.Unlock()
		if waiters == numWaiters+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d waiters, got %d", numWaiters+1, waiters)
		}
		time.Sleep(time.Millisecond)
	}

	// Cancel the 4th waiter while Pass 1 is still blocked.
	cancel()
	if err := <-cancelledCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for cancelled waiter, got %v", err)
	}

	close(releasePass1)

	out1 := <-ch1
	if out1.err != nil {
		t.Fatalf("Sync 1 failed: %v", out1.err)
	}
	if out1.res.Added != 1 {
		t.Fatalf("expected Pass 1 Added=1, got %+v", out1.res)
	}

	for i, ch := range waiterChs {
		out := <-ch
		if out.err != nil {
			t.Fatalf("coalesced waiter %d failed: %v", i, out.err)
		}
		if out.res.Added != 1 || out.res.Unchanged != 1 {
			t.Fatalf("coalesced waiter %d expected Added=1 Unchanged=1, got %+v", i, out.res)
		}
	}

	if got := passCount.Load(); got != 2 {
		t.Fatalf("expected exactly 2 sync passes (1 initial + 1 coalesced), got %d", got)
	}
}

func TestSyncOptimisticConcurrency(t *testing.T) {
	t.Run("mid-flight modification skips stale bundle and commits on recheck", func(t *testing.T) {
		root := t.TempDir()
		docPath := filepath.Join(root, "doc.md")
		writeFile(t, docPath, "# V1\n\nVersion one token.")

		svc, _ := openTestService(t, root)
		var hookCalls atomic.Int32
		svc.beforeCommitHook = func() {
			if hookCalls.Add(1) == 1 {
				writeFile(t, docPath, "# V2\n\nVersion two meteor.")
			}
		}

		res, err := svc.Sync(context.Background())
		if err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if res.Added != 1 || res.Updated != 0 {
			t.Fatalf("expected Added=1 Updated=0 after recheck, got %+v", res)
		}
		if hookCalls.Load() != 2 {
			t.Fatalf("expected 2 passes (initial + 1 recheck), got %d", hookCalls.Load())
		}

		getRes, err := svc.Get(context.Background(), "doc.md", 0, 0)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if getRes.Stale {
			t.Fatalf("expected Stale=false after recheck commit, got %+v", getRes)
		}

		searchRes, err := svc.Search(context.Background(), model.SearchRequest{Question: "meteor"})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(searchRes.Hits) != 1 || searchRes.Hits[0].Title != "V2" {
			t.Fatalf("expected V2 indexed, got %+v", searchRes.Hits)
		}
	})

	t.Run("mid-flight deletion is not committed", func(t *testing.T) {
		root := t.TempDir()
		vanishPath := filepath.Join(root, "vanish.md")
		writeFile(t, vanishPath, "# Vanish\n\nTemporary content.")

		svc, _ := openTestService(t, root)
		var hookCalls atomic.Int32
		svc.beforeCommitHook = func() {
			if hookCalls.Add(1) == 1 {
				_ = os.Remove(vanishPath)
			}
		}

		res, err := svc.Sync(context.Background())
		if err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if res.Added != 0 || res.Deleted != 0 {
			t.Fatalf("expected Added=0 Deleted=0, got %+v", res)
		}

		listRes, err := svc.List(context.Background(), "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(listRes.Items) != 0 {
			t.Fatalf("expected empty list, got %+v", listRes.Items)
		}
	})

	t.Run("continuous churn is bounded and does not loop infinitely", func(t *testing.T) {
		root := t.TempDir()
		churnPath := filepath.Join(root, "churn.md")
		writeFile(t, churnPath, "# Initial\n\nSeed.")

		svc, _ := openTestService(t, root)
		var hookCalls atomic.Int32
		svc.beforeCommitHook = func() {
			n := hookCalls.Add(1)
			writeFile(t, churnPath, "# Churn\n\nMutation "+string(rune('A'+n)))
		}

		res, err := svc.Sync(context.Background())
		if err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if res.Added != 0 {
			t.Fatalf("expected stale bundle not committed, got %+v", res)
		}
		if hookCalls.Load() != maxSyncPasses {
			t.Fatalf("expected bounded %d passes, got %d", maxSyncPasses, hookCalls.Load())
		}
	})
}

func TestSearchValidationSnippetsAndCoverage(t *testing.T) {
	root := t.TempDir()
	longBody := strings.Repeat("padding words ", 30) + "target comet appears here " + strings.Repeat("trailing words ", 30)
	writeFile(t, filepath.Join(root, "space.md"), "# Space\n\n"+longBody)

	svc, _ := openTestService(t, root)
	ctx := context.Background()

	if _, err := svc.Search(ctx, model.SearchRequest{Question: "   ", Keywords: []string{"  "}}); !errors.Is(err, httpapi.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty query, got %v", err)
	}
	if _, err := svc.Search(ctx, model.SearchRequest{Question: "comet", Limit: -1}); !errors.Is(err, httpapi.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for negative limit, got %v", err)
	}

	if _, err := svc.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Add an unsynced file to verify SyncCoverage reflects pending changes.
	writeFile(t, filepath.Join(root, "unsynced.md"), "# Unsynced\n\nPending file.")

	resp, err := svc.Search(ctx, model.SearchRequest{Question: "comet"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(resp.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %+v", resp.Hits)
	}
	if utf8.RuneCountInString(resp.Hits[0].Snippet) > defaultSnippetRunes {
		t.Fatalf("snippet exceeds %d runes: %d", defaultSnippetRunes, utf8.RuneCountInString(resp.Hits[0].Snippet))
	}
	if !strings.Contains(resp.Hits[0].Snippet, "comet") {
		t.Fatalf("expected snippet to contain matched term, got %q", resp.Hits[0].Snippet)
	}
	if resp.SyncCoverage.LastSyncAt == "" || !resp.SyncCoverage.Pending.Stale || resp.SyncCoverage.Pending.Added != 1 {
		t.Fatalf("unexpected SyncCoverage: %+v", resp.SyncCoverage)
	}
}

func TestGetLineSlicingSecurityAndStaleness(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "outside.md")
	writeFile(t, outsideFile, "secret\n")

	docPath := filepath.Join(root, "docs", "note.md")
	writeFile(t, docPath, "line1\r\nline2\r\nline3\r\nline4\r\nline5\r\n")
	writeFile(t, filepath.Join(root, "empty.md"), "")

	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.md")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	svc, _ := openTestService(t, root)
	ctx := context.Background()

	// Unsynced file is stale.
	res, err := svc.Get(ctx, "docs/note.md", 2, 4)
	if err != nil {
		t.Fatalf("Get before sync: %v", err)
	}
	if !res.Stale || res.StartLine != 2 || res.EndLine != 4 || res.TotalLines != 5 || res.Content != "line2\nline3\nline4" {
		t.Fatalf("unexpected Get result before sync: %+v", res)
	}

	// Sync makes it non-stale.
	if _, err := svc.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	resSynced, err := svc.Get(ctx, "docs/note.md", 0, 99)
	if err != nil {
		t.Fatalf("Get after sync: %v", err)
	}
	if resSynced.Stale || resSynced.StartLine != 1 || resSynced.EndLine != 5 || resSynced.TotalLines != 5 {
		t.Fatalf("unexpected Get result after sync: %+v", resSynced)
	}

	// Modifying file on disk makes it stale again.
	writeFile(t, docPath, "line1\nchanged\n")
	resModified, err := svc.Get(ctx, "docs/note.md", 0, 0)
	if err != nil {
		t.Fatalf("Get after modify: %v", err)
	}
	if !resModified.Stale || resModified.TotalLines != 2 || resModified.Content != "line1\nchanged" {
		t.Fatalf("unexpected Get result after modify: %+v", resModified)
	}

	// Empty file defaults cleanly.
	resEmpty, err := svc.Get(ctx, "empty.md", 0, 0)
	if err != nil {
		t.Fatalf("Get empty file: %v", err)
	}
	if resEmpty.TotalLines != 0 || resEmpty.StartLine != 0 || resEmpty.EndLine != 0 || resEmpty.Content != "" {
		t.Fatalf("unexpected empty file Get result: %+v", resEmpty)
	}

	// Invalid inputs -> ErrInvalidInput.
	invalidCases := []struct {
		name  string
		path  string
		start int
		end   int
	}{
		{"empty path", "   ", 0, 0},
		{"absolute path", "/etc/passwd", 0, 0},
		{"dotdot prefix", "../outside.md", 0, 0},
		{"dotdot nested", "docs/../../outside.md", 0, 0},
		{"directory", "docs", 0, 0},
		{"symlink escape", "escape.md", 0, 0},
		{"start past EOF", "docs/note.md", 10, 0},
		{"end before start", "docs/note.md", 2, 1},
		{"start > 1 on empty", "empty.md", 2, 0},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Get(ctx, tc.path, tc.start, tc.end); !errors.Is(err, httpapi.ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput for %s, got %v", tc.name, err)
			}
		})
	}

	// Missing file -> ErrNotFound.
	if _, err := svc.Get(ctx, "docs/missing.md", 0, 0); !errors.Is(err, httpapi.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing file, got %v", err)
	}

	// Additional OpenRoot cases: backslashes, file-as-dir, internal symlink, dangling symlinks.
	if err := os.Symlink("docs/note.md", filepath.Join(root, "alias.md")); err != nil {
		t.Fatalf("symlink internal: %v", err)
	}
	if err := os.Symlink("../outside-missing.md", filepath.Join(root, "dangling-escape.md")); err != nil {
		t.Fatalf("symlink dangling escape: %v", err)
	}
	if err := os.Symlink("docs/missing.md", filepath.Join(root, "dangling-local.md")); err != nil {
		t.Fatalf("symlink dangling local: %v", err)
	}

	aliasRes, err := svc.Get(ctx, "alias.md", 1, 1)
	if err != nil {
		t.Fatalf("Get internal symlink: %v", err)
	}
	if aliasRes.Content != "line1" {
		t.Fatalf("unexpected internal symlink Get content: %+v", aliasRes)
	}

	for _, tc := range []struct {
		name string
		path string
	}{
		{"backslash separator", `docs\note.md`},
		{"backslash traversal", `..\outside.md`},
		{"file used as directory", "empty.md/child.md"},
		{"dangling symlink escape", "dangling-escape.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Get(ctx, tc.path, 0, 0); !errors.Is(err, httpapi.ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput for %s, got %v", tc.name, err)
			}
		})
	}

	if _, err := svc.Get(ctx, "dangling-local.md", 0, 0); !errors.Is(err, httpapi.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for dangling local symlink, got %v", err)
	}
}

func TestSyncPostCommitCanceledContextAndDirtyRecovery(t *testing.T) {
	t.Run("post-commit canceled ctx does not leave index stale", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "alpha.md"), "# Alpha\n\nUnique quasar token.")

		svc, _ := openTestService(t, root)
		ctx, cancel := context.WithCancel(context.Background())
		svc.afterCommitHook = func() {
			cancel()
		}

		res, err := svc.Sync(ctx)
		if err != nil {
			t.Fatalf("Sync failed despite commit succeeding before cancel: %v", err)
		}
		if res.Added != 1 {
			t.Fatalf("expected Added=1, got %+v", res)
		}

		searchRes, err := svc.Search(context.Background(), model.SearchRequest{Question: "quasar"})
		if err != nil {
			t.Fatalf("Search failed: %v", err)
		}
		if len(searchRes.Hits) != 1 || searchRes.Hits[0].Path != "alpha.md" {
			t.Fatalf("expected alpha.md in snapshot after post-commit ctx cancel, got %+v", searchRes.Hits)
		}
		if searchRes.SyncCoverage.Pending.Stale || searchRes.SyncCoverage.LastSyncAt == "" {
			t.Fatalf("expected non-stale snapshot coverage with LastSyncAt, got %+v", searchRes.SyncCoverage)
		}
	})

	t.Run("failed post-commit reload sets indexDirty and recovers on zero-change sync", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "beta.md"), "# Beta\n\nUnique pulsar token.")

		svc, _ := openTestService(t, root)
		var failOnce atomic.Bool
		failOnce.Store(true)
		svc.testBeforeReload = func() error {
			if failOnce.Swap(false) {
				return errors.New("simulated reload failure")
			}
			return nil
		}

		if _, err := svc.Sync(context.Background()); err == nil {
			t.Fatal("expected Sync to return reload error")
		}
		if !svc.indexDirty.Load() {
			t.Fatal("expected indexDirty=true after reload failure")
		}

		// No disk changes: zero-upsert/zero-delete sync must still reload and clear indexDirty.
		res, err := svc.Sync(context.Background())
		if err != nil {
			t.Fatalf("recovery Sync failed: %v", err)
		}
		if res.Added != 0 || res.Updated != 0 || res.Deleted != 0 || res.Unchanged != 1 {
			t.Fatalf("unexpected recovery sync result: %+v", res)
		}
		if svc.indexDirty.Load() {
			t.Fatal("expected indexDirty=false after recovery sync")
		}

		searchRes, err := svc.Search(context.Background(), model.SearchRequest{Question: "pulsar"})
		if err != nil {
			t.Fatalf("Search after recovery failed: %v", err)
		}
		if len(searchRes.Hits) != 1 || searchRes.Hits[0].Path != "beta.md" {
			t.Fatalf("expected beta.md after recovery sync, got %+v", searchRes.Hits)
		}
		if searchRes.SyncCoverage.Pending.Stale || searchRes.SyncCoverage.LastSyncAt == "" {
			t.Fatalf("expected fresh SyncCoverage after recovery sync, got %+v", searchRes.SyncCoverage)
		}
	})
}

func TestSyncLogicalPathReverificationAndDeletionEligibility(t *testing.T) {
	t.Run("mid-flight symlink escape with identical content is not committed", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		payload := "# Shared\n\nIdentical payload content."
		insidePath := filepath.Join(root, "inside.md")
		outsidePath := filepath.Join(outside, "outside.md")
		linkPath := filepath.Join(root, "link.md")

		writeFile(t, insidePath, payload)
		writeFile(t, outsidePath, payload)
		if err := os.Symlink("inside.md", linkPath); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}

		svc, _ := openTestService(t, root)
		var hookCalls atomic.Int32
		svc.beforeCommitHook = func() {
			if hookCalls.Add(1) == 1 {
				_ = os.Remove(linkPath)
				_ = os.Symlink(outsidePath, linkPath)
			}
		}

		res, err := svc.Sync(context.Background())
		if err != nil {
			t.Fatalf("Sync failed: %v", err)
		}
		if res.Added != 1 {
			t.Fatalf("expected only inside.md (Added=1) committed, got %+v", res)
		}
		listRes, err := svc.List(context.Background(), "")
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if len(listRes.Items) != 1 || listRes.Items[0].Path != "inside.md" {
			t.Fatalf("expected only inside.md in index, got %+v", listRes.Items)
		}
	})

	t.Run("mid-flight symlink target swap with identical content triggers recheck", func(t *testing.T) {
		root := t.TempDir()
		payload := "# Shared\n\nIdentical target swap payload."
		writeFile(t, filepath.Join(root, "a.md"), payload)
		writeFile(t, filepath.Join(root, "b.md"), payload)
		linkPath := filepath.Join(root, "link.md")
		if err := os.Symlink("a.md", linkPath); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}

		svc, _ := openTestService(t, root)
		var hookCalls atomic.Int32
		svc.beforeCommitHook = func() {
			if hookCalls.Add(1) == 1 {
				_ = os.Remove(linkPath)
				_ = os.Symlink("b.md", linkPath)
			}
		}

		res, err := svc.Sync(context.Background())
		if err != nil {
			t.Fatalf("Sync failed: %v", err)
		}
		if hookCalls.Load() != 2 {
			t.Fatalf("expected 2 passes due to target swap recheck, got %d", hookCalls.Load())
		}
		if res.Added != 3 {
			t.Fatalf("expected Added=3 after recheck, got %+v", res)
		}
	})

	t.Run("note replaced by directory or escaping symlink gets deleted on sync", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "outside.md")
		writeFile(t, outsideFile, "# Outside\n\nSecret.")

		dirNote := filepath.Join(root, "replaced-dir.md")
		symNote := filepath.Join(root, "replaced-escape.md")
		writeFile(t, dirNote, "# Dir Note\n\nUnique dirnote-token.")
		writeFile(t, symNote, "# Sym Note\n\nUnique symnote-token.")

		svc, _ := openTestService(t, root)
		ctx := context.Background()
		if _, err := svc.Sync(ctx); err != nil {
			t.Fatalf("initial Sync: %v", err)
		}

		// Replace replaced-dir.md with a directory, and replaced-escape.md with an escaping symlink.
		if err := os.Remove(dirNote); err != nil {
			t.Fatalf("remove dirNote: %v", err)
		}
		if err := os.Mkdir(dirNote, 0o755); err != nil {
			t.Fatalf("mkdir dirNote: %v", err)
		}
		if err := os.Remove(symNote); err != nil {
			t.Fatalf("remove symNote: %v", err)
		}
		if err := os.Symlink(outsideFile, symNote); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}

		res, err := svc.Sync(ctx)
		if err != nil {
			t.Fatalf("Sync after replacements failed: %v", err)
		}
		if res.Deleted != 2 {
			t.Fatalf("expected Deleted=2, got %+v", res)
		}

		listRes, err := svc.List(ctx, "")
		if err != nil {
			t.Fatalf("List failed: %v", err)
		}
		if len(listRes.Items) != 0 {
			t.Fatalf("expected empty list after deletion, got %+v", listRes.Items)
		}

		for _, q := range []string{"dirnote-token", "symnote-token"} {
			sr, err := svc.Search(ctx, model.SearchRequest{Question: q})
			if err != nil {
				t.Fatalf("Search %q failed: %v", q, err)
			}
			if len(sr.Hits) != 0 {
				t.Fatalf("expected 0 hits for deleted doc token %q, got %+v", q, sr.Hits)
			}
		}
	})
}
