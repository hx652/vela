package harbor_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/scope"
)

// --- Controllable fake inference clients ---

type fakeEmbedder struct {
	mu           sync.Mutex
	enabled      bool
	fingerprint  string
	model        string
	onEmbedBatch func(ctx context.Context, texts []string) ([][]float32, error)
}

var _ infer.Embedder = (*fakeEmbedder)(nil)

func newFakeEmbedder(enabled bool) *fakeEmbedder {
	fp := ""
	model := ""
	if enabled {
		model = "fake-embed-v1"
		fp = infer.CoordinateFingerprint("fake-embedder", model)
	}
	return &fakeEmbedder{
		enabled:     enabled,
		fingerprint: fp,
		model:       model,
	}
}

func (e *fakeEmbedder) Enabled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.enabled
}

func (e *fakeEmbedder) Fingerprint() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.enabled {
		return ""
	}
	return e.fingerprint
}

func (e *fakeEmbedder) SetOnEmbedBatch(fn func(ctx context.Context, texts []string) ([][]float32, error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onEmbedBatch = fn
}

func (e *fakeEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	enabled := e.enabled
	e.mu.Unlock()
	if !enabled {
		return nil, infer.ErrDisabled
	}
	return deterministicUnitVec(text), nil
}

func (e *fakeEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	enabled := e.enabled
	hook := e.onEmbedBatch
	e.mu.Unlock()
	if !enabled {
		return nil, infer.ErrDisabled
	}
	if hook != nil {
		return hook(ctx, texts)
	}
	if len(texts) == 0 {
		return nil, nil
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = deterministicUnitVec(text)
	}
	return out, nil
}

func (e *fakeEmbedder) Health(ctx context.Context) infer.HealthStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.enabled {
		return infer.HealthStatus{Enabled: false, Healthy: false}
	}
	return infer.HealthStatus{
		Enabled:   true,
		Healthy:   true,
		Model:     e.model,
		LatencyMs: 1,
	}
}

func deterministicUnitVec(text string) []float32 {
	v := []float32{1, 0.5, 0.25, 0.125}
	for i, b := range []byte(text) {
		v[i%len(v)] += float32(b%17+1) * 0.05
	}
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	norm := float32(math.Sqrt(sum))
	for i := range v {
		v[i] /= norm
	}
	return v
}

type fakeReranker struct {
	mu      sync.Mutex
	enabled bool
	model   string
}

var _ infer.Reranker = (*fakeReranker)(nil)

func newFakeReranker(enabled bool) *fakeReranker {
	model := ""
	if enabled {
		model = "fake-rerank-v1"
	}
	return &fakeReranker{
		enabled: enabled,
		model:   model,
	}
}

func (r *fakeReranker) Enabled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.enabled
}

func (r *fakeReranker) Rerank(ctx context.Context, query string, documents []string) ([]infer.RerankScore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	enabled := r.enabled
	r.mu.Unlock()
	if !enabled {
		return nil, infer.ErrDisabled
	}
	if len(documents) == 0 {
		return nil, nil
	}
	out := make([]infer.RerankScore, len(documents))
	for i := range documents {
		out[i] = infer.RerankScore{
			Index:    i,
			RawScore: 2.0 - 0.1*float64(i),
		}
	}
	return out, nil
}

func (r *fakeReranker) Health(ctx context.Context) infer.HealthStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return infer.HealthStatus{Enabled: false, Healthy: false}
	}
	return infer.HealthStatus{
		Enabled:   true,
		Healthy:   true,
		Model:     r.model,
		LatencyMs: 1,
	}
}

// --- Test fixtures & YAML helpers ---

type kbYAMLSpec struct {
	Name      string
	Path      string
	Summary   string
	MetaFiles []string
}

func canonicalDir(t *testing.T, dir string) string {
	t.Helper()
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("filepath.Abs(%q): %v", dir, err)
	}
	canon, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("filepath.EvalSymlinks(%q): %v", abs, err)
	}
	return canon
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func writeKBsYAML(t *testing.T, path string, specs []kbYAMLSpec) {
	t.Helper()
	var b strings.Builder
	if len(specs) == 0 {
		b.WriteString("kbs: []\n")
	} else {
		b.WriteString("kbs:\n")
		for _, s := range specs {
			fmt.Fprintf(&b, "  - name: %q\n", s.Name)
			fmt.Fprintf(&b, "    path: %q\n", s.Path)
			fmt.Fprintf(&b, "    summary: %q\n", s.Summary)
			if len(s.MetaFiles) == 0 {
				b.WriteString("    meta_files: []\n")
			} else {
				b.WriteString("    meta_files:\n")
				for _, mf := range s.MetaFiles {
					fmt.Fprintf(&b, "      - %q\n", mf)
				}
			}
		}
	}
	writeFile(t, path, b.String())
}

func assertDBFilesNotExist(t *testing.T, indexDir, kbName string) {
	t.Helper()
	for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
		p := filepath.Join(indexDir, kbName+suffix)
		_, err := os.Stat(p)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %q to be deleted, got stat err=%v", p, err)
		}
	}
}

func assertUnknownKBError(t *testing.T, op string, err error) {
	t.Helper()
	if !errors.Is(err, harbor.ErrUnknownKB) {
		t.Errorf("%s: got err=%v, want errors.Is(_, harbor.ErrUnknownKB)", op, err)
		return
	}
	if !strings.Contains(strings.ToLower(err.Error()), "list_kbs") {
		t.Errorf("%s: ErrUnknownKB message %q should guide caller to call list_kbs", op, err.Error())
	}
}

func assertNonNilReloadSlices(t *testing.T, res harbor.ReloadResult) {
	t.Helper()
	if res.Added == nil {
		t.Errorf("ReloadResult.Added is nil, want non-nil slice")
	}
	if res.Removed == nil {
		t.Errorf("ReloadResult.Removed is nil, want non-nil slice")
	}
	if res.Updated == nil {
		t.Errorf("ReloadResult.Updated is nil, want non-nil slice")
	}
	if res.ContentScopeChanged == nil {
		t.Errorf("ReloadResult.ContentScopeChanged is nil, want non-nil slice")
	}
}

// --- Open tests ---

