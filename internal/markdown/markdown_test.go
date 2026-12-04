package markdown_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hx652/vela/internal/markdown"
)

func TestSplitLines(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want []string
	}{
		{"nil", nil, nil},
		{"empty", []byte(""), nil},
		{"bom only", []byte("\xEF\xBB\xBF"), nil},
		{"single line no newline", []byte("hello"), []string{"hello"}},
		{"single line with lf", []byte("hello\n"), []string{"hello"}},
		{"bom and crlf", []byte("\xEF\xBB\xBFa\r\nb\r\n"), []string{"a", "b"}},
		{"lone cr", []byte("a\rb\rc\r"), []string{"a", "b", "c"}},
		{"double trailing newline keeps one empty line", []byte("a\n\n"), []string{"a", ""}},
		{"single newline is one empty line", []byte("\n"), []string{""}},
		{"only strips one bom", []byte("\xEF\xBB\xBF\xEF\xBB\xBFa"), []string{"\xEF\xBB\xBFa"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := markdown.SplitLines(tc.raw)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("SplitLines(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseEmptyFile(t *testing.T) {
	doc := markdown.Parse("notes/empty.md", nil)
	if doc.Path != "notes/empty.md" {
		t.Errorf("Path = %q, want notes/empty.md", doc.Path)
	}
	if doc.Title != "empty" {
		t.Errorf("Title = %q, want empty", doc.Title)
	}
	if doc.Summary != "" {
		t.Errorf("Summary = %q, want empty", doc.Summary)
	}
	if doc.FrontmatterJSON != "{}" {
		t.Errorf("FrontmatterJSON = %q, want {}", doc.FrontmatterJSON)
	}
	if doc.TotalLines != 0 {
		t.Errorf("TotalLines = %d, want 0", doc.TotalLines)
	}
	// Title is non-empty ("empty"), so one IsSummary pseudo-chunk is generated.
	if len(doc.Chunks) != 1 {
		t.Fatalf("len(Chunks) = %d, want 1", len(doc.Chunks))
	}
	c := doc.Chunks[0]
	if !c.IsSummary || c.Ordinal != 0 || c.StartLine != 0 || c.EndLine != 0 || c.Text != "empty" {
		t.Errorf("unexpected summary chunk: %+v", c)
	}
}

func TestParseFrontmatterAndTitleFallback(t *testing.T) {
	t.Run("valid frontmatter with large number precision", func(t *testing.T) {
		raw := strings.Join([]string{
			"---",
			"title: Architecture Overview",
			"summary: High-level design of Vela v2",
			"id: 9007199254740993",
			"tags:",
			"  - go",
			"  - search",
			"---",
			"# Architecture Overview",
			"",
			"Body paragraph here.",
			"",
		}, "\n")

		doc := markdown.Parse("docs/arch.md", []byte(raw))
		if doc.Title != "Architecture Overview" {
			t.Errorf("Title = %q, want Architecture Overview", doc.Title)
		}
		if doc.Summary != "High-level design of Vela v2" {
			t.Errorf("Summary = %q, want High-level design of Vela v2", doc.Summary)
		}
		if doc.TotalLines != 11 {
			t.Errorf("TotalLines = %d, want 11", doc.TotalLines)
		}

		// Verify numeric precision preserved in FrontmatterJSON.
		dec := json.NewDecoder(strings.NewReader(doc.FrontmatterJSON))
		dec.UseNumber()
		var fm map[string]any
		if err := dec.Decode(&fm); err != nil {
			t.Fatalf("FrontmatterJSON invalid JSON %q: %v", doc.FrontmatterJSON, err)
		}
		if got, ok := fm["id"].(json.Number); !ok || got.String() != "9007199254740993" {
			t.Errorf("fm[id] = %#v, want json.Number(9007199254740993)", fm["id"])
		}

		// Expect 1 body chunk + 1 summary chunk.
		if len(doc.Chunks) != 2 {
			t.Fatalf("len(Chunks) = %d, want 2; chunks=%+v", len(doc.Chunks), doc.Chunks)
		}
		body := doc.Chunks[0]
		if body.IsSummary {
			t.Errorf("chunk[0] should not be summary")
		}
		if body.StartLine != 11 || body.EndLine != 11 {
			t.Errorf("body lines = %d..%d, want 11..11", body.StartLine, body.EndLine)
		}
		// Leading H1 duplicates Title, so HeadingChain should be stripped to "".
		if body.HeadingChain != "" {
			t.Errorf("HeadingChain = %q, want empty", body.HeadingChain)
		}
		if body.IndexText != "Architecture Overview\nBody paragraph here." {
			t.Errorf("IndexText = %q", body.IndexText)
		}

		sum := doc.Chunks[1]
		if !sum.IsSummary || sum.Ordinal != 1 || sum.StartLine != 0 || sum.EndLine != 0 {
			t.Errorf("unexpected summary chunk: %+v", sum)
		}
		if sum.Text != "Architecture Overview\nHigh-level design of Vela v2" {
			t.Errorf("summary Text = %q", sum.Text)
		}
	})

	t.Run("h1 fallback skips fenced code block", func(t *testing.T) {
		raw := strings.Join([]string{
			"```bash",
			"# not a heading",
			"```",
			"",
			"# Real Title",
			"",
			"Content line.",
		}, "\n")

		doc := markdown.Parse("fallback.md", []byte(raw))
		if doc.Title != "Real Title" {
			t.Errorf("Title = %q, want Real Title", doc.Title)
		}
	})

	t.Run("malformed and non-mapping frontmatter tolerated", func(t *testing.T) {
		for _, raw := range []string{
			"---\n: invalid: [yaml\n---\nHello\n",
			"---\n- item1\n- item2\n---\nHello\n",
			"---\njust a scalar\n---\nHello\n",
		} {
			doc := markdown.Parse("bad-fm.md", []byte(raw))
			if doc.FrontmatterJSON != "{}" {
				t.Errorf("FrontmatterJSON = %q, want {} for %q", doc.FrontmatterJSON, raw)
			}
			if doc.Title != "bad-fm" {
				t.Errorf("Title = %q, want bad-fm", doc.Title)
			}
			if len(doc.Chunks) == 0 {
				t.Errorf("expected body chunks for %q", raw)
			}
		}
	})
}

func TestParseFencedCodeBlocksAndHeadingChains(t *testing.T) {
	raw := strings.Join([]string{
		"# Guide",
		"",
		"## Empty Shell",
		"",
		"### Details",
		"Intro paragraph.",
		"",
		"````markdown",
		"```",
		"# Fake heading inside 4-backtick fence",
		"```",
		"````",
		"",
		"~~~txt",
		"## Fake heading inside tilde fence",
		"still inside tilde fence",
		"~~~",
	}, "\n")

	doc := markdown.Parse("guide.md", []byte(raw))
	if doc.Title != "Guide" {
		t.Errorf("Title = %q, want Guide", doc.Title)
	}

	var bodyChunks []markdown.Chunk
	for _, c := range doc.Chunks {
		if !c.IsSummary {
			bodyChunks = append(bodyChunks, c)
		}
	}
	if len(bodyChunks) == 0 {
		t.Fatalf("expected at least 1 body chunk")
	}

	// Empty Shell section had no content, so all body chunks should belong to "Empty Shell > Details".
	for _, c := range bodyChunks {
		if c.HeadingChain != "Empty Shell > Details" {
			t.Errorf("chunk %d HeadingChain = %q, want %q", c.Ordinal, c.HeadingChain, "Empty Shell > Details")
		}
		if !strings.HasPrefix(c.IndexText, "Guide › Empty Shell > Details\n") {
			t.Errorf("chunk %d IndexText prefix mismatch: %q", c.Ordinal, c.IndexText)
		}
	}

	// Verify code fences and blank lines were preserved.
	joined := bodyChunks[0].Text
	if !strings.Contains(joined, "# Fake heading inside 4-backtick fence") {
		t.Errorf("expected 4-backtick fence content preserved, got %q", joined)
	}
	if !strings.Contains(joined, "## Fake heading inside tilde fence") {
		t.Errorf("expected tilde fence content preserved, got %q", joined)
	}
}

func TestParseChunkMergingAndOverlongSingleLine(t *testing.T) {
	// Multiple paragraphs that exceed TargetChunkRunes should split into multiple chunks,
	// while short paragraphs merge.
	p1 := strings.Repeat("alpha ", 90) // ~540 runes
	p2 := strings.Repeat("beta ", 90)  // ~450 runes (p1+p2 > TargetChunkRunes=800)
	p3 := strings.Repeat("gamma ", 10) // ~60 runes (< MinChunkRunes=180, merges with p2 since <= MaxChunkRunes=1200)
	longLine := strings.Repeat("word ", 500) // 2500 runes (> MaxChunkRunes=1200)

	raw := strings.Join([]string{
		"# Chunking Test",
		"",
		p1,
		"",
		p2,
		"",
		p3,
		"",
		"## Long Line",
		longLine,
	}, "\n")

	doc := markdown.Parse("chunk.md", []byte(raw))
	var bodyChunks []markdown.Chunk
	for _, c := range doc.Chunks {
		if !c.IsSummary {
			bodyChunks = append(bodyChunks, c)
		}
	}

	if len(bodyChunks) < 4 {
		t.Fatalf("expected at least 4 body chunks (2 from first section + >=2 from long line), got %d", len(bodyChunks))
	}

	for _, c := range bodyChunks {
		if n := utf8.RuneCountInString(c.Text); n > markdown.MaxChunkRunes {
			t.Errorf("chunk %d exceeds MaxChunkRunes: %d > %d", c.Ordinal, n, markdown.MaxChunkRunes)
		}
		if c.StartLine <= 0 || c.EndLine < c.StartLine || c.EndLine > doc.TotalLines {
			t.Errorf("chunk %d invalid line range %d..%d (TotalLines=%d)", c.Ordinal, c.StartLine, c.EndLine, doc.TotalLines)
		}
	}

	// Verify ordinals are sequential 0..len-1 and last chunk is IsSummary.
	for i, c := range doc.Chunks {
		if c.Ordinal != i {
			t.Errorf("chunk[%d].Ordinal = %d, want %d", i, c.Ordinal, i)
		}
	}
	if !doc.Chunks[len(doc.Chunks)-1].IsSummary {
		t.Errorf("expected last chunk to be IsSummary")
	}
}

func TestParseOutlinksAndExtractAttachments(t *testing.T) {
	longPrefix := strings.Repeat("x", 160)
	raw := strings.Join([]string{
		"# Links",
		"",
		"Relative link [note](sibling.md#sec?v=1) and [upper](../TOP.MD).",
		"Root link [root](/guides/intro.md) and encoded [enc](dir%5Cmy%20file%281%29.md).",
		"Escaped [esc](my\\(doc\\).md) and backslash [win](sub\\child.md).",
		"Self link [self](current.md) and escaping [out](../../outside.md) and [rootout](/../outside.md).",
		"External [web](https://example.com/a.md), [proto](//cdn.example.com/a.md), [anchor](#local).",
		"Image ![diagram](assets/arch.png#fig1?w=100) and [pdf](/files/spec.pdf?dl=1).",
		"Duplicate image ![again](assets/arch.png) and markdown image ![not-outlink](other.md).",
		"Inline code `[ignored](inline.md)` and ``[also](inline2.md)``.",
		"```md",
		"[fenced](fenced.md)",
		"![fenced-img](fenced.png)",
		"```",
		"Second context for [sibling](sibling.md).",
		"Third context for [sibling](sibling.md) should be capped.",
		longPrefix + " [long](long-target.md)",
	}, "\n")

	doc := markdown.Parse("sub/current.md", []byte(raw))

	// Check Outlinks.
	wantTargets := []string{
		"sub/sibling.md",
		"TOP.MD",
		"guides/intro.md",
		"sub/dir/my file(1).md",
		"sub/my(doc).md",
		"sub/sub/child.md",
		"sub/sibling.md",
		"sub/long-target.md",
	}

	if len(doc.Outlinks) != len(wantTargets) {
		t.Fatalf("len(Outlinks) = %d, want %d; got=%+v", len(doc.Outlinks), len(wantTargets), doc.Outlinks)
	}
	for i, want := range wantTargets {
		if doc.Outlinks[i].TargetPath != want {
			t.Errorf("Outlinks[%d].TargetPath = %q, want %q", i, doc.Outlinks[i].TargetPath, want)
		}
	}

	// Verify context line truncation with ellipsis.
	lastCtx := doc.Outlinks[len(doc.Outlinks)-1].ContextLine
	if utf8.RuneCountInString(lastCtx) > markdown.MaxContextLineRunes {
		t.Errorf("ContextLine rune count = %d, want <= %d", utf8.RuneCountInString(lastCtx), markdown.MaxContextLineRunes)
	}
	if !strings.HasSuffix(lastCtx, "…") {
		t.Errorf("truncated ContextLine %q should end with ellipsis", lastCtx)
	}

	// Check ExtractAttachments.
	attachments := markdown.ExtractAttachments("sub/current.md", []byte(raw))
	wantAttachments := []string{
		"sub/assets/arch.png",
		"files/spec.pdf",
	}
	if !reflect.DeepEqual(attachments, wantAttachments) {
		t.Errorf("ExtractAttachments() = %#v, want %#v", attachments, wantAttachments)
	}
}

func TestParseEdgeCasesAndConcurrency(t *testing.T) {
	t.Run("backtick fence with backtick in info string is not a fence", func(t *testing.T) {
		raw := "```foo`bar\n# Real Heading\nSee [target](target.md).\n"
		doc := markdown.Parse("doc.md", []byte(raw))
		if doc.Title != "Real Heading" {
			t.Errorf("Title = %q, want Real Heading", doc.Title)
		}
		if len(doc.Outlinks) != 1 || doc.Outlinks[0].TargetPath != "target.md" {
			t.Errorf("Outlinks = %+v, want [target.md]", doc.Outlinks)
		}
	})

	t.Run("unclosed fence extends to EOF", func(t *testing.T) {
		raw := "Intro line.\n\n```python\n# Not a heading\n[not-a-link](x.md)\n"
		doc := markdown.Parse("unclosed.md", []byte(raw))
		if doc.Title != "unclosed" {
			t.Errorf("Title = %q, want unclosed", doc.Title)
		}
		if len(doc.Outlinks) != 0 {
			t.Errorf("Outlinks = %+v, want empty", doc.Outlinks)
		}
	})

	t.Run("angle-bracket, titled, balanced parens, same-line dedup, escaped brackets", func(t *testing.T) {
		raw := strings.Join([]string{
			`[spaced](<dir/my note.md> "A Title")`,
			`[parens](foo_(bar).md 'Single Title')`,
			`[dup1](same.md) and [dup2](same.md)`,
			`\[escaped](nope.md) and \![link-not-img](yes.md)`,
		}, "\n")
		doc := markdown.Parse("a.md", []byte(raw))
		want := []string{"dir/my note.md", "foo_(bar).md", "same.md", "yes.md"}
		if len(doc.Outlinks) != len(want) {
			t.Fatalf("Outlinks = %+v, want %v", doc.Outlinks, want)
		}
		for i, w := range want {
			if doc.Outlinks[i].TargetPath != w {
				t.Errorf("Outlinks[%d].TargetPath = %q, want %q", i, doc.Outlinks[i].TargetPath, w)
			}
		}
	})

	t.Run("CJK multibyte rune truncation", func(t *testing.T) {
		cjk := strings.Repeat("中", 200)
		raw := cjk + " [link](b.md)\n"
		doc := markdown.Parse("a.md", []byte(raw))
		if len(doc.Outlinks) != 1 {
			t.Fatalf("len(Outlinks) = %d, want 1", len(doc.Outlinks))
		}
		ctx := doc.Outlinks[0].ContextLine
		if !utf8.ValidString(ctx) {
			t.Errorf("ContextLine is not valid UTF-8: %q", ctx)
		}
		if utf8.RuneCountInString(ctx) != markdown.MaxContextLineRunes {
			t.Errorf("ContextLine rune count = %d, want %d", utf8.RuneCountInString(ctx), markdown.MaxContextLineRunes)
		}
	})

	t.Run("yaml alias expansion bomb falls back to no frontmatter", func(t *testing.T) {
		raw := strings.Join([]string{
			"---",
			"title: Bomb",
			"a: &a [x, x, x, x]",
			"b: &b [*a, *a, *a, *a]",
			"c: &c [*b, *b, *b, *b]",
			"d: &d [*c, *c, *c, *c]",
			"e: &e [*d, *d, *d, *d]",
			"f: &f [*e, *e, *e, *e]",
			"g: &g [*f, *f, *f, *f]",
			"h: &h [*g, *g, *g, *g]",
			"---",
			"# Safe Body",
			"",
			"Normal content.",
		}, "\n")

		doc := markdown.Parse("bomb.md", []byte(raw))
		if doc.FrontmatterJSON != "{}" {
			t.Errorf("FrontmatterJSON = %q, want {}", doc.FrontmatterJSON)
		}
		if doc.Title != "Safe Body" {
			t.Errorf("Title = %q, want Safe Body", doc.Title)
		}
	})

	t.Run("many unmatched open brackets stay linear and still parse trailing link", func(t *testing.T) {
		raw := strings.Repeat("[", 50000) + " [ok](target.md)\n"
		doc := markdown.Parse("brackets.md", []byte(raw))
		if len(doc.Outlinks) != 1 || doc.Outlinks[0].TargetPath != "target.md" {
			t.Errorf("Outlinks = %+v, want [target.md]", doc.Outlinks)
		}
	})
}
