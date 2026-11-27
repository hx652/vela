package markdown_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/model"
)

func TestParseFrontmatterAndMetadata(t *testing.T) {
	raw := []byte("---\n" +
		"title:  Vela Architecture  \n" +
		"summary:  Deterministic retrieval for Markdown KBs.  \n" +
		"tags:\n" +
		"  - search\n" +
		"  - markdown\n" +
		"draft: false\n" +
		"---\n" +
		"\n" +
		"Body paragraph on line 10.\n")

	const (
		mtime int64 = 1700000000000000000
		fp          = "embed-v1:1024"
	)

	doc, chunks, links, err := markdown.Parse(`docs\sub\arch.md`, raw, mtime, fp)
	if err != nil {
		t.Fatalf("Parse returned unexpected error: %v", err)
	}

	if doc.Path != "docs/sub/arch.md" {
		t.Errorf("Path = %q, want %q", doc.Path, "docs/sub/arch.md")
	}
	if doc.ContentHash != model.SHA256Hex(raw) {
		t.Errorf("ContentHash = %q, want %q", doc.ContentHash, model.SHA256Hex(raw))
	}
	if doc.MtimeUnixNano != mtime {
		t.Errorf("MtimeUnixNano = %d, want %d", doc.MtimeUnixNano, mtime)
	}
	if doc.Size != int64(len(raw)) {
		t.Errorf("Size = %d, want %d", doc.Size, len(raw))
	}
	if doc.TotalLines != 10 {
		t.Errorf("TotalLines = %d, want 10", doc.TotalLines)
	}
	if doc.Title != "Vela Architecture" {
		t.Errorf("Title = %q, want %q", doc.Title, "Vela Architecture")
	}
	if doc.Summary != "Deterministic retrieval for Markdown KBs." {
		t.Errorf("Summary = %q, want %q", doc.Summary, "Deterministic retrieval for Markdown KBs.")
	}
	if doc.Frontmatter == nil {
		t.Fatalf("Frontmatter is nil, want populated map")
	}
	if draft, ok := doc.Frontmatter["draft"].(bool); !ok || draft {
		t.Errorf("Frontmatter[draft] = %#v, want false", doc.Frontmatter["draft"])
	}
	if tags, ok := doc.Frontmatter["tags"].([]any); !ok || len(tags) != 2 {
		t.Errorf("Frontmatter[tags] = %#v, want 2-element slice", doc.Frontmatter["tags"])
	}
	if len(links) != 0 {
		t.Errorf("len(links) = %d, want 0", len(links))
	}

	if len(chunks) != 2 {
		t.Fatalf("len(chunks) = %d, want 2 (summary + 1 body)", len(chunks))
	}

	sum := chunks[0]
	if !sum.IsSummary || sum.Ordinal != 0 {
		t.Errorf("summary chunk = {IsSummary:%v Ordinal:%d}, want {true, 0}", sum.IsSummary, sum.Ordinal)
	}
	if sum.StartLine != 1 || sum.EndLine != 8 {
		t.Errorf("summary lines = [%d..%d], want [1..8]", sum.StartLine, sum.EndLine)
	}
	if sum.Text != doc.Summary {
		t.Errorf("summary Text = %q, want %q", sum.Text, doc.Summary)
	}
	wantSumIndex := model.BuildIndexText(doc.Title, "", doc.Summary)
	if sum.IndexText != wantSumIndex {
		t.Errorf("summary IndexText = %q, want %q", sum.IndexText, wantSumIndex)
	}
	if sum.CacheKey != model.EmbeddingCacheKey(wantSumIndex, fp) {
		t.Errorf("summary CacheKey mismatch")
	}

	body := chunks[1]
	if body.IsSummary || body.Ordinal != 1 {
		t.Errorf("body chunk = {IsSummary:%v Ordinal:%d}, want {false, 1}", body.IsSummary, body.Ordinal)
	}
	if body.StartLine != 10 || body.EndLine != 10 {
		t.Errorf("body lines = [%d..%d], want [10..10]", body.StartLine, body.EndLine)
	}
	if body.Text != "Body paragraph on line 10." {
		t.Errorf("body Text = %q", body.Text)
	}
	wantBodyIndex := model.BuildIndexText(doc.Title, "", body.Text)
	if body.IndexText != wantBodyIndex {
		t.Errorf("body IndexText = %q, want %q", body.IndexText, wantBodyIndex)
	}
	if body.CacheKey != model.EmbeddingCacheKey(wantBodyIndex, fp) {
		t.Errorf("body CacheKey mismatch")
	}
}