func TestOpen_MultiKB_NoAutoSync(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "nested", "index") // does not exist yet; Open must ensure it
	alphaDir := filepath.Join(base, "alpha")
	betaDir := filepath.Join(base, "beta")

	writeFile(t, filepath.Join(alphaDir, "RULES.md"), "# Alpha Rules\nFollow conventions.\n")
	writeFile(t, filepath.Join(alphaDir, "guide.md"), "# Alpha Guide\nAlpha content body.\n")
	writeFile(t, filepath.Join(betaDir, "notes.md"), "# Beta Notes\nBeta content body.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha KB", MetaFiles: []string{"RULES.md"}},
		{Name: "beta", Path: betaDir, Summary: "Beta KB"},
	})

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(true),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	if info, err := os.Stat(indexDir); err != nil || !info.IsDir() {
		t.Fatalf("expected IndexDir %q to exist as directory, err=%v", indexDir, err)
	}

	// Verify roster order and no auto-sync on startup (DocCount == 0).
	listed, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs: %v", err)
	}
	if len(listed.KBs) != 2 {
		t.Fatalf("ListKBs len = %d, want 2", len(listed.KBs))
	}
	if listed.KBs[0].Name != "alpha" || listed.KBs[0].Summary != "Alpha KB" || listed.KBs[0].DocCount != 0 {
		t.Errorf("KBs[0] = %+v, want alpha with DocCount=0", listed.KBs[0])
	}
	if !slices.Equal(listed.KBs[0].MetaFiles, []string{"RULES.md"}) {
		t.Errorf("KBs[0].MetaFiles = %v, want [RULES.md]", listed.KBs[0].MetaFiles)
	}
	if listed.KBs[1].Name != "beta" || listed.KBs[1].Summary != "Beta KB" || listed.KBs[1].DocCount != 0 {
		t.Errorf("KBs[1] = %+v, want beta with DocCount=0", listed.KBs[1])
	}
	if listed.KBs[1].MetaFiles == nil || len(listed.KBs[1].MetaFiles) != 0 {
		t.Errorf("KBs[1].MetaFiles = %#v, want non-nil empty slice", listed.KBs[1].MetaFiles)
	}

	// Search before Sync must return kb.ErrNotSynced (confirming no auto-sync).
	if _, err := h.Search(ctx, "alpha", retrieval.SearchRequest{Question: "Alpha"}); !errors.Is(err, kb.ErrNotSynced) {
		t.Errorf("Search before Sync: got err=%v, want kb.ErrNotSynced", err)
	}

	// Sync only alpha; beta stays at 0 docs.
	syncRes, err := h.Sync(ctx, "alpha", kb.SyncOptions{})
	if err != nil {
		t.Fatalf("Sync(alpha): %v", err)
	}
	if syncRes.Added != 1 {
		t.Errorf("Sync(alpha).Added = %d, want 1", syncRes.Added)
	}

	listed, err = h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs after sync: %v", err)
	}
	if listed.KBs[0].DocCount != 1 || listed.KBs[1].DocCount != 0 {
		t.Errorf("DocCounts = [%d, %d], want [1, 0]", listed.KBs[0].DocCount, listed.KBs[1].DocCount)
	}
}

func TestOpen_EmptyKBsYAML(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, nil)

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(false),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open(empty): %v", err)
	}
	defer func() { _ = h.Close() }()

	listed, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs: %v", err)
	}
	if listed.KBs == nil || len(listed.KBs) != 0 {
		t.Fatalf("ListKBs.KBs = %#v, want non-nil empty slice", listed.KBs)
	}

	_, err = h.Status(ctx, "any")
	assertUnknownKBError(t, "Status(any)", err)
}

func TestOpen_InvalidKBsYAML_FailFast(t *testing.T) {
	ctx := context.Background()

	t.Run("syntax error", func(t *testing.T) {
		base := canonicalDir(t, t.TempDir())
		kbsPath := filepath.Join(base, "kbs.yaml")
		writeFile(t, kbsPath, "kbs:\n  - name: [broken\n")

		h, err := harbor.Open(ctx, harbor.Options{
			ServerConfig:  config.ServerConfig{IndexDir: filepath.Join(base, "index")},
			KBsConfigPath: kbsPath,
			Embedder:      newFakeEmbedder(false),
			Reranker:      newFakeReranker(false),
		})
		if err == nil {
			_ = h.Close()
			t.Fatal("expected error for invalid YAML syntax, got nil")
		}
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("got err=%v, want errors.Is(_, config.ErrInvalidConfig)", err)
		}
	})

	t.Run("missing kb directory", func(t *testing.T) {
		base := canonicalDir(t, t.TempDir())
		kbsPath := filepath.Join(base, "kbs.yaml")
		writeKBsYAML(t, kbsPath, []kbYAMLSpec{
			{Name: "missing", Path: filepath.Join(base, "does-not-exist"), Summary: "missing"},
		})

		h, err := harbor.Open(ctx, harbor.Options{
			ServerConfig:  config.ServerConfig{IndexDir: filepath.Join(base, "index")},
			KBsConfigPath: kbsPath,
			Embedder:      newFakeEmbedder(false),
			Reranker:      newFakeReranker(false),
		})
		if err == nil {
			_ = h.Close()
			t.Fatal("expected error for missing KB directory, got nil")
		}
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("got err=%v, want errors.Is(_, config.ErrInvalidConfig)", err)
		}
	})

	t.Run("invalid host path map", func(t *testing.T) {
		base := canonicalDir(t, t.TempDir())
		kbsPath := filepath.Join(base, "kbs.yaml")
		writeKBsYAML(t, kbsPath, nil)

		h, err := harbor.Open(ctx, harbor.Options{
			ServerConfig: config.ServerConfig{
				IndexDir: filepath.Join(base, "index"),
				HostPathMap: []config.PathMapping{
					{ContainerPrefix: "relative/not-abs", HostPrefix: "/host"},
				},
			},
			KBsConfigPath: kbsPath,
			Embedder:      newFakeEmbedder(false),
			Reranker:      newFakeReranker(false),
		})
		if err == nil {
			_ = h.Close()
			t.Fatal("expected error for invalid HostPathMap, got nil")
		}
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("got err=%v, want errors.Is(_, config.ErrInvalidConfig)", err)
		}
	})

	t.Run("partial open failure cleans up earlier KB", func(t *testing.T) {
		base := canonicalDir(t, t.TempDir())
		indexDir := filepath.Join(base, "index")
		goodDir := filepath.Join(base, "good")
		badDir := filepath.Join(base, "bad")

		writeFile(t, filepath.Join(goodDir, "doc.md"), "# Good\nContent.\n")
		writeFile(t, filepath.Join(badDir, "RULES.md"), "# Bad\n")
		writeFile(t, filepath.Join(badDir, scope.DefaultIgnoreFile), "RULES.md\n")

		kbsPath := filepath.Join(base, "kbs.yaml")
		writeKBsYAML(t, kbsPath, []kbYAMLSpec{
			{Name: "good", Path: goodDir, Summary: "Good"},
			{Name: "bad", Path: badDir, Summary: "Bad", MetaFiles: []string{"RULES.md"}},
		})

		h, err := harbor.Open(ctx, harbor.Options{
			ServerConfig:  config.ServerConfig{IndexDir: indexDir},
			KBsConfigPath: kbsPath,
			Embedder:      newFakeEmbedder(false),
			Reranker:      newFakeReranker(false),
		})
		if err == nil {
			_ = h.Close()
			t.Fatal("expected error on .velaignore conflict, got nil")
		}
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Errorf("got err=%v, want errors.Is(_, scope.ErrMetaIgnoredConflict)", err)
		}
	})
}

// --- Routing, ListKBs defensive copies, and HostPath mapping ---

