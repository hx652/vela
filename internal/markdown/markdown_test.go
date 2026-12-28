package markdown_test

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hx652/vela/internal/markdown"
)

func TestSplitLines(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []string
	}{
		{
			name: "nil input",
			in:   nil,
			want: []string{},
		},
		{
			name: "empty input",
			in:   []byte(""),
			want: []string{},
		},
		{
			name: "BOM only",
			in:   []byte("\xEF\xBB\xBF"),
			want: []string{},
		},
		{
			name: "single leading BOM stripped",
			in:   []byte("\xEF\xBB\xBFhello\nworld\n"),
			want: []string{"hello", "world"},
		},
		{
			name: "only single leading BOM stripped",
			in:   []byte("\xEF\xBB\xBF\xEF\xBB\xBFhello"),
			want: []string{"\xEF\xBB\xBFhello"},
		},
		{
			name: "CRLF normalized and trailing newline dropped",
			in:   []byte("a\r\nb\r\nc\r\n"),
			want: []string{"a", "b", "c"},
		},
		{
			name: "lone CR normalized",
			in:   []byte("a\rb\rc\r"),
			want: []string{"a", "b", "c"},
		},
		{
			name: "mixed line endings without trailing newline",
			in:   []byte("a\r\nb\rc\nd"),
			want: []string{"a", "b", "c", "d"},
		},
		{
			name: "double trailing newline preserves one empty line",
			in:   []byte("a\n\n"),
			want: []string{"a", ""},
		},
		{
			name: "single newline only",
			in:   []byte("\n"),
			want: []string{""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := markdown.SplitLines(tc.in)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("SplitLines(%q) = %#v, want %#v", string(tc.in), got, tc.want)
			}
		})
	}
}

func TestParse_FrontmatterAndSummaryChunk(t *testing.T) {
	doc := []byte(`---
title: Architecture Overview
summary: "  Core system design and boundaries.  "
tags:
  - architecture
  - design
created: 20250101
updated_at: 1700000000
---
# Ignored As Title Because Frontmatter Wins

Body paragraph explaining the architecture.
`)

	got := markdown.Parse("docs/arch.md", doc)
	if got.Title != "Architecture Overview" {
		t.Errorf("Title = %q, want Architecture Overview", got.Title)
	}
	if got.Summary != "Core system design and boundaries." {
		t.Errorf("Summary = %q", got.Summary)
	}
	if !reflect.DeepEqual(got.Tags, []string{"architecture", "design"}) {
		t.Errorf("Tags = %v", got.Tags)
	}
	if got.CreatedAt != "20250101" {
		t.Errorf("CreatedAt = %q, want 20250101 (no float64 corruption)", got.CreatedAt)
	}
	if got.UpdatedAt != "1700000000" {
		t.Errorf("UpdatedAt = %q, want 1700000000 (no float64 corruption)", got.UpdatedAt)
	}
	if got.LineCount != len(markdown.SplitLines(doc)) {
		t.Errorf("LineCount = %d, want %d", got.LineCount, len(markdown.SplitLines(doc)))
	}

	if got.SummaryChunk == nil {
		t.Fatalf("SummaryChunk is nil, want non-nil")
	}
	if got.SummaryChunk.Text == "" || len(got.SummaryChunk.ContentHash) != 64 {
		t.Errorf("SummaryChunk = %+v, want non-empty text and 64-hex SHA-256", got.SummaryChunk)
	}
	if len(got.BodyChunks) == 0 {
		t.Fatalf("expected non-empty BodyChunks")
	}
	// SummaryChunk is structurally separate from BodyChunks.
	for i, bc := range got.BodyChunks {
		if bc.Ordinal != i {
			t.Errorf("BodyChunk[%d].Ordinal = %d", i, bc.Ordinal)
		}
		if bc.StartLine < 1 || bc.EndLine < bc.StartLine || bc.EndLine > got.LineCount {
			t.Errorf("BodyChunk[%d] invalid line range %d..%d (LineCount=%d)", i, bc.StartLine, bc.EndLine, got.LineCount)
		}
		if len(bc.ContentHash) != 64 {
			t.Errorf("BodyChunk[%d].ContentHash len = %d, want 64", i, len(bc.ContentHash))
		}
	}
}