func TestTitleFallbackOrder(t *testing.T) {
	t.Run("H1 fallback ignoring code fence", func(t *testing.T) {
		raw := []byte("```bash\n# not a heading\n```\n\n# Real Heading ##\n\nContent.\n")
		doc, chunks, _, err := markdown.Parse("notes/sample.md", raw, 1, "fp")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if doc.Title != "Real Heading" {
			t.Errorf("Title = %q, want %q", doc.Title, "Real Heading")
		}
		// Summary pseudo-chunk falls back to Title when summary is empty.
		if len(chunks) == 0 || !chunks[0].IsSummary {
			t.Fatalf("expected summary pseudo-chunk at index 0")
		}
		if chunks[0].Text != "Real Heading" || chunks[0].IndexText != "Real Heading" {
			t.Errorf("summary chunk = {Text:%q IndexText:%q}, want Title without duplication", chunks[0].Text, chunks[0].IndexText)
		}
		if chunks[0].StartLine != 1 || chunks[0].EndLine != 1 {
			t.Errorf("summary lines = [%d..%d], want [1..1]", chunks[0].StartLine, chunks[0].EndLine)
		}
	})

	t.Run("filename fallback", func(t *testing.T) {
		raw := []byte("Just a plain note without any heading.\n")
		doc, _, _, err := markdown.Parse("guides/getting-started.md", raw, 1, "fp")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if doc.Title != "getting-started" {
			t.Errorf("Title = %q, want %q", doc.Title, "getting-started")
		}
	})

	t.Run("invalid relPath returns error", func(t *testing.T) {
		for _, bad := range []string{"", "   ", ".", "..", "../escape.md"} {
			if _, _, _, err := markdown.Parse(bad, []byte("hi"), 1, "fp"); err == nil {
				t.Errorf("Parse(%q) expected error, got nil", bad)
			}
		}
	})
}