func TestRouting_UnknownKB_ListKBsDefensiveCopy_HostPathMap(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	alphaDir := filepath.Join(base, "kbs", "alpha")

	writeFile(t, filepath.Join(alphaDir, "META.md"), "# Meta\nConventions here.\n")
	writeFile(t, filepath.Join(alphaDir, "assets", "diagram.png"), "png-bytes")
	writeFile(t, filepath.Join(alphaDir, "doc.md"), "# Doc Title\nSee [diagram](assets/diagram.png).\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha", MetaFiles: []string{"META.md"}},
	})

	hostRoot := "/host-mapped-root"
	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig: config.ServerConfig{
			IndexDir: indexDir,
			HostPathMap: []config.PathMapping{
				{ContainerPrefix: filepath.Join(base, "kbs"), HostPrefix: hostRoot},
			},
		},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	// Unknown KB returns ErrUnknownKB with list_kbs guidance across all 6 routed operations.
	_, err = h.GetMeta(ctx, "no-such-kb")
	assertUnknownKBError(t, "GetMeta", err)
	_, err = h.List(ctx, "no-such-kb", kb.ListRequest{})
	assertUnknownKBError(t, "List", err)
	_, err = h.Search(ctx, "no-such-kb", retrieval.SearchRequest{Question: "hello"})
	assertUnknownKBError(t, "Search", err)
	_, err = h.Get(ctx, "no-such-kb", kb.GetRequest{Path: "doc.md"})
	assertUnknownKBError(t, "Get", err)
	_, err = h.Status(ctx, "no-such-kb")
	assertUnknownKBError(t, "Status", err)
	_, err = h.Sync(ctx, "no-such-kb", kb.SyncOptions{})
	assertUnknownKBError(t, "Sync", err)

	// ListKBs defensive copy check: mutating returned slices must not affect Harbor state.
	first, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs(1): %v", err)
	}
	first.KBs[0].MetaFiles[0] = "CORRUPTED.md"
	first.KBs[0].Name = "CORRUPTED"

	second, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs(2): %v", err)
	}
	if second.KBs[0].Name != "alpha" {
		t.Errorf("KB name mutated via ListKBs result: got %q, want alpha", second.KBs[0].Name)
	}
	if !slices.Equal(second.KBs[0].MetaFiles, []string{"META.md"}) {
		t.Errorf("MetaFiles mutated via ListKBs result: got %v, want [META.md]", second.KBs[0].MetaFiles)
	}

	// HostPath mapping across GetMeta, Get (doc + attachment), and Status.
	metaRes, err := h.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if len(metaRes.Files) != 1 || metaRes.Files[0].HostPath != filepath.Join(hostRoot, "alpha", "META.md") {
		t.Errorf("GetMeta HostPath = %+v, want %q", metaRes.Files, filepath.Join(hostRoot, "alpha", "META.md"))
	}

	getRes, err := h.Get(ctx, "alpha", kb.GetRequest{Path: "doc.md"})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	wantDocHost := filepath.Join(hostRoot, "alpha", "doc.md")
	if getRes.HostPath != wantDocHost {
		t.Errorf("Get.HostPath = %q, want %q", getRes.HostPath, wantDocHost)
	}
	if len(getRes.Attachments) != 1 || !getRes.Attachments[0].Exists {
		t.Fatalf("Get.Attachments = %+v, want 1 existing attachment", getRes.Attachments)
	}
	wantAttHost := filepath.Join(hostRoot, "alpha", "assets", "diagram.png")
	if getRes.Attachments[0].HostPath != wantAttHost {
		t.Errorf("Attachment.HostPath = %q, want %q", getRes.Attachments[0].HostPath, wantAttHost)
	}

	statusRes, err := h.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	wantRootHost := filepath.Join(hostRoot, "alpha")
	if statusRes.HostPath != wantRootHost {
		t.Errorf("Status.HostPath = %q, want %q", statusRes.HostPath, wantRootHost)
	}
}

// --- Reload pre-publish failure ---

func TestReload_PrePublishFailures_KeepExistingRosterIntact(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	alphaDir := filepath.Join(base, "alpha")
	betaDir := filepath.Join(base, "beta")

	writeFile(t, filepath.Join(alphaDir, "a.md"), "# Alpha A\nUnique alpha content.\n")
	writeFile(t, filepath.Join(betaDir, "b.md"), "# Beta B\nUnique beta content.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	validSpecs := []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha Orig"},
		{Name: "beta", Path: betaDir, Summary: "Beta Orig"},
	}
	writeKBsYAML(t, kbsPath, validSpecs)

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(alpha): %v", err)
	}

	assertRosterIntact := func(t *testing.T, phase string) {
		t.Helper()
		listed, err := h.ListKBs(ctx)
		if err != nil {
			t.Fatalf("%s: ListKBs failed: %v", phase, err)
		}
		if len(listed.KBs) != 2 || listed.KBs[0].Name != "alpha" || listed.KBs[0].Summary != "Alpha Orig" || listed.KBs[1].Name != "beta" {
			t.Fatalf("%s: roster corrupted: %+v", phase, listed.KBs)
		}
		if _, err := h.Get(ctx, "alpha", kb.GetRequest{Path: "a.md"}); err != nil {
			t.Errorf("%s: Get(alpha, a.md) failed: %v", phase, err)
		}
		if _, err := h.Search(ctx, "alpha", retrieval.SearchRequest{Question: "Unique alpha"}); err != nil {
			t.Errorf("%s: Search(alpha) failed: %v", phase, err)
		}
		if _, err := h.Get(ctx, "beta", kb.GetRequest{Path: "b.md"}); err != nil {
			t.Errorf("%s: Get(beta, b.md) failed: %v", phase, err)
		}
	}

	// 1. YAML syntax error.
	writeFile(t, kbsPath, "kbs:\n  - name: [bad-yaml\n")
	if _, err := h.Reload(ctx); err == nil || !errors.Is(err, config.ErrInvalidConfig) || errors.Is(err, harbor.ErrReloadCleanup) {
		t.Fatalf("Reload(syntax error): got err=%v, want config.ErrInvalidConfig (not ErrReloadCleanup)", err)
	}
	assertRosterIntact(t, "after syntax error")

	// 2. Missing directory for a newly added KB (even while changing alpha's summary).
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha Mutated"},
		{Name: "ghost", Path: filepath.Join(base, "no-such-dir"), Summary: "Ghost"},
	})
	if _, err := h.Reload(ctx); err == nil || !errors.Is(err, config.ErrInvalidConfig) || errors.Is(err, harbor.ErrReloadCleanup) {
		t.Fatalf("Reload(missing dir): got err=%v, want config.ErrInvalidConfig (not ErrReloadCleanup)", err)
	}
	assertRosterIntact(t, "after missing dir")

	// 3. .velaignore vs meta_files conflict on an updated KB.
	writeFile(t, filepath.Join(alphaDir, scope.DefaultIgnoreFile), "a.md\n")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha Conflict", MetaFiles: []string{"a.md"}},
		{Name: "beta", Path: betaDir, Summary: "Beta Orig"},
	})
	if _, err := h.Reload(ctx); err == nil || !errors.Is(err, scope.ErrMetaIgnoredConflict) || errors.Is(err, harbor.ErrReloadCleanup) {
		t.Fatalf("Reload(.velaignore conflict): got err=%v, want scope.ErrMetaIgnoredConflict (not ErrReloadCleanup)", err)
	}
	// Clean up .velaignore and verify roster is still intact.
	_ = os.Remove(filepath.Join(alphaDir, scope.DefaultIgnoreFile))
	assertRosterIntact(t, "after .velaignore conflict")
}

