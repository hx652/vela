package kb_test

import (
	"context"
	"errors"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/scope"
)

// --- Controllable fake infer.Embedder & infer.Reranker ---

type fakeEmbedder struct {
	mu          sync.Mutex
	enabled     bool
	fingerprint string
	dim         int
	health      infer.HealthStatus

	queryCalls    atomic.Int64
	batchCalls    atomic.Int64
	embeddedTexts atomic.Int64

	queryErr     error
	batchErr     error
	onEmbedQuery func(ctx context.Context, text string) ([]float32, error)
	onEmbedBatch func(ctx context.Context, texts []string) ([][]float32, error)
}

var _ infer.Embedder = (*fakeEmbedder)(nil)

func newDisabledEmbedder() *fakeEmbedder {
	return &fakeEmbedder{
		enabled: false,
		health:  infer.HealthStatus{Enabled: false, Healthy: false},
	}
}

func newFakeEmbedder(model string, dim int) *fakeEmbedder {
	if dim <= 0 {
		dim = 4
	}
	return &fakeEmbedder{
		enabled:     true,
		fingerprint: infer.CoordinateFingerprint("fake", "http://fake-embed", model),
		dim:         dim,
		health: infer.HealthStatus{
			Enabled:   true,
			Healthy:   true,
			Model:     model,
			LatencyMs: 3,
		},
	}
}

func (f *fakeEmbedder) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

func (f *fakeEmbedder) Fingerprint() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.enabled {
		return ""
	}
	return f.fingerprint
}

func (f *fakeEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if !f.Enabled() {
		return nil, infer.ErrDisabled
	}
	f.queryCalls.Add(1)
	f.mu.Lock()
	hook := f.onEmbedQuery
	qErr := f.queryErr
	dim := f.dim
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, text)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if qErr != nil {
		return nil, qErr
	}
	return deterministicUnitVec(text, dim), nil
}

func (f *fakeEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if !f.Enabled() {
		return nil, infer.ErrDisabled
	}
	if len(texts) == 0 {
		return nil, nil
	}
	f.batchCalls.Add(1)
	f.embeddedTexts.Add(int64(len(texts)))

	f.mu.Lock()
	hook := f.onEmbedBatch
	bErr := f.batchErr
	dim := f.dim
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, texts)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if bErr != nil {
		return nil, bErr
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = deterministicUnitVec(text, dim)
	}
	return out, nil
}

func (f *fakeEmbedder) Health(ctx context.Context) infer.HealthStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.health
}

func (f *fakeEmbedder) resetCounts() {
	f.queryCalls.Store(0)
	f.batchCalls.Store(0)
	f.embeddedTexts.Store(0)
}

func deterministicUnitVec(text string, dim int) []float32 {
	vec := make([]float32, dim)
	var sumSq float64
	for i := 0; i < dim; i++ {
		h := fnv.New32a()
		_, _ = h.Write([]byte(text))
		_, _ = h.Write([]byte{byte(i + 1)})
		// Keep components strictly positive in [0.1, 1.1) so norm is never zero.
		val := 0.1 + float64(h.Sum32()%1000)/1000.0
		vec[i] = float32(val)
		sumSq += val * val
	}
	norm := float32(math.Sqrt(sumSq))
	for i := range vec {
		vec[i] /= norm
	}
	return vec
}

type fakeReranker struct {
	mu          sync.Mutex
	enabled     bool
	health      infer.HealthStatus
	rerankCalls atomic.Int64
	rerankErr   error
	onRerank    func(ctx context.Context, query string, docs []string) ([]infer.RerankScore, error)
}

var _ infer.Reranker = (*fakeReranker)(nil)

func newDisabledReranker() *fakeReranker {
	return &fakeReranker{
		enabled: false,
		health:  infer.HealthStatus{Enabled: false, Healthy: false},
	}
}

func newFakeReranker(model string) *fakeReranker {
	return &fakeReranker{
		enabled: true,
		health: infer.HealthStatus{
			Enabled:   true,
			Healthy:   true,
			Model:     model,
			LatencyMs: 5,
		},
	}
}

func (f *fakeReranker) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

func (f *fakeReranker) Rerank(ctx context.Context, query string, docs []string) ([]infer.RerankScore, error) {
	if !f.Enabled() {
		return nil, infer.ErrDisabled
	}
	if len(docs) == 0 {
		return nil, nil
	}
	f.rerankCalls.Add(1)

	f.mu.Lock()
	hook := f.onRerank
	rErr := f.rerankErr
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, query, docs)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rErr != nil {
		return nil, rErr
	}
	out := make([]infer.RerankScore, len(docs))
	for i := range docs {
		// Positive logits so sigmoid > LowConfidenceThreshold (0.35).
		out[i] = infer.RerankScore{
			Index:    i,
			RawScore: 2.0 - 0.05*float64(i),
		}
	}
	return out, nil
}

func (f *fakeReranker) Health(ctx context.Context) infer.HealthStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.health
}

// --- Shared filesystem & KB test helpers ---

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", dir, err)
	}
	return resolved
}

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", full, err)
	}
	return full
}

