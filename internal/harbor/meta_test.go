package harbor_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/kb"
)

func writeKBsYAMLWithMeta(t *testing.T, path string, entries []config.KBEntry) {
	t.Helper()
	var b strings.Builder
	if len(entries) == 0 {
		b.WriteString("kbs: []\n")
	} else {
		b.WriteString("kbs:\n")
		for _, e := range entries {
			fmt.Fprintf(&b, "  - name: %s\n    path: %s\n    summary: %q\n", e.Name, e.Path, e.Summary)
			if len(e.MetaFiles) > 0 {
				b.WriteString("    meta_files:\n")
				for _, mf := range e.MetaFiles {
					fmt.Fprintf(&b, "      - %q\n", mf)
				}
			}
		}
	}
	writeFile(t, path, b.String())
}

func metaFilePaths(res harbor.GetMetaResult) []string {
	out := make([]string, len(res.Files))
	for i, f := range res.Files {
		out[i] = f.Path
	}
	return out
}

func TestNewValidatesMetaFilesFailFastAndDefensiveCopies(t *testing.T) {
	t.Run("missing_meta_file", func(t *testing.T) {
		base := t.TempDir()
		kbA := filepath.Join(base, "alpha")
		writeFile(t, filepath.Join(kbA, "doc.md"), "# Doc\n")
		kbsFile := filepath.Join(base, "kbs.yaml")
		writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
			{Name: "alpha", Path: kbA, Summary: "Alpha", MetaFiles: []string{"AGENTS.md"}},
		})

		_, err := harbor.New(config.ServerConfig{IndexDir: filepath.Join(base, "indexes"), KBsFile: kbsFile}, newBM25Infer())
		if !errors.Is(err, harbor.ErrInvalidConfig) || !errors.Is(err, harbor.ErrDocNotFound) {
			t.Fatalf("expected error wrapping ErrInvalidConfig and ErrDocNotFound, got %v", err)
		}
		if !strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "AGENTS.md") {
			t.Fatalf("expected error to name kb and path, got %v", err)
		}
	})

	t.Run("velaignore_conflict", func(t *testing.T) {
		base := t.TempDir()
		kbA := filepath.Join(base, "alpha")
		writeFile(t, filepath.Join(kbA, "AGENTS.md"), "# Agents\n")
		writeFile(t, filepath.Join(kbA, ".velaignore"), "AGENTS.md\n")
		kbsFile := filepath.Join(base, "kbs.yaml")
		writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
			{Name: "alpha", Path: kbA, Summary: "Alpha", MetaFiles: []string{"AGENTS.md"}},
		})

		_, err := harbor.New(config.ServerConfig{IndexDir: filepath.Join(base, "indexes"), KBsFile: kbsFile}, newBM25Infer())
		if !errors.Is(err, harbor.ErrInvalidConfig) || !errors.Is(err, harbor.ErrIgnored) {
			t.Fatalf("expected error wrapping ErrInvalidConfig and ErrIgnored, got %v", err)
		}
	})

	t.Run("oversize_meta_files", func(t *testing.T) {
		base := t.TempDir()
		kbA := filepath.Join(base, "alpha")
		writeFile(t, filepath.Join(kbA, "big.md"), strings.Repeat("a", kb.MaxMetaBytes+1))
		kbsFile := filepath.Join(base, "kbs.yaml")
		writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
			{Name: "alpha", Path: kbA, Summary: "Alpha", MetaFiles: []string{"big.md"}},
		})

		_, err := harbor.New(config.ServerConfig{IndexDir: filepath.Join(base, "indexes"), KBsFile: kbsFile}, newBM25Infer())
		if !errors.Is(err, harbor.ErrInvalidConfig) || !errors.Is(err, harbor.ErrMetaTooLarge) {
			t.Fatalf("expected error wrapping ErrInvalidConfig and ErrMetaTooLarge, got %v", err)
		}
	})

	t.Run("caller_owned_meta_files_and_declaration_order", func(t *testing.T) {
		base := t.TempDir()
		kbA := filepath.Join(base, "kbs", "alpha")
		kbB := filepath.Join(base, "kbs", "beta")
		writeFile(t, filepath.Join(kbA, "z.md"), "Z rule\n")
		writeFile(t, filepath.Join(kbA, "a.md"), "A rule\n")
		writeFile(t, filepath.Join(kbB, "doc.md"), "# Doc\n")

		kbsFile := filepath.Join(base, "kbs.yaml")
		writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
			{Name: "alpha", Path: kbA, Summary: "Alpha", MetaFiles: []string{"z.md", "a.md"}},
			{Name: "beta", Path: kbB, Summary: "Beta"},
		})

		h, err := harbor.New(config.ServerConfig{IndexDir: filepath.Join(base, "indexes"), KBsFile: kbsFile}, newBM25Infer())
		if err != nil {
			t.Fatalf("harbor.New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })

		kbs := h.ListKBs()
		if len(kbs) != 2 {
			t.Fatalf("expected 2 KBs, got %+v", kbs)
		}
		if !reflect.DeepEqual(kbs[0].MetaFiles, []string{"z.md", "a.md"}) {
			t.Fatalf("expected declaration order [z.md a.md], got %+v", kbs[0].MetaFiles)
		}
		if kbs[1].MetaFiles == nil || len(kbs[1].MetaFiles) != 0 {
			t.Fatalf("expected non-nil empty MetaFiles for beta, got %#v", kbs[1].MetaFiles)
		}

		// Mutating slice returned by ListKBs must not affect roster.
		kbs[0].MetaFiles[0] = "MUTATED.md"
		st, err := h.Status(context.Background(), "alpha")
		if err != nil {
			t.Fatalf("status alpha: %v", err)
		}
		if !reflect.DeepEqual(st.MetaFiles, []string{"z.md", "a.md"}) {
			t.Fatalf("ListKBs mutation leaked into Status: %+v", st.MetaFiles)
		}

		// Mutating slice returned by Status must not affect roster.
		st.MetaFiles[1] = "MUTATED2.md"
		kbs2 := h.ListKBs()
		if !reflect.DeepEqual(kbs2[0].MetaFiles, []string{"z.md", "a.md"}) {
			t.Fatalf("Status mutation leaked into ListKBs: %+v", kbs2[0].MetaFiles)
		}
		metaRes, err := h.GetMeta(context.Background(), "alpha")
		if err != nil {
			t.Fatalf("GetMeta alpha: %v", err)
		}
		if !reflect.DeepEqual(metaFilePaths(metaRes), []string{"z.md", "a.md"}) {
			t.Fatalf("Status mutation leaked into GetMeta: %+v", metaRes)
		}

		// Empty beta returns non-nil empty Files slice.
		betaMeta, err := h.GetMeta(context.Background(), "beta")
		if err != nil {
			t.Fatalf("GetMeta beta: %v", err)
		}
		if betaMeta.Files == nil || len(betaMeta.Files) != 0 {
			t.Fatalf("expected non-nil empty Files for beta, got %#v", betaMeta.Files)
		}
	})
}