// --- Reload diff & scope change timeline ---

func TestReload_Add_SummaryUpdate_MetaFilesScopeTimeline_Remove(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	alphaDir := filepath.Join(base, "alpha")
	betaDir := filepath.Join(base, "beta")

	writeFile(t, filepath.Join(alphaDir, "a.md"), "# Doc A\nquasarprotocol alpha special document.\n")
	writeFile(t, filepath.Join(alphaDir, "b.md"), "# Doc B\nnebulaengine remaining content document.\n")
	writeFile(t, filepath.Join(betaDir, "beta.md"), "# Beta Doc\nBeta content.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v1"},
	})

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(alpha): %v", err)
	}

	// Step 1: Add new KB (beta).
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v1"},
		{Name: "beta", Path: betaDir, Summary: "Beta v1"},
	})
	relAdd, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload(add): %v", err)
	}
	assertNonNilReloadSlices(t, relAdd)
	if !slices.Equal(relAdd.Added, []string{"beta"}) || len(relAdd.Removed) != 0 || len(relAdd.Updated) != 0 || len(relAdd.ContentScopeChanged) != 0 {
		t.Fatalf("Reload(add) = %+v, want Added=[beta] and others empty", relAdd)
	}
	if _, err := h.Sync(ctx, "beta", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(beta): %v", err)
	}

	// Step 2: Summary-only change on alpha -> Updated=[alpha], ContentScopeChanged empty.
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v2 summary"},
		{Name: "beta", Path: betaDir, Summary: "Beta v1"},
	})
	relSummary, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload(summary): %v", err)
	}
	assertNonNilReloadSlices(t, relSummary)
	if !slices.Equal(relSummary.Updated, []string{"alpha"}) || len(relSummary.ContentScopeChanged) != 0 || len(relSummary.Added) != 0 || len(relSummary.Removed) != 0 {
		t.Fatalf("Reload(summary) = %+v, want Updated=[alpha], ContentScopeChanged=[]", relSummary)
	}
	listed, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs: %v", err)
	}
	if listed.KBs[0].Summary != "Alpha v2 summary" {
		t.Errorf("ListKBs alpha summary = %q, want %q", listed.KBs[0].Summary, "Alpha v2 summary")
	}

	// Step 3: MetaFiles change — move synced a.md into alpha's meta_files.
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v2 summary", MetaFiles: []string{"a.md"}},
		{Name: "beta", Path: betaDir, Summary: "Beta v1"},
	})
	relMeta, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload(meta_files): %v", err)
	}
	assertNonNilReloadSlices(t, relMeta)
	if !slices.Equal(relMeta.Updated, []string{"alpha"}) || !slices.Equal(relMeta.ContentScopeChanged, []string{"alpha"}) {
		t.Fatalf("Reload(meta_files) = %+v, want Updated=[alpha] and ContentScopeChanged=[alpha]", relMeta)
	}

	// Immediately after Reload (before next Sync):
	// 3a. GetMeta immediately reads a.md.
	metaRes, err := h.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("GetMeta(alpha): %v", err)
	}
	if len(metaRes.Files) != 1 || metaRes.Files[0].Path != "a.md" || !strings.Contains(metaRes.Files[0].Content, "quasarprotocol") {
		t.Errorf("GetMeta(alpha) = %+v, want a.md content", metaRes.Files)
	}

	// 3b. Get immediately rejects a.md with kb.ErrMetaFile.
	if _, err := h.Get(ctx, "alpha", kb.GetRequest{Path: "a.md"}); !errors.Is(err, kb.ErrMetaFile) {
		t.Errorf("Get(alpha, a.md) after meta_files reload: got err=%v, want kb.ErrMetaFile", err)
	}

	// 3c. Status sees pending deletion of a.md.
	statusBeforeSync, err := h.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status(alpha): %v", err)
	}
	if !slices.Contains(statusBeforeSync.Pending.Deleted, "a.md") || statusBeforeSync.Pending.Total < 1 {
		t.Errorf("Status(alpha).Pending = %+v, want a.md in Pending.Deleted", statusBeforeSync.Pending)
	}

	// 3d. List keeps old snapshot (a.md still present) until next Sync.
	listBeforeSync, err := h.List(ctx, "alpha", kb.ListRequest{})
	if err != nil {
		t.Fatalf("List(alpha) before sync: %v", err)
	}
	if listBeforeSync.Total != 2 {
		t.Errorf("List(alpha).Total before sync = %d, want 2 (old snapshot)", listBeforeSync.Total)
	}

	// 3e. Search keeps old snapshot (a.md still searchable) until next Sync.
	searchBeforeSync, err := h.Search(ctx, "alpha", retrieval.SearchRequest{Question: "quasarprotocol"})
	if err != nil {
		t.Fatalf("Search(alpha) before sync: %v", err)
	}
	foundA := false
	for _, hit := range searchBeforeSync.Hits {
		if hit.Path == "a.md" {
			foundA = true
		}
	}
	if !foundA {
		t.Errorf("Search(alpha) before sync did not return a.md from old snapshot; hits=%+v", searchBeforeSync.Hits)
	}

	// 3f. Next Sync reconciles snapshot: removes a.md from List and Search.
	syncAfterMeta, err := h.Sync(ctx, "alpha", kb.SyncOptions{})
	if err != nil {
		t.Fatalf("Sync(alpha) after meta_files change: %v", err)
	}
	if syncAfterMeta.Deleted != 1 {
		t.Errorf("Sync(alpha).Deleted = %d, want 1", syncAfterMeta.Deleted)
	}
	listAfterSync, err := h.List(ctx, "alpha", kb.ListRequest{})
	if err != nil {
		t.Fatalf("List(alpha) after sync: %v", err)
	}
	if listAfterSync.Total != 1 || len(listAfterSync.Docs) != 1 || listAfterSync.Docs[0].Path != "b.md" {
		t.Errorf("List(alpha) after sync = %+v, want only b.md", listAfterSync)
	}
	searchAfterSync, err := h.Search(ctx, "alpha", retrieval.SearchRequest{Question: "quasarprotocol"})
	if err != nil {
		t.Fatalf("Search(alpha) after sync: %v", err)
	}
	for _, hit := range searchAfterSync.Hits {
		if hit.Path == "a.md" {
			t.Errorf("Search(alpha) after sync still returned a.md: %+v", searchAfterSync.Hits)
		}
	}
	statusAfterSync, err := h.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status(alpha) after sync: %v", err)
	}
	if statusAfterSync.Pending.Total != 0 || statusAfterSync.IndexedDocs != 1 {
		t.Errorf("Status(alpha) after sync: IndexedDocs=%d Pending=%+v, want 1 doc and 0 pending", statusAfterSync.IndexedDocs, statusAfterSync.Pending)
	}

	// Step 4: Remove KB (beta) -> Removed=[beta], immediate ErrUnknownKB, .db/-wal/-shm deleted before Reload returns.
	betaDB := filepath.Join(indexDir, "beta.db")
	if _, err := os.Stat(betaDB); err != nil {
		t.Fatalf("expected %q to exist before removal, err=%v", betaDB, err)
	}

	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v2 summary", MetaFiles: []string{"a.md"}},
	})
	relRemove, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload(remove beta): %v", err)
	}
	assertNonNilReloadSlices(t, relRemove)
	if !slices.Equal(relRemove.Removed, []string{"beta"}) || len(relRemove.Added) != 0 || len(relRemove.Updated) != 0 {
		t.Fatalf("Reload(remove beta) = %+v, want Removed=[beta]", relRemove)
	}

	assertDBFilesNotExist(t, indexDir, "beta")

	_, err = h.List(ctx, "beta", kb.ListRequest{})
	assertUnknownKBError(t, "List(beta) after removal", err)
	_, err = h.Status(ctx, "beta")
	assertUnknownKBError(t, "Status(beta) after removal", err)
}