func intPtr(v int) *int {
	return &v
}

func openTestKB(
	t *testing.T,
	cfg config.KBConfig,
	dbPath string,
	emb infer.Embedder,
	rer infer.Reranker,
	mapper config.HostPathMapper,
) *kb.KB {
	t.Helper()
	k, err := kb.Open(context.Background(), kb.OpenOptions{
		Config:         cfg,
		DBPath:         dbPath,
		Embedder:       emb,
		Reranker:       rer,
		HostPathMapper: mapper,
	})
	if err != nil {
		t.Fatalf("kb.Open(%q): %v", cfg.Name, err)
	}
	t.Cleanup(func() {
		_ = k.Close()
	})
	return k
}

// --- M1 Read Tests ---

func TestOpen_RootMismatch(t *testing.T) {
	ctx := context.Background()
	rootA := canonicalTempDir(t)
	rootB := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "test.db")

	k1, err := kb.Open(ctx, kb.OpenOptions{
		Config:   config.KBConfig{Name: "docs", Path: rootA},
		DBPath:   dbPath,
		Embedder: newDisabledEmbedder(),
		Reranker: newDisabledReranker(),
	})
	if err != nil {
		t.Fatalf("Open rootA failed: %v", err)
	}
	if err := k1.Close(); err != nil {
		t.Fatalf("Close rootA failed: %v", err)
	}

	// Opening the same SQLite DB against a different root directory must fail with ErrRootMismatch.
	k2, err := kb.Open(ctx, kb.OpenOptions{
		Config:   config.KBConfig{Name: "docs", Path: rootB},
		DBPath:   dbPath,
		Embedder: newDisabledEmbedder(),
		Reranker: newDisabledReranker(),
	})
	if err == nil {
		_ = k2.Close()
		t.Fatalf("expected ErrRootMismatch when opening existing DB with different root, got nil")
	}
	if !errors.Is(err, kb.ErrRootMismatch) {
		t.Fatalf("expected errors.Is(err, kb.ErrRootMismatch), got: %v", err)
	}

	// Reopening with the original rootA must still succeed.
	k3 := openTestKB(t, config.KBConfig{Name: "docs", Path: rootA}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})
	if got := k3.Config().Path; got != rootA {
		t.Fatalf("Config().Path = %q, want %q", got, rootA)
	}
}

func TestOpen_MetaFilesDefensiveCopy(t *testing.T) {
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "meta-copy.db")
	writeTestFile(t, root, "RULES.md", "# Rules\n")

	metaSlice := []string{"RULES.md"}
	k := openTestKB(t, config.KBConfig{
		Name:      "docs",
		Path:      root,
		Summary:   "initial",
		MetaFiles: metaSlice,
	}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

	// Mutate caller's slice immediately after Open.
	metaSlice[0] = "MUTATED.md"
	got := k.Config()
	if len(got.MetaFiles) != 1 || got.MetaFiles[0] != "RULES.md" {
		t.Fatalf("Open did not defensively copy MetaFiles: got %v", got.MetaFiles)
	}

	// Mutate slice returned by Config() and verify internal state is unaffected.
	got.MetaFiles[0] = "MUTATED_AGAIN.md"
	got2 := k.Config()
	if len(got2.MetaFiles) != 1 || got2.MetaFiles[0] != "RULES.md" {
		t.Fatalf("Config() did not return defensive copy of MetaFiles: got %v", got2.MetaFiles)
	}
}

func TestOpen_VelaignoreConflictAndInvalidRuleFailFast(t *testing.T) {
	ctx := context.Background()

	t.Run("meta_file_ignored_conflict", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "conflict.db")
		writeTestFile(t, root, "RULES.md", "# Rules\n")
		writeTestFile(t, root, scope.DefaultIgnoreFile, "RULES.md\n")

		k, err := kb.Open(ctx, kb.OpenOptions{
			Config: config.KBConfig{
				Name:      "docs",
				Path:      root,
				MetaFiles: []string{"RULES.md"},
			},
			DBPath:   dbPath,
			Embedder: newDisabledEmbedder(),
			Reranker: newDisabledReranker(),
		})
		if err == nil {
			_ = k.Close()
			t.Fatalf("expected ErrMetaIgnoredConflict, got nil")
		}
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Fatalf("expected errors.Is(err, scope.ErrMetaIgnoredConflict), got: %v", err)
		}
	})

	t.Run("invalid_velaignore_rule", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "invalid-ignore.db")
		writeTestFile(t, root, scope.DefaultIgnoreFile, "!not-supported.md\n")

		k, err := kb.Open(ctx, kb.OpenOptions{
			Config:   config.KBConfig{Name: "docs", Path: root},
			DBPath:   dbPath,
			Embedder: newDisabledEmbedder(),
			Reranker: newDisabledReranker(),
		})
		if err == nil {
			_ = k.Close()
			t.Fatalf("expected ErrInvalidIgnoreRule, got nil")
		}
		if !errors.Is(err, scope.ErrInvalidIgnoreRule) {
			t.Fatalf("expected errors.Is(err, scope.ErrInvalidIgnoreRule), got: %v", err)
		}
	})

	t.Run("nil_inference_rejected", func(t *testing.T) {
		root := canonicalTempDir(t)
		dbPath := filepath.Join(canonicalTempDir(t), "nil-infer.db")
		if _, err := kb.Open(ctx, kb.OpenOptions{
			Config:   config.KBConfig{Name: "docs", Path: root},
			DBPath:   dbPath,
			Embedder: nil,
			Reranker: newDisabledReranker(),
		}); err == nil {
			t.Fatalf("expected error for nil Embedder")
		}
		if _, err := kb.Open(ctx, kb.OpenOptions{
			Config:   config.KBConfig{Name: "docs", Path: root},
			DBPath:   dbPath,
			Embedder: newDisabledEmbedder(),
			Reranker: nil,
		}); err == nil {
			t.Fatalf("expected error for nil Reranker")
		}
	})
}

