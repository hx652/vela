package kb_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hx652/vela/internal/ignore"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
)

func openTestKBWithHost(t *testing.T, root, hostRoot, dbPath string, inf infer.Client) *kb.KB {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", root, err)
	}
	k, err := kb.Open(kb.Options{
		Name:         "test-kb",
		RootPath:     resolved,
		HostRootPath: hostRoot,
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

func TestValidateAndGetMetaEmptyScopeIgnoresMalformedVelaignore(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	writeFile(t, root, ".velaignore", "!negation.md\n")

	k := openTestKB(t, root, dbPath, newBM25OnlyInfer())
	ctx := context.Background()

	for _, scope := range []kb.ContentScope{{}, {MetaFiles: []string{}}} {
		if err := k.ValidateMeta(ctx, scope); err != nil {
			t.Fatalf("ValidateMeta(empty) unexpected error: %v", err)
		}
		res, err := k.GetMeta(ctx, scope)
		if err != nil {
			t.Fatalf("GetMeta(empty) unexpected error: %v", err)
		}
		if res.KB != "test-kb" {
			t.Errorf("GetMeta.KB = %q, want test-kb", res.KB)
		}
		if res.Files == nil || len(res.Files) != 0 {
			t.Errorf("GetMeta.Files = %#v, want empty non-nil slice", res.Files)
		}
	}

	// Pre-cancelled context and closed KB still fail.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := k.ValidateMeta(cancelled, kb.ContentScope{}); !errors.Is(err, context.Canceled) {
		t.Errorf("ValidateMeta(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := k.GetMeta(cancelled, kb.ContentScope{}); !errors.Is(err, context.Canceled) {
		t.Errorf("GetMeta(cancelled) = %v, want context.Canceled", err)
	}

	if err := k.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := k.ValidateMeta(ctx, kb.ContentScope{}); !errors.Is(err, kb.ErrClosed) {
		t.Errorf("ValidateMeta(closed) = %v, want ErrClosed", err)
	}
	if _, err := k.GetMeta(ctx, kb.ContentScope{}); !errors.Is(err, kb.ErrClosed) {
		t.Errorf("GetMeta(closed) = %v, want ErrClosed", err)
	}
}

func TestGetMetaOrderedLiveReadAndHostPath(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	inf := newHybridInfer("fp-v1")

	contentZ := "---\ntitle: Zeta\n---\n\n# Zeta Rules\n\nRule 1.\n"
	contentA := "# Sub Alpha\n\nFollow conventions.\n"
	writeFile(t, root, "z.md", contentZ)
	writeFile(t, root, "sub/a.MD", contentA)

	scope := kb.ContentScope{
		Generation: 1,
		MetaFiles:  []string{"z.md", "sub/a.MD"},
	}

	// With HostRootPath configured, works before first Sync without calling inference.
	k := openTestKBWithHost(t, root, "/host/test-kb", dbPath, inf)
	ctx := context.Background()

	if err := k.ValidateMeta(ctx, scope); err != nil {
		t.Fatalf("ValidateMeta: %v", err)
	}
	res, err := k.GetMeta(ctx, scope)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if res.KB != "test-kb" || len(res.Files) != 2 {
		t.Fatalf("unexpected GetMeta result: %+v", res)
	}
	if res.Files[0].Path != "z.md" || res.Files[0].HostPath != "/host/test-kb/z.md" || res.Files[0].Content != contentZ {
		t.Errorf("Files[0] = %+v", res.Files[0])
	}
	if res.Files[1].Path != "sub/a.MD" || res.Files[1].HostPath != "/host/test-kb/sub/a.MD" || res.Files[1].Content != contentA {
		t.Errorf("Files[1] = %+v", res.Files[1])
	}
	if inf.embedCalls.Load() != 0 || inf.rerankCalls.Load() != 0 {
		t.Error("GetMeta must not call inference")
	}
	if k.Meta().DocCount != 0 {
		t.Errorf("DocCount = %d, want 0", k.Meta().DocCount)
	}

	// Live edit reflected immediately without Sync.
	updatedZ := "# Zeta Rules v2\n\nUpdated live."
	writeFile(t, root, "z.md", updatedZ)
	res2, err := k.GetMeta(ctx, scope)
	if err != nil {
		t.Fatalf("GetMeta after edit: %v", err)
	}
	if res2.Files[0].Content != updatedZ {
		t.Errorf("Files[0].Content = %q, want %q", res2.Files[0].Content, updatedZ)
	}

	// Without HostRootPath, HostPath stays empty.
	kNoHost := openTestKBWithHost(t, root, "", filepath.Join(t.TempDir(), "nohost.db"), newBM25OnlyInfer())
	resNoHost, err := kNoHost.GetMeta(ctx, scope)
	if err != nil {
		t.Fatalf("GetMeta (no host): %v", err)
	}
	for _, f := range resNoHost.Files {
		if f.HostPath != "" {
			t.Errorf("expected empty HostPath for %s without mapping, got %q", f.Path, f.HostPath)
		}
	}
}

func TestValidateAndGetMetaErrorsAndPriority(t *testing.T) {
	ctx := context.Background()

	assertBothFail := func(t *testing.T, k *kb.KB, scope kb.ContentScope, wantErr error) error {
		t.Helper()
		vErr := k.ValidateMeta(ctx, scope)
		if !errors.Is(vErr, wantErr) {
			t.Fatalf("ValidateMeta() err = %v, want %v", vErr, wantErr)
		}
		res, gErr := k.GetMeta(ctx, scope)
		if !errors.Is(gErr, wantErr) {
			t.Fatalf("GetMeta() err = %v, want %v", gErr, wantErr)
		}
		if res.KB != "" || res.Files != nil {
			t.Fatalf("GetMeta() must return zero GetMetaResult on error, got %+v", res)
		}
		return gErr
	}

	t.Run("syntax checks precede malformed velaignore", func(t *testing.T) {
		root := t.TempDir()
		// Even with malformed .velaignore, syntax errors take precedence.
		writeFile(t, root, ".velaignore", "!bad\n")
		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())

		for _, bad := range [][]string{
			{""},
			{" AGENTS.md"},
			{"/AGENTS.md"},
			{"C:AGENTS.md"},
			{"docs\\a.md"},
			{"./AGENTS.md"},
			{"a//b.md"},
			{"../a.md"},
			{"*.md"},
			{"README.txt"},
		} {
			assertBothFail(t, k, kb.ContentScope{MetaFiles: bad}, kb.ErrInvalidInput)
		}
	})

	t.Run("duplicate check returns ErrInvalidInput", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "AGENTS.md", "# Agents\n")
		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())
		assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"AGENTS.md", "AGENTS.md"}}, kb.ErrInvalidInput)
	})

	t.Run("malformed velaignore on non-empty scope", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, ".velaignore", "!bad\n")
		writeFile(t, root, "ok.md", "# OK\n")
		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())
		assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md"}}, ignore.ErrUnsupportedSyntax)
	})

	t.Run("ignored missing symlink invalid utf8 and all-or-nothing", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, ".velaignore", "ignored.md\nignored_dir/\n")
		writeFile(t, root, "ok.md", "# OK\n")
		writeFile(t, root, "ignored.md", "# Ignored\n")
		writeFile(t, root, ".hidden.md", "# Hidden\n")
		writeFile(t, root, ".git/rules.md", "# Git\n")
		writeFile(t, root, "node_modules/pkg.md", "# Node\n")
		writeFile(t, root, "realdir/inside.md", "# Inside\n")
		writeFile(t, root, "badutf8.md", string([]byte{0xff, 0xfe, 0x01}))
		if err := os.Mkdir(filepath.Join(root, "adir.md"), 0o755); err != nil {
			t.Fatal(err)
		}

		symlinksOK := true
		if err := os.Symlink("ok.md", filepath.Join(root, "symfile.md")); err != nil {
			symlinksOK = false
		} else {
			if err := os.Symlink("realdir", filepath.Join(root, "symdir")); err != nil {
				t.Fatal(err)
			}
		}

		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())

		// Ignored (including non-existent ignored path -> ErrIgnored precedes ErrDocNotFound).
		for _, p := range []string{"ignored.md", "ignored_dir/missing.md", ".hidden.md", ".git/rules.md", "node_modules/pkg.md"} {
			assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md", p}}, kb.ErrIgnored)
		}

		// Missing file (after valid first file verifies all-or-nothing zero return).
		assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md", "missing.md"}}, kb.ErrDocNotFound)

		// Directory named .md.
		assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md", "adir.md"}}, kb.ErrInvalidMetaFile)

		// Symlink file and symlink directory component.
		if symlinksOK {
			assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md", "symfile.md"}}, kb.ErrInvalidMetaFile)
			assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md", "symdir/inside.md"}}, kb.ErrInvalidMetaFile)
		}

		// Invalid UTF-8.
		assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"ok.md", "badutf8.md"}}, kb.ErrInvalidMetaFile)
	})

	t.Run("size limit boundary and priority over utf8", func(t *testing.T) {
		root := t.TempDir()
		half := kb.MaxMetaBytes / 2
		writeFile(t, root, "first.md", strings.Repeat("a", half))
		writeFile(t, root, "second_exact.md", strings.Repeat("b", kb.MaxMetaBytes-half))
		writeFile(t, root, "second_over.md", strings.Repeat("c", kb.MaxMetaBytes-half+1))
		// Invalid UTF-8 that also pushes combined size past MaxMetaBytes -> ErrMetaTooLarge wins.
		overInvalid := bytes.Repeat([]byte{0xff}, kb.MaxMetaBytes-half+1)
		if err := os.WriteFile(filepath.Join(root, "over_utf8.md"), overInvalid, 0o644); err != nil {
			t.Fatal(err)
		}

		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())

		// Exact MaxMetaBytes succeeds.
		exactScope := kb.ContentScope{MetaFiles: []string{"first.md", "second_exact.md"}}
		if err := k.ValidateMeta(ctx, exactScope); err != nil {
			t.Fatalf("exact MaxMetaBytes ValidateMeta failed: %v", err)
		}
		res, err := k.GetMeta(ctx, exactScope)
		if err != nil {
			t.Fatalf("exact MaxMetaBytes GetMeta failed: %v", err)
		}
		if len(res.Files[0].Content)+len(res.Files[1].Content) != kb.MaxMetaBytes {
			t.Fatalf("combined size = %d, want %d", len(res.Files[0].Content)+len(res.Files[1].Content), kb.MaxMetaBytes)
		}

		// MaxMetaBytes + 1 fails with ErrMetaTooLarge naming overflowing file.
		err = assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"first.md", "second_over.md"}}, kb.ErrMetaTooLarge)
		if !strings.Contains(err.Error(), "second_over.md") {
			t.Errorf("ErrMetaTooLarge error %q should name overflowing file second_over.md", err.Error())
		}

		// Size check precedes UTF-8 check.
		err = assertBothFail(t, k, kb.ContentScope{MetaFiles: []string{"first.md", "over_utf8.md"}}, kb.ErrMetaTooLarge)
		if !strings.Contains(err.Error(), "over_utf8.md") {
			t.Errorf("ErrMetaTooLarge error %q should name overflowing file over_utf8.md", err.Error())
		}
	})
}

