package markdown_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/model"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestParse_FrontmatterAndSummaryChunk(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"---",
		"summary: Architecture overview of the Vela knowledge base.",
		"created: 2026-01-15",
		"updated: 2026-02-20",
		"---",
		"# Vela Architecture",
		"",
		"Vela stores metadata in SQLite.",
		"",
		"## Retrieval",
		"BM25 runs purely in memory.",
	}, "\n") + "\n")

	bundle, err := markdown.Parse("docs/arch.md", raw, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("Parse returned unexpected error: %v", err)
	}

	doc := bundle.Document
	if doc.Path != "docs/arch.md" {
		t.Errorf("Path = %q, want %q", doc.Path, "docs/arch.md")
	}
	if doc.ContentHash != sha256Hex(raw) {
		t.Errorf("ContentHash mismatch: got %q, want %q", doc.ContentHash, sha256Hex(raw))
	}
	if doc.Title != "Vela Architecture" {
		t.Errorf("Title = %q, want %q", doc.Title, "Vela Architecture")
	}
	if doc.Summary != "Architecture overview of the Vela knowledge base." {
		t.Errorf("Summary = %q", doc.Summary)
	}
	if doc.Created != "2026-01-15" {
		t.Errorf("Created = %q, want %q", doc.Created, "2026-01-15")
	}
	if doc.Updated != "2026-02-20" {
		t.Errorf("Updated = %q, want %q", doc.Updated, "2026-02-20")
	}

	if len(bundle.Chunks) != 3 {
		t.Fatalf("len(Chunks) = %d, want 3: %+v", len(bundle.Chunks), bundle.Chunks)
	}

	// Chunk 0: summary chunk spanning frontmatter lines 1..5
	c0 := bundle.Chunks[0]
	if c0.ChunkIndex != 0 || c0.HeadingPath != "summary" || c0.StartLine != 1 || c0.EndLine != 5 {
		t.Errorf("Chunk 0 = %+v", c0)
	}
	if c0.Content != doc.Summary || c0.ContentHash != sha256Hex([]byte(c0.Content)) {
		t.Errorf("Chunk 0 content/hash mismatch: %+v", c0)
	}

	// Chunk 1: body under "# Vela Architecture" (line 8)
	c1 := bundle.Chunks[1]
	if c1.ChunkIndex != 1 || c1.HeadingPath != "Vela Architecture" || c1.StartLine != 8 || c1.EndLine != 8 {
		t.Errorf("Chunk 1 = %+v", c1)
	}
	if c1.Content != "Vela stores metadata in SQLite." {
		t.Errorf("Chunk 1 Content = %q", c1.Content)
	}

	// Chunk 2: body under "## Retrieval" (line 11)
	c2 := bundle.Chunks[2]
	if c2.ChunkIndex != 2 || c2.HeadingPath != "Vela Architecture > Retrieval" || c2.StartLine != 11 || c2.EndLine != 11 {
		t.Errorf("Chunk 2 = %+v", c2)
	}

	// Verify IncludeSummaryChunk: false omits chunk 0.
	opts := markdown.DefaultOptions()
	opts.IncludeSummaryChunk = false
	bundleNoSum, err := markdown.Parse("docs/arch.md", raw, opts)
	if err != nil {
		t.Fatalf("Parse(IncludeSummaryChunk=false) error: %v", err)
	}
	if len(bundleNoSum.Chunks) != 2 {
		t.Fatalf("len(Chunks) = %d, want 2", len(bundleNoSum.Chunks))
	}
	if bundleNoSum.Chunks[0].ChunkIndex != 0 || bundleNoSum.Chunks[0].HeadingPath != "Vela Architecture" {
		t.Errorf("unexpected first chunk without summary: %+v", bundleNoSum.Chunks[0])
	}
}

func TestParse_MalformedFrontmatterDegradesGracefully(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"---",
		"summary: [unclosed",
		"  bad: yaml: ::::",
		"---",
		"# Fallback Title",
		"Body still indexed.",
	}, "\n"))

	bundle, err := markdown.Parse("notes/bad-fm.md", raw, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("expected graceful degradation, got error: %v", err)
	}
	if bundle.Document.Summary != "" || bundle.Document.Created != "" || bundle.Document.Updated != "" {
		t.Errorf("expected empty metadata on malformed frontmatter, got %+v", bundle.Document)
	}
	if bundle.Document.Title != "Fallback Title" {
		t.Errorf("Title = %q, want %q", bundle.Document.Title, "Fallback Title")
	}
	if len(bundle.Chunks) != 1 || bundle.Chunks[0].StartLine != 6 || bundle.Chunks[0].EndLine != 6 {
		t.Errorf("unexpected chunks: %+v", bundle.Chunks)
	}
}