// --- Fast remove + recreate same KB name (-race) ---

func TestReload_FastRemoveAndRecreateSameName_NoGhostRace(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	oldDir := filepath.Join(base, "ephemeral-old")
	newDir := filepath.Join(base, "ephemeral-new")

	writeFile(t, filepath.Join(oldDir, "old.md"), "# Old Doc\noldghostmarker content.\n")
	writeFile(t, filepath.Join(newDir, "new.md"), "# New Doc\nfreshmarker content.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "ephemeral", Path: oldDir, Summary: "Old"},
	})

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	if _, err := h.Sync(ctx, "ephemeral", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(old): %v", err)
	}
	if _, err := h.Search(ctx, "ephemeral", retrieval.SearchRequest{Question: "oldghostmarker"}); err != nil {
		t.Fatalf("Search(old): %v", err)
	}

	// Run concurrent readers during remove + immediate recreate to verify race safety.
	var stopReaders atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopReaders.Load() {
				if _, err := h.ListKBs(ctx); err != nil {
					errCh <- fmt.Errorf("concurrent ListKBs: %w", err)
					return
				}
				if _, err := h.List(ctx, "ephemeral", kb.ListRequest{}); err != nil && !errors.Is(err, harbor.ErrUnknownKB) && !errors.Is(err, kb.ErrClosed) {
					errCh <- fmt.Errorf("concurrent List: %w", err)
					return
				}
				if _, err := h.Status(ctx, "ephemeral"); err != nil && !errors.Is(err, harbor.ErrUnknownKB) && !errors.Is(err, kb.ErrClosed) {
					errCh <- fmt.Errorf("concurrent Status: %w", err)
					return
				}
			}
		}()
	}

	// Remove ephemeral.
	writeKBsYAML(t, kbsPath, nil)
	relRemove, err := h.Reload(ctx)
	if err != nil {
		stopReaders.Store(true)
		wg.Wait()
		t.Fatalf("Reload(remove): %v", err)
	}
	if !slices.Equal(relRemove.Removed, []string{"ephemeral"}) {
		stopReaders.Store(true)
		wg.Wait()
		t.Fatalf("Reload(remove) = %+v, want Removed=[ephemeral]", relRemove)
	}
	assertDBFilesNotExist(t, indexDir, "ephemeral")

	// Immediately recreate ephemeral with same name at newDir.
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "ephemeral", Path: newDir, Summary: "New"},
	})
	relRecreate, err := h.Reload(ctx)
	stopReaders.Store(true)
	wg.Wait()
	close(errCh)
	for rErr := range errCh {
		t.Fatal(rErr)
	}
	if err != nil {
		t.Fatalf("Reload(recreate): %v", err)
	}
	if !slices.Equal(relRecreate.Added, []string{"ephemeral"}) {
		t.Fatalf("Reload(recreate) = %+v, want Added=[ephemeral]", relRecreate)
	}

	// Must be a clean fresh DB: 0 docs, Search returns ErrNotSynced.
	listed, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs: %v", err)
	}
	if len(listed.KBs) != 1 || listed.KBs[0].DocCount != 0 || listed.KBs[0].Summary != "New" {
		t.Fatalf("ListKBs after recreate = %+v, want ephemeral with DocCount=0", listed.KBs)
	}
	if _, err := h.Search(ctx, "ephemeral", retrieval.SearchRequest{Question: "oldghostmarker"}); !errors.Is(err, kb.ErrNotSynced) {
		t.Errorf("Search after recreate before sync: got err=%v, want kb.ErrNotSynced", err)
	}

	// After Sync, only new.md exists — zero ghost data from old.md.
	if _, err := h.Sync(ctx, "ephemeral", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(recreated): %v", err)
	}
	docs, err := h.List(ctx, "ephemeral", kb.ListRequest{})
	if err != nil {
		t.Fatalf("List(recreated): %v", err)
	}
	if docs.Total != 1 || len(docs.Docs) != 1 || docs.Docs[0].Path != "new.md" {
		t.Errorf("List(recreated) = %+v, want only new.md", docs)
	}
}

// --- Same-name root-path change (success and ErrReloadReplace) ---

func TestReload_SameNameRootPathChange_Success(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	root1 := filepath.Join(base, "root1")
	root2 := filepath.Join(base, "root2")

	writeFile(t, filepath.Join(root1, "doc1.md"), "# Doc 1\nFrom root1.\n")
	writeFile(t, filepath.Join(root2, "doc2.md"), "# Doc 2\nFrom root2.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: root1, Summary: "Alpha"},
	})

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(root1): %v", err)
	}

	// Change alpha's root path from root1 to root2.
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: root2, Summary: "Alpha"},
	})
	res, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload(root change): %v", err)
	}
	assertNonNilReloadSlices(t, res)
	if !slices.Equal(res.Updated, []string{"alpha"}) || !slices.Equal(res.ContentScopeChanged, []string{"alpha"}) {
		t.Fatalf("Reload(root change) = %+v, want Updated=[alpha] and ContentScopeChanged=[alpha]", res)
	}
	if len(res.Added) != 0 || len(res.Removed) != 0 {
		t.Fatalf("Reload(root change) = %+v, want Added=[] Removed=[]", res)
	}

	// Fresh DB at root2: unsynced until next Sync.
	st, err := h.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status(alpha): %v", err)
	}
	if st.RootPath != root2 {
		t.Errorf("Status.RootPath = %q, want %q", st.RootPath, root2)
	}
	if st.IndexedDocs != 0 || !slices.Contains(st.Pending.Added, "doc2.md") {
		t.Errorf("Status(alpha) after root change = %+v, want 0 indexed docs and doc2.md pending", st)
	}
	if _, err := h.Search(ctx, "alpha", retrieval.SearchRequest{Question: "root1"}); !errors.Is(err, kb.ErrNotSynced) {
		t.Errorf("Search after root change before sync: got err=%v, want kb.ErrNotSynced", err)
	}

	if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(root2): %v", err)
	}
	listed, err := h.List(ctx, "alpha", kb.ListRequest{})
	if err != nil {
		t.Fatalf("List(root2): %v", err)
	}
	if listed.Total != 1 || len(listed.Docs) != 1 || listed.Docs[0].Path != "doc2.md" {
		t.Errorf("List(root2) = %+v, want only doc2.md", listed)
	}
}