func TestParse_TolerantInvalidFrontmatterAndTitleFallback(t *testing.T) {
	t.Run("malformed YAML frontmatter does not fail parse", func(t *testing.T) {
		doc := []byte("---\ntitle: [unclosed\n---\n# Real Heading\n\nSome content.\n")
		got := markdown.Parse("notes/sample.md", doc)
		if got.Title != "Real Heading" {
			t.Errorf("Title = %q, want Real Heading", got.Title)
		}
		if got.SummaryChunk != nil {
			t.Errorf("SummaryChunk = %+v, want nil", got.SummaryChunk)
		}
		if len(got.BodyChunks) == 0 {
			t.Errorf("expected body chunks despite malformed frontmatter")
		}
	})

	t.Run("filename fallback when no frontmatter title or H1", func(t *testing.T) {
		doc := []byte("## Subheading Only\n\nPlain body text.\n")
		got := markdown.Parse("guides/getting-started.md", doc)
		if got.Title != "getting-started" {
			t.Errorf("Title = %q, want getting-started", got.Title)
		}
	})

	t.Run("empty file produces no body chunks", func(t *testing.T) {
		got := markdown.Parse("empty.md", nil)
		if got.LineCount != 0 || len(got.BodyChunks) != 0 || got.SummaryChunk != nil {
			t.Errorf("empty Parse = %+v", got)
		}
	})
}

func TestParse_FencedCodeBlocksAndInlineCode(t *testing.T) {
	doc := []byte(strings.Join([]string{
		"Intro text with `[inline](ignored1.md)` and ``[multi-backtick](ignored2.md)``.",
		"",
		"   ```markdown",
		"# Fake H1 Inside Backtick Fence",
		"See [fake](ignored3.md) and ![img](ignored.png).",
		"~~~",
		"# Still Inside Backtick Fence (tilde cannot close backtick)",
		"```",
		"",
		"~~~~",
		"# Fake H1 Inside 4-Tilde Fence",
		"~~~",
		"[still-fenced](ignored4.md)",
		"~~~~",
		"",
		"# Real H1",
		"Real link [target](real.md) and ![pic](diagram.png).",
	}, "\n") + "\n")

	got := markdown.Parse("docs/test.md", doc)
	if got.Title != "Real H1" {
		t.Errorf("Title = %q, want Real H1 (fenced H1s must be ignored)", got.Title)
	}
	if len(got.Links) != 1 || got.Links[0].TargetPath != "docs/real.md" {
		t.Errorf("Links = %+v, want only docs/real.md", got.Links)
	}
	if len(got.Attachments) != 1 || got.Attachments[0].TargetPath != "docs/diagram.png" || !got.Attachments[0].IsImage {
		t.Errorf("Attachments = %+v, want only docs/diagram.png", got.Attachments)
	}
}

func TestParse_SectionMergingAndNoGluedWordsOnLongSplit(t *testing.T) {
	t.Run("small adjacent sibling sections merge", func(t *testing.T) {
		doc := []byte(strings.Join([]string{
			"# Guide",
			"## Part A",
			"Short section A text.",
			"## Part B",
			"Short section B text.",
			"## Part C",
			"Short section C text.",
		}, "\n") + "\n")

		got := markdown.Parse("guide.md", doc)
		if len(got.BodyChunks) == 0 {
			t.Fatalf("expected at least 1 body chunk")
		}
		if len(got.BodyChunks) >= 3 {
			t.Errorf("expected small sibling sections (<%d runes) to merge, got %d chunks", markdown.MinChunkRunes, len(got.BodyChunks))
		}
	})

	t.Run("oversized section splits without gluing words", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("# Long Section\n\n")
		// Build > MaxChunkRunes across many lines with distinct word tokens.
		for i := 0; i < 60; i++ {
			b.WriteString("alpha beta gamma delta epsilon zeta eta theta iota kappa\n")
		}
		doc := []byte(b.String())

		got := markdown.Parse("long.md", doc)
		if len(got.BodyChunks) < 2 {
			t.Fatalf("expected oversized section (>%d runes) to split into >=2 chunks, got %d", markdown.MaxChunkRunes, len(got.BodyChunks))
		}

		for i, ch := range got.BodyChunks {
			if strings.Contains(ch.Text, "kappaalpha") {
				t.Errorf("chunk %d glued adjacent words across line boundary", i)
			}
			if ch.StartLine < 1 || ch.EndLine < ch.StartLine || ch.EndLine > got.LineCount {
				t.Errorf("chunk %d invalid line range %d..%d", i, ch.StartLine, ch.EndLine)
			}
		}

		// Also test a single very long line (> MaxChunkRunes) of space-separated words.
		longLine := "# Huge Line\n\n" + strings.Repeat("word ", 400) + "\n"
		gotLong := markdown.Parse("hugeline.md", []byte(longLine))
		if len(gotLong.BodyChunks) < 2 {
			t.Fatalf("expected huge single line to split into >=2 chunks, got %d", len(gotLong.BodyChunks))
		}
		for i, ch := range gotLong.BodyChunks {
			if strings.Contains(ch.Text, "wordword") {
				t.Errorf("huge line chunk %d glued words together", i)
			}
		}
	})
}

