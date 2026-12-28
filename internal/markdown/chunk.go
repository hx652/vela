package markdown

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type headingEntry struct {
	level int
	title string
}

type section struct {
	headingPath string
	startLine   int // 1-based inclusive
	endLine     int // 1-based inclusive
	text        string
	runes       int
}

type chunkPiece struct {
	headingPath string
	startLine   int // 1-based inclusive
	endLine     int // 1-based inclusive
	text        string
	runes       int
	isPartial   bool // true when produced by splitting a single oversized line
}

func buildBodyChunks(lines []string, bodyStart int) []BodyChunk {
	sections := extractSections(lines, bodyStart)
	if len(sections) == 0 {
		return nil
	}

	var pieces []chunkPiece
	for _, sec := range sections {
		if sec.runes <= MaxChunkRunes {
			pieces = append(pieces, chunkPiece{
				headingPath: sec.headingPath,
				startLine:   sec.startLine,
				endLine:     sec.endLine,
				text:        sec.text,
				runes:       sec.runes,
			})
			continue
		}
		pieces = append(pieces, splitSection(lines, sec)...)
	}

	merged := mergePieces(lines, pieces)
	chunks := make([]BodyChunk, len(merged))
	for i, p := range merged {
		chunks[i] = BodyChunk{
			Ordinal:     i,
			HeadingPath: p.headingPath,
			StartLine:   p.startLine,
			EndLine:     p.endLine,
			Text:        p.text,
			ContentHash: sha256Hex(p.text),
		}
	}
	return chunks
}

func formatHeadingPath(stack []headingEntry) string {
	if len(stack) == 0 {
		return ""
	}
	parts := make([]string, len(stack))
	for i, h := range stack {
		parts[i] = h.title
	}
	return strings.Join(parts, " > ")
}

func extractSections(lines []string, bodyStart int) []section {
	var sections []section
	var stack []headingEntry
	var fence fenceState

	secStart := bodyStart
	hasBody := false
	curPath := ""

	flush := func(endExclusive int) {
		if !hasBody {
			return
		}
		// Trim leading and trailing blank lines within this section.
		start := secStart
		end := endExclusive
		for start < end && isBlankLine(lines[start]) {
			start++
		}
		for end > start && isBlankLine(lines[end-1]) {
			end--
		}
		if start >= end {
			return
		}
		text := strings.Join(lines[start:end], "\n")
		sections = append(sections, section{
			headingPath: curPath,
			startLine:   start + 1,
			endLine:     end,
			text:        text,
			runes:       utf8.RuneCountInString(text),
		})
	}

	for i := bodyStart; i < len(lines); i++ {
		line := lines[i]
		_, inFence := fence.processLine(line)
		if !inFence {
			if lvl, title, ok := parseATXHeading(line); ok {
				// Empty shell headings (no body content before the next heading)
				// are skipped automatically because flush checks hasBody.
				flush(i)

				for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
					stack = stack[:len(stack)-1]
				}
				stack = append(stack, headingEntry{level: lvl, title: title})

				secStart = i
				hasBody = false
				curPath = formatHeadingPath(stack)
				continue
			}
		}

		if !isBlankLine(line) || inFence {
			hasBody = true
		}
	}
	flush(len(lines))

	return sections
}

type lineRange struct {
	startLine int // 1-based inclusive
	endLine   int // 1-based inclusive
}

// splitSection splits an oversized section (> MaxChunkRunes) into chunks along
// paragraph/fenced-code-block boundaries, falling back to line and then rune
// boundaries when a single block or line still exceeds MaxChunkRunes.
func splitSection(lines []string, sec section) []chunkPiece {
	blocks := splitIntoAtomicBlocks(lines, sec.startLine, sec.endLine)
	var pieces []chunkPiece

	for _, b := range blocks {
		text := strings.Join(lines[b.startLine-1:b.endLine], "\n")
		r := utf8.RuneCountInString(text)
		if r <= MaxChunkRunes {
			pieces = append(pieces, chunkPiece{
				headingPath: sec.headingPath,
				startLine:   b.startLine,
				endLine:     b.endLine,
				text:        text,
				runes:       r,
			})
			continue
		}
		pieces = append(pieces, splitBlockByLines(lines, sec.headingPath, b.startLine, b.endLine)...)
	}

	return pieces
}

func splitIntoAtomicBlocks(lines []string, startLine, endLine int) []lineRange {
	var blocks []lineRange
	var fence fenceState

	blockStart := -1
	for lineIdx := startLine - 1; lineIdx < endLine; lineIdx++ {
		line := lines[lineIdx]
		_, inFence := fence.processLine(line)
		if inFence {
			if blockStart < 0 {
				blockStart = lineIdx
			}
			continue
		}
		if isBlankLine(line) {
			if blockStart >= 0 {
				blocks = append(blocks, lineRange{
					startLine: blockStart + 1,
					endLine:   lineIdx,
				})
				blockStart = -1
			}
			continue
		}
		if blockStart < 0 {
			blockStart = lineIdx
		}
	}
	if blockStart >= 0 {
		blocks = append(blocks, lineRange{
			startLine: blockStart + 1,
			endLine:   endLine,
		})
	}
	return blocks
}