func TestReload_SameNameRootPathChange_ReopenFailure_ErrReloadReplace(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	root1 := filepath.Join(base, "root1")
	root2 := filepath.Join(base, "root2")
	betaDir := filepath.Join(base, "beta")

	writeFile(t, filepath.Join(root1, "doc1.md"), "# Doc 1\nContent for sync.\n")
	writeFile(t, filepath.Join(root2, "doc2.md"), "# Doc 2\nContent at root2.\n")
	writeFile(t, filepath.Join(betaDir, "beta.md"), "# Beta\nMust stay online.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: root1, Summary: "Alpha"},
		{Name: "beta", Path: betaDir, Summary: "Beta"},
	})

	emb := newFakeEmbedder(true)
	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      emb,
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	// Hold an in-flight Sync on alpha. When Reload enters Phase 2 to take old
	// alpha offline, it cancels this Sync and waits for it to drain before
	// deleting alpha.db and calling kb.Open on root2. At that exact moment
	// (strictly after Phase 1 validation passed and before kb.Open on root2),
	// write an invalid .velaignore into root2 so kb.Open fails deterministically.
	syncStarted := make(chan struct{})
	var once sync.Once
	emb.SetOnEmbedBatch(func(callCtx context.Context, texts []string) ([][]float32, error) {
		once.Do(func() { close(syncStarted) })
		<-callCtx.Done()
		writeFile(t, filepath.Join(root2, scope.DefaultIgnoreFile), "!unsupported-negation\n")
		return nil, callCtx.Err()
	})

	syncDone := make(chan error, 1)
	go func() {
		_, sErr := h.Sync(ctx, "alpha", kb.SyncOptions{})
		syncDone <- sErr
	}()

	select {
	case <-syncStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight Sync to reach EmbedBatch")
	}

	// Update kbs.yaml to replace alpha's root path with root2 (valid during Phase 1).
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: root2, Summary: "Alpha"},
		{Name: "beta", Path: betaDir, Summary: "Beta"},
	})

	res, reloadErr := h.Reload(ctx)
	if reloadErr == nil {
		t.Fatal("expected ErrReloadReplace when replacement kb.Open fails, got nil")
	}
	if !errors.Is(reloadErr, harbor.ErrReloadReplace) {
		t.Fatalf("Reload error = %v, want errors.Is(_, harbor.ErrReloadReplace)", reloadErr)
	}
	assertNonNilReloadSlices(t, res)
	if slices.Contains(res.Updated, "alpha") {
		t.Errorf("ReloadResult.Updated should not contain failed replacement alpha: %+v", res)
	}

	// Wait for the cancelled Sync goroutine to exit cleanly.
	select {
	case <-syncDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled Sync to exit")
	}

	// Old alpha must be offline and its old DB deleted.
	assertDBFilesNotExist(t, indexDir, "alpha")
	_, err = h.Status(ctx, "alpha")
	assertUnknownKBError(t, "Status(alpha) after ErrReloadReplace", err)

	// Other active KBs (beta) must remain available.
	if _, err := h.Get(ctx, "beta", kb.GetRequest{Path: "beta.md"}); err != nil {
		t.Errorf("beta should remain available after alpha ErrReloadReplace: %v", err)
	}

	// Fix root2 and retry Reload: alpha should come back online cleanly.
	emb.SetOnEmbedBatch(nil)
	if err := os.Remove(filepath.Join(root2, scope.DefaultIgnoreFile)); err != nil {
		t.Fatalf("remove bad .velaignore: %v", err)
	}

	retryRes, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("retry Reload after fixing root2: %v", err)
	}
	if !slices.Contains(retryRes.Added, "alpha") {
		t.Errorf("retry ReloadResult = %+v, want alpha in Added", retryRes)
	}
	st, err := h.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status(alpha) after retry Reload: %v", err)
	}
	if st.RootPath != root2 {
		t.Errorf("Status(alpha).RootPath = %q, want %q", st.RootPath, root2)
	}
}

// --- P0 regression tests ---

