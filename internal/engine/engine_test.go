package engine_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/engine"
	"github.com/hx652/vela/internal/inference"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

// Compile-time checks that internal/inference clients satisfy engine consumer interfaces.
var (
	_ engine.Embedder = (*inference.EmbedClient)(nil)
	_ engine.Reranker = (*inference.RerankClient)(nil)
)

type fakeEmbedder struct {
	fp        string
	modelName string

	embedQueryFn  func(ctx context.Context, query string) ([]float32, error)
	embedDocsFn   func(ctx context.Context, texts []string) ([][]float32, error)
	healthCheckFn func(ctx context.Context) model.HealthState

	docCalls atomic.Int32
}

func (f *fakeEmbedder) Fingerprint() string { return f.fp }
func (f *fakeEmbedder) ModelName() string {
	if f.modelName == "" {
		return "fake-embed"
	}
	return f.modelName
}
func (f *fakeEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	if f.embedQueryFn != nil {
		return f.embedQueryFn(ctx, query)
	}
	return []float32{1, 0, 0}, nil
}
func (f *fakeEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	f.docCalls.Add(1)
	if f.embedDocsFn != nil {
		return f.embedDocsFn(ctx, texts)
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{1, 0, 0}
	}
	return out, nil
}
func (f *fakeEmbedder) HealthCheck(ctx context.Context) model.HealthState {
	if f.healthCheckFn != nil {
		return f.healthCheckFn(ctx)
	}
	return model.HealthState{Enabled: true, Healthy: true}
}

type fakeReranker struct {
	modelName     string
	rerankFn      func(ctx context.Context, query string, docs []string) ([]float64, error)
	healthCheckFn func(ctx context.Context) model.HealthState

	calls atomic.Int32
}

func (f *fakeReranker) ModelName() string {
	if f.modelName == "" {
		return "fake-rerank"
	}
	return f.modelName
}
func (f *fakeReranker) Rerank(ctx context.Context, query string, docs []string) ([]float64, error) {
	f.calls.Add(1)
	if f.rerankFn != nil {
		return f.rerankFn(ctx, query, docs)
	}
	scores := make([]float64, len(docs))
	for i := range docs {
		scores[i] = 0.8
	}
	return scores, nil
}
func (f *fakeReranker) HealthCheck(ctx context.Context) model.HealthState {
	if f.healthCheckFn != nil {
		return f.healthCheckFn(ctx)
	}
	return model.HealthState{Enabled: true, Healthy: true}
}