func TestHeadingHierarchyAndCodeFences(t *testing.T) {
	raw := []byte(strings.Join([]string{
		"# Top Doc",              // 1
		"",                       // 2
		"Intro paragraph.",       // 3
		"",                       // 4
		"## Section A",           // 5
		"",                       // 6
		"### Sub A1",             // 7
		"",                       // 8
		"```go",                  // 9
		"# Fake H1 in backticks", // 10
		"## Fake H2 in backticks", // 11
		"```",                    // 12
		"",                       // 13
		"After backtick fence.",  // 14
		"",                       // 15
		"~~~python",              // 16
		"# Fake comment in tilde", // 17
		"~~~",                    // 18
		"",                       // 19
		"## Section B",           // 20
		"",                       // 21
		"Body B.",                // 22
	}, "\n") + "\n")

	doc, chunks, _, err := markdown.Parse("a.md", raw, 0, "fp-1")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if doc.Title != "Top Doc" {
		t.Fatalf("Title = %q, want %q", doc.Title, "Top Doc")
	}

	// Expect: summary (0), Intro (1), Sub A1 (2), Section B (3).
	// Heading-only Section A (line 5) is folded because Sub A1 carries "Section A > Sub A1".
	if len(chunks) != 4 {
		for i, c := range chunks {
			t.Logf("chunk[%d]: summary=%v chain=%q lines=[%d..%d] text=%q", i, c.IsSummary, c.HeadingChain, c.StartLine, c.EndLine, c.Text)
		}
		t.Fatalf("len(chunks) = %d, want 4", len(chunks))
	}

	if chunks[1].HeadingChain != "" || chunks[1].StartLine != 1 || chunks[1].EndLine != 3 {
		t.Errorf("chunk[1] = {chain:%q lines:[%d..%d]}, want {\"\", [1..3]}", chunks[1].HeadingChain, chunks[1].StartLine, chunks[1].EndLine)
	}
	if chunks[2].HeadingChain != "Section A > Sub A1" || chunks[2].StartLine != 7 || chunks[2].EndLine != 18 {
		t.Errorf("chunk[2] = {chain:%q lines:[%d..%d]}, want {\"Section A > Sub A1\", [7..18]}", chunks[2].HeadingChain, chunks[2].StartLine, chunks[2].EndLine)
	}
	if chunks[3].HeadingChain != "Section B" || chunks[3].StartLine != 20 || chunks[3].EndLine != 22 {
		t.Errorf("chunk[3] = {chain:%q lines:[%d..%d]}, want {\"Section B\", [20..22]}", chunks[3].HeadingChain, chunks[3].StartLine, chunks[3].EndLine)
	}

	// Verify IndexText and CacheKey on all chunks.
	for i, c := range chunks {
		if c.Ordinal != i {
			t.Errorf("chunk[%d].Ordinal = %d, want %d", i, c.Ordinal, i)
		}
		if c.DocPath != "a.md" {
			t.Errorf("chunk[%d].DocPath = %q, want %q", i, c.DocPath, "a.md")
		}
		if c.CacheKey != model.EmbeddingCacheKey(c.IndexText, "fp-1") {
			t.Errorf("chunk[%d].CacheKey mismatch", i)
		}
	}
}

func TestChineseAndEnglishChunkingWithLineNumbers(t *testing.T) {
	// Build a document with multiple CJK and English paragraphs in one section
	// exceeding targetChunkRunes (800) so it must split cleanly on blank lines.
	zhPara := strings.Repeat("知识库检索需要精确的行号追踪与语义分块。", 16) // 19 * 16 = 304 runes
	enPara := strings.Repeat("Deterministic retrieval keeps chunks small and focused. ", 6) // 54 * 6 = 324 runes
	codeBlock := "```go\n" + strings.Repeat("fmt.Println(\"hello world\")\n", 10) + "```"

	lines := []string{
		"---",          // 1
		"title: 双语文档", // 2
		"---",          // 3
		"",             // 4
		"## 检索设计",     // 5
		"",             // 6
		zhPara,         // 7
		"",             // 8
		enPara,         // 9
		"",             // 10
		zhPara,         // 11
		"",             // 12
		codeBlock,      // 13..24 (12 lines)
		"",             // 25
		enPara,         // 26
	}
	raw := []byte("\xEF\xBB\xBF" + strings.Join(lines, "\r\n") + "\r\n")

	doc, chunks, _, err := markdown.Parse("kb/bilingual.md", raw, 42, "fp-zh")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if doc.Title != "双语文档" {
		t.Errorf("Title = %q, want %q", doc.Title, "双语文档")
	}
	if doc.TotalLines != 26 {
		t.Errorf("TotalLines = %d, want 26", doc.TotalLines)
	}

	var bodyChunks []model.Chunk
	for _, c := range chunks {
		if !c.IsSummary {
			bodyChunks = append(bodyChunks, c)
		}
	}
	if len(bodyChunks) < 2 {
		t.Fatalf("expected multiple body chunks for long section, got %d", len(bodyChunks))
	}

	prevEnd := 0
	for i, c := range bodyChunks {
		if c.HeadingChain != "检索设计" {
			t.Errorf("body[%d].HeadingChain = %q, want %q", i, c.HeadingChain, "检索设计")
		}
		if c.StartLine <= prevEnd {
			t.Errorf("body[%d] lines [%d..%d] overlap or out of order after %d", i, c.StartLine, c.EndLine, prevEnd)
		}
		if c.StartLine > c.EndLine {
			t.Errorf("body[%d] invalid line range [%d..%d]", i, c.StartLine, c.EndLine)
		}
		if runes := utf8.RuneCountInString(c.Text); runes > 1200 {
			t.Errorf("body[%d] rune count %d exceeds max 1200", i, runes)
		}
		// Ensure fenced code block was not split in the middle.
		if strings.Contains(c.Text, "```go") && !strings.Contains(c.Text, "\n```") {
			t.Errorf("body[%d] split inside fenced code block: %q", i, c.Text)
		}
		wantIdx := model.BuildIndexText(doc.Title, c.HeadingChain, c.Text)
		if c.IndexText != wantIdx {
			t.Errorf("body[%d].IndexText mismatch", i)
		}
		if c.CacheKey != model.EmbeddingCacheKey(wantIdx, "fp-zh") {
			t.Errorf("body[%d].CacheKey mismatch", i)
		}
		prevEnd = c.EndLine
	}

	// Final chunk must end at line 26 (preserving exact CRLF + BOM line numbers).
	if last := bodyChunks[len(bodyChunks)-1]; last.EndLine != 26 {
		t.Errorf("last body chunk EndLine = %d, want 26", last.EndLine)
	}
}

