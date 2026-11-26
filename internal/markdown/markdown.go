package markdown

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/hx652/vela/internal/model"
)

// Options configures Markdown chunking behavior in Parse.
type Options struct {
	// MaxChunkRunes is the soft upper bound on chunk length measured in Unicode runes.
	// Values <= 0 fall back to DefaultOptions().MaxChunkRunes (800).
	MaxChunkRunes int

	// IncludeSummaryChunk emits a synthetic chunk (HeadingPath: "summary") from
	// frontmatter summary text when present.
	IncludeSummaryChunk bool
}

// DefaultOptions returns the default parsing and chunking configuration:
// MaxChunkRunes=800 and IncludeSummaryChunk=true.
func DefaultOptions() Options {
	return Options{
		MaxChunkRunes:       800,
		IncludeSummaryChunk: true,
	}
}

// Parse parses a single Markdown document into a DocumentBundle containing document
// metadata, two-level chunks with exact 1-based line bounds, and deduplicated local
// relative Markdown links.
//
// Responsibilities & behavior:
//   - Computes Document.ContentHash as the SHA-256 hex digest of raw (before line-ending normalization).
//   - Normalizes \r\n line endings to \n while preserving exact 1-based line numbers.
//   - Extracts optional YAML frontmatter delimited by "---" on line 1 and a closing "---" line.
//     Malformed YAML frontmatter degrades gracefully: metadata fields are left empty and parsing
//     continues with the body after the closing delimiter.
//   - Extracts Title from the first ATX H1 heading ("# ...") outside frontmatter and fenced code
//     blocks, falling back to the filename without its ".md" extension.
//   - Emits chunk 0 with HeadingPath "summary" when opts.IncludeSummaryChunk is true and frontmatter
//     summary is non-empty, using the frontmatter line range [1, closeLine].
//   - Splits body text by ATX headings (#..######) into sections with " > "-joined HeadingPath,
//     skipping empty-shell headings that have no body text before the next heading.
//   - Splits sections exceeding opts.MaxChunkRunes on blank-line boundaries while keeping fenced
//     code blocks intact; if a single atomic block exceeds opts.MaxChunkRunes, falls back to line
//     splitting.
//   - Extracts local relative .md links outside frontmatter, fenced code blocks, and inline code
//     spans, excluding images, external URLs, anchor-only links, and paths escaping the KB root.
//
// Failure modes:
//   - Returns an error only when relPath is empty after trimming.
func Parse(relPath string, raw []byte, opts Options) (model.DocumentBundle, error) {
	// Input validation
	trimmedPath := strings.TrimSpace(relPath)
	if trimmedPath == "" {
		return model.DocumentBundle{}, errors.New("markdown: relPath must not be empty")
	}
	cleanPath := path.Clean(strings.ReplaceAll(trimmedPath, "\\", "/"))
	if opts.MaxChunkRunes <= 0 {
		opts.MaxChunkRunes = DefaultOptions().MaxChunkRunes
	}

	docHash := sha256Hex(raw)
	lines := splitLines(raw)

	fm, bodyStartIdx, fmEndLine := parseFrontmatter(lines)

	var chunks []model.Chunk
	if opts.IncludeSummaryChunk && fm.summary != "" {
		chunks = append(chunks, model.Chunk{
			DocPath:     cleanPath,
			HeadingPath: "summary",
			StartLine:   1,
			EndLine:     fmEndLine,
			Content:     fm.summary,
			ContentHash: sha256Hex([]byte(fm.summary)),
		})
	}

	title, bodyChunks := parseBody(cleanPath, lines, bodyStartIdx, opts.MaxChunkRunes)
	if title == "" {
		title = fallbackTitle(cleanPath)
	}
	chunks = append(chunks, bodyChunks...)
	for i := range chunks {
		chunks[i].ChunkIndex = i
	}

	links := extractLinks(cleanPath, lines, bodyStartIdx)

	doc := model.Document{
		Path:        cleanPath,
		ContentHash: docHash,
		Title:       title,
		Summary:     fm.summary,
		Created:     fm.created,
		Updated:     fm.updated,
	}

	return model.DocumentBundle{
		Document: doc,
		Chunks:   chunks,
		Links:    links,
	}, nil
}

type frontmatter struct {
	summary string
	created string
	updated string
}

