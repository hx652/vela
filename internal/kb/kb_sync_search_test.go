package kb_test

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

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
)

// --- M2 Sync & Persistence Tests ---

func TestSync_LifecycleAndPersistence(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "lifecycle.db")

	emb := newFakeEmbedder("embed-v1", 4)
	rer := newFakeReranker("rerank-v1")
	cfg := config.KBConfig{Name: "life", Path: root}

	k := openTestKB(t, cfg, dbPath, emb, rer, config.HostPathMapper{})

	// 1. Sync empty KB.
	res0, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("Sync empty KB: %v", err)
	}
	if res0.Added != 0 || res0.Updated != 0 || res0.Deleted != 0 {
		t.Fatalf("unexpected empty sync result: %+v", res0)
	}

	// 2. Add two mutually linked docs and sync.
	writeTestFile(t, root, "alpha.md", "# Alpha Guide\n\nAlpha links to [Beta](beta.md) right here.\n")
	writeTestFile(t, root, "beta.md", "# Beta Reference\n\nBeta links back to [Alpha](alpha.md) in context.\n")

	res1, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("Sync 2 docs: %v", err)
	}
	if res1.Added != 2 || res1.Updated != 0 || res1.Deleted != 0 || res1.EmbeddedVectors == 0 {
		t.Fatalf("unexpected sync result: %+v", res1)
	}

	// 3. List and Get (verify Links and Backlinks with ContextLine).
	listRes, err := k.List(ctx, kb.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if listRes.Total != 2 || len(listRes.Docs) != 2 {
		t.Fatalf("expected 2 listed docs, got %+v", listRes)
	}

	gotAlpha, err := k.Get(ctx, kb.GetRequest{Path: "alpha.md"})
	if err != nil {
		t.Fatalf("Get alpha.md: %v", err)
	}
	if gotAlpha.Stale {
		t.Fatalf("expected alpha.md Stale=false after Sync")
	}
	if len(gotAlpha.Links) != 1 || gotAlpha.Links[0].TargetPath != "beta.md" || !strings.Contains(gotAlpha.Links[0].ContextLine, "Alpha links to") {
		t.Fatalf("unexpected alpha.md Links: %+v", gotAlpha.Links)
	}
	if len(gotAlpha.Backlinks) != 1 || gotAlpha.Backlinks[0].SourcePath != "beta.md" || gotAlpha.Backlinks[0].SourceTitle != "Beta Reference" || !strings.Contains(gotAlpha.Backlinks[0].ContextLine, "Beta links back") {
		t.Fatalf("unexpected alpha.md Backlinks: %+v", gotAlpha.Backlinks)
	}

	// 4. Modify disk -> Status shows pending -> re-Sync.
	writeTestFile(t, root, "alpha.md", "# Alpha Guide\n\nUpdated alpha content linking to [Beta](beta.md).\n")
	st, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status after modify: %v", err)
	}
	if st.Pending.Total != 1 || len(st.Pending.Modified) != 1 || st.Pending.Modified[0] != "alpha.md" {
		t.Fatalf("expected alpha.md in Pending.Modified, got %+v", st.Pending)
	}

	res2, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("re-Sync: %v", err)
	}
	if res2.Updated != 1 || res2.Unchanged != 1 {
		t.Fatalf("expected Updated=1 Unchanged=1, got %+v", res2)
	}

	// 5. Close and reopen DB -> verify persistence across restart.
	if err := k.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	k2 := openTestKB(t, cfg, dbPath, emb, rer, config.HostPathMapper{})
	stAfter, err := k2.Status(ctx)
	if err != nil {
		t.Fatalf("Status after reopen: %v", err)
	}
	if stAfter.IndexedDocs != 2 || stAfter.Pending.Total != 0 || stAfter.LastSyncedAt == nil || stAfter.NeedsFullReembed {
		t.Fatalf("unexpected Status after reopen: %+v", stAfter)
	}

	gotAfter, err := k2.Get(ctx, kb.GetRequest{Path: "alpha.md"})
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if gotAfter.Stale || len(gotAfter.Backlinks) != 1 || gotAfter.Backlinks[0].SourcePath != "beta.md" {
		t.Fatalf("unexpected Get after reopen: %+v", gotAfter)
	}

	sr, err := k2.Search(ctx, retrieval.SearchRequest{Question: "Updated alpha content"})
	if err != nil {
		t.Fatalf("Search after reopen: %v", err)
	}
	if len(sr.Hits) == 0 || sr.Hits[0].Path != "alpha.md" {
		t.Fatalf("expected alpha.md hit after reopen, got %+v", sr.Hits)
	}
}