func TestGetMeta_LiveReadOrderHostPathAndEmpty(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "getmeta.db")

	writeTestFile(t, root, "zeta.md", "# Zeta v1\n")
	writeTestFile(t, root, "alpha.md", "# Alpha v1\n")

	mapper, err := config.NewHostPathMapper([]config.PathMapping{
		{ContainerPrefix: root, HostPrefix: "/host/kb"},
	})
	if err != nil {
		t.Fatalf("NewHostPathMapper: %v", err)
	}

	k := openTestKB(t, config.KBConfig{
		Name:      "mykb",
		Path:      root,
		MetaFiles: []string{"zeta.md", "alpha.md"},
	}, dbPath, newDisabledEmbedder(), newDisabledReranker(), mapper)

	res, err := k.GetMeta(ctx)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if res.KB != "mykb" {
		t.Fatalf("res.KB = %q, want %q", res.KB, "mykb")
	}
	if len(res.Files) != 2 {
		t.Fatalf("len(res.Files) = %d, want 2", len(res.Files))
	}
	// Declared order preserved (zeta.md before alpha.md).
	if res.Files[0].Path != "zeta.md" || res.Files[0].Content != "# Zeta v1\n" || res.Files[0].HostPath != "/host/kb/zeta.md" {
		t.Fatalf("unexpected Files[0]: %+v", res.Files[0])
	}
	if res.Files[1].Path != "alpha.md" || res.Files[1].Content != "# Alpha v1\n" || res.Files[1].HostPath != "/host/kb/alpha.md" {
		t.Fatalf("unexpected Files[1]: %+v", res.Files[1])
	}

	// Edit on disk without Sync -> GetMeta must reflect immediate edit.
	writeTestFile(t, root, "zeta.md", "# Zeta v2 live\n")
	res2, err := k.GetMeta(ctx)
	if err != nil {
		t.Fatalf("GetMeta after edit: %v", err)
	}
	if res2.Files[0].Content != "# Zeta v2 live\n" {
		t.Fatalf("GetMeta did not reflect live disk edit: got %q", res2.Files[0].Content)
	}

	// Empty meta_files returns non-nil empty slice.
	rootEmpty := canonicalTempDir(t)
	kEmpty := openTestKB(t, config.KBConfig{
		Name: "emptykb",
		Path: rootEmpty,
	}, filepath.Join(canonicalTempDir(t), "empty.db"), newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})
	emptyRes, err := kEmpty.GetMeta(ctx)
	if err != nil {
		t.Fatalf("GetMeta empty: %v", err)
	}
	if emptyRes.Files == nil || len(emptyRes.Files) != 0 {
		t.Fatalf("expected non-nil empty Files slice, got %#v", emptyRes.Files)
	}
}