func TestReload_Phase1PartialFailure_DoesNotMutateLiveKBs(t *testing.T) {
	ctx := context.Background()

	t.Run("second KB prepare failure leaves first KB untouched", func(t *testing.T) {
		base := canonicalDir(t, t.TempDir())
		indexDir := filepath.Join(base, "index")
		alphaDir := filepath.Join(base, "alpha")
		betaDir := filepath.Join(base, "beta")

		writeFile(t, filepath.Join(alphaDir, "a.md"), "# Alpha A\nAlpha content.\n")
		writeFile(t, filepath.Join(alphaDir, "keep.md"), "# Alpha Keep\nStay content.\n")
		writeFile(t, filepath.Join(betaDir, "b.md"), "# Beta B\nBeta content.\n")

		kbsPath := filepath.Join(base, "kbs.yaml")
		writeKBsYAML(t, kbsPath, []kbYAMLSpec{
			{Name: "alpha", Path: alphaDir, Summary: "Alpha v1"},
			{Name: "beta", Path: betaDir, Summary: "Beta v1"},
		})

		h, err := harbor.Open(ctx, harbor.Options{
			ServerConfig:  config.ServerConfig{IndexDir: indexDir},
			KBsConfigPath: kbsPath,
			Embedder:      newFakeEmbedder(true),
			Reranker:      newFakeReranker(false),
		})
		if err != nil {
			t.Fatalf("harbor.Open: %v", err)
		}
		defer func() { _ = h.Close() }()

		if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync(alpha): %v", err)
		}
		if _, err := h.Sync(ctx, "beta", kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync(beta): %v", err)
		}

		// Valid update for alpha, conflicting .velaignore for beta.
		writeFile(t, filepath.Join(betaDir, scope.DefaultIgnoreFile), "b.md\n")
		writeKBsYAML(t, kbsPath, []kbYAMLSpec{
			{Name: "alpha", Path: alphaDir, Summary: "Alpha v2", MetaFiles: []string{"a.md"}},
			{Name: "beta", Path: betaDir, Summary: "Beta v2", MetaFiles: []string{"b.md"}},
		})

		_, err = h.Reload(ctx)
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) || errors.Is(err, harbor.ErrReloadCleanup) {
			t.Fatalf("Reload: got err=%v, want scope.ErrMetaIgnoredConflict (not ErrReloadCleanup)", err)
		}

		// Alpha must remain completely unchanged.
		listed, err := h.ListKBs(ctx)
		if err != nil {
			t.Fatalf("ListKBs: %v", err)
		}
		if listed.KBs[0].Summary != "Alpha v1" || len(listed.KBs[0].MetaFiles) != 0 {
			t.Fatalf("alpha mutated after failed reload: %+v", listed.KBs[0])
		}
		metaRes, err := h.GetMeta(ctx, "alpha")
		if err != nil {
			t.Fatalf("GetMeta(alpha): %v", err)
		}
		if len(metaRes.Files) != 0 {
			t.Errorf("GetMeta(alpha).Files = %+v, want empty", metaRes.Files)
		}
		if _, err := h.Get(ctx, "alpha", kb.GetRequest{Path: "a.md"}); err != nil {
			t.Errorf("Get(alpha, a.md) should still succeed as content doc, got err=%v", err)
		}
		st, err := h.Status(ctx, "alpha")
		if err != nil {
			t.Fatalf("Status(alpha): %v", err)
		}
		if st.Pending.Total != 0 {
			t.Errorf("Status(alpha).Pending = %+v, want 0 pending", st.Pending)
		}
	})

	t.Run("added KB open failure after valid prepare leaves live KB unmutated under concurrent reads", func(t *testing.T) {
		base := canonicalDir(t, t.TempDir())
		indexDir := filepath.Join(base, "index")
		alphaDir := filepath.Join(base, "alpha")
		gammaDir := filepath.Join(base, "gamma")
		otherGammaDir := filepath.Join(base, "gamma-other")

		writeFile(t, filepath.Join(alphaDir, "a.md"), "# Alpha A\nAlpha content.\n")
		writeFile(t, filepath.Join(alphaDir, "keep.md"), "# Alpha Keep\nStay content.\n")
		writeFile(t, filepath.Join(gammaDir, "g.md"), "# Gamma G\nGamma content.\n")
		writeFile(t, filepath.Join(otherGammaDir, "o.md"), "# Other G\nOther content.\n")

		// Seed indexDir/gamma.db with a different root path so gamma's scope
		// validation passes in Phase 1 while kb.Open fails with ErrRootMismatch.
		seedYAML := filepath.Join(base, "seed-gamma.yaml")
		writeKBsYAML(t, seedYAML, []kbYAMLSpec{
			{Name: "gamma", Path: otherGammaDir, Summary: "Seed Gamma"},
		})
		seedH, err := harbor.Open(ctx, harbor.Options{
			ServerConfig:  config.ServerConfig{IndexDir: indexDir},
			KBsConfigPath: seedYAML,
			Embedder:      newFakeEmbedder(false),
			Reranker:      newFakeReranker(false),
		})
		if err != nil {
			t.Fatalf("seed harbor.Open: %v", err)
		}
		if err := seedH.Close(); err != nil {
			t.Fatalf("seed harbor.Close: %v", err)
		}

		kbsPath := filepath.Join(base, "kbs.yaml")
		writeKBsYAML(t, kbsPath, []kbYAMLSpec{
			{Name: "alpha", Path: alphaDir, Summary: "Alpha v1"},
		})

		h, err := harbor.Open(ctx, harbor.Options{
			ServerConfig:  config.ServerConfig{IndexDir: indexDir},
			KBsConfigPath: kbsPath,
			Embedder:      newFakeEmbedder(true),
			Reranker:      newFakeReranker(false),
		})
		if err != nil {
			t.Fatalf("harbor.Open: %v", err)
		}
		defer func() { _ = h.Close() }()

		if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
			t.Fatalf("Sync(alpha): %v", err)
		}

		// Continuously read alpha while Reload prepares alpha and fails opening gamma.
		var stopReaders atomic.Bool
		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stopReaders.Load() {
					if _, gErr := h.Get(ctx, "alpha", kb.GetRequest{Path: "a.md"}); gErr != nil {
						errCh <- fmt.Errorf("concurrent Get(alpha, a.md) observed mutation: %w", gErr)
						return
					}
					mRes, mErr := h.GetMeta(ctx, "alpha")
					if mErr != nil {
						errCh <- fmt.Errorf("concurrent GetMeta(alpha): %w", mErr)
						return
					}
					if len(mRes.Files) != 0 {
						errCh <- fmt.Errorf("concurrent GetMeta(alpha) observed mutated meta_files: %+v", mRes.Files)
						return
					}
				}
			}()
		}

		writeKBsYAML(t, kbsPath, []kbYAMLSpec{
			{Name: "alpha", Path: alphaDir, Summary: "Alpha v2", MetaFiles: []string{"a.md"}},
			{Name: "gamma", Path: gammaDir, Summary: "Gamma New"},
		})

		_, reloadErr := h.Reload(ctx)
		stopReaders.Store(true)
		wg.Wait()
		close(errCh)
		for rErr := range errCh {
			t.Fatal(rErr)
		}

		if !errors.Is(reloadErr, kb.ErrRootMismatch) || errors.Is(reloadErr, harbor.ErrReloadCleanup) {
			t.Fatalf("Reload: got err=%v, want kb.ErrRootMismatch (not ErrReloadCleanup)", reloadErr)
		}

		listed, err := h.ListKBs(ctx)
		if err != nil {
			t.Fatalf("ListKBs: %v", err)
		}
		if len(listed.KBs) != 1 || listed.KBs[0].Name != "alpha" || listed.KBs[0].Summary != "Alpha v1" || len(listed.KBs[0].MetaFiles) != 0 {
			t.Fatalf("roster mutated after failed reload: %+v", listed.KBs)
		}
		if _, err := h.Get(ctx, "alpha", kb.GetRequest{Path: "a.md"}); err != nil {
			t.Errorf("Get(alpha, a.md) after failed reload: %v", err)
		}
		st, err := h.Status(ctx, "alpha")
		if err != nil {
			t.Fatalf("Status(alpha): %v", err)
		}
		if st.Pending.Total != 0 {
			t.Errorf("Status(alpha).Pending = %+v, want 0 pending", st.Pending)
		}
	})
}