// splitLines normalizes \r\n to \n, strips a leading UTF-8 BOM if present,
// and returns 0-based line slices where index i corresponds to 1-based line i+1.
func splitLines(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	s = strings.TrimPrefix(s, "\uFEFF")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// parseFrontmatter extracts YAML frontmatter when line 1 is "---" and a closing
// "---" line exists. Returns the parsed fields, the 0-based start index of the body,
// and the 1-based end line of the frontmatter block (0 if absent).
func parseFrontmatter(lines []string) (frontmatter, int, int) {
	if len(lines) < 2 || strings.TrimRight(lines[0], " \t") != "---" {
		return frontmatter{}, 0, 0
	}

	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return frontmatter{}, 0, 0
	}

	var fm frontmatter
	yamlText := strings.Join(lines[1:closeIdx], "\n")
	var docNode yaml.Node
	if err := yaml.Unmarshal([]byte(yamlText), &docNode); err == nil {
		if docNode.Kind == yaml.DocumentNode && len(docNode.Content) > 0 {
			mapping := docNode.Content[0]
			if mapping.Kind == yaml.MappingNode {
				for i := 0; i+1 < len(mapping.Content); i += 2 {
					kNode := mapping.Content[i]
					vNode := mapping.Content[i+1]
					if kNode.Kind != yaml.ScalarNode || vNode.Kind != yaml.ScalarNode {
						continue
					}
					val := strings.TrimSpace(vNode.Value)
					switch strings.ToLower(strings.TrimSpace(kNode.Value)) {
					case "summary":
						fm.summary = val
					case "created":
						fm.created = val
					case "updated":
						fm.updated = val
					}
				}
			}
		}
	}

	return fm, closeIdx + 1, closeIdx + 1
}

type headingEntry struct {
	level int
	text  string
}

type fenceState struct {
	active bool
	char   byte
	count  int
}

func (f *fenceState) update(line string) {
	if !f.active {
		if ch, cnt, ok := parseFenceOpen(line); ok {
			f.active = true
			f.char = ch
			f.count = cnt
		}
		return
	}
	if isFenceClose(line, f.char, f.count) {
		f.active = false
		f.char = 0
		f.count = 0
	}
}

func parseBody(docPath string, lines []string, bodyStartIdx int, maxRunes int) (string, []model.Chunk) {
	var title string
	var stack []headingEntry
	var chunks []model.Chunk

	var fence fenceState
	secStart := bodyStartIdx

	flushSection := func(secEnd int) {
		if secStart >= secEnd {
			return
		}
		hp := joinHeadingPath(stack)
		emitted := chunkSection(docPath, hp, lines, secStart, secEnd, maxRunes)
		chunks = append(chunks, emitted...)
	}

	for i := bodyStartIdx; i < len(lines); i++ {
		line := lines[i]
		wasInFence := fence.active
		fence.update(line)
		if wasInFence || fence.active {
			continue
		}

		if level, text, ok := parseHeading(line); ok {
			flushSection(i)
			if level == 1 && title == "" {
				title = text
			}
			for len(stack) > 0 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, headingEntry{level: level, text: text})
			secStart = i + 1
		}
	}
	flushSection(len(lines))

	return title, chunks
}

func joinHeadingPath(stack []headingEntry) string {
	if len(stack) == 0 {
		return ""
	}
	parts := make([]string, len(stack))
	for i, h := range stack {
		parts[i] = h.text
	}
	return strings.Join(parts, " > ")
}

type lineBlock struct {
	startIdx int // 0-based inclusive
	endIdx   int // 0-based inclusive
}

// chunkSection turns lines[secStart:secEnd] into one or more non-empty chunks.
func chunkSection(docPath, headingPath string, lines []string, secStart, secEnd, maxRunes int) []model.Chunk {
	start, end, fullContent, ok := trimBlankLines(lines, secStart, secEnd-1)
	if !ok {
		return nil
	}
	if utf8.RuneCountInString(fullContent) <= maxRunes {
		return []model.Chunk{makeChunk(docPath, headingPath, start, end, fullContent)}
	}

	// Level 2: split into atomic blocks on blank-line and code-fence boundaries while keeping fenced code blocks intact.
	blocks := splitAtomicBlocks(lines, start, end)
	var out []model.Chunk

	curStart := -1
	curEnd := -1

	flushCurrent := func() {
		if curStart < 0 {
			return
		}
		if s, e, content, ok := trimBlankLines(lines, curStart, curEnd); ok {
			out = append(out, makeChunk(docPath, headingPath, s, e, content))
		}
		curStart = -1
		curEnd = -1
	}

	for _, blk := range blocks {
		_, _, blkContent, ok := trimBlankLines(lines, blk.startIdx, blk.endIdx)
		if !ok {
			continue
		}
		blkRunes := utf8.RuneCountInString(blkContent)

		if blkRunes > maxRunes {
			flushCurrent()
			out = append(out, splitBlockByLines(docPath, headingPath, lines, blk.startIdx, blk.endIdx, maxRunes)...)
			continue
		}

		if curStart < 0 {
			curStart = blk.startIdx
			curEnd = blk.endIdx
			continue
		}

		_, _, candidate, _ := trimBlankLines(lines, curStart, blk.endIdx)
		if utf8.RuneCountInString(candidate) <= maxRunes {
			curEnd = blk.endIdx
		} else {
			flushCurrent()
			curStart = blk.startIdx
			curEnd = blk.endIdx
		}
	}
	flushCurrent()

	return out
}

