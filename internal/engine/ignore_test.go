package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/store"
)

func TestIgnoreMatcherRules(t *testing.T) {
	m, err := newIgnoreMatcher([]string{
		"# comment",
		"",
		"AGENTS.md",
		"CLAUDE.md",
		"docker/",
		"assets/",
		"topics/drafts/*.md",
		"*.tmp.md",
	})
	if err != nil {
		t.Fatalf("newIgnoreMatcher: %v", err)
	}

	ignoredFiles := []string{
		"AGENTS.md",
		"sub/AGENTS.md",
		"CLAUDE.md",
		"docker/README.md",
		"docker/nested/guide.md",
		"assets/notes.md",
		"topics/drafts/wip.md",
		"topics/scratch.tmp.md",
	}
	for _, p := range ignoredFiles {
		if !m.MatchFile(p) {
			t.Errorf("expected %q to be ignored", p)
		}
	}

	keptFiles := []string{
		"README.md",
		"topics/vela.md",
		"topics/drafts/sub/keep.md",
		"inbox/2026-11-27.md",
	}
	for _, p := range keptFiles {
		if m.MatchFile(p) {
			t.Errorf("expected %q NOT to be ignored", p)
		}
	}

	if !m.MatchDir("docker") || !m.MatchDir("assets") {
		t.Errorf("expected docker/ and assets/ dirs to match MatchDir")
	}
	if m.MatchDir("topics") {
		t.Errorf("expected topics dir NOT to match MatchDir")
	}
}

func TestIgnoreMatcherRejectsUnsupportedSyntax(t *testing.T) {
	for _, pat := range []string{"!keep.md", "  !AGENTS.md", "topics/**/*.md", "**/drafts/"} {
		if _, err := newIgnoreMatcher([]string{pat}); err == nil {
			t.Errorf("newIgnoreMatcher(%q) succeeded, want explicit unsupported syntax error", pat)
		}
	}
}

func TestIgnoreMatcherAllowsFile(t *testing.T) {
	m, err := newIgnoreMatcher([]string{
		"/AGENTS.md",
		"docker/",
		"topics/drafts/*.md",
	})
	if err != nil {
		t.Fatalf("newIgnoreMatcher: %v", err)
	}

	allowed := []string{
		"README.md",
		"sub/AGENTS.md",
		"topics/vela.md",
		"topics/NOTES.MD",
		"topics/drafts/sub/keep.md",
	}
	for _, p := range allowed {
		if !m.AllowsFile(p) {
			t.Errorf("AllowsFile(%q) = false, want true", p)
		}
	}

	rejected := []string{
		"",
		"notes.txt",
		"assets/image.png",
		".git/README.md",
		"topics/.hidden/note.md",
		"node_modules/pkg/README.md",
		"AGENTS.md",
		"docker/README.md",
		"topics/drafts/wip.md",
	}
	for _, p := range rejected {
		if m.AllowsFile(p) {
			t.Errorf("AllowsFile(%q) = true, want false", p)
		}
	}

	var nilMatcher *ignoreMatcher
	if !nilMatcher.AllowsFile("topics/note.md") {
		t.Errorf("nil matcher should allow eligible markdown file")
	}
	if nilMatcher.AllowsFile(".git/note.md") || nilMatcher.AllowsFile("image.png") {
		t.Errorf("nil matcher should still enforce built-in markdown and dir eligibility")
	}
}

func TestEngineIgnoreViaVelaIgnoreFile(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	writeFile(".velaignore", "# KB ignore rules\n/AGENTS.md\n/CLAUDE.md\n/docker/\n/assets/\n")
	writeFile("AGENTS.md", "# Collaboration Rules\nDo not index me.")
	writeFile("CLAUDE.md", "# Claude Rules\nDo not index me.")
	writeFile("docker/README.md", "# Docker Infra\nExcluded dir.")
	writeFile("assets/image.png", "binary-bytes")
	writeFile("assets/readme.md", "# Asset Note\nExcluded dir.")
	writeFile("topics/real-note.md", "# Real Note\nThis is real knowledge.")

	st, err := store.Open(filepath.Join(t.TempDir(), "vela.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	eng, err := New(ctx, Config{
		RootDir: root,
		Store:   st,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer eng.Close()

	res, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if res.Added != 1 {
		t.Fatalf("Sync Added = %d, want 1 (only topics/real-note.md)", res.Added)
	}

	listRes, err := eng.List(ctx, model.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listRes.Items) != 1 || listRes.Items[0].Path != "topics/real-note.md" {
		t.Fatalf("List items = %+v, want only topics/real-note.md", listRes.Items)
	}

	// Get must reject ignored files with fs.ErrInvalid.
	for _, blocked := range []string{"AGENTS.md", "CLAUDE.md", "docker/README.md", "assets/readme.md", "assets/image.png"} {
		if _, err := eng.Get(ctx, model.GetRequest{Path: blocked}); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Get(%q) err = %v, want fs.ErrInvalid", blocked, err)
		}
	}

	// Status should report 0 pending changes.
	stRes, err := eng.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if stRes.PendingAdded != 0 || stRes.PendingModified != 0 || stRes.PendingDeleted != 0 {
		t.Fatalf("Status pending = (%d,%d,%d), want (0,0,0)", stRes.PendingAdded, stRes.PendingModified, stRes.PendingDeleted)
	}

	// Editing .velaignore dynamically removes newly ignored docs on next Sync.
	writeFile(".velaignore", "AGENTS.md\ndocker/\nassets/\ntopics/real-note.md\n")
	sync2, err := eng.Sync(ctx)
	if err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if sync2.Deleted != 1 {
		t.Fatalf("second Sync Deleted = %d, want 1", sync2.Deleted)
	}
}
