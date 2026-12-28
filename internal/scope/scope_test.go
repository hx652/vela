package scope_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/hx652/vela/internal/scope"
)

func createFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestFileClassString(t *testing.T) {
	if got := scope.ClassIgnored.String(); got != "ignored" {
		t.Errorf("ClassIgnored.String() = %q, want ignored", got)
	}
	if got := scope.ClassMeta.String(); got != "meta" {
		t.Errorf("ClassMeta.String() = %q, want meta", got)
	}
	if got := scope.ClassContent.String(); got != "content" {
		t.Errorf("ClassContent.String() = %q, want content", got)
	}
	if got := scope.FileClass(99).String(); got != "unknown" {
		t.Errorf("FileClass(99).String() = %q, want unknown", got)
	}
}

func TestNormalizeRelPath(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"a/b.md", "a/b.md"},
		{"./a/b.md", "a/b.md"},
		{"a//b/./c.md", "a/b/c.md"},
		{`a\b\c.md`, "a/b/c.md"},
		{"a/b/../c.md", "a/c.md"},
	}
	for _, tc := range valid {
		got, err := scope.NormalizeRelPath(tc.in)
		if err != nil {
			t.Errorf("NormalizeRelPath(%q) unexpected err: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeRelPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{"", ".", "./", "/abs/path.md", "..", "../outside.md", "a/../../outside.md"}
	for _, in := range invalid {
		if _, err := scope.NormalizeRelPath(in); !errors.Is(err, scope.ErrPathEscape) {
			t.Errorf("NormalizeRelPath(%q) err = %v, want ErrPathEscape", in, err)
		}
	}
}

func TestNewClassifier_RootCanonicalizationAndDefensiveCopies(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-kb")
	linkRoot := filepath.Join(base, "link-kb")
	if err := os.MkdirAll(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}

	metaIn := []string{"./AGENTS.md", "docs/CONVENTIONS.md"}
	ignoreIn := []byte("drafts/\n")
	c, err := scope.NewClassifier(linkRoot, metaIn, ignoreIn)
	if err != nil {
		t.Fatalf("NewClassifier: %v", err)
	}

	wantRoot, _ := filepath.EvalSymlinks(realRoot)
	if c.Root() != wantRoot {
		t.Errorf("Root() = %q, want %q", c.Root(), wantRoot)
	}

	// Mutate inputs after construction.
	metaIn[0] = "MUTATED.md"
	ignoreIn[0] = 'X'

	gotMeta := c.MetaFiles()
	wantMeta := []string{"AGENTS.md", "docs/CONVENTIONS.md"}
	if !reflect.DeepEqual(gotMeta, wantMeta) {
		t.Errorf("MetaFiles() = %v, want %v", gotMeta, wantMeta)
	}

	// Mutate returned MetaFiles copy.
	gotMeta[0] = "CORRUPTED.md"
	if !reflect.DeepEqual(c.MetaFiles(), wantMeta) {
		t.Errorf("MetaFiles() did not return defensive copy")
	}

	// Non-existent root or file-as-root fails.
	if _, err := scope.NewClassifier(filepath.Join(base, "missing"), nil, nil); err == nil {
		t.Errorf("expected error for missing rootDir")
	}
	notDir := createFile(t, base, "file.txt", "x")
	if _, err := scope.NewClassifier(notDir, nil, nil); err == nil {
		t.Errorf("expected error for non-directory rootDir")
	}
}

func TestClassifier_IgnoreRulesAndClassification(t *testing.T) {
	root := t.TempDir()
	ignore := []byte("\xEF\xBB\xBF# comment line\r\n\r\n/AGENTS.md\rdrafts/\n*.tmp\n")
	c, err := scope.NewClassifier(root, []string{"README.md", "sub/AGENTS.md"}, ignore)
	if err != nil {
		t.Fatalf("NewClassifier: %v", err)
	}

	cases := []struct {
		rel   string
		isDir bool
		want  scope.FileClass
	}{
		// Root-anchored /AGENTS.md ignores root AGENTS.md, NOT sub/AGENTS.md.
		{"AGENTS.md", false, scope.ClassIgnored},
		{"sub/AGENTS.md", false, scope.ClassMeta},
		// Built-in hidden / .git rules.
		{".git", true, scope.ClassIgnored},
		{".git/config", false, scope.ClassIgnored},
		{".hidden", false, scope.ClassIgnored},
		{"sub/.secret/doc.md", false, scope.ClassIgnored},
		{".velaignore", false, scope.ClassIgnored},
		// Directory-only rule drafts/ ignores dir and files inside, not a regular file named drafts.
		{"drafts", true, scope.ClassIgnored},
		{"drafts/note.md", false, scope.ClassIgnored},
		{"sub/drafts", true, scope.ClassIgnored},
		{"sub/drafts/note.md", false, scope.ClassIgnored},
		{"drafts", false, scope.ClassContent},
		// Unanchored glob rule *.tmp.
		{"foo.tmp", false, scope.ClassIgnored},
		{"a/b/bar.tmp", false, scope.ClassIgnored},
		// Meta vs Content.
		{"README.md", false, scope.ClassMeta},
		{"docs/guide.md", false, scope.ClassContent},
		{"docs", true, scope.ClassContent},
	}

	for _, tc := range cases {
		got, err := c.ClassifyPath(tc.rel, tc.isDir)
		if err != nil {
			t.Errorf("ClassifyPath(%q, %v) unexpected err: %v", tc.rel, tc.isDir, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ClassifyPath(%q, %v) = %v, want %v", tc.rel, tc.isDir, got, tc.want)
		}
		wantIgnored := tc.want == scope.ClassIgnored
		if gotIgnored := c.IsIgnored(tc.rel, tc.isDir); gotIgnored != wantIgnored {
			t.Errorf("IsIgnored(%q, %v) = %v, want %v", tc.rel, tc.isDir, gotIgnored, wantIgnored)
		}
	}

	// Invalid / escaping paths.
	for _, bad := range []string{"", "/etc/passwd", "../outside.md"} {
		if _, err := c.ClassifyPath(bad, false); !errors.Is(err, scope.ErrPathEscape) {
			t.Errorf("ClassifyPath(%q) err = %v, want ErrPathEscape", bad, err)
		}
		if !c.IsIgnored(bad, false) {
			t.Errorf("IsIgnored(%q) = false, want true", bad)
		}
	}
}

func TestNewClassifier_InvalidIgnoreRulesFailFast(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name string
		rule string
	}{
		{"leading negation", "!keep.md\n"},
		{"globstar prefix", "**/secret.md\n"},
		{"globstar middle", "a/**/b.md\n"},
		{"bare globstar", "**\n"},
		{"invalid glob syntax", "[unclosed\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := scope.NewClassifier(root, nil, []byte(tc.rule))
			if !errors.Is(err, scope.ErrInvalidIgnoreRule) {
				t.Fatalf("NewClassifier(%s) err = %v, want ErrInvalidIgnoreRule", tc.name, err)
			}
		})
	}
}

func TestNewClassifier_MetaIgnoredConflictAndSymlinks(t *testing.T) {
	t.Run("meta matched directly by ignore rule", func(t *testing.T) {
		root := t.TempDir()
		_, err := scope.NewClassifier(root, []string{"AGENTS.md"}, []byte("/AGENTS.md\n"))
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Fatalf("err = %v, want ErrMetaIgnoredConflict", err)
		}
	})

	t.Run("meta inside ignored parent directory", func(t *testing.T) {
		root := t.TempDir()
		_, err := scope.NewClassifier(root, []string{"private/META.md"}, []byte("private/\n"))
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Fatalf("err = %v, want ErrMetaIgnoredConflict", err)
		}
	})

	t.Run("meta matched by built-in hidden rule", func(t *testing.T) {
		root := t.TempDir()
		_, err := scope.NewClassifier(root, []string{".hidden.md"}, nil)
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Fatalf("err = %v, want ErrMetaIgnoredConflict", err)
		}
	})

	t.Run("meta symlink pointing to ignored target", func(t *testing.T) {
		root := t.TempDir()
		ignoredTarget := createFile(t, root, "ignored/secret.md", "secret")
		if err := os.Symlink(ignoredTarget, filepath.Join(root, "META.md")); err != nil {
			t.Fatal(err)
		}
		_, err := scope.NewClassifier(root, []string{"META.md"}, []byte("ignored/\n"))
		if !errors.Is(err, scope.ErrMetaIgnoredConflict) {
			t.Fatalf("err = %v, want ErrMetaIgnoredConflict", err)
		}
	})

	t.Run("meta symlink escaping root", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "kb")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := createFile(t, parent, "outside.md", "outside")
		if err := os.Symlink(outside, filepath.Join(root, "META.md")); err != nil {
			t.Fatal(err)
		}
		_, err := scope.NewClassifier(root, []string{"META.md"}, nil)
		if !errors.Is(err, scope.ErrPathEscape) {
			t.Fatalf("err = %v, want ErrPathEscape", err)
		}
	})
}