func writeMD(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "vela.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStartupLoadAndAutoSync(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "existing.md", "# Existing Note\n\nThis note was synced before restart.\n")

	st := openTestStore(t)
	eng1, err := engine.New(ctx, engine.Config{RootDir: root, Store: st})
	if err != nil {
		t.Fatalf("engine.New 1: %v", err)
	}
	if _, err := eng1.Sync(ctx); err != nil {
		t.Fatalf("eng1.Sync: %v", err)
	}
	_ = eng1.Close()

	// Add a new file on disk while server is down.
	writeMD(t, root, "new_after_restart.md", "# Fresh Note\n\nAdded before restart.\n")

	// Restart with StartAutoSync: existing.md must be readable immediately, and
	// new_after_restart.md must appear once background sync finishes.
	eng2, err := engine.New(ctx, engine.Config{
		RootDir:       root,
		Store:         st,
		StartAutoSync: true,
	})
	if err != nil {
		t.Fatalf("engine.New 2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	listNow, err := eng2.List(ctx, model.ListRequest{Path: "existing.md"})
	if err != nil {
		t.Fatalf("List existing: %v", err)
	}
	if listNow.Count != 1 {
		t.Fatalf("expected existing.md immediately on startup, got count=%d", listNow.Count)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		res, err := eng2.List(ctx, model.ListRequest{})
		if err != nil {
			t.Fatalf("List all: %v", err)
		}
		if res.Count == 2 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("background StartAutoSync did not index new_after_restart.md in time")
}

func TestSyncCoalescingLinearizability(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "a.md", "# Doc A\n\nInitial content.\n")

	pass1Entered := make(chan struct{})
	pass1Release := make(chan struct{})
	var passCount atomic.Int32

	emb := &fakeEmbedder{
		fp: "fp-linear",
		embedDocsFn: func(ctx context.Context, texts []string) ([][]float32, error) {
			n := passCount.Add(1)
			if n == 1 {
				close(pass1Entered)
				<-pass1Release
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0}
			}
			return out, nil
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: emb})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Start pass 1.
	pass1Done := make(chan error, 1)
	go func() {
		_, err := eng.Sync(ctx)
		pass1Done <- err
	}()

	<-pass1Entered

	// While pass 1 is already past disk scan (blocked inside EmbedDocuments),
	// write a new file and launch two concurrent Sync callers B and C.
	writeMD(t, root, "mid_flight.md", "# Mid Flight\n\nCreated during pass 1.\n")

	type syncOutcome struct {
		res model.SyncResult
		err error
	}
	callerB := make(chan syncOutcome, 1)
	callerC := make(chan syncOutcome, 1)

	go func() {
		res, err := eng.Sync(ctx)
		callerB <- syncOutcome{res, err}
	}()
	go func() {
		res, err := eng.Sync(ctx)
		callerC <- syncOutcome{res, err}
	}()

	// Give B and C a moment to enqueue into pending pass N+1.
	time.Sleep(40 * time.Millisecond)

	// Verify neither B nor C returned early.
	select {
	case <-callerB:
		t.Fatal("callerB returned before pass 1 finished")
	case <-callerC:
		t.Fatal("callerC returned before pass 1 finished")
	default:
	}

	// Release pass 1.
	close(pass1Release)

	if err := <-pass1Done; err != nil {
		t.Fatalf("pass 1 failed: %v", err)
	}
	outB := <-callerB
	outC := <-callerC
	if outB.err != nil || outC.err != nil {
		t.Fatalf("coalesced callers failed: B=%v C=%v", outB.err, outC.err)
	}

	// Both callers B and C must have shared pass 2 (total 2 embedding passes, not 3).
	if got := passCount.Load(); got != 2 {
		t.Fatalf("expected 2 total embed passes (coalesced), got %d", got)
	}

	// Strict linearizability: mid_flight.md MUST be indexed when B and C return.
	got, err := eng.Get(ctx, model.GetRequest{Path: "mid_flight.md"})
	if err != nil {
		t.Fatalf("Get mid_flight.md: %v", err)
	}
	if got.NotIndexed || got.ModifiedSinceSync {
		t.Fatalf("expected mid_flight.md to be freshly indexed, got NotIndexed=%v ModifiedSinceSync=%v", got.NotIndexed, got.ModifiedSinceSync)
	}
}

func TestSyncOptimisticConcurrencySkipsStaleMidFlightEdit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	docPath := writeMD(t, root, "race.md", "# Version 1\n\nOriginal body.\n")

	var mutated atomic.Bool
	emb := &fakeEmbedder{
		fp: "fp-opt",
		embedDocsFn: func(ctx context.Context, texts []string) ([][]float32, error) {
			if mutated.CompareAndSwap(false, true) {
				// Modify the file on disk after parse & during embedding.
				if err := os.WriteFile(docPath, []byte("# Version 2\n\nUpdated mid-flight.\n"), 0o644); err != nil {
					return nil, err
				}
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0}
			}
			return out, nil
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: emb})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	res, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if res.Added != 0 {
		t.Fatalf("expected stale mid-flight file to be skipped (Added=0), got Added=%d", res.Added)
	}

	// Subsequent sync picks up Version 2 cleanly.
	res2, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if res2.Added != 1 {
		t.Fatalf("expected Sync 2 to add Version 2, got Added=%d", res2.Added)
	}
	got, err := eng.Get(ctx, model.GetRequest{Path: "race.md"})
	if err != nil {
		t.Fatalf("Get race.md: %v", err)
	}
	if got.Title != "Version 2" || got.ModifiedSinceSync || got.NotIndexed {
		t.Fatalf("unexpected Get after Sync 2: %+v", got)
	}
}