func splitAtomicBlocks(lines []string, start, end int) []lineBlock {
	var blocks []lineBlock
	var fence fenceState
	blkStart := -1

	for i := start; i <= end; i++ {
		line := lines[i]
		wasInFence := fence.active
		fence.update(line)

		switch {
		case !wasInFence && fence.active:
			// Fence opening line starts a dedicated atomic block.
			if blkStart >= 0 {
				blocks = append(blocks, lineBlock{startIdx: blkStart, endIdx: i - 1})
			}
			blkStart = i
		case wasInFence && !fence.active:
			// Fence closing line ends the fence's atomic block.
			if blkStart < 0 {
				blkStart = i
			}
			blocks = append(blocks, lineBlock{startIdx: blkStart, endIdx: i})
			blkStart = -1
		case wasInFence && fence.active:
			// Inside a fenced code block: keep all lines together.
			if blkStart < 0 {
				blkStart = i
			}
		default:
			if strings.TrimSpace(line) == "" {
				if blkStart >= 0 {
					blocks = append(blocks, lineBlock{startIdx: blkStart, endIdx: i - 1})
					blkStart = -1
				}
				continue
			}
			if blkStart < 0 {
				blkStart = i
			}
		}
	}
	if blkStart >= 0 {
		blocks = append(blocks, lineBlock{startIdx: blkStart, endIdx: end})
	}
	return blocks
}

func splitBlockByLines(docPath, headingPath string, lines []string, start, end, maxRunes int) []model.Chunk {
	var out []model.Chunk
	curStart := -1
	curEnd := -1

	flush := func() {
		if curStart < 0 {
			return
		}
		if s, e, content, ok := trimBlankLines(lines, curStart, curEnd); ok {
			out = append(out, makeChunk(docPath, headingPath, s, e, content))
		}
		curStart = -1
		curEnd = -1
	}

	for i := start; i <= end; i++ {
		if curStart < 0 {
			if strings.TrimSpace(lines[i]) == "" {
				continue
			}
			curStart = i
			curEnd = i
			continue
		}

		_, _, candidate, _ := trimBlankLines(lines, curStart, i)
		if utf8.RuneCountInString(candidate) <= maxRunes {
			curEnd = i
		} else {
			flush()
			if strings.TrimSpace(lines[i]) != "" {
				curStart = i
				curEnd = i
			}
		}
	}
	flush()
	return out
}

// trimBlankLines strips leading and trailing blank lines from lines[start:end+1],
// returning the adjusted inclusive indices and joined text with line indentation preserved.
func trimBlankLines(lines []string, start, end int) (int, int, string, bool) {
	for start <= end && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	for end >= start && strings.TrimSpace(lines[end]) == "" {
		end--
	}
	if start > end {
		return 0, 0, "", false
	}
	return start, end, strings.Join(lines[start:end+1], "\n"), true
}

func makeChunk(docPath, headingPath string, startIdx, endIdx int, content string) model.Chunk {
	return model.Chunk{
		DocPath:     docPath,
		HeadingPath: headingPath,
		StartLine:   startIdx + 1,
		EndLine:     endIdx + 1,
		Content:     content,
		ContentHash: sha256Hex([]byte(content)),
	}
}

func parseFenceOpen(line string) (byte, int, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	count := 0
	for i+count < len(line) && line[i+count] == ch {
		count++
	}
	if count < 3 {
		return 0, 0, false
	}
	rest := line[i+count:]
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, false
	}
	return ch, count, true
}

func isFenceClose(line string, ch byte, minCount int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	count := 0
	for i+count < len(line) && line[i+count] == ch {
		count++
	}
	if count < minCount {
		return false
	}
	for j := i + count; j < len(line); j++ {
		if line[j] != ' ' && line[j] != '\t' {
			return false
		}
	}
	return true
}

func parseHeading(line string) (int, string, bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	level := 0
	for i+level < len(line) && line[i+level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return 0, "", false
	}
	pos := i + level
	if pos < len(line) && line[pos] != ' ' && line[pos] != '\t' {
		return 0, "", false
	}
	text := strings.Trim(line[pos:], " \t")
	// Strip optional CommonMark closing '#' sequence.
	trimmedHashes := strings.TrimRight(text, "#")
	if len(trimmedHashes) < len(text) {
		if trimmedHashes == "" || strings.HasSuffix(trimmedHashes, " ") || strings.HasSuffix(trimmedHashes, "\t") {
			text = strings.TrimRight(trimmedHashes, " \t")
		}
	}
	if text == "" {
		return 0, "", false
	}
	return level, text, true
}

func fallbackTitle(cleanPath string) string {
	base := path.Base(cleanPath)
	ext := path.Ext(base)
	if strings.EqualFold(ext, ".md") {
		return base[:len(base)-len(ext)]
	}
	return base
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
