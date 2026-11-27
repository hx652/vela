package markdown

import (
	"strings"
	"unicode/utf8"

	"github.com/hx652/vela/internal/model"
)

const (
	targetChunkRunes = 800
	maxChunkRunes    = 1200
)

type headingEntry struct {
	level int
	text  string
}

type mdBlock struct {
	startLine   int // 1-based inclusive
	endLine     int // 1-based inclusive
	isHeading   bool
	isCodeBlock bool
}

type mdSection struct {
	headingChain string
	blocks       []mdBlock
}

func buildChunks(doc model.Document, lines []string, fmEndLine, bodyStartIdx int, embedFingerprint string) []model.Chunk {
	var chunks []model.Chunk
	ordinal := 0

	// Summary pseudo-chunk: emitted when the document has a summary or title.
	if doc.Summary != "" || doc.Title != "" {
		endLine := 1
		if fmEndLine > 0 {
			endLine = fmEndLine
		}
		text := doc.Summary
		indexText := model.BuildIndexText(doc.Title, "", doc.Summary)
		if text == "" {
			text = doc.Title
			indexText = model.BuildIndexText(doc.Title, "", "")
		}
		chunks = append(chunks, model.Chunk{
			DocPath:      doc.Path,
			Ordinal:      ordinal,
			IsSummary:    true,
			HeadingChain: "",
			StartLine:    1,
			EndLine:      endLine,
			Text:         text,
			IndexText:    indexText,
			CacheKey:     model.EmbeddingCacheKey(indexText, embedFingerprint),
		})
		ordinal++
	}

	sections := segmentSections(doc.Title, lines, bodyStartIdx)
	for sIdx, sec := range sections {
		if len(sec.blocks) == 0 {
			continue
		}
		// Skip a heading-only section when the immediately following section is
		// a deeper child whose HeadingChain already carries this heading.
		if len(sec.blocks) == 1 && sec.blocks[0].isHeading && sIdx+1 < len(sections) {
			nextChain := sections[sIdx+1].headingChain
			if sec.headingChain == "" || strings.HasPrefix(nextChain, sec.headingChain+" > ") {
				continue
			}
		}

		secChunks := chunkSection(doc, lines, sec, embedFingerprint, &ordinal)
		chunks = append(chunks, secChunks...)
	}

	return chunks
}

func segmentSections(docTitle string, lines []string, bodyStartIdx int) []mdSection {
	var (
		sections []mdSection
		stack    []headingEntry
		fence    fenceState
		curSec   = mdSection{headingChain: ""}
		inPara   = false
		paraBeg  = 0
		codeBeg  = 0
	)

	flushPara := func(endIdx int) {
		if !inPara {
			return
		}
		curSec.blocks = append(curSec.blocks, mdBlock{
			startLine: paraBeg + 1,
			endLine:   endIdx + 1,
		})
		inPara = false
	}

	flushSection := func() {
		if len(curSec.blocks) > 0 {
			sections = append(sections, curSec)
		}
	}

	for i := bodyStartIdx; i < len(lines); i++ {
		line := lines[i]
		wasCode := fence.active
		isFenceDelim := fence.update(line)

		if isFenceDelim {
			if !wasCode && fence.active {
				// Opening a fenced code block.
				flushPara(i - 1)
				codeBeg = i
			} else if wasCode && !fence.active {
				// Closing a fenced code block.
				curSec.blocks = append(curSec.blocks, mdBlock{
					startLine:   codeBeg + 1,
					endLine:     i + 1,
					isCodeBlock: true,
				})
			}
			continue
		}

		if fence.active {
			continue
		}

		if level, text, ok := parseATXHeading(line); ok {
			flushPara(i - 1)
			flushSection()

			for len(stack) > 0 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			if text != "" {
				stack = append(stack, headingEntry{level: level, text: text})
			}

			curSec = mdSection{
				headingChain: formatHeadingChain(stack, docTitle),
				blocks: []mdBlock{{
					startLine: i + 1,
					endLine:   i + 1,
					isHeading: true,
				}},
			}
			continue
		}

		if strings.TrimSpace(line) == "" {
			flushPara(i - 1)
			continue
		}

		if !inPara {
			inPara = true
			paraBeg = i
		}
	}

	if fence.active {
		// Unclosed fenced code block extends to EOF.
		curSec.blocks = append(curSec.blocks, mdBlock{
			startLine:   codeBeg + 1,
			endLine:     len(lines),
			isCodeBlock: true,
		})
	} else {
		flushPara(len(lines) - 1)
	}
	flushSection()

	return sections
}