func TestVectorCacheReuseAndFullReembedOnFingerprintChange(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	docPath := writeMD(t, root, "multi.md", `# Guide

## Section Alpha

Alpha content stays completely unchanged across edits.

## Section Beta

Beta original text.
`)

	st := openTestStore(t)
	embV1 := &fakeEmbedder{fp: "fp-v1", modelName: "embed-v1"}
	eng1, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: embV1})
	if err != nil {
		t.Fatalf("engine.New v1: %v", err)
	}

	res1, err := eng1.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if !res1.FullReembed {
		t.Fatalf("expected initial sync with new fingerprint to set FullReembed=true")
	}
	if res1.ChunksEmbedded == 0 || res1.ChunksReused != 0 {
		t.Fatalf("expected all chunks embedded on initial sync, got embedded=%d reused=%d", res1.ChunksEmbedded, res1.ChunksReused)
	}

	// Modify only Section Beta; Section Alpha and summary chunks must reuse cache.
	if err := os.WriteFile(docPath, []byte(`# Guide

## Section Alpha

Alpha content stays completely unchanged across edits.

## Section Beta

Beta has been updated with brand new details.
`), 0o644); err != nil {
		t.Fatalf("rewrite multi.md: %v", err)
	}

	res2, err := eng1.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if res2.FullReembed {
		t.Fatalf("expected incremental sync with same fingerprint to have FullReembed=false")
	}
	if res2.ChunksReused == 0 {
		t.Fatalf("expected unchanged chunks to be reused from vector cache, got ChunksReused=0")
	}
	if res2.ChunksEmbedded == 0 || res2.ChunksEmbedded >= res2.ChunksTotal {
		t.Fatalf("expected partial embedding on edit, got embedded=%d total=%d", res2.ChunksEmbedded, res2.ChunksTotal)
	}
	_ = eng1.Close()

	// Switch embedder fingerprint -> must trigger FullReembed and zero reuse.
	embV2 := &fakeEmbedder{fp: "fp-v2", modelName: "embed-v2"}
	eng2, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: embV2})
	if err != nil {
		t.Fatalf("engine.New v2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	res3, err := eng2.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 3 (fp change): %v", err)
	}
	if !res3.FullReembed {
		t.Fatalf("expected FullReembed=true when embedder fingerprint changes")
	}
	if res3.ChunksReused != 0 || res3.ChunksEmbedded != res3.ChunksTotal {
		t.Fatalf("expected all chunks re-embedded on fingerprint change, got embedded=%d reused=%d total=%d",
			res3.ChunksEmbedded, res3.ChunksReused, res3.ChunksTotal)
	}
}

func TestFailFastOnEmbedderAndRerankerErrors(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "base.md", "# Base\n\nReliable kubernetes deployment notes.\n")

	st := openTestStore(t)

	// First sync cleanly with healthy embedder.
	var failEmbedDocs atomic.Bool
	var failEmbedQuery atomic.Bool
	emb := &fakeEmbedder{
		fp: "fp-ff",
		embedDocsFn: func(ctx context.Context, texts []string) ([][]float32, error) {
			if failEmbedDocs.Load() {
				return nil, errors.New("embedding service unavailable")
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0}
			}
			return out, nil
		},
		embedQueryFn: func(ctx context.Context, query string) ([]float32, error) {
			if failEmbedQuery.Load() {
				return nil, errors.New("embed query failed")
			}
			return []float32{1, 0}, nil
		},
	}

	var failRerank atomic.Bool
	rr := &fakeReranker{
		rerankFn: func(ctx context.Context, query string, docs []string) ([]float64, error) {
			if failRerank.Load() {
				return nil, errors.New("reranker timeout")
			}
			scores := make([]float64, len(docs))
			for i := range docs {
				scores[i] = 0.9
			}
			return scores, nil
		},
	}

	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: emb, Reranker: rr})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	// Add a new file and fail EmbedDocuments: Sync must fail fast without
	// modifying SQLite or swapping snapshot.
	writeMD(t, root, "second.md", "# Second\n\nShould not be committed.\n")
	failEmbedDocs.Store(true)
	if _, err := eng.Sync(ctx); err == nil {
		t.Fatal("expected Sync to fail fast on EmbedDocuments error")
	}

	listRes, err := eng.List(ctx, model.ListRequest{})
	if err != nil {
		t.Fatalf("List after failed sync: %v", err)
	}
	if listRes.Count != 1 || listRes.Items[0].Path != "base.md" {
		t.Fatalf("snapshot must remain unchanged after failed sync, got %+v", listRes.Items)
	}

	// Fail EmbedQuery during Search -> must fail fast, never degrade to BM25.
	failEmbedQuery.Store(true)
	if _, err := eng.Search(ctx, model.SearchRequest{Question: "kubernetes"}); err == nil {
		t.Fatal("expected Search to fail fast on EmbedQuery error")
	}
	failEmbedQuery.Store(false)

	// Fail Rerank during Search -> must fail fast, never degrade to RRF.
	failRerank.Store(true)
	if _, err := eng.Search(ctx, model.SearchRequest{Question: "kubernetes"}); err == nil {
		t.Fatal("expected Search to fail fast on Rerank error")
	}
}