func TestGetWithMetaFileScopeAndPriority(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	writeFile(t, root, "AGENTS.md", "# Agents\n\nLine 2.\n")
	writeFile(t, root, "sub/RULES.md", "# Rules\n")
	writeFile(t, root, ".velaignore", "ignored_meta.md\n")

	symlinksOK := true
	if err := os.Symlink("AGENTS.md", filepath.Join(root, "alias_meta.md")); err != nil {
		symlinksOK = false
	} else {
		if err := os.Symlink("alias_meta.md", filepath.Join(root, "chain_meta.md")); err != nil {
			t.Fatal(err)
		}
	}

	k := openTestKB(t, root, dbPath, newBM25OnlyInfer())
	ctx := context.Background()
	scope := kb.ContentScope{
		Generation: 1,
		MetaFiles:  []string{"AGENTS.md", "sub/RULES.md", "deleted_meta.md", "ignored_meta.md"},
	}

	// Direct metadata file.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "AGENTS.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
		t.Errorf("Get(AGENTS.md) = %v, want ErrMetaFile", err)
	}
	// Deleted metadata file still returns ErrMetaFile (not ErrDocNotFound).
	if _, err := k.Get(ctx, kb.GetRequest{Path: "deleted_meta.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
		t.Errorf("Get(deleted_meta.md) = %v, want ErrMetaFile", err)
	}
	// Normalized path pointing to metadata file.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "./AGENTS.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
		t.Errorf("Get(./AGENTS.md) = %v, want ErrMetaFile", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "sub/./RULES.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
		t.Errorf("Get(sub/./RULES.md) = %v, want ErrMetaFile", err)
	}
	// Ignored metadata path: ErrMetaFile precedes .velaignore.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "ignored_meta.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
		t.Errorf("Get(ignored_meta.md) = %v, want ErrMetaFile", err)
	}
	// Regular symlink and chained symlink targeting metadata file.
	if symlinksOK {
		if _, err := k.Get(ctx, kb.GetRequest{Path: "alias_meta.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
			t.Errorf("Get(alias_meta.md) = %v, want ErrMetaFile", err)
		}
		if _, err := k.Get(ctx, kb.GetRequest{Path: "chain_meta.md"}, scope); !errors.Is(err, kb.ErrMetaFile) {
			t.Errorf("Get(chain_meta.md) = %v, want ErrMetaFile", err)
		}
	}
	// Invalid line range takes precedence over ErrMetaFile.
	if _, err := k.Get(ctx, kb.GetRequest{Path: "AGENTS.md", StartLine: intPtr(0)}, scope); !errors.Is(err, kb.ErrInvalidInput) {
		t.Errorf("Get(AGENTS.md, StartLine=0) = %v, want ErrInvalidInput", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "AGENTS.md", StartLine: intPtr(5), EndLine: intPtr(2)}, scope); !errors.Is(err, kb.ErrInvalidInput) {
		t.Errorf("Get(AGENTS.md, 5..2) = %v, want ErrInvalidInput", err)
	}
	if _, err := k.Get(ctx, kb.GetRequest{Path: "AGENTS.md", EndLine: intPtr(0)}, scope); !errors.Is(err, kb.ErrInvalidInput) {
		t.Errorf("Get(AGENTS.md, EndLine=0) = %v, want ErrInvalidInput", err)
	}
}

func TestStatusAndSyncContentScopeTransitionsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "kb.db")
	ctx := context.Background()

	writeFile(t, root, "AGENTS.md", "# Agents Rules\n\nMetaTokenUnique. See [Arch](arch.md).\n")
	writeFile(t, root, "guide.md", "# Guide\n\nSee [Agents](AGENTS.md).\n")
	writeFile(t, root, "arch.md", "# Arch\n\nNormal architecture content.\n")

	symlinksOK := true
	if err := os.Symlink("AGENTS.md", filepath.Join(root, "link_to_meta.md")); err != nil {
		symlinksOK = false
	}

	k := openTestKB(t, root, dbPath, newBM25OnlyInfer())

	// 1. Initial sync with empty scope indexes all docs (including link_to_meta.md if supported).
	scopeEmpty := kb.ContentScope{Generation: 1}
	res, err := k.Sync(ctx, kb.SyncOptions{}, scopeEmpty)
	if err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	wantInitial := 3
	if symlinksOK {
		wantInitial = 4
	}
	if res.Added != wantInitial {
		t.Fatalf("initial Added = %d, want %d", res.Added, wantInitial)
	}

	// 2. Declare AGENTS.md as metadata (gen 2) WITHOUT syncing yet.
	scopeMeta := kb.ContentScope{Generation: 2, MetaFiles: []string{"AGENTS.md"}}
	st, err := k.Status(ctx, scopeMeta)
	if err != nil {
		t.Fatalf("status before meta sync: %v", err)
	}
	wantDeletedPending := 1
	if symlinksOK {
		wantDeletedPending = 2 // AGENTS.md + link_to_meta.md
	}
	if st.Pending.Deleted != wantDeletedPending || st.Pending.Added != 0 || st.Pending.Modified != 0 {
		t.Fatalf("pending = %+v, want deleted=%d", st.Pending, wantDeletedPending)
	}
	// Old snapshot still has AGENTS.md until Sync runs.
	if st.DocCount != wantInitial {
		t.Fatalf("DocCount before sync = %d, want %d", st.DocCount, wantInitial)
	}
	guideBefore, err := k.Get(ctx, kb.GetRequest{Path: "guide.md"}, scopeMeta)
	if err != nil {
		t.Fatalf("get guide before sync: %v", err)
	}
	if len(guideBefore.Outlinks) != 1 || guideBefore.Outlinks[0].Path != "AGENTS.md" {
		t.Fatalf("guide outlinks before sync = %+v, want AGENTS.md", guideBefore.Outlinks)
	}
	archBefore, err := k.Get(ctx, kb.GetRequest{Path: "arch.md"}, scopeMeta)
	if err != nil {
		t.Fatalf("get arch before sync: %v", err)
	}
	wantInlinks := []string{"AGENTS.md"}
	if symlinksOK {
		wantInlinks = []string{"AGENTS.md", "link_to_meta.md"}
	}
	var gotInlinks []string
	for _, l := range archBefore.Inlinks {
		gotInlinks = append(gotInlinks, l.Path)
	}
	if !reflect.DeepEqual(gotInlinks, wantInlinks) {
		t.Fatalf("arch inlinks before sync = %v, want %v", gotInlinks, wantInlinks)
	}

	// 3. Sync under scopeMeta deletes AGENTS.md (and link_to_meta.md) from index.
	res, err = k.Sync(ctx, kb.SyncOptions{}, scopeMeta)
	if err != nil {
		t.Fatalf("sync with meta scope: %v", err)
	}
	if res.Deleted != wantDeletedPending {
		t.Fatalf("sync Deleted = %d, want %d", res.Deleted, wantDeletedPending)
	}

	// List, Search, DocCount, Inlinks, Outlinks all exclude AGENTS.md.
	stAfter, err := k.Status(ctx, scopeMeta)
	if err != nil {
		t.Fatalf("status after meta sync: %v", err)
	}
	if stAfter.DocCount != 2 || stAfter.Pending.Added != 0 || stAfter.Pending.Modified != 0 || stAfter.Pending.Deleted != 0 {
		t.Fatalf("status after meta sync = %+v", stAfter)
	}
	lr, err := k.List(kb.ListRequest{})
	if err != nil {
		t.Fatalf("list after meta sync: %v", err)
	}
	for _, it := range lr.Items {
		if it.Path == "AGENTS.md" || it.Path == "link_to_meta.md" {
			t.Fatalf("metadata/symlink unexpectedly present in List: %s", it.Path)
		}
	}
	sr, err := k.Search(ctx, kb.SearchRequest{Question: "MetaTokenUnique"})
	if err != nil {
		t.Fatalf("search after meta sync: %v", err)
	}
	if len(sr.Hits) != 0 {
		t.Fatalf("expected 0 hits for MetaTokenUnique after sync, got %+v", sr.Hits)
	}
	guideAfter, err := k.Get(ctx, kb.GetRequest{Path: "guide.md"}, scopeMeta)
	if err != nil {
		t.Fatalf("get guide after sync: %v", err)
	}
	if len(guideAfter.Outlinks) != 0 {
		t.Fatalf("guide outlinks after sync = %+v, want empty", guideAfter.Outlinks)
	}
	archAfter, err := k.Get(ctx, kb.GetRequest{Path: "arch.md"}, scopeMeta)
	if err != nil {
		t.Fatalf("get arch after sync: %v", err)
	}
	if len(archAfter.Inlinks) != 0 {
		t.Fatalf("arch inlinks after sync = %+v, want empty", archAfter.Inlinks)
	}

	// 4. Editing AGENTS.md produces no Pending changes and no Sync updates.
	writeFile(t, root, "AGENTS.md", "# Agents Rules v2\n\nMetaTokenUnique edited.\n")
	future := time.Now().Add(10 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "AGENTS.md"), future, future)
	stEdit, err := k.Status(ctx, scopeMeta)
	if err != nil {
		t.Fatalf("status after meta edit: %v", err)
	}
	if stEdit.Pending != (kb.PendingChanges{}) {
		t.Fatalf("expected zero pending changes after editing metadata, got %+v", stEdit.Pending)
	}
	resEdit, err := k.Sync(ctx, kb.SyncOptions{}, scopeMeta)
	if err != nil {
		t.Fatalf("sync after meta edit: %v", err)
	}
	if resEdit.Added != 0 || resEdit.Updated != 0 || resEdit.Touched != 0 || resEdit.Deleted != 0 {
		t.Fatalf("expected no sync changes after editing metadata, got %+v", resEdit)
	}

	// 5. Removing AGENTS.md from MetaFiles makes Get work immediately and next Sync re-indexes it.
	scopeBack := kb.ContentScope{Generation: 3}
	gotMeta, err := k.Get(ctx, kb.GetRequest{Path: "AGENTS.md"}, scopeBack)
	if err != nil {
		t.Fatalf("Get(AGENTS.md) after removing from scope failed: %v", err)
	}
	if !gotMeta.Stale || gotMeta.Title != "Agents Rules v2" {
		t.Fatalf("unexpected Get(AGENTS.md) after removal: %+v", gotMeta)
	}
	stBack, err := k.Status(ctx, scopeBack)
	if err != nil {
		t.Fatalf("status after removal: %v", err)
	}
	if stBack.Pending.Added != wantDeletedPending {
		t.Fatalf("pending added after removal = %d, want %d", stBack.Pending.Added, wantDeletedPending)
	}
	resBack, err := k.Sync(ctx, kb.SyncOptions{}, scopeBack)
	if err != nil {
		t.Fatalf("sync after removal: %v", err)
	}
	if resBack.Added != wantDeletedPending {
		t.Fatalf("sync added after removal = %d, want %d", resBack.Added, wantDeletedPending)
	}
	srBack, err := k.Search(ctx, kb.SearchRequest{Question: "MetaTokenUnique"})
	if err != nil {
		t.Fatalf("search after re-indexing: %v", err)
	}
	if len(srBack.Hits) == 0 {
		t.Fatal("expected MetaTokenUnique to be searchable again after re-indexing")
	}
}