func TestSync_IncrementalVectorReuseAndTouchOnly(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "reuse.db")

	// Build a two-section document guaranteed to split into >= 2 body chunks.
	sec1 := "## Section One\n\n" + strings.Repeat("alpha architecture design detail ", 25) + "\n\n"
	sec2 := "## Section Two\n\n" + strings.Repeat("beta storage indexing pipeline ", 25) + "\n"
	multiContent := "# Multi Chunk Doc\n\n" + sec1 + sec2
	parsed := markdown.Parse("multi.md", []byte(multiContent))
	if len(parsed.BodyChunks) < 2 {
		t.Fatalf("test fixture bug: expected >= 2 body chunks, got %d", len(parsed.BodyChunks))
	}

	writeTestFile(t, root, "multi.md", multiContent)
	otherPath := writeTestFile(t, root, "other.md", "# Other\n\nShort document.\n")

	emb := newFakeEmbedder("embed-v1", 4)
	k := openTestKB(t, config.KBConfig{Name: "reuse", Path: root}, dbPath, emb, newDisabledReranker(), config.HostPathMapper{})

	// Initial sync embeds all chunks.
	res1, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	if res1.EmbeddedVectors < 3 || res1.ReusedVectors != 0 {
		t.Fatalf("unexpected initial sync counts: %+v", res1)
	}

	// 1. Unchanged sync -> 0 embed calls.
	emb.resetCounts()
	res2, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("unchanged Sync: %v", err)
	}
	if emb.batchCalls.Load() != 0 || emb.embeddedTexts.Load() != 0 || res2.EmbeddedVectors != 0 || res2.Unchanged != 2 {
		t.Fatalf("expected 0 embed calls on unchanged sync, got calls=%d texts=%d res=%+v",
			emb.batchCalls.Load(), emb.embeddedTexts.Load(), res2)
	}

	// 2. Touch-only (advance mtime without changing content) -> 0 embed calls and Pending clears.
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(otherPath, future, future); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	stPending, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status after touch: %v", err)
	}
	if stPending.Pending.Total != 1 || len(stPending.Pending.Modified) != 1 || stPending.Pending.Modified[0] != "other.md" {
		t.Fatalf("expected other.md in Pending.Modified after touch, got %+v", stPending.Pending)
	}

	emb.resetCounts()
	res3, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("touch-only Sync: %v", err)
	}
	if emb.batchCalls.Load() != 0 || emb.embeddedTexts.Load() != 0 || res3.EmbeddedVectors != 0 || res3.Touched != 1 {
		t.Fatalf("expected 0 embed calls and Touched=1 on touch-only sync, got calls=%d texts=%d res=%+v",
			emb.batchCalls.Load(), emb.embeddedTexts.Load(), res3)
	}
	stCleared, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status after touch-only sync: %v", err)
	}
	if stCleared.Pending.Total != 0 {
		t.Fatalf("expected Pending.Total=0 after touch-only mtime writeback, got %+v", stCleared.Pending)
	}

	// 3. Small edit in Section Two only -> Section One vector reused, only Section Two re-embedded.
	sec2Edited := "## Section Two\n\n" + strings.Repeat("gamma revised storage pipeline ", 25) + "\n"
	writeTestFile(t, root, "multi.md", "# Multi Chunk Doc\n\n"+sec1+sec2Edited)

	emb.resetCounts()
	res4, err := k.Sync(ctx, kb.SyncOptions{})
	if err != nil {
		t.Fatalf("small-edit Sync: %v", err)
	}
	if res4.Updated != 1 || res4.Unchanged != 1 {
		t.Fatalf("expected Updated=1 Unchanged=1, got %+v", res4)
	}
	if res4.ReusedVectors < 1 {
		t.Fatalf("expected ReusedVectors >= 1 for unchanged section, got %+v", res4)
	}
	if res4.EmbeddedVectors != 1 || emb.embeddedTexts.Load() != 1 {
		t.Fatalf("expected exactly 1 newly embedded chunk, got res.EmbeddedVectors=%d emb.embeddedTexts=%d",
			res4.EmbeddedVectors, emb.embeddedTexts.Load())
	}
}