func splitBlockByLines(lines []string, headingPath string, startLine, endLine int) []chunkPiece {
	var pieces []chunkPiece
	curStart := -1

	flush := func(endInclusive int) {
		if curStart < 0 {
			return
		}
		text := strings.Join(lines[curStart-1:endInclusive], "\n")
		pieces = append(pieces, chunkPiece{
			headingPath: headingPath,
			startLine:   curStart,
			endLine:     endInclusive,
			text:        text,
			runes:       utf8.RuneCountInString(text),
		})
		curStart = -1
	}

	for ln := startLine; ln <= endLine; ln++ {
		line := lines[ln-1]
		lineRunes := utf8.RuneCountInString(line)
		if lineRunes > MaxChunkRunes {
			flush(ln - 1)
			pieces = append(pieces, splitOversizedLine(headingPath, ln, line)...)
			continue
		}

		if curStart < 0 {
			curStart = ln
			continue
		}

		candidate := strings.Join(lines[curStart-1:ln], "\n")
		if utf8.RuneCountInString(candidate) > MaxChunkRunes {
			flush(ln - 1)
			curStart = ln
		}
	}
	flush(endLine)
	return pieces
}

func splitOversizedLine(headingPath string, lineNum int, line string) []chunkPiece {
	var pieces []chunkPiece
	start := 0
	for start < len(line) {
		// Skip leading whitespace for subsequent segments.
		for start < len(line) {
			r, size := utf8.DecodeRuneInString(line[start:])
			if !unicode.IsSpace(r) {
				break
			}
			start += size
		}
		if start >= len(line) {
			break
		}

		// Find byte offset of up to MaxChunkRunes runes ahead.
		cut := len(line)
		count := 0
		lastSpaceEnd := -1
		lastSpaceStart := -1
		for i := start; i < len(line); {
			r, size := utf8.DecodeRuneInString(line[i:])
			if count >= MaxChunkRunes {
				cut = i
				break
			}
			if unicode.IsSpace(r) && count >= MaxChunkRunes/2 {
				lastSpaceStart = i
				lastSpaceEnd = i + size
			}
			count++
			i += size
		}

		nextStart := cut
		segEnd := cut
		if cut < len(line) && lastSpaceStart >= 0 {
			segEnd = lastSpaceStart
			nextStart = lastSpaceEnd
		}

		seg := strings.TrimRightFunc(line[start:segEnd], unicode.IsSpace)
		if seg != "" {
			pieces = append(pieces, chunkPiece{
				headingPath: headingPath,
				startLine:   lineNum,
				endLine:     lineNum,
				text:        seg,
				runes:       utf8.RuneCountInString(seg),
				isPartial:   true,
			})
		}
		start = nextStart
	}
	return pieces
}

func mergePieces(lines []string, pieces []chunkPiece) []chunkPiece {
	if len(pieces) <= 1 {
		return pieces
	}

	out := make([]chunkPiece, 0, len(pieces))
	cur := pieces[0]
	for i := 1; i < len(pieces); i++ {
		next := pieces[i]
		mergedText := joinPieceTexts(lines, cur, next)
		mergedRunes := utf8.RuneCountInString(mergedText)

		canMerge := mergedRunes <= TargetChunkRunes ||
			(mergedRunes <= MaxChunkRunes && (cur.runes < MinChunkRunes || next.runes < MinChunkRunes))

		if canMerge {
			cur.endLine = next.endLine
			cur.text = mergedText
			cur.runes = mergedRunes
			cur.isPartial = cur.isPartial || next.isPartial
			continue
		}

		out = append(out, cur)
		cur = next
	}
	out = append(out, cur)
	return out
}

func joinPieceTexts(lines []string, a, b chunkPiece) string {
	// For full multi-line blocks, re-slice the original lines so blank lines and
	// indentation are preserved verbatim.
	if !a.isPartial && !b.isPartial && a.endLine < b.startLine {
		return strings.Join(lines[a.startLine-1:b.endLine], "\n")
	}

	// Same-line split segments: insert a space separator when needed so words
	// never glue together.
	if a.endLine == b.startLine {
		if needsSpaceSeparator(a.text, b.text) {
			return a.text + " " + b.text
		}
		return a.text + b.text
	}

	// Partial segment followed by later lines: preserve intervening blank lines
	// without re-slicing the already-split line.
	if a.endLine < b.startLine {
		gap := lines[a.endLine : b.startLine-1]
		if len(gap) == 0 {
			return a.text + "\n" + b.text
		}
		return a.text + "\n" + strings.Join(gap, "\n") + "\n" + b.text
	}

	return a.text + "\n" + b.text
}

func needsSpaceSeparator(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(a)
	first, _ := utf8.DecodeRuneInString(b)
	return !unicode.IsSpace(last) && !unicode.IsSpace(first)
}