func formatHeadingChain(stack []headingEntry, docTitle string) string {
	if len(stack) == 0 {
		return ""
	}
	start := 0
	if stack[0].level == 1 && stack[0].text == docTitle {
		start = 1
	}
	if start >= len(stack) {
		return ""
	}
	parts := make([]string, 0, len(stack)-start)
	for _, h := range stack[start:] {
		parts = append(parts, h.text)
	}
	return strings.Join(parts, " > ")
}

func chunkSection(doc model.Document, lines []string, sec mdSection, embedFingerprint string, ordinal *int) []model.Chunk {
	var out []model.Chunk

	emitRange := func(startLine, endLine int) {
		// Trim leading/trailing blank lines so line bounds match actual content.
		for startLine <= endLine && strings.TrimSpace(lines[startLine-1]) == "" {
			startLine++
		}
		for endLine >= startLine && strings.TrimSpace(lines[endLine-1]) == "" {
			endLine--
		}
		if startLine > endLine {
			return
		}
		text := strings.TrimSpace(strings.Join(lines[startLine-1:endLine], "\n"))
		if text == "" {
			return
		}
		indexText := model.BuildIndexText(doc.Title, sec.headingChain, text)
		out = append(out, model.Chunk{
			DocPath:      doc.Path,
			Ordinal:      *ordinal,
			IsSummary:    false,
			HeadingChain: sec.headingChain,
			StartLine:    startLine,
			EndLine:      endLine,
			Text:         text,
			IndexText:    indexText,
			CacheKey:     model.EmbeddingCacheKey(indexText, embedFingerprint),
		})
		*ordinal++
	}

	emitOversizedBlock := func(b mdBlock) {
		subStart := b.startLine
		subRunes := 0
		for ln := b.startLine; ln <= b.endLine; ln++ {
			lineText := lines[ln-1]
			lineRunes := utf8.RuneCountInString(lineText)

			// A single line longer than maxChunkRunes: flush prior lines, then
			// split this line by rune chunks while preserving its exact line number.
			if lineRunes > maxChunkRunes {
				if ln > subStart {
					emitRange(subStart, ln-1)
				}
				runes := []rune(strings.TrimSpace(lineText))
				for off := 0; off < len(runes); off += targetChunkRunes {
					end := off + targetChunkRunes
					if end > len(runes) {
						end = len(runes)
					}
					part := strings.TrimSpace(string(runes[off:end]))
					if part == "" {
						continue
					}
					indexText := model.BuildIndexText(doc.Title, sec.headingChain, part)
					out = append(out, model.Chunk{
						DocPath:      doc.Path,
						Ordinal:      *ordinal,
						IsSummary:    false,
						HeadingChain: sec.headingChain,
						StartLine:    ln,
						EndLine:      ln,
						Text:         part,
						IndexText:    indexText,
						CacheKey:     model.EmbeddingCacheKey(indexText, embedFingerprint),
					})
					*ordinal++
				}
				subStart = ln + 1
				subRunes = 0
				continue
			}

			added := lineRunes
			if ln > subStart {
				added++ // newline
			}
			if subRunes > 0 && subRunes+added > targetChunkRunes {
				emitRange(subStart, ln-1)
				subStart = ln
				subRunes = lineRunes
			} else {
				subRunes += added
			}
		}
		if subStart <= b.endLine {
			emitRange(subStart, b.endLine)
		}
	}

	curStart := 0
	curEnd := 0
	curOnlyHeading := false

	for _, b := range sec.blocks {
		bRunes := rangeRuneCount(lines, b.startLine, b.endLine)

		if curStart == 0 {
			if bRunes > maxChunkRunes {
				emitOversizedBlock(b)
				continue
			}
			curStart = b.startLine
			curEnd = b.endLine
			curOnlyHeading = b.isHeading
			continue
		}

		combinedRunes := rangeRuneCount(lines, curStart, b.endLine)
		curRunes := rangeRuneCount(lines, curStart, curEnd)

		if combinedRunes <= targetChunkRunes || (combinedRunes <= maxChunkRunes && (curOnlyHeading || curRunes < targetChunkRunes/2)) {
			curEnd = b.endLine
			curOnlyHeading = false
			continue
		}

		emitRange(curStart, curEnd)
		curStart = 0
		curEnd = 0
		curOnlyHeading = false

		if bRunes > maxChunkRunes {
			emitOversizedBlock(b)
		} else {
			curStart = b.startLine
			curEnd = b.endLine
			curOnlyHeading = b.isHeading
		}
	}

	if curStart > 0 {
		emitRange(curStart, curEnd)
	}

	return out
}

func rangeRuneCount(lines []string, startLine, endLine int) int {
	if startLine > endLine {
		return 0
	}
	total := 0
	for ln := startLine; ln <= endLine; ln++ {
		if ln > startLine {
			total++ // '\n'
		}
		total += utf8.RuneCountInString(lines[ln-1])
	}
	return total
}