func TestGetMeta_RejectsMissingSymlinkOversizedAndIgnored(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_meta_file", func(t *testing.T) {
		root := canonicalTempDir(t)
		k := openTestKB(t, config.KBConfig{
			Name:      "docs",
			Path:      root,
			MetaFiles: []string{"MISSING.md"},
		}, filepath.Join(canonicalTempDir(t), "missing.db"), newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

		_, err := k.GetMeta(ctx)
		if err == nil {
			t.Fatalf("expected error for missing meta file, got nil")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist, got: %v", err)
		}
	})

	t.Run("symlink_escape_meta_file", func(t *testing.T) {
		root := canonicalTempDir(t)
		outsideDir := canonicalTempDir(t)
		outsideFile := writeTestFile(t, outsideDir, "secret.md", "# Secret\n")

		// Create the KB first while RULES.md is a normal file, then replace with symlink escaping root.
		metaPath := writeTestFile(t, root, "RULES.md", "# Ok\n")
		k := openTestKB(t, config.KBConfig{
			Name:      "docs",
			Path:      root,
			MetaFiles: []string{"RULES.md"},
		}, filepath.Join(canonicalTempDir(t), "sym.db"), newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

		if err := os.Remove(metaPath); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if err := os.Symlink(outsideFile, metaPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		_, err := k.GetMeta(ctx)
		if err == nil {
			t.Fatalf("expected ErrPathEscape for symlink-escaping meta file, got nil")
		}
		if !errors.Is(err, kb.ErrPathEscape) && !errors.Is(err, scope.ErrPathEscape) {
			t.Fatalf("expected ErrPathEscape, got: %v", err)
		}
	})

	t.Run("over_256KiB_meta_file", func(t *testing.T) {
		root := canonicalTempDir(t)
		big := strings.Repeat("a", 256*1024+1)
		writeTestFile(t, root, "BIG.md", big)

		k := openTestKB(t, config.KBConfig{
			Name:      "docs",
			Path:      root,
			MetaFiles: []string{"BIG.md"},
		}, filepath.Join(canonicalTempDir(t), "big.db"), newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

		_, err := k.GetMeta(ctx)
		if err == nil {
			t.Fatalf("expected error for meta file exceeding 256KiB, got nil")
		}
	})

	t.Run("ignored_meta_file_via_live_velaignore", func(t *testing.T) {
		root := canonicalTempDir(t)
		writeTestFile(t, root, "RULES.md", "# Rules\n")

		k := openTestKB(t, config.KBConfig{
			Name:      "docs",
			Path:      root,
			MetaFiles: []string{"RULES.md"},
		}, filepath.Join(canonicalTempDir(t), "ign.db"), newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

		// Edit .velaignore on disk after Open to ignore RULES.md.
		writeTestFile(t, root, scope.DefaultIgnoreFile, "RULES.md\n")

		_, err := k.GetMeta(ctx)
		if err == nil {
			t.Fatalf("expected ErrMetaIgnoredConflict, got nil")
		}
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Fatalf("expected scope.ErrMetaIgnoredConflict, got: %v", err)
		}
	})
}

func TestGet_LiveReadStaleAttachmentsAndSnapshotLinks(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "get-live.db")

	docContent := strings.Join([]string{
		"# Main Doc",
		"",
		"See [Other](other.md) for details.",
		"Diagram: ![arch](assets/arch.png)",
		"Final line.",
	}, "\n") + "\n"

	otherContent := strings.Join([]string{
		"# Other Doc",
		"",
		"Back reference to [Main](doc.md) here.",
	}, "\n") + "\n"

	writeTestFile(t, root, "doc.md", docContent)
	writeTestFile(t, root, "other.md", otherContent)

	mapper, err := config.NewHostPathMapper([]config.PathMapping{
		{ContainerPrefix: root, HostPrefix: "/host/docs"},
	})
	if err != nil {
		t.Fatalf("NewHostPathMapper: %v", err)
	}

	k := openTestKB(t, config.KBConfig{Name: "notes", Path: root}, dbPath, newDisabledEmbedder(), newDisabledReranker(), mapper)

	// 1. Before any Sync: newly created doc is readable live, Stale=true, Links/Backlinks are empty [],
	//    Attachments are live-extracted with Exists=false.
	unsynced, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"})
	if err != nil {
		t.Fatalf("Get unsynced doc.md: %v", err)
	}
	if !unsynced.Stale {
		t.Fatalf("expected Stale=true for unsynced doc")
	}
	if unsynced.HostPath != "/host/docs/doc.md" {
		t.Fatalf("HostPath = %q, want %q", unsynced.HostPath, "/host/docs/doc.md")
	}
	if unsynced.Links == nil || len(unsynced.Links) != 0 {
		t.Fatalf("expected non-nil empty Links before sync, got %#v", unsynced.Links)
	}
	if unsynced.Backlinks == nil || len(unsynced.Backlinks) != 0 {
		t.Fatalf("expected non-nil empty Backlinks before sync, got %#v", unsynced.Backlinks)
	}
	if len(unsynced.Attachments) != 1 {
		t.Fatalf("expected 1 live attachment, got %d", len(unsynced.Attachments))
	}
	att := unsynced.Attachments[0]
	if att.TargetPath != "assets/arch.png" || !att.IsImage || att.Exists {
		t.Fatalf("unexpected attachment before creation: %+v", att)
	}

	// 2. Create attachment on disk without Sync -> Exists toggles immediately to true + HostPath set.
	attFile := writeTestFile(t, root, "assets/arch.png", "fake-png")
	liveAttRes, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"})
	if err != nil {
		t.Fatalf("Get after creating attachment: %v", err)
	}
	if len(liveAttRes.Attachments) != 1 || !liveAttRes.Attachments[0].Exists || liveAttRes.Attachments[0].HostPath != "/host/docs/assets/arch.png" {
		t.Fatalf("expected live Exists=true with HostPath, got %+v", liveAttRes.Attachments)
	}

	// Remove attachment on disk without Sync -> Exists toggles immediately back to false.
	if err := os.Remove(attFile); err != nil {
		t.Fatalf("Remove attachment: %v", err)
	}
	liveAttRes2, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"})
	if err != nil {
		t.Fatalf("Get after removing attachment: %v", err)
	}
	if len(liveAttRes2.Attachments) != 1 || liveAttRes2.Attachments[0].Exists {
		t.Fatalf("expected live Exists=false after removal, got %+v", liveAttRes2.Attachments)
	}

	// 3. Sync -> Stale=false, Links & Backlinks populated with ContextLine from snapshot.
	if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	synced, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"})
	if err != nil {
		t.Fatalf("Get synced doc.md: %v", err)
	}
	if synced.Stale {
		t.Fatalf("expected Stale=false after Sync")
	}
	if len(synced.Links) != 1 || synced.Links[0].TargetPath != "other.md" || !strings.Contains(synced.Links[0].ContextLine, "Other") {
		t.Fatalf("unexpected synced Links: %+v", synced.Links)
	}
	if len(synced.Backlinks) != 1 || synced.Backlinks[0].SourcePath != "other.md" || !strings.Contains(synced.Backlinks[0].ContextLine, "Back reference") {
		t.Fatalf("unexpected synced Backlinks: %+v", synced.Backlinks)
	}

	// 4. Modify doc.md on disk (replace link to other.md with link to third.md) WITHOUT Sync:
	//    Content is live, Stale=true, but Links & Backlinks MUST still reflect last synced snapshot!
	editedDoc := "# Main Doc Edited\n\nNow links to [Third](third.md) instead.\n"
	writeTestFile(t, root, "doc.md", editedDoc)
	afterEdit, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"})
	if err != nil {
		t.Fatalf("Get after disk edit: %v", err)
	}
	if !afterEdit.Stale {
		t.Fatalf("expected Stale=true after unsynced disk edit")
	}
	if !strings.Contains(afterEdit.Content, "Now links to [Third](third.md)") {
		t.Fatalf("expected live disk Content, got %q", afterEdit.Content)
	}
	if len(afterEdit.Links) != 1 || afterEdit.Links[0].TargetPath != "other.md" {
		t.Fatalf("Links must come from last synced snapshot (not live-extracted), got %+v", afterEdit.Links)
	}
	if len(afterEdit.Backlinks) != 1 || afterEdit.Backlinks[0].SourcePath != "other.md" {
		t.Fatalf("Backlinks must come from last synced snapshot, got %+v", afterEdit.Backlinks)
	}
}

func TestGet_LineRangesAndEmptyFile(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "ranges.db")

	writeTestFile(t, root, "multi.md", "line1 [Ref](target.md)\nline2\nline3\nline4\nline5 ![img](pic.png)\n")
	writeTestFile(t, root, "target.md", "# Target\nBack to [Multi](multi.md)\n")
	writeTestFile(t, root, "empty.md", "")

	k := openTestKB(t, config.KBConfig{Name: "notes", Path: root}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})
	if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Line slice only slices Content; Links/Backlinks/Attachments remain document-level.
	res, err := k.Get(ctx, kb.GetRequest{
		Path:      "multi.md",
		StartLine: intPtr(2),
		EndLine:   intPtr(4),
	})
	if err != nil {
		t.Fatalf("Get line range 2..4: %v", err)
	}
	if res.StartLine != 2 || res.EndLine != 4 || res.TotalLines != 5 {
		t.Fatalf("unexpected line metadata: start=%d end=%d total=%d", res.StartLine, res.EndLine, res.TotalLines)
	}
	if res.Content != "line2\nline3\nline4" {
		t.Fatalf("sliced Content = %q, want %q", res.Content, "line2\nline3\nline4")
	}
	if len(res.Links) != 1 || len(res.Backlinks) != 1 || len(res.Attachments) != 1 {
		t.Fatalf("expected document-level Links(1)/Backlinks(1)/Attachments(1), got %d/%d/%d",
			len(res.Links), len(res.Backlinks), len(res.Attachments))
	}

	// Invalid line ranges must return ErrInvalidRange.
	invalidRanges := []struct {
		name  string
		start *int
		end   *int
	}{
		{"start_zero", intPtr(0), nil},
		{"end_zero", nil, intPtr(0)},
		{"start_negative", intPtr(-1), intPtr(2)},
		{"start_gt_end", intPtr(4), intPtr(2)},
		{"start_gt_total", intPtr(6), nil},
		{"end_gt_total", intPtr(1), intPtr(6)},
	}
	for _, tc := range invalidRanges {
		t.Run(tc.name, func(t *testing.T) {
			_, err := k.Get(ctx, kb.GetRequest{Path: "multi.md", StartLine: tc.start, EndLine: tc.end})
			if !errors.Is(err, kb.ErrInvalidRange) {
				t.Fatalf("expected ErrInvalidRange for %s, got: %v", tc.name, err)
			}
		})
	}

	// 0-line empty file with nil range succeeds.
	emptyRes, err := k.Get(ctx, kb.GetRequest{Path: "empty.md"})
	if err != nil {
		t.Fatalf("Get empty.md: %v", err)
	}
	if emptyRes.TotalLines != 0 || emptyRes.StartLine != 0 || emptyRes.EndLine != 0 || emptyRes.Content != "" {
		t.Fatalf("unexpected empty file result: %+v", emptyRes)
	}
	if emptyRes.Links == nil || emptyRes.Backlinks == nil || emptyRes.Attachments == nil {
		t.Fatalf("expected non-nil empty slices on empty file")
	}

	// Specifying a line range on a 0-line empty file returns ErrInvalidRange.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "empty.md", StartLine: intPtr(1)}); !errors.Is(err, kb.ErrInvalidRange) {
		t.Fatalf("expected ErrInvalidRange on empty file with StartLine=1, got: %v", err)
	}
}