func TestSearchRRFPerDocCapRerankAndLowConfidence(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Create a long document with 6 sections matching "alpha" so per-doc cap (3)
	// is exercised, plus 4 short documents.
	var longDoc strings.Builder
	longDoc.WriteString("# Long Alpha Manual\n\n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&longDoc, "## Part %d\n\nAlpha configuration details for part %d.\n\n", i, i)
	}
	writeMD(t, root, "long.md", longDoc.String())
	writeMD(t, root, "short1.md", "# Short One\n\nAlpha quickstart guide.\n")
	writeMD(t, root, "short2.md", "# Short Two\n\nAlpha troubleshooting checklist.\n")
	writeMD(t, root, "short3.md", "# Short Three\n\nAlpha deployment topology.\n")
	writeMD(t, root, "short4.md", "# Short Four\n\nAlpha security notes.\n")

	emb := &fakeEmbedder{
		fp: "fp-search",
		embedDocsFn: func(ctx context.Context, texts []string) ([][]float32, error) {
			out := make([][]float32, len(texts))
			for i, txt := range texts {
				if strings.Contains(txt, "Short Two") {
					out[i] = []float32{0.99, 0.14}
				} else {
					out[i] = []float32{0.7, 0.7}
				}
			}
			return out, nil
		},
		embedQueryFn: func(ctx context.Context, query string) ([]float32, error) {
			return []float32{1, 0}, nil
		},
	}

	var capturedRerankDocs []string
	var lowScoreMode atomic.Bool
	rr := &fakeReranker{
		rerankFn: func(ctx context.Context, query string, docs []string) ([]float64, error) {
			capturedRerankDocs = append([]string(nil), docs...)
			scores := make([]float64, len(docs))
			for i, d := range docs {
				if lowScoreMode.Load() {
					scores[i] = 0.10 + float64(len(docs)-i)*0.005
					continue
				}
				switch {
				case strings.Contains(d, "Short Two"):
					scores[i] = 0.95
				case strings.Contains(d, "Long Alpha Manual"):
					scores[i] = 0.60
				default:
					scores[i] = 0.40
				}
			}
			return scores, nil
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: emb, Reranker: rr})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	res, err := eng.Search(ctx, model.SearchRequest{Question: "alpha"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if rr.calls.Load() != 1 {
		t.Fatalf("expected single Rerank call, got %d", rr.calls.Load())
	}

	// Verify per-doc cap: at most 3 chunks from long.md sent to Reranker.
	longCount := 0
	for _, d := range capturedRerankDocs {
		if strings.Contains(d, "Long Alpha Manual") {
			longCount++
		}
	}
	if longCount > 3 {
		t.Fatalf("expected at most 3 chunks from long.md in rerank candidates, got %d", longCount)
	}

	// Verify document-level collapse (1 hit per doc) and monotonic rerank ordering.
	if res.LowConfidence {
		t.Fatalf("expected high confidence search, got LowConfidence=true (%s)", res.LowConfidenceReason)
	}
	if len(res.Hits) == 0 || res.Hits[0].Path != "short2.md" {
		t.Fatalf("expected short2.md ranked first by reranker, got %+v", res.Hits)
	}
	seenPaths := make(map[string]bool)
	for i, h := range res.Hits {
		if seenPaths[h.Path] {
			t.Fatalf("duplicate doc path %q in SearchHits", h.Path)
		}
		seenPaths[h.Path] = true
		if i > 0 && h.Score > res.Hits[i-1].Score {
			t.Fatalf("hits not monotonically sorted by score: %+v", res.Hits)
		}
		if h.StartLine <= 0 || h.EndLine < h.StartLine || h.Snippet == "" {
			t.Fatalf("invalid line range or empty snippet on hit %+v", h)
		}
	}

	// Low confidence when top rerank score < 0.25: must flag LowConfidence and
	// still return top 2-3 closest hits (capped at 3).
	lowScoreMode.Store(true)
	lowRes, err := eng.Search(ctx, model.SearchRequest{Question: "alpha", Limit: 5})
	if err != nil {
		t.Fatalf("Search low confidence: %v", err)
	}
	if !lowRes.LowConfidence || lowRes.LowConfidenceReason == "" {
		t.Fatalf("expected LowConfidence=true with reason, got %+v", lowRes)
	}
	if len(lowRes.Hits) == 0 || len(lowRes.Hits) > 3 {
		t.Fatalf("expected 1..3 closest hits on low confidence, got %d", len(lowRes.Hits))
	}
}

func TestGetStaleHashLinksSlicingAndPathSecurity(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outsideDir := t.TempDir()

	writeMD(t, root, "a.md", "# Doc A\n\nSee [Doc B](b.md) for details.\nLine 4\nLine 5\n")
	bPath := writeMD(t, root, "b.md", "# Doc B\n\nBack to [Doc A](a.md).\n")

	// Ignored directories and escaping symlink.
	writeMD(t, root, ".git/ignored.md", "# Ignored\n")
	writeMD(t, root, ".serena/ignored.md", "# Ignored\n")
	writeMD(t, root, "node_modules/pkg/readme.md", "# Ignored\n")
	outsideFile := writeMD(t, outsideDir, "secret.md", "# Secret\n")
	if err := os.Symlink(outsideFile, filepath.Join(root, "escape.md")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	syncRes, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if syncRes.Added != 2 {
		t.Fatalf("expected only a.md and b.md indexed (ignoring hidden/node_modules/escaping symlink), got Added=%d", syncRes.Added)
	}

	// Clean Get with line range and links.
	gotA, err := eng.Get(ctx, model.GetRequest{Path: "a.md", StartLine: 2, EndLine: 4})
	if err != nil {
		t.Fatalf("Get a.md: %v", err)
	}
	if gotA.ModifiedSinceSync || gotA.NotIndexed || gotA.StaleNotice != "" {
		t.Fatalf("expected fresh a.md, got %+v", gotA)
	}
	if gotA.TotalLines != 5 || gotA.StartLine != 2 || gotA.EndLine != 4 {
		t.Fatalf("unexpected line metadata: total=%d start=%d end=%d", gotA.TotalLines, gotA.StartLine, gotA.EndLine)
	}
	if len(gotA.Outlinks) != 1 || gotA.Outlinks[0].Path != "b.md" {
		t.Fatalf("expected outlink to b.md, got %+v", gotA.Outlinks)
	}
	if len(gotA.Inlinks) != 1 || gotA.Inlinks[0].Path != "b.md" {
		t.Fatalf("expected inlink from b.md, got %+v", gotA.Inlinks)
	}

	// Modify b.md on disk without syncing -> ModifiedSinceSync=true.
	if err := os.WriteFile(bPath, []byte("# Doc B\n\nEdited locally without sync.\n"), 0o644); err != nil {
		t.Fatalf("edit b.md: %v", err)
	}
	gotB, err := eng.Get(ctx, model.GetRequest{Path: "b.md"})
	if err != nil {
		t.Fatalf("Get b.md: %v", err)
	}
	if !gotB.ModifiedSinceSync || gotB.StaleNotice == "" {
		t.Fatalf("expected ModifiedSinceSync=true with StaleNotice, got %+v", gotB)
	}
	if !strings.Contains(gotB.Content, "Edited locally without sync") {
		t.Fatalf("expected live disk content, got %q", gotB.Content)
	}

	// Create new unindexed file -> NotIndexed=true.
	writeMD(t, root, "unindexed.md", "# New\n")
	gotU, err := eng.Get(ctx, model.GetRequest{Path: "unindexed.md"})
	if err != nil {
		t.Fatalf("Get unindexed.md: %v", err)
	}
	if !gotU.NotIndexed || gotU.StaleNotice == "" {
		t.Fatalf("expected NotIndexed=true with StaleNotice, got %+v", gotU)
	}

	// Path traversal and escaping symlink rejections.
	for _, bad := range []string{"../secret.md", "/etc/passwd", "escape.md", ""} {
		if _, err := eng.Get(ctx, model.GetRequest{Path: bad}); err == nil {
			t.Fatalf("expected Get(%q) to fail", bad)
		}
	}
}

func TestStatusStatLagAndParallelHealthChecks(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	keepPath := writeMD(t, root, "keep.md", "# Keep\n\nSame.\n")
	modPath := writeMD(t, root, "mod.md", "# Mod\n\nBefore.\n")
	delPath := writeMD(t, root, "del.md", "# Del\n\nBye.\n")
	_ = keepPath

	emb := &fakeEmbedder{
		fp: "fp-health",
		healthCheckFn: func(ctx context.Context) model.HealthState {
			time.Sleep(150 * time.Millisecond)
			return model.HealthState{Enabled: true, Healthy: true}
		},
	}
	rr := &fakeReranker{
		healthCheckFn: func(ctx context.Context) model.HealthState {
			time.Sleep(150 * time.Millisecond)
			return model.HealthState{Enabled: true, Healthy: false, Error: "connection refused"}
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: emb, Reranker: rr})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Mutate disk: +1 added, +1 modified (change size), +1 deleted.
	writeMD(t, root, "added.md", "# Added\n\nBrand new.\n")
	if err := os.WriteFile(modPath, []byte("# Mod\n\nAfter modification with different size.\n"), 0o644); err != nil {
		t.Fatalf("modify mod.md: %v", err)
	}
	if err := os.Remove(delPath); err != nil {
		t.Fatalf("remove del.md: %v", err)
	}

	start := time.Now()
	status, err := eng.Status(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}

	// Parallel health checks: two 150ms sleeps should finish well under 290ms.
	if elapsed > 290*time.Millisecond {
		t.Fatalf("expected parallel health checks (<290ms), took %v", elapsed)
	}
	if status.PendingAdded != 1 || status.PendingModified != 1 || status.PendingDeleted != 1 {
		t.Fatalf("unexpected pending counts: added=%d modified=%d deleted=%d",
			status.PendingAdded, status.PendingModified, status.PendingDeleted)
	}
	if !status.EmbedderHealth.Enabled || !status.EmbedderHealth.Healthy {
		t.Fatalf("unexpected embedder health: %+v", status.EmbedderHealth)
	}
	if !status.RerankerHealth.Enabled || status.RerankerHealth.Healthy || status.RerankerHealth.Error == "" {
		t.Fatalf("unexpected reranker health: %+v", status.RerankerHealth)
	}
}

func TestConcurrentReadsDuringSyncUnderRace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for i := 0; i < 5; i++ {
		writeMD(t, root, fmt.Sprintf("doc%d.md", i), fmt.Sprintf("# Doc %d\n\nConcurrency test keyword%d.\n", i, i))
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrent readers (List, Search, Get, Status).
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = eng.List(ctx, model.ListRequest{})
					_, _ = eng.Search(ctx, model.SearchRequest{Question: "Concurrency test"})
					_, _ = eng.Get(ctx, model.GetRequest{Path: "doc0.md"})
					_, _ = eng.Status(ctx)
				}
			}
		}(r)
	}

	// Repeated concurrent writers + syncs.
	for iter := 0; iter < 6; iter++ {
		writeMD(t, root, fmt.Sprintf("iter%d.md", iter), fmt.Sprintf("# Iter %d\n\nDynamic update %d.\n", iter, iter))
		if _, err := eng.Sync(ctx); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Sync iter %d: %v", iter, err)
		}
	}

	close(stop)
	wg.Wait()
}