func TestSync_FullReembedAtomicity(t *testing.T) {
	ctx := context.Background()

	t.Run("embedder_failure_preserves_prior_vector_space", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "atomic-err.db")
		writeTestFile(t, root, "doc1.md", "# Doc One\n\nOriginal searchable content one.\n")
		writeTestFile(t, root, "doc2.md", "# Doc Two\n\nOriginal searchable content two.\n")

		embV1 := newFakeEmbedder("embed-v1", 4)
		k1 := openTestKB(t, config.KBConfig{Name: "atom", Path: root}, dbPath, embV1, newDisabledReranker(), config.HostPathMapper{})
		if _, err := k1.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("initial Sync v1: %v", err)
		}
		if err := k1.Close(); err != nil {
			t.Fatalf("Close v1: %v", err)
		}

		// Reopen with a new fingerprint embedder that fails during EmbedBatch.
		embV2 := newFakeEmbedder("embed-v2", 8)
		embV2.batchErr = infer.ErrUnavailable
		k2 := openTestKB(t, config.KBConfig{Name: "atom", Path: root}, dbPath, embV2, newDisabledReranker(), config.HostPathMapper{})

		_, err := k2.Sync(ctx, kb.SyncOptions{})
		if err == nil {
			t.Fatalf("expected fullReembed Sync to fail when embedder fails")
		}
		if !errors.Is(err, kb.ErrSyncIncomplete) && !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("expected ErrSyncIncomplete or ErrUnavailable, got: %v", err)
		}
		if err := k2.Close(); err != nil {
			t.Fatalf("Close v2: %v", err)
		}

		// Reopen with v1 embedder: prior vector space must remain intact and searchable!
		k3 := openTestKB(t, config.KBConfig{Name: "atom", Path: root}, dbPath, embV1, newDisabledReranker(), config.HostPathMapper{})
		st, err := k3.Status(ctx)
		if err != nil {
			t.Fatalf("Status v1 after failed v2 reembed: %v", err)
		}
		if st.NeedsFullReembed {
			t.Fatalf("expected NeedsFullReembed=false for v1 after failed v2 reembed")
		}
		sr, err := k3.Search(ctx, retrieval.SearchRequest{Question: "Original searchable content one"})
		if err != nil {
			t.Fatalf("Search v1 after failed v2 reembed: %v", err)
		}
		if len(sr.Hits) == 0 || sr.Hits[0].Path != "doc1.md" {
			t.Fatalf("expected intact v1 search results, got %+v", sr.Hits)
		}
	})

	t.Run("mid_reembed_file_change_never_corrupts_vector_space", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "atomic-change.db")
		writeTestFile(t, root, "doc1.md", "# Doc One\n\nAlpha content v1.\n")

		embV1 := newFakeEmbedder("embed-v1", 4)
		k1 := openTestKB(t, config.KBConfig{Name: "atom2", Path: root}, dbPath, embV1, newDisabledReranker(), config.HostPathMapper{})
		if _, err := k1.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("initial Sync v1: %v", err)
		}
		if err := k1.Close(); err != nil {
			t.Fatalf("Close v1: %v", err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		embV2 := newFakeEmbedder("embed-v2", 8)
		embV2.onEmbedBatch = func(ctx context.Context, texts []string) ([][]float32, error) {
			once.Do(func() {
				close(entered)
				<-release
			})
			out := make([][]float32, len(texts))
			for i, txt := range texts {
				out[i] = deterministicUnitVec(txt, 8)
			}
			return out, nil
		}

		k2 := openTestKB(t, config.KBConfig{Name: "atom2", Path: root}, dbPath, embV2, newDisabledReranker(), config.HostPathMapper{})
		errCh := make(chan error, 1)
		go func() {
			_, err := k2.Sync(ctx, kb.SyncOptions{})
			errCh <- err
		}()

		<-entered
		// Mutate doc1.md while fullReembed is in flight.
		writeTestFile(t, root, "doc1.md", "# Doc One\n\nBeta mutated mid-reembed.\n")
		close(release)

		syncErr := <-errCh
		if syncErr != nil {
			// Aborted cleanly: prior v1 vector space must remain intact and searchable.
			if !errors.Is(syncErr, kb.ErrSyncIncomplete) {
				t.Fatalf("expected ErrSyncIncomplete on aborted mid-reembed change, got: %v", syncErr)
			}
			if err := k2.Close(); err != nil {
				t.Fatalf("Close k2: %v", err)
			}
			k3 := openTestKB(t, config.KBConfig{Name: "atom2", Path: root}, dbPath, embV1, newDisabledReranker(), config.HostPathMapper{})
			sr, err := k3.Search(ctx, retrieval.SearchRequest{Question: "Alpha content v1"})
			if err != nil {
				t.Fatalf("Search v1 after aborted mid-reembed: %v", err)
			}
			if len(sr.Hits) == 0 {
				t.Fatalf("expected intact v1 hits after aborted mid-reembed")
			}
		} else {
			// Committed consistent v2 snapshot: v2 search must succeed cleanly and Status must flag the new edit.
			sr, err := k2.Search(ctx, retrieval.SearchRequest{Question: "Alpha content v1"})
			if err != nil {
				t.Fatalf("Search v2 after committed reembed: %v", err)
			}
			if len(sr.Hits) == 0 {
				t.Fatalf("expected consistent v2 hits")
			}
			st, err := k2.Status(ctx)
			if err != nil {
				t.Fatalf("Status after committed reembed: %v", err)
			}
			if st.NeedsFullReembed {
				t.Fatalf("expected NeedsFullReembed=false after committed v2 reembed")
			}
		}
	})
}