func TestGet_AccessControlAndSymlinkBypass(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	outsideDir := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "acl.db")

	metaFile := writeTestFile(t, root, "RULES.md", "# Rules\n")
	ignoredFile := writeTestFile(t, root, "secret/private.md", "# Private\n")
	outsideFile := writeTestFile(t, outsideDir, "outside.md", "# Outside\n")
	writeTestFile(t, root, scope.DefaultIgnoreFile, "secret/\n")

	// Symlinks attempting to bypass meta, ignored, and root boundaries.
	if err := os.Symlink(metaFile, filepath.Join(root, "link-to-meta.md")); err != nil {
		t.Fatalf("Symlink meta: %v", err)
	}
	if err := os.Symlink(ignoredFile, filepath.Join(root, "link-to-ignored.md")); err != nil {
		t.Fatalf("Symlink ignored: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "link-to-outside.md")); err != nil {
		t.Fatalf("Symlink outside: %v", err)
	}

	k := openTestKB(t, config.KBConfig{
		Name:      "acl",
		Path:      root,
		MetaFiles: []string{"RULES.md"},
	}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

	cases := []struct {
		name    string
		path    string
		wantErr error
	}{
		{"meta_file", "RULES.md", kb.ErrMetaFile},
		{"ignored_file", "secret/private.md", kb.ErrIgnored},
		{"path_escape_dotdot", "../outside.md", kb.ErrPathEscape},
		{"symlink_to_outside", "link-to-outside.md", kb.ErrPathEscape},
		{"symlink_to_meta_bypass", "link-to-meta.md", kb.ErrMetaFile},
		{"symlink_to_ignored_bypass", "link-to-ignored.md", kb.ErrIgnored},
		{"missing_file", "does-not-exist.md", kb.ErrNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := k.Get(ctx, kb.GetRequest{Path: tc.path})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Get(%q): got err=%v, want errors.Is(_, %v)", tc.path, err, tc.wantErr)
			}
		})
	}
}