func TestSymlinkedVaultRoot(t *testing.T) {
	ctx := context.Background()
	realRoot := t.TempDir()
	writeMD(t, realRoot, "note.md", "# Root Note\n\nInside real root.\n")
	writeMD(t, realRoot, "sub/nested.md", "# Nested Note\n\nNested content.\n")

	linkParent := t.TempDir()
	linkRoot := filepath.Join(linkParent, "vault-link")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatalf("symlink vault root: %v", err)
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: linkRoot, Store: st})
	if err != nil {
		t.Fatalf("engine.New with symlinked root: %v", err)
	}
	defer func() { _ = eng.Close() }()

	res1, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if res1.Added != 2 || res1.Deleted != 0 {
		t.Fatalf("expected Added=2 Deleted=0 on symlinked root, got %+v", res1)
	}

	// Second sync must keep all docs intact (never wipe index).
	res2, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if res2.Unchanged != 2 || res2.Deleted != 0 {
		t.Fatalf("expected Unchanged=2 Deleted=0 on re-sync, got %+v", res2)
	}

	listRes, err := eng.List(ctx, model.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if listRes.Count != 2 {
		t.Fatalf("expected 2 docs listed, got %d", listRes.Count)
	}

	got, err := eng.Get(ctx, model.GetRequest{Path: "sub/nested.md"})
	if err != nil {
		t.Fatalf("Get sub/nested.md: %v", err)
	}
	if got.NotIndexed || got.ModifiedSinceSync || !strings.Contains(got.Content, "Nested content") {
		t.Fatalf("unexpected Get result on symlinked root: %+v", got)
	}

	status, err := eng.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.PendingAdded != 0 || status.PendingModified != 0 || status.PendingDeleted != 0 {
		t.Fatalf("expected zero pending changes on symlinked root, got %+v", status)
	}
}