func TestSync_SingleWriterNoPiggyback(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "single-writer.db")

	writeTestFile(t, root, "a.md", "# Doc A\n\nInitial file A.\n")

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var firstBatch atomic.Bool
	var activeBatches atomic.Int32
	var maxActiveBatches atomic.Int32

	emb := newFakeEmbedder("embed-v1", 4)
	emb.onEmbedBatch = func(ctx context.Context, texts []string) ([][]float32, error) {
		cur := activeBatches.Add(1)
		for {
			prev := maxActiveBatches.Load()
			if cur <= prev || maxActiveBatches.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer activeBatches.Add(-1)

		if firstBatch.CompareAndSwap(false, true) {
			close(enteredA)
			<-releaseA
		}
		out := make([][]float32, len(texts))
		for i, txt := range texts {
			out[i] = deterministicUnitVec(txt, 4)
		}
		return out, nil
	}

	k := openTestKB(t, config.KBConfig{Name: "sw", Path: root}, dbPath, emb, newDisabledReranker(), config.HostPathMapper{})

	type syncOutcome struct {
		res kb.SyncResult
		err error
	}
	resA := make(chan syncOutcome, 1)
	resB := make(chan syncOutcome, 1)

	// Start Sync A and wait deterministically until it is inside EmbedBatch.
	go func() {
		r, err := k.Sync(ctx, kb.SyncOptions{})
		resA <- syncOutcome{r, err}
	}()
	<-enteredA

	// While Sync A is blocked in EmbedBatch, add b.md on disk and start Sync B.
	writeTestFile(t, root, "b.md", "# Doc B\n\nAdded while Sync A was in flight.\n")
	go func() {
		r, err := k.Sync(ctx, kb.SyncOptions{})
		resB <- syncOutcome{r, err}
	}()

	// Unblock Sync A. Sync B must serialize behind A and perform a fresh scan picking up b.md.
	close(releaseA)

	outA := <-resA
	outB := <-resB
	if outA.err != nil {
		t.Fatalf("Sync A failed: %v", outA.err)
	}
	if outB.err != nil {
		t.Fatalf("Sync B failed: %v", outB.err)
	}
	if maxActiveBatches.Load() != 1 {
		t.Fatalf("expected single-writer serialization (maxActiveBatches=1), got %d", maxActiveBatches.Load())
	}
	if outA.res.Added != 1 {
		t.Fatalf("expected Sync A to add only a.md (Added=1), got %+v", outA.res)
	}
	if outB.res.Added != 1 {
		t.Fatalf("expected Sync B not to piggyback and to add b.md (Added=1), got %+v", outB.res)
	}

	gotB, err := k.Get(ctx, kb.GetRequest{Path: "b.md"})
	if err != nil {
		t.Fatalf("Get b.md: %v", err)
	}
	if gotB.Stale {
		t.Fatalf("expected b.md Stale=false after Sync B")
	}
}

