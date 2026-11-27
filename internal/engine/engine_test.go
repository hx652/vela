package engine_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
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
	if !res.ConfidenceCalibrated {
		t.Fatalf("expected ConfidenceCalibrated=true when reranker is enabled")
	}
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
	if !lowRes.ConfidenceCalibrated {
		t.Fatalf("expected ConfidenceCalibrated=true in low-confidence rerank result")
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

func TestSearchSummaryBoostAndBodyRepresentative(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	writeMD(t, root, "boosted.md", `---
summary: quantum flux overview
---
# Boosted Doc

## Overview

General flux introduction notes.

## Deep Dive

Detailed quantum flux calibration guide.
`)
	writeMD(t, root, "other.md", "# Other Doc\n\nQuantum flux notes.\n")
	writeMD(t, root, "summary_only.md", `---
summary: xylophone zephyr unique
---
# Summary Only

## First Section

Completely unrelated gardening paragraph.
`)

	rr := &fakeReranker{
		rerankFn: func(ctx context.Context, query string, docs []string) ([]float64, error) {
			scores := make([]float64, len(docs))
			for i, d := range docs {
				switch {
				case strings.Contains(d, "quantum flux overview"):
					// Summary pseudo-chunk gets the highest score.
					scores[i] = 0.95
				case strings.Contains(d, "Other Doc"):
					scores[i] = 0.80
				case strings.Contains(d, "Detailed quantum flux calibration guide"):
					scores[i] = 0.70
				case strings.Contains(d, "General flux introduction notes"):
					scores[i] = 0.50
				default:
					scores[i] = 0.40
				}
			}
			return scores, nil
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Reranker: rr})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Summary chunk boosts boosted.md above other.md (0.95 > 0.80), while
	// representative position & snippet come from the highest-scoring body chunk.
	res, err := eng.Search(ctx, model.SearchRequest{Question: "quantum flux"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res.Hits) < 2 {
		t.Fatalf("expected at least 2 hits, got %+v", res.Hits)
	}
	top := res.Hits[0]
	if top.Path != "boosted.md" {
		t.Fatalf("expected boosted.md ranked first via summary boost, got %q (hits=%+v)", top.Path, res.Hits)
	}
	if top.Score != 0.95 {
		t.Fatalf("expected boosted.md to keep summary best score 0.95, got %v", top.Score)
	}
	if top.Summary != "quantum flux overview" {
		t.Fatalf("expected hit.Summary populated, got %q", top.Summary)
	}
	if !strings.Contains(top.Snippet, "Detailed quantum flux calibration guide") {
		t.Fatalf("expected representative snippet from best body chunk, got %q", top.Snippet)
	}
	if strings.Contains(top.Snippet, "quantum flux overview") {
		t.Fatalf("summary pseudo-chunk must not steal representative snippet, got %q", top.Snippet)
	}
	if !strings.Contains(top.HeadingChain, "Deep Dive") {
		t.Fatalf("expected HeadingChain from best body chunk (Deep Dive), got %q", top.HeadingChain)
	}
	if top.StartLine <= 1 || top.EndLine < top.StartLine {
		t.Fatalf("expected body chunk line range, got %d..%d", top.StartLine, top.EndLine)
	}

	// When ONLY the summary chunk matches in candidates, fall back to the
	// document's first body chunk in the snapshot.
	sumOnlyRes, err := eng.Search(ctx, model.SearchRequest{Question: "xylophone zephyr"})
	if err != nil {
		t.Fatalf("Search summary_only: %v", err)
	}
	if len(sumOnlyRes.Hits) != 1 || sumOnlyRes.Hits[0].Path != "summary_only.md" {
		t.Fatalf("expected summary_only.md hit, got %+v", sumOnlyRes.Hits)
	}
	hit := sumOnlyRes.Hits[0]
	if hit.Summary != "xylophone zephyr unique" {
		t.Fatalf("expected hit.Summary populated, got %q", hit.Summary)
	}
	if !strings.Contains(hit.Snippet, "Completely unrelated gardening paragraph") {
		t.Fatalf("expected fallback to first body chunk, got snippet=%q", hit.Snippet)
	}
	if hit.StartLine <= 1 || hit.EndLine < hit.StartLine {
		t.Fatalf("expected body line range on fallback, got %d..%d", hit.StartLine, hit.EndLine)
	}
}

func TestSearchDocPanoramaAndOtherLocations(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	var b strings.Builder
	b.WriteString("---\nsummary: Complete storage architecture overview\n---\n# Storage Manual\n\n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&b, "## Section %d\n\nStorage engine architecture details for section %d with enough text.\n\n", i, i)
	}
	writeMD(t, root, "storage.md", b.String())

	// Also add 14 more multi-section docs to verify the wider 36-chunk rerank pool.
	for d := 1; d <= 14; d++ {
		var sb strings.Builder
		fmt.Fprintf(&sb, "# Extra Doc %d\n\n", d)
		for s := 1; s <= 3; s++ {
			fmt.Fprintf(&sb, "## Part %d\n\nStorage notes for extra doc %d part %d.\n\n", s, d, s)
		}
		writeMD(t, root, fmt.Sprintf("extra_%02d.md", d), sb.String())
	}

	var rerankPoolSize int
	rr := &fakeReranker{
		rerankFn: func(ctx context.Context, query string, docs []string) ([]float64, error) {
			rerankPoolSize = len(docs)
			scores := make([]float64, len(docs))
			for i, d := range docs {
				if strings.Contains(d, "Storage Manual") {
					scores[i] = 0.90 - float64(i)*0.01
				} else {
					scores[i] = 0.50
				}
			}
			return scores, nil
		},
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st, Reranker: rr})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	res, err := eng.Search(ctx, model.SearchRequest{Question: "storage", Limit: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if rerankPoolSize != 36 {
		t.Fatalf("expected wider rerank candidate pool of 36 chunks, got %d", rerankPoolSize)
	}
	if len(res.Hits) == 0 || res.Hits[0].Path != "storage.md" {
		t.Fatalf("expected storage.md first, got %+v", res.Hits)
	}
	hit := res.Hits[0]
	if hit.Summary != "Complete storage architecture overview" {
		t.Fatalf("expected hit.Summary populated, got %q", hit.Summary)
	}
	if len(hit.OtherLocations) != 3 {
		t.Fatalf("expected 3 OtherLocations for 6-section doc, got %d (%+v)", len(hit.OtherLocations), hit.OtherLocations)
	}
	type rng struct{ s, e int }
	seen := map[rng]bool{{hit.StartLine, hit.EndLine}: true}
	for _, loc := range hit.OtherLocations {
		if loc.StartLine <= 0 || loc.EndLine < loc.StartLine {
			t.Fatalf("invalid OtherLocation line range: %+v", loc)
		}
		k := rng{loc.StartLine, loc.EndLine}
		if seen[k] {
			t.Fatalf("duplicate or primary range in OtherLocations: %+v (primary=%d..%d)", loc, hit.StartLine, hit.EndLine)
		}
		seen[k] = true
	}
}

func TestSearchBM25HonestConfidenceCalibration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Create 10 documents where every chunk contains "common" so IDF is tiny and
	// BM25 score is a weak positive value (< 0.5), which must NOT trigger LowConfidence.
	for i := 0; i < 10; i++ {
		writeMD(t, root, fmt.Sprintf("doc%d.md", i), fmt.Sprintf("# Common Doc %d\n\nThis note mentions common topic %d.\n", i, i))
	}

	st := openTestStore(t)
	eng, err := engine.New(ctx, engine.Config{RootDir: root, Store: st})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	res, err := eng.Search(ctx, model.SearchRequest{Question: "common"})
	if err != nil {
		t.Fatalf("Search common: %v", err)
	}
	if len(res.Hits) == 0 {
		t.Fatal("expected hits for common")
	}
	if res.Hits[0].Score <= 0 || res.Hits[0].Score >= 0.5 {
		t.Fatalf("test setup expected weak positive BM25 score in (0, 0.5), got %v", res.Hits[0].Score)
	}
	if res.ConfidenceCalibrated {
		t.Fatal("expected ConfidenceCalibrated=false in BM25-only mode")
	}
	if res.LowConfidence {
		t.Fatalf("expected LowConfidence=false on positive BM25 hits, got true (%q)", res.LowConfidenceReason)
	}
	const wantReason = "reranker disabled; scores are relative and not confidence-calibrated"
	if res.LowConfidenceReason != wantReason {
		t.Fatalf("expected LowConfidenceReason=%q, got %q", wantReason, res.LowConfidenceReason)
	}

	// Zero hits must set LowConfidence=true and ConfidenceCalibrated=false.
	emptyRes, err := eng.Search(ctx, model.SearchRequest{Question: "nonexistenttermxyz"})
	if err != nil {
		t.Fatalf("Search nonexistent: %v", err)
	}
	if len(emptyRes.Hits) != 0 {
		t.Fatalf("expected 0 hits, got %d", len(emptyRes.Hits))
	}
	if emptyRes.ConfidenceCalibrated {
		t.Fatal("expected ConfidenceCalibrated=false on zero-hit BM25 search")
	}
	if !emptyRes.LowConfidence || emptyRes.LowConfidenceReason != "no matching documents found" {
		t.Fatalf("expected LowConfidence=true with no-match reason, got %+v", emptyRes)
	}
}

func TestSearchCustomLowConfidenceThreshold(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeMD(t, root, "a.md", "# Alpha\n\nKubernetes networking guide.\n")
	writeMD(t, root, "b.md", "# Beta\n\nKubernetes scheduling guide.\n")

	st := openTestStore(t)

	// Invalid thresholds (> 1 or NaN) must be rejected by New.
	for _, bad := range []float64{1.01, 2.5, math.NaN()} {
		if eng, err := engine.New(ctx, engine.Config{
			RootDir:                root,
			Store:                  st,
			LowConfidenceThreshold: bad,
		}); err == nil {
			_ = eng.Close()
			t.Fatalf("expected engine.New to reject LowConfidenceThreshold=%v", bad)
		}
	}

	var score atomic.Int64 // stored as milli-units
	score.Store(500)       // 0.50: above default 0.25, below custom 0.60
	rr := &fakeReranker{
		rerankFn: func(ctx context.Context, query string, docs []string) ([]float64, error) {
			s := float64(score.Load()) / 1000.0
			out := make([]float64, len(docs))
			for i := range docs {
				out[i] = s
			}
			return out, nil
		},
	}

	eng, err := engine.New(ctx, engine.Config{
		RootDir:                root,
		Store:                  st,
		Reranker:               rr,
		LowConfidenceThreshold: 0.60,
	})
	if err != nil {
		t.Fatalf("engine.New custom threshold: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Score 0.50 < custom threshold 0.60 -> LowConfidence=true, ConfidenceCalibrated=true.
	lowRes, err := eng.Search(ctx, model.SearchRequest{Question: "kubernetes"})
	if err != nil {
		t.Fatalf("Search 0.50: %v", err)
	}
	if !lowRes.ConfidenceCalibrated || !lowRes.LowConfidence || !strings.Contains(lowRes.LowConfidenceReason, "0.60") {
		t.Fatalf("expected calibrated low confidence against 0.60 threshold, got %+v", lowRes)
	}

	// Score 0.70 >= custom threshold 0.60 -> LowConfidence=false, ConfidenceCalibrated=true.
	score.Store(700)
	okRes, err := eng.Search(ctx, model.SearchRequest{Question: "kubernetes"})
	if err != nil {
		t.Fatalf("Search 0.70: %v", err)
	}
	if !okRes.ConfidenceCalibrated || okRes.LowConfidence || okRes.LowConfidenceReason != "" {
		t.Fatalf("expected calibrated high confidence at 0.70, got %+v", okRes)
	}

	// Zero hits with reranker enabled -> ConfidenceCalibrated=true, LowConfidence=true.
	zeroRes, err := eng.Search(ctx, model.SearchRequest{Question: "nonexistenttermxyz"})
	if err != nil {
		t.Fatalf("Search zero hits: %v", err)
	}
	if !zeroRes.ConfidenceCalibrated || !zeroRes.LowConfidence || zeroRes.LowConfidenceReason != "no matching documents found" {
		t.Fatalf("expected calibrated low confidence on zero hits, got %+v", zeroRes)
	}
}
