package ignore_test

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/hx652/vela/internal/ignore"
)

func TestNilAndZeroMatcherBuiltins(t *testing.T) {
	var nilMatcher *ignore.Matcher
	var zeroMatcher ignore.Matcher

	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"", false, false},
		{"", true, false},
		{".", false, false},
		{".", true, false},
		{"notes.md", false, false},
		{"docs/guide.md", false, false},
		{".velaignore", false, true},
		{".hidden.md", false, true},
		{"docs/.hidden.md", false, true},
		{".git", true, true},
		{".git/config", false, true},
		{"docs/.obsidian/workspace.json", false, true},
		{"node_modules", true, true},
		{"node_modules/pkg/readme.md", false, true},
		{"web/node_modules", true, true},
		{"web/node_modules/pkg/readme.md", false, true},
		{"node_modules", false, false},
		{"docs/node_modules", false, false},
	}

	for _, tc := range cases {
		if got := nilMatcher.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("nil.Match(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
		if got := zeroMatcher.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("zero.Match(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}
}

func TestCompileEmptyAndComments(t *testing.T) {
	raw := "\xEF\xBB\xBF\r\n   \t  \r# top comment\n  \t # indented comment\r\n\n"
	m, err := ignore.Compile([]byte(raw))
	if err != nil {
		t.Fatalf("Compile() unexpected error: %v", err)
	}
	if m.Match("readme.md", false) {
		t.Errorf("expected readme.md not to be ignored")
	}
	if !m.Match(".git/HEAD", false) {
		t.Errorf("expected built-in hidden dir exclusion to apply")
	}
}

func TestCompileAndMatchRules(t *testing.T) {
	raw := strings.Join([]string{
		"# comment",
		"  *.tmp  ",
		"drafts/",
		"/root-only.md",
		"/topdir/",
		"docs/private",
		"sub/dir/",
		"note-?.md",
		"log-[0-9].txt",
	}, "\r\n")

	m, err := ignore.Compile([]byte(raw))
	if err != nil {
		t.Fatalf("Compile() unexpected error: %v", err)
	}

	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		// Unanchored glob without '/': matches at any depth.
		{"a.tmp", false, true},
		{"a/b/c.tmp", false, true},
		{"a/dir.tmp/file.md", false, true},
		{"a.tmp.md", false, false},

		// Unanchored directory rule: matches dir and all descendants at any depth, not regular files.
		{"drafts", true, true},
		{"drafts", false, false},
		{"drafts/post.md", false, true},
		{"a/b/drafts", true, true},
		{"a/b/drafts/post.md", false, true},
		{"a/b/drafts", false, false},

		// Leading '/' anchored file rule.
		{"root-only.md", false, true},
		{"sub/root-only.md", false, false},

		// Leading '/' anchored dir rule.
		{"topdir", true, true},
		{"topdir", false, false},
		{"topdir/a.md", false, true},
		{"sub/topdir", true, false},
		{"sub/topdir/a.md", false, false},

		// Internal '/' without leading '/': anchored to root.
		{"docs/private", false, true},
		{"docs/private", true, true},
		{"docs/private/secret.md", false, true},
		{"other/docs/private", false, false},
		{"other/docs/private/secret.md", false, false},

		// Internal '/' with trailing '/': anchored dir rule.
		{"sub/dir", true, true},
		{"sub/dir", false, false},
		{"sub/dir/a.md", false, true},
		{"x/sub/dir/a.md", false, false},

		// Single-char wildcard and character class.
		{"note-1.md", false, true},
		{"a/note-x.md", false, true},
		{"note-12.md", false, false},
		{"log-5.txt", false, true},
		{"log-a.txt", false, false},
	}

	for _, tc := range cases {
		if got := m.Match(tc.path, tc.isDir); got != tc.want {
			t.Errorf("Match(%q, %v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}
}

func TestCompileUnsupportedSyntax(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantLine string
	}{
		{
			name:     "leading negation",
			raw:      "*.tmp\n!keep.tmp\n",
			wantLine: "2",
		},
		{
			name:     "indented negation",
			raw:      "  \t !keep.tmp",
			wantLine: "1",
		},
		{
			name:     "globstar",
			raw:      "# ok\n\n**/secret.md\n",
			wantLine: "3",
		},
		{
			name:     "inline globstar",
			raw:      "a/**/b.md",
			wantLine: "1",
		},
		{
			name:     "invalid glob unclosed bracket",
			raw:      "ok.md\nbad[abc.md\n",
			wantLine: "2",
		},
		{
			name:     "invalid glob in second segment",
			raw:      "dir/bad[.md\n",
			wantLine: "1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ignore.Compile([]byte(tc.raw))
			if err == nil {
				t.Fatalf("Compile(%q) succeeded, want ErrUnsupportedSyntax", tc.raw)
			}
			if !errors.Is(err, ignore.ErrUnsupportedSyntax) {
				t.Errorf("Compile(%q) error = %v, want wrapping ErrUnsupportedSyntax", tc.raw, err)
			}
			if !strings.Contains(err.Error(), tc.wantLine) {
				t.Errorf("Compile(%q) error = %q, want line number %s", tc.raw, err.Error(), tc.wantLine)
			}
		})
	}
}

func TestMatcherConcurrentUse(t *testing.T) {
	m, err := ignore.Compile([]byte("*.tmp\ndrafts/\n/secret.md\n"))
	if err != nil {
		t.Fatalf("Compile() error: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if !m.Match("drafts/a.md", false) {
					t.Errorf("expected drafts/a.md to match")
				}
				if m.Match("docs/a.md", false) {
					t.Errorf("expected docs/a.md not to match")
				}
				if !m.Match(".hidden/a.md", false) {
					t.Errorf("expected .hidden/a.md to match")
				}
			}
		}()
	}
	wg.Wait()
}

func TestMatchDeepPathAncestors(t *testing.T) {
	m, err := ignore.Compile([]byte("drafts/\n/a/b/c/\n*.tmp\n"))
	if err != nil {
		t.Fatalf("Compile() error: %v", err)
	}

	deep := strings.Repeat("dir/", 200) + "leaf.md"
	if m.Match(deep, false) {
		t.Errorf("expected deep clean path not to match")
	}

	deepDrafts := strings.Repeat("dir/", 150) + "drafts/" + strings.Repeat("sub/", 50) + "leaf.md"
	if !m.Match(deepDrafts, false) {
		t.Errorf("expected deep path under drafts/ to match")
	}

	deepAnchored := "a/b/c/" + strings.Repeat("sub/", 100) + "leaf.md"
	if !m.Match(deepAnchored, false) {
		t.Errorf("expected deep path under anchored /a/b/c/ to match")
	}

	deepClean := strings.Repeat("dir/", 64) + "leaf.md"
	allocs := testing.AllocsPerRun(100, func() {
		if m.Match(deepClean, false) {
			t.Fatal("unexpected match")
		}
	})
	if allocs > 2 {
		t.Errorf("Match on clean deep path allocated %.1f times, want <= 2", allocs)
	}
}