func TestSearch_ReadinessMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("never_synced_returns_ErrNotSynced", func(t *testing.T) {
		root := canonicalTempDir(t)
		writeTestFile(t, root, "doc.md", "# Doc\nHello.\n")
		emb := newFakeEmbedder("embed-v1", 4)
		rer := newFakeReranker("rerank-v1")
		k := openTestKB(t, config.KBConfig{Name: "m1", Path: root}, filepath.Join(canonicalTempDir(t), "m1.db"), emb, rer, config.HostPathMapper{})

		_, err := k.Search(ctx, retrieval.SearchRequest{Question: "hello"})
		if !errors.Is(err, kb.ErrNotSynced) {
			t.Fatalf("expected ErrNotSynced, got: %v", err)
		}
		if emb.queryCalls.Load() != 0 || rer.rerankCalls.Load() != 0 {
			t.Fatalf("expected 0 inference calls when not synced")
		}
	})

	t.Run("synced_zero_chunks_returns_empty_without_inference", func(t *testing.T) {
		root := canonicalTempDir(t)
		emb := newFakeEmbedder("embed-v1", 4)
		rer := newFakeReranker("rerank-v1")
		k := openTestKB(t, config.KBConfig{Name: "m2", Path: root}, filepath.Join(canonicalTempDir(t), "m2.db"), emb, rer, config.HostPathMapper{})

		if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync empty: %v", err)
		}
		res, err := k.Search(ctx, retrieval.SearchRequest{Question: "anything"})
		if err != nil {
			t.Fatalf("Search on 0 chunks: %v", err)
		}
		if res.Hits == nil || len(res.Hits) != 0 || res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("unexpected empty SearchResult: %+v", res)
		}
		if emb.queryCalls.Load() != 0 || rer.rerankCalls.Load() != 0 {
			t.Fatalf("expected 0 inference calls on 0 chunks, got query=%d rerank=%d",
				emb.queryCalls.Load(), rer.rerankCalls.Load())
		}
	})

	t.Run("enabled_embedder_missing_or_mismatched_fingerprint_returns_ErrNeedsFullReembed", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "m3.db")
		writeTestFile(t, root, "doc.md", "# Doc\nSearchable body text.\n")

		// Sync with disabled embedder (no stored vectors).
		k1 := openTestKB(t, config.KBConfig{Name: "m3", Path: root}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})
		if _, err := k1.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync disabled: %v", err)
		}
		if err := k1.Close(); err != nil {
			t.Fatalf("Close k1: %v", err)
		}

		// Reopen with enabled embedder -> missing vectors -> ErrNeedsFullReembed.
		embV1 := newFakeEmbedder("embed-v1", 4)
		k2 := openTestKB(t, config.KBConfig{Name: "m3", Path: root}, dbPath, embV1, newDisabledReranker(), config.HostPathMapper{})
		if _, err := k2.Search(ctx, retrieval.SearchRequest{Question: "Searchable"}); !errors.Is(err, kb.ErrNeedsFullReembed) {
			t.Fatalf("expected ErrNeedsFullReembed for missing vectors, got: %v", err)
		}
		// Sync with v1, close, reopen with v2 -> mismatched fingerprint -> ErrNeedsFullReembed.
		if _, err := k2.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync v1: %v", err)
		}
		if err := k2.Close(); err != nil {
			t.Fatalf("Close k2: %v", err)
		}

		embV2 := newFakeEmbedder("embed-v2", 4)
		k3 := openTestKB(t, config.KBConfig{Name: "m3", Path: root}, dbPath, embV2, newDisabledReranker(), config.HostPathMapper{})
		if _, err := k3.Search(ctx, retrieval.SearchRequest{Question: "Searchable"}); !errors.Is(err, kb.ErrNeedsFullReembed) {
			t.Fatalf("expected ErrNeedsFullReembed for fingerprint mismatch, got: %v", err)
		}
	})

	t.Run("enabled_inference_error_fails_fast", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "m4.db")
		writeTestFile(t, root, "doc.md", "# Doc\nSearchable body text.\n")

		emb := newFakeEmbedder("embed-v1", 4)
		rer := newFakeReranker("rerank-v1")
		k := openTestKB(t, config.KBConfig{Name: "m4", Path: root}, dbPath, emb, rer, config.HostPathMapper{})
		if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync: %v", err)
		}

		// EmbedQuery error propagates fail-fast.
		emb.mu.Lock()
		emb.queryErr = infer.ErrUnavailable
		emb.mu.Unlock()
		if _, err := k.Search(ctx, retrieval.SearchRequest{Question: "Searchable"}); !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("expected infer.ErrUnavailable from EmbedQuery, got: %v", err)
		}
		emb.mu.Lock()
		emb.queryErr = nil
		emb.mu.Unlock()

		// Rerank error propagates fail-fast.
		rer.mu.Lock()
		rer.rerankErr = infer.ErrUnavailable
		rer.mu.Unlock()
		if _, err := k.Search(ctx, retrieval.SearchRequest{Question: "Searchable"}); !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("expected infer.ErrUnavailable from Rerank, got: %v", err)
		}
	})
}