func TestReload_FailedCleanup_TrackedAcrossSubsequentReloads(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0555 does not prevent file removal when running as root")
	}

	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	alphaDir := filepath.Join(base, "alpha")
	oldDir := filepath.Join(base, "ephemeral-old")
	newDir := filepath.Join(base, "ephemeral-new")

	writeFile(t, filepath.Join(alphaDir, "alpha.md"), "# Alpha\nAlways online.\n")
	writeFile(t, filepath.Join(oldDir, "old.md"), "# Old\noldghostmarker persisted.\n")
	writeFile(t, filepath.Join(newDir, "new.md"), "# New\nfreshmarker clean.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v1"},
		{Name: "ephemeral", Path: oldDir, Summary: "Old"},
	})

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	defer func() {
		_ = os.Chmod(indexDir, 0o755)
		_ = h.Close()
	}()

	if _, err := h.Sync(ctx, "ephemeral", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(ephemeral): %v", err)
	}
	ephDB := filepath.Join(indexDir, "ephemeral.db")
	if _, err := os.Stat(ephDB); err != nil {
		t.Fatalf("expected %q to exist before removal, err=%v", ephDB, err)
	}

	// Block deletion of ephemeral.db by making indexDir read-only.
	if err := os.Chmod(indexDir, 0o555); err != nil {
		t.Fatalf("Chmod(indexDir, 0555): %v", err)
	}

	// 1. Remove ephemeral -> fails with ErrReloadCleanup, unpublishes ephemeral, keeps DB on disk.
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v1"},
	})
	resRemove, err := h.Reload(ctx)
	if !errors.Is(err, harbor.ErrReloadCleanup) {
		t.Fatalf("Reload(remove while unwritable): got err=%v, want errors.Is(_, harbor.ErrReloadCleanup)", err)
	}
	if !slices.Equal(resRemove.Removed, []string{"ephemeral"}) {
		t.Errorf("ReloadResult.Removed = %v, want [ephemeral]", resRemove.Removed)
	}
	_, statusErr := h.Status(ctx, "ephemeral")
	assertUnknownKBError(t, "Status(ephemeral) after failed removal cleanup", statusErr)
	if _, statErr := os.Stat(ephDB); statErr != nil {
		t.Fatalf("expected %q to still exist after failed cleanup, stat err=%v", ephDB, statErr)
	}

	// 2. Subsequent Reload with no roster changes opportunistically retries and still reports ErrReloadCleanup.
	if _, err := h.Reload(ctx); !errors.Is(err, harbor.ErrReloadCleanup) {
		t.Fatalf("Reload(no-op retry while blocked): got err=%v, want errors.Is(_, harbor.ErrReloadCleanup)", err)
	}

	// 3. Re-adding same KB name (plus updating alpha) while cleanup is still blocked MUST fail
	// with ErrReloadCleanup, refuse to reuse the dirty DB, and leave alpha untouched.
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha v2"},
		{Name: "ephemeral", Path: newDir, Summary: "New"},
	})
	if _, err := h.Reload(ctx); !errors.Is(err, harbor.ErrReloadCleanup) {
		t.Fatalf("Reload(re-add while blocked): got err=%v, want errors.Is(_, harbor.ErrReloadCleanup)", err)
	}
	_, statusErr = h.Status(ctx, "ephemeral")
	assertUnknownKBError(t, "Status(ephemeral) after blocked re-add", statusErr)
	listed, err := h.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs after blocked re-add: %v", err)
	}
	if len(listed.KBs) != 1 || listed.KBs[0].Name != "alpha" || listed.KBs[0].Summary != "Alpha v1" {
		t.Fatalf("roster mutated during blocked re-add: %+v", listed.KBs)
	}

	// 4. Unblock cleanup -> next Reload cleans up dirty DB, opens fresh ephemeral, and applies alpha update.
	if err := os.Chmod(indexDir, 0o755); err != nil {
		t.Fatalf("Chmod(indexDir, 0755): %v", err)
	}
	resRetry, err := h.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload(after unblocking cleanup): %v", err)
	}
	assertNonNilReloadSlices(t, resRetry)
	if !slices.Equal(resRetry.Added, []string{"ephemeral"}) || !slices.Equal(resRetry.Updated, []string{"alpha"}) {
		t.Fatalf("Reload(after unblock) = %+v, want Added=[ephemeral] Updated=[alpha]", resRetry)
	}

	// Fresh DB: 0 docs, Search returns ErrNotSynced, Sync indexes only new.md.
	if _, err := h.Search(ctx, "ephemeral", retrieval.SearchRequest{Question: "oldghostmarker"}); !errors.Is(err, kb.ErrNotSynced) {
		t.Errorf("Search(ephemeral) before sync: got err=%v, want kb.ErrNotSynced", err)
	}
	if _, err := h.Sync(ctx, "ephemeral", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(fresh ephemeral): %v", err)
	}
	docs, err := h.List(ctx, "ephemeral", kb.ListRequest{})
	if err != nil {
		t.Fatalf("List(fresh ephemeral): %v", err)
	}
	if docs.Total != 1 || len(docs.Docs) != 1 || docs.Docs[0].Path != "new.md" {
		t.Errorf("List(fresh ephemeral) = %+v, want only new.md", docs)
	}
}

// --- Close tests ---

func TestClose_PreservesDB_Idempotent_PostCloseReturnsErrClosed(t *testing.T) {
	ctx := context.Background()
	base := canonicalDir(t, t.TempDir())
	indexDir := filepath.Join(base, "index")
	alphaDir := filepath.Join(base, "alpha")

	writeFile(t, filepath.Join(alphaDir, "doc.md"), "# Persisted Doc\nShould survive Close.\n")

	kbsPath := filepath.Join(base, "kbs.yaml")
	writeKBsYAML(t, kbsPath, []kbYAMLSpec{
		{Name: "alpha", Path: alphaDir, Summary: "Alpha"},
	})

	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}

	if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); err != nil {
		t.Fatalf("Sync(alpha): %v", err)
	}

	alphaDB := filepath.Join(indexDir, "alpha.db")
	if _, err := os.Stat(alphaDB); err != nil {
		t.Fatalf("expected %q to exist before Close, err=%v", alphaDB, err)
	}

	// Close is idempotent (and safe for repeated/concurrent calls).
	if err := h.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// Graceful Close must NOT delete .db files on disk.
	if _, err := os.Stat(alphaDB); err != nil {
		t.Errorf("expected %q to remain on disk after Close, got err=%v", alphaDB, err)
	}

	// All post-close operations must return harbor.ErrClosed.
	if _, err := h.ListKBs(ctx); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("ListKBs after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.GetMeta(ctx, "alpha"); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("GetMeta after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.List(ctx, "alpha", kb.ListRequest{}); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("List after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.Search(ctx, "alpha", retrieval.SearchRequest{Question: "Persisted"}); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("Search after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.Get(ctx, "alpha", kb.GetRequest{Path: "doc.md"}); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("Get after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.Status(ctx, "alpha"); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("Status after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.Sync(ctx, "alpha", kb.SyncOptions{}); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("Sync after Close: got err=%v, want harbor.ErrClosed", err)
	}
	if _, err := h.Reload(ctx); !errors.Is(err, harbor.ErrClosed) {
		t.Errorf("Reload after Close: got err=%v, want harbor.ErrClosed", err)
	}

	// Reopening Harbor against the same IndexDir preserves the synced index.
	h2, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  config.ServerConfig{IndexDir: indexDir},
		KBsConfigPath: kbsPath,
		Embedder:      newFakeEmbedder(true),
		Reranker:      newFakeReranker(false),
	})
	if err != nil {
		t.Fatalf("reopen harbor.Open: %v", err)
	}
	defer func() { _ = h2.Close() }()

	listed, err := h2.ListKBs(ctx)
	if err != nil {
		t.Fatalf("reopen ListKBs: %v", err)
	}
	if len(listed.KBs) != 1 || listed.KBs[0].DocCount != 1 {
		t.Errorf("reopen ListKBs = %+v, want persisted DocCount=1", listed.KBs)
	}
}