func TestGetRejectsNonMarkdownAndExcludedDirs(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	writeMD(t, root, "valid.md", "# Valid\n\nAllowed unindexed markdown.\n")
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("plain text"), 0o644); err != nil {
		t.Fatalf("write secret.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	writeMD(t, root, ".git/notes.md", "# Git Note\n")
	writeMD(t, root, ".serena/cache.md", "# Serena Note\n")
	writeMD(t, root, "node_modules/pkg/readme.md", "# Pkg Readme\n")

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	for _, rejected := range []string{
		"secret.txt",
		"config.json",
		".git/notes.md",
		".serena/cache.md",
		"node_modules/pkg/readme.md",
	} {
		_, err := eng.Get(ctx, model.GetRequest{Path: rejected})
		if err == nil {
			t.Fatalf("expected Get(%q) to be rejected", rejected)
		}
		if !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("expected Get(%q) error to wrap fs.ErrInvalid, got %v", rejected, err)
		}
	}

	// Unindexed eligible .md file must still be readable with NotIndexed=true.
	got, err := eng.Get(ctx, model.GetRequest{Path: "valid.md"})
	if err != nil {
		t.Fatalf("Get valid.md: %v", err)
	}
	if !got.NotIndexed || !strings.Contains(got.Content, "Allowed unindexed markdown") {
		t.Fatalf("expected unindexed valid.md content, got %+v", got)
	}
}