func TestParse_CRLFAndCodeFenceProtection(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"```bash",
		"# Not a title or heading",
		"echo [not-a-link](secret.md)",
		"```",
		"",
		"~~~python",
		"# Also not a heading",
		"~~~",
		"",
		"# Real Title",
		"See [valid](sibling.md) and ignore `[inline](ignored.md)`.",
	}, "\r\n") + "\r\n")

	bundle, err := markdown.Parse("dir/guide.md", raw, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if bundle.Document.Title != "Real Title" {
		t.Errorf("Title = %q, want %q", bundle.Document.Title, "Real Title")
	}
	if bundle.Document.ContentHash != sha256Hex(raw) {
		t.Errorf("ContentHash should hash raw CRLF bytes")
	}

	if len(bundle.Chunks) != 2 {
		t.Fatalf("len(Chunks) = %d, want 2: %+v", len(bundle.Chunks), bundle.Chunks)
	}
	// Preamble chunk (code fences before H1): lines 1..8
	if bundle.Chunks[0].HeadingPath != "" || bundle.Chunks[0].StartLine != 1 || bundle.Chunks[0].EndLine != 8 {
		t.Errorf("Chunk 0 = %+v", bundle.Chunks[0])
	}
	// Body under "# Real Title": line 11
	if bundle.Chunks[1].HeadingPath != "Real Title" || bundle.Chunks[1].StartLine != 11 || bundle.Chunks[1].EndLine != 11 {
		t.Errorf("Chunk 1 = %+v", bundle.Chunks[1])
	}

	wantLinks := []model.Link{{FromPath: "dir/guide.md", ToPath: "dir/sibling.md"}}
	if len(bundle.Links) != len(wantLinks) || bundle.Links[0] != wantLinks[0] {
		t.Errorf("Links = %+v, want %+v", bundle.Links, wantLinks)
	}
}

func TestParse_TitleFallbackAndEmptyShellHeadings(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"## Section A",
		"### Sub A1",
		"Content under A1.",
		"## Section B",
		"Content under B.",
	}, "\n"))

	bundle, err := markdown.Parse("notes/my-note.md", raw, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if bundle.Document.Title != "my-note" {
		t.Errorf("Title = %q, want %q", bundle.Document.Title, "my-note")
	}
	if len(bundle.Chunks) != 2 {
		t.Fatalf("len(Chunks) = %d, want 2 (empty shell Section A should not emit): %+v", len(bundle.Chunks), bundle.Chunks)
	}
	if bundle.Chunks[0].HeadingPath != "Section A > Sub A1" || bundle.Chunks[0].StartLine != 3 || bundle.Chunks[0].EndLine != 3 {
		t.Errorf("Chunk 0 = %+v", bundle.Chunks[0])
	}
	if bundle.Chunks[1].HeadingPath != "Section B" || bundle.Chunks[1].StartLine != 5 || bundle.Chunks[1].EndLine != 5 {
		t.Errorf("Chunk 1 = %+v", bundle.Chunks[1])
	}
}