func TestReloadMetaFilesDiffValidationAndVisibility(t *testing.T) {
	base := t.TempDir()
	kbsDir := filepath.Join(base, "kbs")
	kbA := filepath.Join(kbsDir, "alpha")
	kbB := filepath.Join(kbsDir, "beta")
	kbC := filepath.Join(kbsDir, "gamma")
	writeFile(t, filepath.Join(kbA, "AGENTS.md"), "Agents v1\n")
	writeFile(t, filepath.Join(kbA, "rules", "guide.md"), "Guide v1\n")
	writeFile(t, filepath.Join(kbA, "doc.md"), "# Doc Content\n\nSearchable body tokenalpha.\n")
	writeFile(t, filepath.Join(kbB, "BETA.md"), "Beta rules\n")
	writeFile(t, filepath.Join(kbB, "beta-doc.md"), "# Beta Doc\n\nBeta body.\n")
	writeFile(t, filepath.Join(kbC, "gamma.md"), "# Gamma\n")

	resolvedKBsDir, err := filepath.EvalSymlinks(kbsDir)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}

	kbsFile := filepath.Join(base, "kbs.yaml")
	indexDir := filepath.Join(base, "indexes")
	writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v1", MetaFiles: []string{"AGENTS.md", "rules/guide.md"}},
		{Name: "beta", Path: kbB, Summary: "Beta v1", MetaFiles: []string{"BETA.md"}},
	})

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
	t.Cleanup(func() { _ = h.Close(ctx) })

	if _, err := h.Sync(ctx, "alpha", harbor.SyncOptions{}); err != nil {
		t.Fatalf("sync alpha: %v", err)
	}
	if _, err := h.Sync(ctx, "beta", harbor.SyncOptions{}); err != nil {
		t.Fatalf("sync beta: %v", err)
	}

	// 1. Summary-only change: Updated, NOT ContentScopeChanged.
	writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v2", MetaFiles: []string{"AGENTS.md", "rules/guide.md"}},
		{Name: "beta", Path: kbB, Summary: "Beta v1", MetaFiles: []string{"BETA.md"}},
	})
	rep, err := h.Reload(ctx)
	if err != nil || rep == nil {
		t.Fatalf("summary reload failed: rep=%+v err=%v", rep, err)
	}
	if !reflect.DeepEqual(rep.Updated, []string{"alpha"}) ||
		rep.ContentScopeChanged == nil || len(rep.ContentScopeChanged) != 0 ||
		!reflect.DeepEqual(rep.Unchanged, []string{"beta"}) {
		t.Fatalf("unexpected summary reload report: %+v", rep)
	}

	// 2. Reorder-only change: Updated, NOT ContentScopeChanged; GetMeta returns new order.
	writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v2", MetaFiles: []string{"rules/guide.md", "AGENTS.md"}},
		{Name: "beta", Path: kbB, Summary: "Beta v1", MetaFiles: []string{"BETA.md"}},
	})
	rep, err = h.Reload(ctx)
	if err != nil || rep == nil {
		t.Fatalf("reorder reload failed: rep=%+v err=%v", rep, err)
	}
	if !reflect.DeepEqual(rep.Updated, []string{"alpha"}) ||
		rep.ContentScopeChanged == nil || len(rep.ContentScopeChanged) != 0 {
		t.Fatalf("unexpected reorder reload report: %+v", rep)
	}
	metaRes, err := h.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("GetMeta after reorder: %v", err)
	}
	if !reflect.DeepEqual(metaFilePaths(metaRes), []string{"rules/guide.md", "AGENTS.md"}) {
		t.Fatalf("expected reordered meta files, got %+v", metaFilePaths(metaRes))
	}
	if metaRes.Files[0].HostPath != "/host/kbs/alpha/rules/guide.md" {
		t.Fatalf("unexpected HostPath: %+v", metaRes.Files[0])
	}

	// 3. Adding a meta file (doc.md): Updated AND ContentScopeChanged.
	//    Immediate: GetMeta live reads & Get rejects with ErrMetaFile;
	//    Deferred: List/Search still contain doc.md until Sync.
	writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v2", MetaFiles: []string{"rules/guide.md", "AGENTS.md", "doc.md"}},
		{Name: "beta", Path: kbB, Summary: "Beta v1", MetaFiles: []string{"BETA.md"}},
	})
	rep, err = h.Reload(ctx)
	if err != nil || rep == nil {
		t.Fatalf("add meta reload failed: rep=%+v err=%v", rep, err)
	}
	if !reflect.DeepEqual(rep.Updated, []string{"alpha"}) ||
		!reflect.DeepEqual(rep.ContentScopeChanged, []string{"alpha"}) {
		t.Fatalf("unexpected add-meta reload report: %+v", rep)
	}

	// Live disk edit is reflected immediately by GetMeta.
	writeFile(t, filepath.Join(kbA, "AGENTS.md"), "Agents v2\n")
	metaRes, err = h.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("GetMeta after add: %v", err)
	}
	if !reflect.DeepEqual(metaFilePaths(metaRes), []string{"rules/guide.md", "AGENTS.md", "doc.md"}) {
		t.Fatalf("unexpected meta files: %+v", metaFilePaths(metaRes))
	}
	if metaRes.Files[1].Content != "Agents v2\n" {
		t.Fatalf("expected live edit in GetMeta, got %q", metaRes.Files[1].Content)
	}

	// Get immediately rejects doc.md with ErrMetaFile.
	if _, err := h.Get(ctx, "alpha", harbor.GetRequest{Path: "doc.md"}); !errors.Is(err, harbor.ErrMetaFile) {
		t.Fatalf("expected ErrMetaFile for doc.md immediately after reload, got %v", err)
	}

	// Status reflects new Pending.Deleted immediately; List/Search still show old snapshot.
	st, err := h.Status(ctx, "alpha")
	if err != nil || st.Pending.Deleted != 1 {
		t.Fatalf("expected Pending.Deleted=1 before Sync, got st=%+v err=%v", st, err)
	}
	lr, err := h.List(ctx, "alpha", harbor.ListRequest{})
	if err != nil || lr.Total != 1 || lr.Items[0].Path != "doc.md" {
		t.Fatalf("expected doc.md still in List before Sync, got lr=%+v err=%v", lr, err)
	}
	sr, err := h.Search(ctx, "alpha", harbor.SearchRequest{Question: "tokenalpha"})
	if err != nil || len(sr.Hits) != 1 || sr.Hits[0].Path != "doc.md" {
		t.Fatalf("expected doc.md still in Search before Sync, got sr=%+v err=%v", sr, err)
	}

	// After Sync, List and Search exclude doc.md.
	if _, err := h.Sync(ctx, "alpha", harbor.SyncOptions{}); err != nil {
		t.Fatalf("sync alpha after add meta: %v", err)
	}
	lr, err = h.List(ctx, "alpha", harbor.ListRequest{})
	if err != nil || lr.Total != 0 {
		t.Fatalf("expected doc.md excluded from List after Sync, got lr=%+v err=%v", lr, err)
	}
	sr, err = h.Search(ctx, "alpha", harbor.SearchRequest{Question: "tokenalpha"})
	if err != nil || len(sr.Hits) != 0 {
		t.Fatalf("expected doc.md excluded from Search after Sync, got sr=%+v err=%v", sr, err)
	}

	// 4. Removing a meta file (doc.md): Updated AND ContentScopeChanged.
	writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v2", MetaFiles: []string{"rules/guide.md", "AGENTS.md"}},
		{Name: "beta", Path: kbB, Summary: "Beta v1", MetaFiles: []string{"BETA.md"}},
	})
	rep, err = h.Reload(ctx)
	if err != nil || rep == nil {
		t.Fatalf("remove meta reload failed: rep=%+v err=%v", rep, err)
	}
	if !reflect.DeepEqual(rep.Updated, []string{"alpha"}) ||
		!reflect.DeepEqual(rep.ContentScopeChanged, []string{"alpha"}) {
		t.Fatalf("unexpected remove-meta reload report: %+v", rep)
	}
	if _, err := h.Get(ctx, "alpha", harbor.GetRequest{Path: "doc.md"}); err != nil {
		t.Fatalf("expected Get(doc.md) to succeed immediately after removing from meta_files: %v", err)
	}
	if _, err := h.Sync(ctx, "alpha", harbor.SyncOptions{}); err != nil {
		t.Fatalf("sync alpha after remove meta: %v", err)
	}
	lr, err = h.List(ctx, "alpha", harbor.ListRequest{})
	if err != nil || lr.Total != 1 || lr.Items[0].Path != "doc.md" {
		t.Fatalf("expected doc.md restored in List after Sync, got lr=%+v err=%v", lr, err)
	}

	// 5. Validation failure on an UNCHANGED KB (beta): delete BETA.md while updating alpha & adding gamma.
	//    Entire reload must be rejected, returning (nil, err) wrapping ErrInvalidConfig + ErrDocNotFound,
	//    preserving old roster and rolling back gamma.db.
	if err := os.Remove(filepath.Join(kbB, "BETA.md")); err != nil {
		t.Fatalf("remove BETA.md: %v", err)
	}
	writeKBsYAMLWithMeta(t, kbsFile, []config.KBEntry{
		{Name: "alpha", Path: kbA, Summary: "Alpha v3", MetaFiles: []string{"rules/guide.md", "AGENTS.md"}},
		{Name: "beta", Path: kbB, Summary: "Beta v1", MetaFiles: []string{"BETA.md"}},
		{Name: "gamma", Path: kbC, Summary: "Gamma"},
	})
	rep, err = h.Reload(ctx)
	if rep != nil || !errors.Is(err, harbor.ErrInvalidConfig) || !errors.Is(err, harbor.ErrDocNotFound) {
		t.Fatalf("expected (nil, ErrInvalidConfig+ErrDocNotFound) on unchanged KB missing meta file, got rep=%+v err=%v", rep, err)
	}
	if _, statErr := os.Stat(filepath.Join(indexDir, "gamma.db")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected rolled-back gamma.db removed, stat err: %v", statErr)
	}
	kbs := h.ListKBs()
	if len(kbs) != 2 || kbs[0].Summary != "Alpha v2" || kbs[1].Name != "beta" {
		t.Fatalf("expected old roster preserved after failed reload, got %+v", kbs)
	}

	// 6. Ignored meta file on unchanged KB (beta) also rejects entire reload.
	writeFile(t, filepath.Join(kbB, "BETA.md"), "Beta rules restored\n")
	writeFile(t, filepath.Join(kbB, ".velaignore"), "BETA.md\n")
	rep, err = h.Reload(ctx)
	if rep != nil || !errors.Is(err, harbor.ErrInvalidConfig) || !errors.Is(err, harbor.ErrIgnored) {
		t.Fatalf("expected (nil, ErrInvalidConfig+ErrIgnored) on unchanged KB ignored meta file, got rep=%+v err=%v", rep, err)
	}
}