func TestVaultRootMismatchOnNew(t *testing.T) {
	ctx := context.Background()
	rootA := t.TempDir()
	rootB := t.TempDir()
	writeMD(t, rootA, "a.md", "# Vault A\n\nContent A.\n")
	writeMD(t, rootB, "b.md", "# Vault B\n\nContent B.\n")

	st := openTestStore(t)
	engA, err := engine.New(ctx, engine.Config{RootDir: rootA, Store: st})
	if err != nil {
		t.Fatalf("engine.New rootA: %v", err)
	}
	if _, err := engA.Sync(ctx); err != nil {
		t.Fatalf("Sync rootA: %v", err)
	}
	_ = engA.Close()

	// Opening another vault against rootA's store must fail immediately.
	if engB, err := engine.New(ctx, engine.Config{RootDir: rootB, Store: st}); err == nil {
		_ = engB.Close()
		t.Fatal("expected engine.New to reject mismatched VaultRoot")
	}

	// Re-opening rootA via a symlink resolving to the same real path must succeed.
	linkParent := t.TempDir()
	linkA := filepath.Join(linkParent, "link-a")
	if err := os.Symlink(rootA, linkA); err != nil {
		t.Fatalf("symlink rootA: %v", err)
	}
	engA2, err := engine.New(ctx, engine.Config{RootDir: linkA, Store: st})
	if err != nil {
		t.Fatalf("engine.New symlink to rootA: %v", err)
	}
	_ = engA2.Close()
}