func TestParse_Level2ChunkingAndAtomicCodeBlocks(t *testing.T) {
	// Section has 3 paragraphs + a fenced code block containing a blank line.
	// With MaxChunkRunes=60, paragraphs split on blank lines while the fenced code
	// block stays intact as a single chunk.
	raw := []byte(strings.Join([]string{
		"# Long Doc",
		"First paragraph with enough characters to fill one chunk.",
		"",
		"Second paragraph also has enough characters to split cleanly.",
		"",
		"```go",
		"func a() {}",
		"",
		"func b() {}",
		"```",
	}, "\n"))

	opts := markdown.Options{MaxChunkRunes: 65, IncludeSummaryChunk: true}
	bundle, err := markdown.Parse("long.md", raw, opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(bundle.Chunks) != 3 {
		t.Fatalf("len(Chunks) = %d, want 3: %+v", len(bundle.Chunks), bundle.Chunks)
	}

	if bundle.Chunks[0].StartLine != 2 || bundle.Chunks[0].EndLine != 2 {
		t.Errorf("Chunk 0 bounds = %d..%d, want 2..2", bundle.Chunks[0].StartLine, bundle.Chunks[0].EndLine)
	}
	if bundle.Chunks[1].StartLine != 4 || bundle.Chunks[1].EndLine != 4 {
		t.Errorf("Chunk 1 bounds = %d..%d, want 4..4", bundle.Chunks[1].StartLine, bundle.Chunks[1].EndLine)
	}
	if bundle.Chunks[2].StartLine != 6 || bundle.Chunks[2].EndLine != 10 {
		t.Errorf("Chunk 2 bounds = %d..%d, want 6..10", bundle.Chunks[2].StartLine, bundle.Chunks[2].EndLine)
	}
	if !strings.Contains(bundle.Chunks[2].Content, "func a() {}") || !strings.Contains(bundle.Chunks[2].Content, "func b() {}") {
		t.Errorf("fenced code block should remain intact: %q", bundle.Chunks[2].Content)
	}
}

func TestParse_OversizedSingleBlockFallsBackToLineSplitting(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"# Big Block",
		"line 1 with twenty chars",
		"line 2 with twenty chars",
		"line 3 with twenty chars",
		"line 4 with twenty chars",
	}, "\n"))

	opts := markdown.Options{MaxChunkRunes: 55, IncludeSummaryChunk: false}
	bundle, err := markdown.Parse("big.md", raw, opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(bundle.Chunks) != 2 {
		t.Fatalf("len(Chunks) = %d, want 2: %+v", len(bundle.Chunks), bundle.Chunks)
	}
	if bundle.Chunks[0].StartLine != 2 || bundle.Chunks[0].EndLine != 3 {
		t.Errorf("Chunk 0 bounds = %d..%d, want 2..3", bundle.Chunks[0].StartLine, bundle.Chunks[0].EndLine)
	}
	if bundle.Chunks[1].StartLine != 4 || bundle.Chunks[1].EndLine != 5 {
		t.Errorf("Chunk 1 bounds = %d..%d, want 4..5", bundle.Chunks[1].StartLine, bundle.Chunks[1].EndLine)
	}
	for _, ch := range bundle.Chunks {
		if utf8.RuneCountInString(ch.Content) > opts.MaxChunkRunes {
			t.Errorf("chunk %d exceeds MaxChunkRunes: %d > %d", ch.ChunkIndex, utf8.RuneCountInString(ch.Content), opts.MaxChunkRunes)
		}
	}
}

func TestParse_LinkExtractionFilteringAndResolution(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"# Links",
		"- [sibling](./b.md#section-1)",
		"- [duplicate](b.md?view=raw)",
		"- [parent](../root.md)",
		"- [encoded](sub/%E7%AC%94%E8%AE%B0%201.md)",
		"- [escape](../../outside.md)",
		"- [external-https](https://example.com/a.md)",
		"- [external-http](http://example.com/b.md)",
		"- [mailto](mailto:test@example.com)",
		"- [anchor](#local-heading)",
		"- [abs](/etc/readme.md)",
		"- [non-md](diagram.png)",
		"- ![image](cover.md)",
		"- ``[double-tick](ignored1.md)``",
		"- `[single-tick](ignored2.md)`",
	}, "\n"))

	bundle, err := markdown.Parse("notes/a.md", raw, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	want := []model.Link{
		{FromPath: "notes/a.md", ToPath: "notes/b.md"},
		{FromPath: "notes/a.md", ToPath: "root.md"},
		{FromPath: "notes/a.md", ToPath: "notes/sub/笔记 1.md"},
	}
	if len(bundle.Links) != len(want) {
		t.Fatalf("Links = %+v, want %+v", bundle.Links, want)
	}
	for i := range want {
		if bundle.Links[i] != want[i] {
			t.Errorf("Links[%d] = %+v, want %+v", i, bundle.Links[i], want[i])
		}
	}
}

func TestParse_EmptyRelPathReturnsError(t *testing.T) {
	if _, err := markdown.Parse("   ", []byte("# Hi"), markdown.DefaultOptions()); err == nil {
		t.Fatal("expected error for empty relPath, got nil")
	}
}