// --- M4 Lazy-Load / Publish Concurrency Matrix (channel-gated, -race safe) ---

func TestConcurrency_HotSearchBlockedInRerankerDuringSyncCommit(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "m4-hot.db")

	v1Doc := "# Version One Title\n\nline3 alpha_v1_marker details.\n"
	writeTestFile(t, root, "doc.md", v1Doc)

	emb := newFakeEmbedder("embed-v1", 4)
	rer := newFakeReranker("rerank-v1")

	rerankEntered := make(chan struct{})
	releaseRerank := make(chan struct{})
	var blockOnce atomic.Bool

	rer.onRerank = func(ctx context.Context, query string, docs []string) ([]infer.RerankScore, error) {
		if blockOnce.CompareAndSwap(false, true) {
			close(rerankEntered)
			select {
			case <-releaseRerank:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		out := make([]infer.RerankScore, len(docs))
		for i := range docs {
			out[i] = infer.RerankScore{Index: i, RawScore: 2.0 - 0.1*float64(i)}
		}
		return out, nil
	}

	k := openTestKB(t, config.KBConfig{Name: "m4hot", Path: root}, dbPath, emb, rer, config.HostPathMapper{})
	if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync v1: %v", err)
	}

	// Start Search v1 and wait until it is blocked inside fakeReranker on the v1 SearchData snapshot.
	type searchOutcome struct {
		res retrieval.SearchResult
		err error
	}
	v1Ch := make(chan searchOutcome, 1)
	go func() {
		res, err := k.Search(ctx, retrieval.SearchRequest{Question: "alpha_v1_marker"})
		v1Ch <- searchOutcome{res, err}
	}()
	<-rerankEntered

	// While Search v1 is in flight, update doc.md to v2 with a different title, content, and line positions, and Sync v2.
	v2Doc := strings.Join([]string{
		"# Version Two Title",
		"",
		"padding line 3",
		"padding line 4",
		"padding line 5",
		"## New Heading",
		"",
		"beta_v2_marker details on line 8.",
	}, "\n") + "\n"
	writeTestFile(t, root, "doc.md", v2Doc)

	if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync v2 while Search v1 blocked: %v", err)
	}

	// New Search must immediately see v2 (without waiting for Search v1 to finish).
	v2Res, err := k.Search(ctx, retrieval.SearchRequest{Question: "beta_v2_marker"})
	if err != nil {
		t.Fatalf("Search v2: %v", err)
	}
	if len(v2Res.Hits) != 1 {
		t.Fatalf("expected 1 hit for v2, got %+v", v2Res.Hits)
	}
	if v2Res.Hits[0].Title != "Version Two Title" || !strings.Contains(v2Res.Hits[0].Snippet, "beta_v2_marker") {
		t.Fatalf("expected v2 title & snippet, got %+v", v2Res.Hits[0])
	}

	// Release Search v1 and verify zero cross-version tearing: v1 title, v1 snippet, v1 lines!
	close(releaseRerank)
	v1Out := <-v1Ch
	if v1Out.err != nil {
		t.Fatalf("Search v1 failed: %v", v1Out.err)
	}
	if len(v1Out.res.Hits) != 1 {
		t.Fatalf("expected 1 hit for v1, got %+v", v1Out.res.Hits)
	}
	h1 := v1Out.res.Hits[0]
	if h1.Title != "Version One Title" {
		t.Fatalf("cross-version tearing: Search v1 got Title=%q, want %q", h1.Title, "Version One Title")
	}
	if !strings.Contains(h1.Snippet, "alpha_v1_marker") || strings.Contains(h1.Snippet, "beta_v2_marker") {
		t.Fatalf("cross-version tearing: Search v1 got Snippet=%q", h1.Snippet)
	}
	if h1.Anchor.EndLine > 3 {
		t.Fatalf("cross-version tearing: Search v1 got Anchor=%+v (expected lines within v1 3-line doc)", h1.Anchor)
	}
}