func TestClassifier_Resolve(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "kb")
	sibling := filepath.Join(parent, "kb2") // prefix-collision trap!
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}

	contentPath := createFile(t, root, "docs/guide.md", "# Guide\n")
	metaPath := createFile(t, root, "AGENTS.md", "# Rules\n")
	ignoredPath := createFile(t, root, "drafts/wip.md", "# WIP\n")
	outsidePath := createFile(t, sibling, "secret.md", "# Outside\n")

	if err := os.Symlink(contentPath, filepath.Join(root, "link-content.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(metaPath, filepath.Join(root, "link-meta.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ignoredPath, filepath.Join(root, "link-ignored.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsidePath, filepath.Join(root, "link-escape.md")); err != nil {
		t.Fatal(err)
	}

	c, err := scope.NewClassifier(root, []string{"AGENTS.md"}, []byte("drafts/\n"))
	if err != nil {
		t.Fatalf("NewClassifier: %v", err)
	}

	// Regular content file.
	res, err := c.Resolve("./docs/guide.md")
	if err != nil {
		t.Fatalf("Resolve content: %v", err)
	}
	if res.RelPath != "docs/guide.md" || res.TargetRelPath != "docs/guide.md" || res.Class != scope.ClassContent {
		t.Errorf("Resolve content = %+v", res)
	}
	if res.AbsPath != filepath.Join(c.Root(), "docs", "guide.md") {
		t.Errorf("AbsPath = %q, want under %q", res.AbsPath, c.Root())
	}

	// Symlink to content file.
	res, err = c.Resolve("link-content.md")
	if err != nil {
		t.Fatalf("Resolve link-content: %v", err)
	}
	if res.RelPath != "link-content.md" || res.TargetRelPath != "docs/guide.md" || res.Class != scope.ClassContent {
		t.Errorf("Resolve link-content = %+v", res)
	}

	// Symlink to meta file -> ClassMeta.
	res, err = c.Resolve("link-meta.md")
	if err != nil {
		t.Fatalf("Resolve link-meta: %v", err)
	}
	if res.Class != scope.ClassMeta || res.TargetRelPath != "AGENTS.md" {
		t.Errorf("Resolve link-meta = %+v, want ClassMeta", res)
	}

	// Symlink to ignored file -> ClassIgnored.
	res, err = c.Resolve("link-ignored.md")
	if err != nil {
		t.Fatalf("Resolve link-ignored: %v", err)
	}
	if res.Class != scope.ClassIgnored || res.TargetRelPath != "drafts/wip.md" {
		t.Errorf("Resolve link-ignored = %+v, want ClassIgnored", res)
	}

	// Symlink escaping to sibling directory with shared prefix ("kb2") -> ErrPathEscape.
	if _, err := c.Resolve("link-escape.md"); !errors.Is(err, scope.ErrPathEscape) {
		t.Errorf("Resolve link-escape err = %v, want ErrPathEscape", err)
	}

	// Lexical escape -> ErrPathEscape.
	if _, err := c.Resolve("../kb2/secret.md"); !errors.Is(err, scope.ErrPathEscape) {
		t.Errorf("Resolve lexical escape err = %v, want ErrPathEscape", err)
	}

	// Non-existent file -> fs.ErrNotExist.
	if _, err := c.Resolve("docs/missing.md"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Resolve missing err = %v, want fs.ErrNotExist", err)
	}
}

func TestLoadClassifier(t *testing.T) {
	root := t.TempDir()

	// Missing .velaignore succeeds with empty rules.
	c1, err := scope.LoadClassifier(root, []string{"AGENTS.md"})
	if err != nil {
		t.Fatalf("LoadClassifier without .velaignore: %v", err)
	}
	if c1.IsIgnored("drafts/a.md", false) {
		t.Errorf("expected drafts/a.md not ignored when .velaignore missing")
	}

	// Present .velaignore is loaded.
	createFile(t, root, scope.DefaultIgnoreFile, "drafts/\n")
	c2, err := scope.LoadClassifier(root, []string{"AGENTS.md"})
	if err != nil {
		t.Fatalf("LoadClassifier with .velaignore: %v", err)
	}
	if !c2.IsIgnored("drafts/a.md", false) {
		t.Errorf("expected drafts/a.md ignored after creating .velaignore")
	}
}

func TestContentScopeFingerprint_DeterministicAndSensitive(t *testing.T) {
	root := t.TempDir()

	c1, err := scope.NewClassifier(root, []string{"AGENTS.md", "docs/A.md"}, []byte("drafts/\n*.tmp\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Equivalent rules with BOM, CRLF, comments, blank lines.
	c2, err := scope.NewClassifier(root, []string{"./AGENTS.md", "docs//A.md"}, []byte("\xEF\xBB\xBF# comment\r\n\r\ndrafts/\r\n*.tmp\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Different ignore rules.
	c3, err := scope.NewClassifier(root, []string{"AGENTS.md", "docs/A.md"}, []byte("drafts/\n*.bak\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Different meta_files.
	c4, err := scope.NewClassifier(root, []string{"AGENTS.md"}, []byte("drafts/\n*.tmp\n"))
	if err != nil {
		t.Fatal(err)
	}

	fp1 := c1.ContentScopeFingerprint()
	fp2 := c2.ContentScopeFingerprint()
	fp3 := c3.ContentScopeFingerprint()
	fp4 := c4.ContentScopeFingerprint()

	if fp1 == "" {
		t.Fatalf("fingerprint should not be empty")
	}
	if fp1 != fp2 {
		t.Errorf("equivalent scopes produced different fingerprints: %q vs %q", fp1, fp2)
	}
	if fp1 == fp3 {
		t.Errorf("different ignore rules produced same fingerprint %q", fp1)
	}
	if fp1 == fp4 {
		t.Errorf("different meta_files produced same fingerprint %q", fp1)
	}

	// Concurrent access check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if got := c1.ContentScopeFingerprint(); got != fp1 {
					t.Errorf("concurrent fingerprint mismatch: %q != %q", got, fp1)
				}
			}
		}()
	}
	wg.Wait()
}