func TestOversizedCodeBlockAndSingleLine(t *testing.T) {
	// An oversized code block (> 1200 runes) must be split safely without losing line numbers.
	var sb strings.Builder
	sb.WriteString("# Huge\n\n```text\n")
	for i := 0; i < 40; i++ {
		sb.WriteString(strings.Repeat("a", 50) + "\n")
	}
	sb.WriteString("```\n\n")
	sb.WriteString(strings.Repeat("x", 1500) + "\n")

	_, chunks, _, err := markdown.Parse("huge.md", []byte(sb.String()), 0, "fp")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	bodyCount := 0
	for _, c := range chunks {
		if c.IsSummary {
			continue
		}
		bodyCount++
		if r := utf8.RuneCountInString(c.Text); r > 1200 {
			t.Errorf("chunk %d exceeds max 1200 runes: %d", c.Ordinal, r)
		}
		if c.StartLine < 1 || c.EndLine < c.StartLine {
			t.Errorf("chunk %d invalid line range [%d..%d]", c.Ordinal, c.StartLine, c.EndLine)
		}
	}
	if bodyCount < 4 {
		t.Errorf("expected oversized content to split into >=4 body chunks, got %d", bodyCount)
	}
}

func TestRelativeMarkdownLinks(t *testing.T) {
	longPrefix := strings.Repeat("这是一段很长的中文上下文用来测试截断行为", 9) // 171 runes
	raw := []byte(strings.Join([]string{
		"---",
		"title: Links Test",
		"---",
		"See [Sibling](./sibling.md#sec-1?raw=1) and [Parent](../root-note.md \"opt title\").",
		"Encoded [Chinese](%E4%B8%AD%E6%96%87/%E7%AC%94%E8%AE%B0.md#top) and [Angles](<sub/with space.md>).",
		"Ignore [HTTP](https://example.com/a.md) and [Mail](mailto:a@b.com) and [Anchor](#only-anchor).",
		"Ignore [Escape](../../../outside.md) and [Image](![pic](img.png)) and ![ImgMD](pic.md) and [PDF](doc.pdf).",
		"Ignore [Self](current.md) and inline `[CodeLink](ignored.md)` and ``[DoubleCode](ignored2.md)``.",
		"```md",
		"Ignore [Fenced](fenced.md)",
		"```",
		"~~~md",
		"Ignore [TildeFenced](tilde.md)",
		"~~~",
		"Dup [First](sibling.md) and [Second](sibling.md).",
		"   " + longPrefix + " [LongTarget](deep/target.md)   ",
	}, "\n") + "\n")

	_, _, links, err := markdown.Parse("notes/sub/current.md", raw, 0, "fp")
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	type wantLink struct {
		to       string
		contains string
	}
	want := []wantLink{
		{to: "notes/sub/sibling.md", contains: "[Sibling](./sibling.md#sec-1?raw=1)"},
		{to: "notes/root-note.md", contains: "[Parent](../root-note.md"},
		{to: "notes/sub/中文/笔记.md", contains: "[Chinese]"},
		{to: "notes/sub/sub/with space.md", contains: "[Angles]"},
		{to: "notes/sub/sibling.md", contains: "Dup [First](sibling.md)"},
		{to: "notes/sub/deep/target.md", contains: "这是一段很长的中文上下文"},
	}

	if len(links) != len(want) {
		for i, l := range links {
			t.Logf("link[%d]: %s -> %s (%q)", i, l.FromPath, l.ToPath, l.ContextLine)
		}
		t.Fatalf("len(links) = %d, want %d", len(links), len(want))
	}

	for i, w := range want {
		got := links[i]
		if got.FromPath != "notes/sub/current.md" {
			t.Errorf("link[%d].FromPath = %q, want %q", i, got.FromPath, "notes/sub/current.md")
		}
		if got.ToPath != w.to {
			t.Errorf("link[%d].ToPath = %q, want %q", i, got.ToPath, w.to)
		}
		if !strings.Contains(got.ContextLine, w.contains) {
			t.Errorf("link[%d].ContextLine = %q, want substring %q", i, got.ContextLine, w.contains)
		}
		if rc := utf8.RuneCountInString(got.ContextLine); rc > 150 {
			t.Errorf("link[%d].ContextLine rune count = %d, want <= 150", i, rc)
		}
	}

	// Verify truncation suffix on the long line.
	lastCtx := links[len(links)-1].ContextLine
	if utf8.RuneCountInString(lastCtx) != 150 {
		t.Errorf("truncated ContextLine rune count = %d, want 150", utf8.RuneCountInString(lastCtx))
	}
	if !strings.HasSuffix(lastCtx, "…") {
		t.Errorf("truncated ContextLine = %q, want trailing ellipsis …", lastCtx)
	}
}