func TestSyncGenerationMonotonicity(t *testing.T) {
	ctx := context.Background()

	listPaths := func(t *testing.T, k *kb.KB) []string {
		t.Helper()
		lr, err := k.List(kb.ListRequest{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		out := make([]string, len(lr.Items))
		for i, it := range lr.Items {
			out[i] = it.Path
		}
		return out
	}

	t.Run("high-gen followed by late low-gen does not regress", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "doc.md", "# Doc\n")
		writeFile(t, root, "meta.md", "# Meta\n")
		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())

		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 2, MetaFiles: []string{"meta.md"}}); err != nil {
			t.Fatalf("gen2 sync: %v", err)
		}
		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1}); err != nil {
			t.Fatalf("late gen1 sync: %v", err)
		}
		if got := listPaths(t, k); !reflect.DeepEqual(got, []string{"doc.md"}) {
			t.Fatalf("indexed paths = %v, want [doc.md] (must not regress to gen1)", got)
		}
	})

	t.Run("failed high-gen followed by late low-gen retries under high-gen", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "doc.md", "# Doc\n")
		writeFile(t, root, "meta.md", "# Meta\n")
		inf := newHybridInfer("fp-v1")
		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), inf)

		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1}); err != nil {
			t.Fatalf("gen1 sync: %v", err)
		}

		// Force gen2 sync to fail during embed.
		inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
			return nil, errors.New("boom")
		}
		if _, err := k.Sync(ctx, kb.SyncOptions{Full: true}, kb.ContentScope{Generation: 2, MetaFiles: []string{"meta.md"}}); err == nil {
			t.Fatal("expected gen2 sync to fail")
		}

		// Restore embed and run late low-gen sync; must still apply gen2.
		inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0, 0}
			}
			return out, nil
		}
		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1}); err != nil {
			t.Fatalf("late gen1 retry sync: %v", err)
		}
		if got := listPaths(t, k); !reflect.DeepEqual(got, []string{"doc.md"}) {
			t.Fatalf("indexed paths = %v, want [doc.md] (failed gen2 must stick)", got)
		}
	})

	t.Run("cancelled high-gen waiter does not roll back accepted generation", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "doc.md", "# Doc\n")
		writeFile(t, root, "meta.md", "# Meta\n")
		inf := newHybridInfer("fp-v1")

		round1Started := make(chan struct{})
		releaseRound1 := make(chan struct{})
		var embedCall atomic.Int32
		inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
			if kind == infer.EmbedDocument && embedCall.Add(1) == 1 {
				close(round1Started)
				<-releaseRound1
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0, 0}
			}
			return out, nil
		}

		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), inf)
		r1Err := make(chan error, 1)
		go func() {
			_, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1})
			r1Err <- err
		}()
		<-round1Started

		// Queue gen2 waiter then cancel it.
		waitCtx, cancelWait := context.WithCancel(ctx)
		wErr := make(chan error, 1)
		go func() {
			_, err := k.Sync(waitCtx, kb.SyncOptions{}, kb.ContentScope{Generation: 2, MetaFiles: []string{"meta.md"}})
			wErr <- err
		}()
		time.Sleep(30 * time.Millisecond)
		cancelWait()
		if err := <-wErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled gen2 waiter err = %v, want context.Canceled", err)
		}

		// Finish round 1 (which captured gen1).
		close(releaseRound1)
		if err := <-r1Err; err != nil {
			t.Fatalf("round 1 err: %v", err)
		}
		if got := listPaths(t, k); !reflect.DeepEqual(got, []string{"doc.md", "meta.md"}) {
			t.Fatalf("after round 1 (gen1) paths = %v, want [doc.md meta.md]", got)
		}

		// Late gen1 sync must run under the accepted gen2.
		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1}); err != nil {
			t.Fatalf("late gen1 sync: %v", err)
		}
		if got := listPaths(t, k); !reflect.DeepEqual(got, []string{"doc.md"}) {
			t.Fatalf("indexed paths = %v, want [doc.md] (cancelled gen2 must not roll back)", got)
		}
	})

	t.Run("pre-cancelled ctx does not advance generation", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "doc.md", "# Doc\n")
		writeFile(t, root, "meta.md", "# Meta\n")
		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), newBM25OnlyInfer())

		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1}); err != nil {
			t.Fatalf("gen1 sync: %v", err)
		}

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := k.Sync(cancelled, kb.SyncOptions{}, kb.ContentScope{Generation: 5, MetaFiles: []string{"meta.md"}}); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancelled gen5 err = %v, want context.Canceled", err)
		}

		if _, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1}); err != nil {
			t.Fatalf("subsequent gen1 sync: %v", err)
		}
		if got := listPaths(t, k); !reflect.DeepEqual(got, []string{"doc.md", "meta.md"}) {
			t.Fatalf("indexed paths = %v, want [doc.md meta.md] (pre-cancelled gen5 must not advance)", got)
		}
	})

	t.Run("low-gen Full true merged with high-gen applies both", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "doc.md", "# Doc\n")
		writeFile(t, root, "meta.md", "# Meta\n")
		inf := newHybridInfer("fp-v1")

		round1Started := make(chan struct{})
		releaseRound1 := make(chan struct{})
		var embedCall atomic.Int32
		inf.embedFn = func(ctx context.Context, kind infer.EmbedKind, texts []string) ([][]float32, error) {
			if kind == infer.EmbedDocument && embedCall.Add(1) == 1 {
				close(round1Started)
				<-releaseRound1
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0, 0}
			}
			return out, nil
		}

		k := openTestKB(t, root, filepath.Join(t.TempDir(), "kb.db"), inf)
		r1Err := make(chan error, 1)
		go func() {
			_, err := k.Sync(ctx, kb.SyncOptions{}, kb.ContentScope{Generation: 1})
			r1Err <- err
		}()
		<-round1Started

		// Coalesce low-gen Full:true and high-gen Full:false into pending round 2.
		lowRes := make(chan kb.SyncResult, 1)
		lowErr := make(chan error, 1)
		go func() {
			res, err := k.Sync(ctx, kb.SyncOptions{Full: true}, kb.ContentScope{Generation: 1})
			lowRes <- res
			lowErr <- err
		}()

		highRes := make(chan kb.SyncResult, 1)
		highErr := make(chan error, 1)
		go func() {
			res, err := k.Sync(ctx, kb.SyncOptions{Full: false}, kb.ContentScope{Generation: 2, MetaFiles: []string{"meta.md"}})
			highRes <- res
			highErr <- err
		}()

		time.Sleep(30 * time.Millisecond)
		close(releaseRound1)

		if err := <-r1Err; err != nil {
			t.Fatalf("round 1 err: %v", err)
		}
		if err := <-lowErr; err != nil {
			t.Fatalf("low-gen waiter err: %v", err)
		}
		if err := <-highErr; err != nil {
			t.Fatalf("high-gen waiter err: %v", err)
		}
		lr := <-lowRes
		hr := <-highRes
		if !lr.FullReembed || !hr.FullReembed {
			t.Fatalf("expected FullReembed=true for both coalesced waiters, got low=%+v high=%+v", lr, hr)
		}
		if got := listPaths(t, k); !reflect.DeepEqual(got, []string{"doc.md"}) {
			t.Fatalf("indexed paths = %v, want [doc.md] (gen2 scope must apply with Full)", got)
		}
	})
}