func TestList_SnapshotPrefixSortLimitAndTotal(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "list.db")

	writeTestFile(t, root, "a/first.md", "---\ntitle: First\ncreated: 2026-01-01\nupdated: 2026-03-01\ntags: [go]\n---\nBody 1\n")
	writeTestFile(t, root, "a/second.md", "---\ntitle: Second\ncreated: 2026-02-01\nupdated: 2026-02-15\n---\nBody 2\n")
	writeTestFile(t, root, "b/third.md", "---\ntitle: Third\ncreated: 2026-01-15\nupdated: 2026-04-01\n---\nBody 3\n")

	k := openTestKB(t, config.KBConfig{Name: "kb1", Path: root}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

	// Before sync: List returns empty non-nil slice.
	before, err := k.List(ctx, kb.ListRequest{})
	if err != nil {
		t.Fatalf("List before sync: %v", err)
	}
	if before.Docs == nil || len(before.Docs) != 0 || before.Total != 0 {
		t.Fatalf("expected empty non-nil Docs before sync, got %+v", before)
	}

	if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// Newly added unsynced file must NOT appear in List (SQLite snapshot).
	writeTestFile(t, root, "a/unsynced.md", "# Unsynced\n")

	// Default sort (path ascending).
	byPath, err := k.List(ctx, kb.ListRequest{})
	if err != nil {
		t.Fatalf("List default: %v", err)
	}
	if byPath.Total != 3 || len(byPath.Docs) != 3 {
		t.Fatalf("expected Total=3 len=3, got Total=%d len=%d", byPath.Total, len(byPath.Docs))
	}
	wantPathOrder := []string{"a/first.md", "a/second.md", "b/third.md"}
	for i, want := range wantPathOrder {
		if byPath.Docs[i].Path != want {
			t.Fatalf("path sort[%d] = %q, want %q", i, byPath.Docs[i].Path, want)
		}
	}

	// SortByUpdated (descending: b/third.md 04-01, a/first.md 03-01, a/second.md 02-15).
	byUpdated, err := k.List(ctx, kb.ListRequest{Sort: kb.SortByUpdated})
	if err != nil {
		t.Fatalf("List SortByUpdated: %v", err)
	}
	wantUpdatedOrder := []string{"b/third.md", "a/first.md", "a/second.md"}
	for i, want := range wantUpdatedOrder {
		if byUpdated.Docs[i].Path != want {
			t.Fatalf("updated sort[%d] = %q, want %q", i, byUpdated.Docs[i].Path, want)
		}
	}

	// SortByCreated (descending: a/second.md 02-01, b/third.md 01-15, a/first.md 01-01).
	byCreated, err := k.List(ctx, kb.ListRequest{Sort: kb.SortByCreated})
	if err != nil {
		t.Fatalf("List SortByCreated: %v", err)
	}
	wantCreatedOrder := []string{"a/second.md", "b/third.md", "a/first.md"}
	for i, want := range wantCreatedOrder {
		if byCreated.Docs[i].Path != want {
			t.Fatalf("created sort[%d] = %q, want %q", i, byCreated.Docs[i].Path, want)
		}
	}

	// PathPrefix + Limit: Total reflects matched count (2), Docs capped to Limit (1).
	filtered, err := k.List(ctx, kb.ListRequest{
		PathPrefix: "a/",
		Sort:       kb.SortByPath,
		Limit:      intPtr(1),
	})
	if err != nil {
		t.Fatalf("List PathPrefix+Limit: %v", err)
	}
	if filtered.Total != 2 || len(filtered.Docs) != 1 || filtered.Docs[0].Path != "a/first.md" {
		t.Fatalf("unexpected filtered result: %+v", filtered)
	}

	// DocCount matches SQLite count.
	cnt, err := k.DocCount(ctx)
	if err != nil {
		t.Fatalf("DocCount: %v", err)
	}
	if cnt != 3 {
		t.Fatalf("DocCount = %d, want 3", cnt)
	}

	// Invalid Sort and Limit < 1 return ErrInvalidArgument.
	if _, err := k.List(ctx, kb.ListRequest{Sort: "bogus"}); !errors.Is(err, kb.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for unknown sort, got: %v", err)
	}
	if _, err := k.List(ctx, kb.ListRequest{Limit: intPtr(0)}); !errors.Is(err, kb.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for Limit=0, got: %v", err)
	}
}