func TestEmptyAndThematicBreakDocuments(t *testing.T) {
	t.Run("empty file", func(t *testing.T) {
		doc, chunks, links, err := markdown.Parse("empty.md", nil, 0, "fp")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if doc.Title != "empty" {
			t.Errorf("Title = %q, want %q", doc.Title, "empty")
		}
		if len(chunks) != 1 || !chunks[0].IsSummary {
			t.Errorf("expected 1 summary chunk for empty file, got %d", len(chunks))
		}
		if len(links) != 0 {
			t.Errorf("expected 0 links, got %d", len(links))
		}
	})

	t.Run("thematic breaks not frontmatter", func(t *testing.T) {
		raw := []byte("---\nJust prose between horizontal rules.\n---\n")
		doc, chunks, _, err := markdown.Parse("hr.md", raw, 0, "fp")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if doc.Frontmatter != nil {
			t.Errorf("expected nil Frontmatter for thematic breaks, got %#v", doc.Frontmatter)
		}
		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks (summary + body), got %d", len(chunks))
		}
		if chunks[1].StartLine != 1 || chunks[1].EndLine != 3 {
			t.Errorf("body lines = [%d..%d], want [1..3]", chunks[1].StartLine, chunks[1].EndLine)
		}
	})
}

func TestDocumentTotalLines(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want int
	}{
		{name: "nil empty", raw: nil, want: 0},
		{name: "zero-byte empty", raw: []byte(""), want: 0},
		{name: "single line without trailing LF", raw: []byte("hello"), want: 1},
		{name: "single line with trailing LF", raw: []byte("hello\n"), want: 1},
		{name: "multi-line LF", raw: []byte("a\nb\nc\n"), want: 3},
		{name: "multi-line CRLF with BOM", raw: []byte("\xEF\xBB\xBFa\r\nb\r\nc\r\n"), want: 3},
		{name: "multi-line CR without trailing newline", raw: []byte("a\rb\rc"), want: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, _, _, err := markdown.Parse("lines.md", tc.raw, 0, "fp")
			if err != nil {
				t.Fatalf("Parse error: %v", err)
			}
			if doc.TotalLines != tc.want {
				t.Errorf("TotalLines = %d, want %d", doc.TotalLines, tc.want)
			}
		})
	}
}