func TestConcurrency_ColdLoadOverlappingSyncNeverRegresses(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "m4-cold.db")

	writeTestFile(t, root, "doc.md", "# Version One\n\nonly_in_v1_token\n")
	emb := newFakeEmbedder("embed-v1", 4)
	k1 := openTestKB(t, config.KBConfig{Name: "m4cold", Path: root}, dbPath, emb, newDisabledReranker(), config.HostPathMapper{})
	if _, err := k1.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync v1: %v", err)
	}
	if err := k1.Close(); err != nil {
		t.Fatalf("Close k1: %v", err)
	}

	// Reopen cold (SearchData not loaded) and update disk to v2.
	writeTestFile(t, root, "doc.md", "# Version Two\n\nonly_in_v2_token\n")

	enteredEmbed := make(chan struct{})
	releaseEmbed := make(chan struct{})
	var embedOnce atomic.Bool
	emb2 := newFakeEmbedder("embed-v1", 4)
	emb2.onEmbedBatch = func(ctx context.Context, texts []string) ([][]float32, error) {
		if embedOnce.CompareAndSwap(false, true) {
			close(enteredEmbed)
			<-releaseEmbed
		}
		out := make([][]float32, len(texts))
		for i, txt := range texts {
			out[i] = deterministicUnitVec(txt, 4)
		}
		return out, nil
	}

	k2 := openTestKB(t, config.KBConfig{Name: "m4cold", Path: root}, dbPath, emb2, newDisabledReranker(), config.HostPathMapper{})

	syncDone := make(chan error, 1)
	go func() {
		_, err := k2.Sync(ctx, kb.SyncOptions{})
		syncDone <- err
	}()
	<-enteredEmbed

	// Launch concurrent cold-load Searches right as Sync proceeds to commit.
	var wg sync.WaitGroup
	const readers = 6
	readerErrs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := k2.Search(ctx, retrieval.SearchRequest{Question: "only_in_v2_token"})
			if err != nil {
				readerErrs <- err
			}
		}()
	}

	close(releaseEmbed)
	if err := <-syncDone; err != nil {
		t.Fatalf("Sync v2: %v", err)
	}
	wg.Wait()
	close(readerErrs)
	for err := range readerErrs {
		t.Fatalf("concurrent cold Search failed: %v", err)
	}

	// Post-commit Search MUST see v2 (never regressed to v1 by the overlapping cold load!).
	postRes, err := k2.Search(ctx, retrieval.SearchRequest{Question: "only_in_v2_token"})
	if err != nil {
		t.Fatalf("post-commit Search: %v", err)
	}
	if len(postRes.Hits) != 1 || postRes.Hits[0].Title != "Version Two" || !strings.Contains(postRes.Hits[0].Snippet, "only_in_v2_token") {
		t.Fatalf("cold load regressed cache to v1; post-commit Search got: %+v", postRes.Hits)
	}
}