func TestParse_AdjacentParagraphAndCodeFenceBoundaries(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"# Adjacent",
		"Intro paragraph right before a backtick fence without a blank line.",
		"```go",
		"func a() {}",
		"",
		"func b() {}",
		"```",
		"Trailing paragraph right after the fence without a blank line.",
		"~~~sh",
		"echo hello",
		"~~~",
	}, "\n"))

	// Each block fits within 75 runes on its own, but paragraph + fence exceeds 75 runes.
	opts := markdown.Options{MaxChunkRunes: 75, IncludeSummaryChunk: false}
	bundle, err := markdown.Parse("adj.md", raw, opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(bundle.Chunks) != 4 {
		t.Fatalf("len(Chunks) = %d, want 4: %+v", len(bundle.Chunks), bundle.Chunks)
	}

	wantBounds := [][2]int{{2, 2}, {3, 7}, {8, 8}, {9, 11}}
	for i, want := range wantBounds {
		got := bundle.Chunks[i]
		if got.StartLine != want[0] || got.EndLine != want[1] {
			t.Errorf("Chunk %d bounds = %d..%d, want %d..%d (content=%q)", i, got.StartLine, got.EndLine, want[0], want[1], got.Content)
		}
	}
	wantBacktickFence := "```go\nfunc a() {}\n\nfunc b() {}\n```"
	if bundle.Chunks[1].Content != wantBacktickFence {
		t.Errorf("backtick fence chunk = %q, want %q", bundle.Chunks[1].Content, wantBacktickFence)
	}
	wantTildeFence := "~~~sh\necho hello\n~~~"
	if bundle.Chunks[3].Content != wantTildeFence {
		t.Errorf("tilde fence chunk = %q, want %q", bundle.Chunks[3].Content, wantTildeFence)
	}
}

func TestParse_PreservesChunkIndentation(t *testing.T) {
	t.Run("section with leading blank lines and indented first line", func(t *testing.T) {
		raw := []byte(strings.Join([]string{
			"# Indented",
			"",
			"    indented code line 1",
			"    indented code line 2",
			"",
		}, "\n"))

		bundle, err := markdown.Parse("indent.md", raw, markdown.Options{MaxChunkRunes: 200})
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if len(bundle.Chunks) != 1 {
			t.Fatalf("len(Chunks) = %d, want 1", len(bundle.Chunks))
		}
		c := bundle.Chunks[0]
		if c.StartLine != 3 || c.EndLine != 4 {
			t.Errorf("bounds = %d..%d, want 3..4", c.StartLine, c.EndLine)
		}
		want := "    indented code line 1\n    indented code line 2"
		if c.Content != want {
			t.Errorf("Content = %q, want %q", c.Content, want)
		}
	})

	t.Run("line-split fallback preserves indentation of subsequent chunks", func(t *testing.T) {
		raw := []byte(strings.Join([]string{
			"# Nested List",
			"  - first nested item here",
			"  - second nested item here",
			"    - third deeper item here",
		}, "\n"))

		bundle, err := markdown.Parse("list.md", raw, markdown.Options{MaxChunkRunes: 35})
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if len(bundle.Chunks) != 3 {
			t.Fatalf("len(Chunks) = %d, want 3: %+v", len(bundle.Chunks), bundle.Chunks)
		}
		wants := []struct {
			line    int
			content string
		}{
			{2, "  - first nested item here"},
			{3, "  - second nested item here"},
			{4, "    - third deeper item here"},
		}
		for i, w := range wants {
			c := bundle.Chunks[i]
			if c.StartLine != w.line || c.EndLine != w.line || c.Content != w.content {
				t.Errorf("Chunk %d = (%d..%d, %q), want (%d..%d, %q)", i, c.StartLine, c.EndLine, c.Content, w.line, w.line, w.content)
			}
		}
	})
}

func TestParse_LinkEscapesAndPostDecodeAbsoluteCheck(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"# Escaped and Encoded Links",
		`- [parens](foo\(1\).md)`,
		`- [space](my\ note.md)`,
		`- [winsep](sub\doc.md)`,
		`- [pct-abs](%2Fguide.md)`,
		`- [pct-bslash](%5Cguide.md)`,
		`- [esc-abs](\/guide.md)`,
		`- [pct-drive](C%3A/guide.md)`,
		`- [raw-drive](C:/guide.md)`,
	}, "\n"))

	bundle, err := markdown.Parse("notes/a.md", raw, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	want := []model.Link{
		{FromPath: "notes/a.md", ToPath: "notes/foo(1).md"},
		{FromPath: "notes/a.md", ToPath: "notes/my note.md"},
		{FromPath: "notes/a.md", ToPath: "notes/sub/doc.md"},
	}
	if len(bundle.Links) != len(want) {
		t.Fatalf("Links = %+v, want %+v", bundle.Links, want)
	}
	for i := range want {
		if bundle.Links[i] != want[i] {
			t.Errorf("Links[%d] = %+v, want %+v", i, bundle.Links[i], want[i])
		}
	}
}