func TestMinChunkRunesMerging(t *testing.T) {
	t.Run("trailing tiny paragraph merges backward within same section", func(t *testing.T) {
		medPara := strings.Repeat("Medium context paragraph for retrieval quality. ", 15) // 48 * 15 = 720 runes
		raw := []byte(strings.Join([]string{
			"---",                        // 1
			"title: Chunk Merge Guide",   // 2
			"summary: Merging tiny tail", // 3
			"---",                        // 4
			"",                           // 5
			"## Design",                  // 6
			"",                           // 7
			medPara,                      // 8
			"",                           // 9
			"Tiny tail line 1.",          // 10
			"Tiny tail line 2.",          // 11
			"",                           // 12
			"## Next Section",            // 13
			"",                           // 14
			"Short separate section.",    // 15
		}, "\n") + "\n")

		doc, chunks, _, err := markdown.Parse("guide.md", raw, 0, "fp-merge")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		if doc.TotalLines != 15 {
			t.Errorf("TotalLines = %d, want 15", doc.TotalLines)
		}

		// Expect: summary (0), merged Design section (1), Next Section (2).
		if len(chunks) != 3 {
			for i, c := range chunks {
				t.Logf("chunk[%d]: summary=%v ord=%d chain=%q lines=[%d..%d] runes=%d",
					i, c.IsSummary, c.Ordinal, c.HeadingChain, c.StartLine, c.EndLine, utf8.RuneCountInString(c.Text))
			}
			t.Fatalf("len(chunks) = %d, want 3", len(chunks))
		}

		// Summary chunk untouched at Ordinal 0.
		if !chunks[0].IsSummary || chunks[0].Ordinal != 0 || chunks[0].StartLine != 1 || chunks[0].EndLine != 4 {
			t.Errorf("summary chunk altered: %+v", chunks[0])
		}

		// Design section merged into one chunk covering lines 6..11.
		c1 := chunks[1]
		if c1.Ordinal != 1 || c1.HeadingChain != "Design" {
			t.Errorf("chunk[1] = {Ordinal:%d HeadingChain:%q}, want {1, \"Design\"}", c1.Ordinal, c1.HeadingChain)
		}
		if c1.StartLine != 6 || c1.EndLine != 11 {
			t.Errorf("chunk[1] lines = [%d..%d], want [6..11]", c1.StartLine, c1.EndLine)
		}
		if !strings.Contains(c1.Text, "Tiny tail line 2.") {
			t.Errorf("chunk[1] missing merged tail text")
		}
		if r := utf8.RuneCountInString(c1.Text); r < 180 || r > 1200 {
			t.Errorf("chunk[1] rune count = %d, want in [180..1200]", r)
		}
		wantIdx1 := model.BuildIndexText(doc.Title, c1.HeadingChain, c1.Text)
		if c1.IndexText != wantIdx1 {
			t.Errorf("chunk[1].IndexText mismatch")
		}
		if c1.CacheKey != model.EmbeddingCacheKey(wantIdx1, "fp-merge") {
			t.Errorf("chunk[1].CacheKey mismatch")
		}

		// Different section must not be merged into Design.
		c2 := chunks[2]
		if c2.Ordinal != 2 || c2.HeadingChain != "Next Section" || c2.StartLine != 13 || c2.EndLine != 15 {
			t.Errorf("chunk[2] = {Ordinal:%d HeadingChain:%q lines:[%d..%d]}, want {2, \"Next Section\", [13..15]}",
				c2.Ordinal, c2.HeadingChain, c2.StartLine, c2.EndLine)
		}
	})

	t.Run("tiny middle chunk blocked forward merges backward and preserves code fence", func(t *testing.T) {
		paraA := strings.Repeat("Alpha paragraph provides background context. ", 16) // 45 * 16 = 720 runes
		hugeB := strings.Repeat("Beta paragraph is near max chunk size limit. ", 25) // 45 * 25 = 1125 runes
		raw := []byte(strings.Join([]string{
			"# Merge Cases",           // 1
			"",                        // 2
			"## Mixed",                // 3
			"",                        // 4
			paraA,                     // 5
			"",                        // 6
			"```go",                   // 7
			"fmt.Println(\"ok\")",     // 8
			"```",                     // 9
			"",                        // 10
			hugeB,                     // 11
		}, "\n") + "\n")

		doc, chunks, _, err := markdown.Parse("mixed.md", raw, 0, "fp-mix")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		// Expect: summary (0), merged paraA+codeFence (1), hugeB (2).
		if len(chunks) != 3 {
			for i, c := range chunks {
				t.Logf("chunk[%d]: summary=%v ord=%d chain=%q lines=[%d..%d] runes=%d",
					i, c.IsSummary, c.Ordinal, c.HeadingChain, c.StartLine, c.EndLine, utf8.RuneCountInString(c.Text))
			}
			t.Fatalf("len(chunks) = %d, want 3", len(chunks))
		}

		c1 := chunks[1]
		if c1.StartLine != 3 || c1.EndLine != 9 {
			t.Errorf("chunk[1] lines = [%d..%d], want [3..9]", c1.StartLine, c1.EndLine)
		}
		if !strings.Contains(c1.Text, "```go\nfmt.Println(\"ok\")\n```") {
			t.Errorf("chunk[1] did not preserve fenced code block intact: %q", c1.Text)
		}
		if chunks[2].StartLine != 11 || chunks[2].EndLine != 11 {
			t.Errorf("chunk[2] lines = [%d..%d], want [11..11]", chunks[2].StartLine, chunks[2].EndLine)
		}

		for i, c := range chunks {
			if c.Ordinal != i {
				t.Errorf("chunk[%d].Ordinal = %d, want %d", i, c.Ordinal, i)
			}
			if !c.IsSummary {
				wantIdx := model.BuildIndexText(doc.Title, c.HeadingChain, c.Text)
				if c.IndexText != wantIdx {
					t.Errorf("chunk[%d].IndexText mismatch", i)
				}
				if c.CacheKey != model.EmbeddingCacheKey(wantIdx, "fp-mix") {
					t.Errorf("chunk[%d].CacheKey mismatch", i)
				}
			}
		}
	})

	t.Run("tiny trailing chunk stays separate when merging exceeds maxChunkRunes", func(t *testing.T) {
		hugeA := strings.Repeat("Large block close to maximum allowed runes. ", 26) // 44 * 26 = 1144 runes
		tail := strings.Repeat("Tiny trailing note. ", 4)                           // 80 runes (1144 + 2 + 80 = 1226 > 1200)
		raw := []byte(strings.Join([]string{
			"## Limit", // 1
			"",         // 2
			hugeA,      // 3
			"",         // 4
			tail,       // 5
		}, "\n") + "\n")

		_, chunks, _, err := markdown.Parse("limit.md", raw, 0, "fp-lim")
		if err != nil {
			t.Fatalf("Parse error: %v", err)
		}
		// Summary (0) + hugeA (1) + tail (2).
		if len(chunks) != 3 {
			t.Fatalf("len(chunks) = %d, want 3", len(chunks))
		}
		for i, c := range chunks {
			if c.IsSummary {
				continue
			}
			if r := utf8.RuneCountInString(c.Text); r > 1200 {
				t.Errorf("chunk[%d] rune count %d exceeds max 1200", i, r)
			}
		}
		if chunks[1].StartLine != 1 || chunks[1].EndLine != 3 {
			t.Errorf("chunk[1] lines = [%d..%d], want [1..3]", chunks[1].StartLine, chunks[1].EndLine)
		}
		if chunks[2].StartLine != 5 || chunks[2].EndLine != 5 {
			t.Errorf("chunk[2] lines = [%d..%d], want [5..5]", chunks[2].StartLine, chunks[2].EndLine)
		}
	})
}