func TestConcurrency_PostCommitRefreshAndCloseWaitCleanly(t *testing.T) {
	ctx := context.Background()

	t.Run("post_commit_refresh_survives_caller_cancel", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "m4-cancel.db")

		writeTestFile(t, root, "doc.md", "# V1\n\nv1_content_marker\n")
		emb := newFakeEmbedder("embed-v1", 4)
		k := openTestKB(t, config.KBConfig{Name: "m4cancel", Path: root}, dbPath, emb, newDisabledReranker(), config.HostPathMapper{})

		if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync v1: %v", err)
		}
		// Warm SearchData cache.
		if _, err := k.Search(ctx, retrieval.SearchRequest{Question: "v1_content_marker"}); err != nil {
			t.Fatalf("warm Search v1: %v", err)
		}

		// Update to v2 and race a caller ctx cancel right as EmbedBatch returns
		// (exercising commit/post-commit refresh resilience under -race).
		writeTestFile(t, root, "doc.md", "# V2\n\nv2_content_marker\n")
		syncCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		emb.mu.Lock()
		emb.onEmbedBatch = func(ctx context.Context, texts []string) ([][]float32, error) {
			out := make([][]float32, len(texts))
			for i, txt := range texts {
				out[i] = deterministicUnitVec(txt, 4)
			}
			go cancel()
			return out, nil
		}
		emb.mu.Unlock()

		_, err := k.Sync(syncCtx, kb.SyncOptions{})
		emb.mu.Lock()
		emb.onEmbedBatch = nil
		emb.mu.Unlock()

		if err != nil && !errors.Is(err, kb.ErrRefreshAfterCommit) {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected Sync v2 error: %v", err)
			}
			// Cancelled before commit: a fresh Sync must commit and refresh cleanly.
			if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
				t.Fatalf("retry Sync v2: %v", err)
			}
		}

		// Whenever commit landed, warm SearchData must reflect v2 (never stale v1).
		res, err := k.Search(ctx, retrieval.SearchRequest{Question: "v2_content_marker"})
		if err != nil {
			t.Fatalf("Search v2: %v", err)
		}
		if len(res.Hits) != 1 || res.Hits[0].Title != "V2" || !strings.Contains(res.Hits[0].Snippet, "v2_content_marker") {
			t.Fatalf("expected refreshed v2 SearchData, got %+v", res.Hits)
		}
	})

	t.Run("close_waits_for_active_search_and_cancels_inflight_sync", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "m4-close.db")
		writeTestFile(t, root, "doc.md", "# Doc\n\ninitial_token\n")

		emb := newFakeEmbedder("embed-v1", 4)
		rer := newFakeReranker("rerank-v1")
		k := openTestKB(t, config.KBConfig{Name: "m4close", Path: root}, dbPath, emb, rer, config.HostPathMapper{})
		if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
			t.Fatalf("initial Sync: %v", err)
		}

		// Block both a Search (in reranker) and a Sync (in embedder), then call Close().
		rerankEntered := make(chan struct{})
		releaseRerank := make(chan struct{})
		rer.mu.Lock()
		rer.onRerank = func(ctx context.Context, query string, docs []string) ([]infer.RerankScore, error) {
			close(rerankEntered)
			select {
			case <-releaseRerank:
				out := make([]infer.RerankScore, len(docs))
				for i := range docs {
					out[i] = infer.RerankScore{Index: i, RawScore: 1.5}
				}
				return out, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		rer.mu.Unlock()

		embedEntered := make(chan struct{})
		emb.mu.Lock()
		emb.onEmbedBatch = func(ctx context.Context, texts []string) ([][]float32, error) {
			close(embedEntered)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		emb.mu.Unlock()

		writeTestFile(t, root, "doc.md", "# Doc\n\nupdated_token_for_sync\n")

		searchDone := make(chan error, 1)
		go func() {
			_, err := k.Search(ctx, retrieval.SearchRequest{Question: "initial_token"})
			searchDone <- err
		}()
		<-rerankEntered

		syncDone := make(chan error, 1)
		go func() {
			_, err := k.Sync(ctx, kb.SyncOptions{})
			syncDone <- err
		}()
		<-embedEntered

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- k.Close()
		}()

		// Release the blocked Search; Sync should be cancelled by Close().
		close(releaseRerank)

		if err := <-syncDone; err == nil {
			t.Fatalf("expected in-flight Sync to return error when cancelled by Close")
		}
		_ = <-searchDone // May succeed or return context/closed error; must not race or panic.
		if err := <-closeDone; err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	})
}