func TestStatus_PendingDiffNeedsFullReembedAndHealth(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "status.db")

	writeTestFile(t, root, "keep.md", "# Keep\nContent.\n")
	writeTestFile(t, root, "modify.md", "# Modify\nOriginal.\n")
	writeTestFile(t, root, "delete.md", "# Delete\nWill be removed.\n")

	emb := newDisabledEmbedder()
	rer := newFakeReranker("rerank-v1")

	k := openTestKB(t, config.KBConfig{Name: "st", Path: root}, dbPath, emb, rer, config.HostPathMapper{})

	// Before sync: 3 pending added, 0 indexed, LastSyncedAt == nil.
	st0, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status before sync: %v", err)
	}
	if st0.IndexedDocs != 0 || st0.LastSyncedAt != nil {
		t.Fatalf("expected 0 indexed docs and nil LastSyncedAt, got %+v", st0)
	}
	if st0.Pending.Total != 3 || len(st0.Pending.Added) != 3 || st0.Pending.Modified == nil || st0.Pending.Deleted == nil {
		t.Fatalf("unexpected initial Pending: %+v", st0.Pending)
	}
	if st0.Embedder.Enabled || !st0.Reranker.Enabled || !st0.Reranker.Healthy || st0.Reranker.Model != "rerank-v1" {
		t.Fatalf("unexpected inference health: emb=%+v rer=%+v", st0.Embedder, st0.Reranker)
	}

	// Sync -> Pending clears.
	if _, err := k.Sync(ctx, kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	st1, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status after sync: %v", err)
	}
	if st1.IndexedDocs != 3 || st1.IndexedChunks == 0 || st1.LastSyncedAt == nil || st1.Pending.Total != 0 {
		t.Fatalf("unexpected Status after sync: %+v", st1)
	}

	// Mutate filesystem: add, modify, delete.
	writeTestFile(t, root, "added.md", "# Added\n")
	writeTestFile(t, root, "modify.md", "# Modify\nChanged content with different length.\n")
	if err := os.Remove(filepath.Join(root, "delete.md")); err != nil {
		t.Fatalf("Remove delete.md: %v", err)
	}

	st2, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status after fs mutations: %v", err)
	}
	if st2.Pending.Total != 3 ||
		len(st2.Pending.Added) != 1 || st2.Pending.Added[0] != "added.md" ||
		len(st2.Pending.Modified) != 1 || st2.Pending.Modified[0] != "modify.md" ||
		len(st2.Pending.Deleted) != 1 || st2.Pending.Deleted[0] != "delete.md" {
		t.Fatalf("unexpected Pending diff: %+v", st2.Pending)
	}

	// Reopen with an enabled embedder while DB has no vectors -> NeedsFullReembed == true.
	if err := k.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	embOn := newFakeEmbedder("embed-v1", 4)
	k2 := openTestKB(t, config.KBConfig{Name: "st", Path: root}, dbPath, embOn, rer, config.HostPathMapper{})
	st3, err := k2.Status(ctx)
	if err != nil {
		t.Fatalf("Status with enabled embedder: %v", err)
	}
	if !st3.NeedsFullReembed {
		t.Fatalf("expected NeedsFullReembed=true when vectors are missing for enabled embedder")
	}
	if !st3.Embedder.Enabled || !st3.Embedder.Healthy || st3.Embedder.Model != "embed-v1" {
		t.Fatalf("unexpected enabled embedder health: %+v", st3.Embedder)
	}
}