func TestExtractReferences_SyntaxAndNormalizationOrder(t *testing.T) {
	// Include a very long multi-byte UTF-8 line to verify rune-safe ContextLine truncation.
	longUTF8Prefix := strings.Repeat("中", 220)
	doc := []byte(strings.Join([]string{
		"1. Nested parens: [nested](sub/file(1).md#sec-1)",
		"2. Angle brackets: [spaced](<sub/my doc.md>)",
		`3. Backslash unescape before slash conversion: [escaped](foo\(bar\).md)`,
		"4. URL percent-unescape: [encoded](dir%20one/note%282%29.md)",
		"5. Relative parent: [up](../shared/common.md#top)",
		"6. External links excluded: [web](https://example.com/a.md) [mail](mailto:a@b.com) [frag](#local)",
		"7. Local attachments: ![arch](assets/arch.png) and [spec](assets/spec.pdf) and ![ext](https://example.com/x.png)",
		"8. " + longUTF8Prefix + " [cjk](cjk.md)",
	}, "\n") + "\n")

	links, atts := markdown.ExtractReferences("guides/intro.md", doc)

	// Consistency with Parse.
	parsed := markdown.Parse("guides/intro.md", doc)
	if !reflect.DeepEqual(links, parsed.Links) {
		t.Errorf("ExtractReferences links != Parse links")
	}
	if !reflect.DeepEqual(atts, parsed.Attachments) {
		t.Errorf("ExtractReferences attachments != Parse attachments")
	}

	wantLinks := []struct {
		target   string
		fragment string
		text     string
		line     int
	}{
		{"guides/sub/file(1).md", "sec-1", "nested", 1},
		{"guides/sub/my doc.md", "", "spaced", 2},
		{"guides/foo(bar).md", "", "escaped", 3},
		{"guides/dir one/note(2).md", "", "encoded", 4},
		{"shared/common.md", "top", "up", 5},
		{"guides/cjk.md", "", "cjk", 8},
	}

	if len(links) != len(wantLinks) {
		t.Fatalf("len(links) = %d, want %d; got %+v", len(links), len(wantLinks), links)
	}
	for i, w := range wantLinks {
		g := links[i]
		if g.TargetPath != w.target || g.Fragment != w.fragment || g.Text != w.text || g.Line != w.line {
			t.Errorf("link[%d] = %+v, want target=%q frag=%q text=%q line=%d", i, g, w.target, w.fragment, w.text, w.line)
		}
		if !utf8.ValidString(g.ContextLine) {
			t.Errorf("link[%d].ContextLine is not valid UTF-8: %q", i, g.ContextLine)
		}
		if rc := utf8.RuneCountInString(g.ContextLine); rc > markdown.MaxContextLineRunes {
			t.Errorf("link[%d].ContextLine rune count = %d, exceeds MaxContextLineRunes (%d)", i, rc, markdown.MaxContextLineRunes)
		}
	}

	if len(atts) != 2 {
		t.Fatalf("len(atts) = %d, want 2; got %+v", len(atts), atts)
	}
	if atts[0].TargetPath != "guides/assets/arch.png" || !atts[0].IsImage || atts[0].Text != "arch" || atts[0].Line != 7 {
		t.Errorf("atts[0] = %+v", atts[0])
	}
	if atts[1].TargetPath != "guides/assets/spec.pdf" || atts[1].IsImage || atts[1].Text != "spec" || atts[1].Line != 7 {
		t.Errorf("atts[1] = %+v", atts[1])
	}
}