func TestSearchFailFastOnEmbeddingFingerprintMismatch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "doc.md", "# Fingerprint Test\n\nVector search safety check.\n")

	st := openTestStore(t)
	embV1 := &fakeEmbedder{fp: "fp-v1", modelName: "embed-v1"}
	eng1, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: embV1})
	if err != nil {
		t.Fatalf("engine.New v1: %v", err)
	}
	if _, err := eng1.Sync(ctx); err != nil {
		t.Fatalf("Sync v1: %v", err)
	}
	_ = eng1.Close()

	var queryCalled atomic.Bool
	embV2 := &fakeEmbedder{
		fp:        "fp-v2",
		modelName: "embed-v2",
		embedQueryFn: func(ctx context.Context, query string) ([]float32, error) {
			queryCalled.Store(true)
			return []float32{1, 0, 0}, nil
		},
	}
	eng2, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: embV2})
	if err != nil {
		t.Fatalf("engine.New v2: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	_, err = eng2.Search(ctx, model.SearchRequest{Question: "safety"})
	if err == nil {
		t.Fatal("expected Search to fail fast on embedding fingerprint mismatch")
	}
	if !strings.Contains(err.Error(), "embedding fingerprint mismatch") {
		t.Fatalf("unexpected error message: %v", err)
	}
	if queryCalled.Load() {
		t.Fatal("EmbedQuery should not be invoked when fingerprint mismatches")
	}

	// After syncing with v2, Search succeeds.
	if _, err := eng2.Sync(ctx); err != nil {
		t.Fatalf("Sync v2: %v", err)
	}
	res, err := eng2.Search(ctx, model.SearchRequest{Question: "safety"})
	if err != nil {
		t.Fatalf("Search after v2 sync: %v", err)
	}
	if len(res.Hits) == 0 || res.Hits[0].Path != "doc.md" {
		t.Fatalf("expected doc.md hit after v2 sync, got %+v", res.Hits)
	}
}

func TestCloseRejectsNewAndPendingSyncUnderRace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "doc.md", "# Close Test\n\nTesting shutdown boundary.\n")

	passEntered := make(chan struct{})
	emb := &fakeEmbedder{
		fp: "fp-close",
		embedDocsFn: func(ctx context.Context, texts []string) ([][]float32, error) {
			select {
			case <-passEntered:
			default:
				close(passEntered)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Embedder: emb})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Start in-flight pass 1.
	pass1Err := make(chan error, 1)
	go func() {
		_, err := eng.Sync(ctx)
		pass1Err <- err
	}()
	<-passEntered

	// Enqueue pending pass 2 while pass 1 is blocked.
	pendingErr := make(chan error, 1)
	go func() {
		_, err := eng.Sync(ctx)
		pendingErr <- err
	}()
	time.Sleep(30 * time.Millisecond)

	// Hammer Sync concurrently with Close under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = eng.Sync(ctx)
			}
		}()
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	if err := <-pass1Err; err == nil {
		t.Fatal("expected in-flight Sync to fail when Close cancels runCtx")
	}
	if err := <-pendingErr; !errors.Is(err, engine.ErrClosed) {
		t.Fatalf("expected pending Sync to fail with ErrClosed, got %v", err)
	}
	if _, err := eng.Sync(ctx); !errors.Is(err, engine.ErrClosed) {
		t.Fatalf("expected Sync after Close to return ErrClosed, got %v", err)
	}
}

func TestStartupAutoSyncRecordsError(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "a.md", "# Startup Fail\n\nBody.\n")

	emb := &fakeEmbedder{
		fp: "fp-startup-err",
		embedDocsFn: func(ctx context.Context, texts []string) ([][]float32, error) {
			return nil, errors.New("upstream embedder down")
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{
		RootDir:       root,
		Store:         st,
		Embedder:      emb,
		StartAutoSync: true,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syncErr := eng.LastSyncErr(); syncErr != nil {
			if !strings.Contains(syncErr.Error(), "upstream embedder down") {
				t.Fatalf("unexpected LastSyncErr: %v", syncErr)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("expected LastSyncErr to record startup background sync failure")
}