func TestUpdateConfig_LiveVelaignoreAndClose(t *testing.T) {
	ctx := context.Background()
	root := canonicalTempDir(t)
	otherRoot := canonicalTempDir(t)
	dbPath := filepath.Join(canonicalTempDir(t), "update-close.db")

	writeTestFile(t, root, "RULES.md", "# Rules\n")
	writeTestFile(t, root, "GUIDE.md", "# Guide\n")
	writeTestFile(t, root, "doc.md", "# Doc\nHello.\n")

	k := openTestKB(t, config.KBConfig{
		Name:      "cfgkb",
		Path:      root,
		Summary:   "v1",
		MetaFiles: []string{"RULES.md"},
	}, dbPath, newDisabledEmbedder(), newDisabledReranker(), config.HostPathMapper{})

	// Rejects Name change with ErrInvalidArgument.
	if _, err := k.UpdateConfig(ctx, config.KBConfig{
		Name:      "renamed",
		Path:      root,
		Summary:   "v1",
		MetaFiles: []string{"RULES.md"},
	}); !errors.Is(err, kb.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument on Name change, got: %v", err)
	}

	// Rejects Path change with ErrRootMismatch.
	if _, err := k.UpdateConfig(ctx, config.KBConfig{
		Name:      "cfgkb",
		Path:      otherRoot,
		Summary:   "v1",
		MetaFiles: []string{"RULES.md"},
	}); !errors.Is(err, kb.ErrRootMismatch) {
		t.Fatalf("expected ErrRootMismatch on Path change, got: %v", err)
	}

	// Summary-only update -> ContentScopeChanged == false.
	updSummary, err := k.UpdateConfig(ctx, config.KBConfig{
		Name:      "cfgkb",
		Path:      root,
		Summary:   "v2",
		MetaFiles: []string{"RULES.md"},
	})
	if err != nil {
		t.Fatalf("UpdateConfig summary: %v", err)
	}
	if updSummary.ContentScopeChanged {
		t.Fatalf("expected ContentScopeChanged=false for summary-only update")
	}
	if k.Config().Summary != "v2" {
		t.Fatalf("Summary = %q, want %q", k.Config().Summary, "v2")
	}

	// MetaFiles update -> ContentScopeChanged == true, immediately affects Get and GetMeta.
	updMeta, err := k.UpdateConfig(ctx, config.KBConfig{
		Name:      "cfgkb",
		Path:      root,
		Summary:   "v2",
		MetaFiles: []string{"RULES.md", "GUIDE.md"},
	})
	if err != nil {
		t.Fatalf("UpdateConfig meta_files: %v", err)
	}
	if !updMeta.ContentScopeChanged {
		t.Fatalf("expected ContentScopeChanged=true when MetaFiles changed")
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "GUIDE.md"}); !errors.Is(err, kb.ErrMetaFile) {
		t.Fatalf("expected ErrMetaFile for newly declared meta file, got: %v", err)
	}

	// Live .velaignore edit takes effect immediately on Get, GetMeta, Status without UpdateConfig or Sync.
	writeTestFile(t, root, scope.DefaultIgnoreFile, "doc.md\n")
	if _, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"}); !errors.Is(err, kb.ErrIgnored) {
		t.Fatalf("expected ErrIgnored after live .velaignore edit, got: %v", err)
	}
	st, err := k.Status(ctx)
	if err != nil {
		t.Fatalf("Status after live .velaignore edit: %v", err)
	}
	if st.Pending.Total != 0 {
		t.Fatalf("expected ignored doc.md excluded from Status.Pending, got: %+v", st.Pending)
	}

	// Close idempotency & post-close ErrClosed (except Config()).
	if err := k.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := k.Close(); err != nil {
		t.Fatalf("second Close (idempotent): %v", err)
	}

	// DB file must remain on disk after Close.
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected DB file to persist on disk after Close: %v", err)
	}

	// Config() remains callable after Close.
	if cfg := k.Config(); cfg.Name != "cfgkb" || cfg.Summary != "v2" {
		t.Fatalf("Config() after Close returned unexpected value: %+v", cfg)
	}

	// All other operations must return ErrClosed.
	if _, err := k.DocCount(ctx); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("DocCount after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.GetMeta(ctx); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("GetMeta after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.List(ctx, kb.ListRequest{}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("List after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "doc.md"}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("Get after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.Status(ctx); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("Status after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.Search(ctx, retrieval.SearchRequest{Question: "hello"}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("Search after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.Sync(ctx, kb.SyncOptions{}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("Sync after Close: got %v, want ErrClosed", err)
	}
	if _, err := k.UpdateConfig(ctx, config.KBConfig{Name: "cfgkb", Path: root}); !errors.Is(err, kb.ErrClosed) {
		t.Fatalf("UpdateConfig after Close: got %v, want ErrClosed", err)
	}
}
