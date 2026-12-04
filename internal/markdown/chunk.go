package markdown

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type fenceState struct {
	active bool
	char   byte
	length int
}

// step advances the CommonMark fenced code block state for line.
// It returns true if line is inside (or forms the delimiter of) a fenced code block.
func (f *fenceState) step(line string) bool {
	if !f.active {
		if ch, n, ok := matchOpeningFence(line); ok {
			f.active = true
			f.char = ch
			f.length = n
			return true
		}
		return false
	}

	if isClosingFence(line, f.char, f.length) {
		f.active = false
		f.char = 0
		f.length = 0
		return true
	}
	return true
}

func matchOpeningFence(line string) (byte, int, bool) {
	i := skipUpToThreeSpaces(line)
	if i < 0 || i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	n := j - i
	if n < 3 {
		return 0, 0, false
	}
	info := line[j:]
	if ch == '`' && strings.IndexByte(info, '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(line string, openChar byte, openLen int) bool {
	i := skipUpToThreeSpaces(line)
	if i < 0 || i >= len(line) || line[i] != openChar {
		return false
	}
	j := i
	for j < len(line) && line[j] == openChar {
		j++
	}
	if j-i < openLen {
		return false
	}
	return strings.Trim(line[j:], " \t") == ""
}

func skipUpToThreeSpaces(line string) int {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
		if spaces > 3 {
			return -1
		}
	}
	return spaces
}

func parseATXHeading(line string) (int, string, bool) {
	i := skipUpToThreeSpaces(line)
	if i < 0 || i >= len(line) || line[i] != '#' {
		return 0, "", false
	}
	j := i
	for j < len(line) && line[j] == '#' {
		j++
	}
	level := j - i
	if level < 1 || level > 6 {
		return 0, "", false
	}
	if j < len(line) && line[j] != ' ' && line[j] != '\t' {
		return 0, "", false
	}

	rest := strings.Trim(line[j:], " \t")
	// Strip optional CommonMark closing '#' sequence preceded by space/tab (or whole string).
	if strings.HasSuffix(rest, "#") {
		k := len(rest)
		for k > 0 && rest[k-1] == '#' {
			k--
		}
		if k == 0 || rest[k-1] == ' ' || rest[k-1] == '\t' {
			rest = strings.TrimRight(rest[:k], " \t")
		}
	}
	return level, rest, true
}

type headingEntry struct {
	level int
	text  string
}

type section struct {
	headings []headingEntry
	// startIdx and endIdx are 0-based [startIdx, endIdx) indices into lines.
	startIdx int
	endIdx   int
}

func findFirstH1(lines []string, bodyStart int) string {
	var fence fenceState
	for i := bodyStart; i < len(lines); i++ {
		if fence.step(lines[i]) {
			continue
		}
		if level, text, ok := parseATXHeading(lines[i]); ok && level == 1 && text != "" {
			return text
		}
	}
	return ""
}

func splitSections(lines []string, bodyStart int) []section {
	var sections []section
	var stack []headingEntry
	var fence fenceState

	curStart := bodyStart
	curHeadings := append([]headingEntry(nil), stack...)

	for i := bodyStart; i < len(lines); i++ {
		if fence.step(lines[i]) {
			continue
		}
		if level, text, ok := parseATXHeading(lines[i]); ok {
			if i > curStart {
				sections = append(sections, section{
					headings: curHeadings,
					startIdx: curStart,
					endIdx:   i,
				})
			}
			for len(stack) > 0 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			if text != "" {
				stack = append(stack, headingEntry{level: level, text: text})
			}
			curHeadings = append([]headingEntry(nil), stack...)
			curStart = i + 1
		}
	}

	if curStart < len(lines) {
		sections = append(sections, section{
			headings: curHeadings,
			startIdx: curStart,
			endIdx:   len(lines),
		})
	}

	return sections
}

func formatHeadingChain(headings []headingEntry, title string) string {
	if len(headings) == 0 {
		return ""
	}
	start := 0
	if headings[0].level == 1 && headings[0].text == title {
		start = 1
	}
	if start >= len(headings) {
		return ""
	}
	parts := make([]string, 0, len(headings)-start)
	for _, h := range headings[start:] {
		parts = append(parts, h.text)
	}
	return strings.Join(parts, " > ")
}

type textBlock struct {
	startLine  int // 1-based inclusive
	endLine    int // 1-based inclusive
	text       string
	isFragment bool
}

func buildSectionBlocks(lines []string, startIdx, endIdx int) []textBlock {
	var rawBlocks []textBlock
	var fence fenceState

	i := startIdx
	for i < endIdx {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			i++
			continue
		}

		// Fenced code block: keep together as one atomic block.
		if fence.step(line) {
			blockStart := i
			i++
			for i < endIdx && fence.active {
				fence.step(lines[i])
				i++
			}
			rawBlocks = append(rawBlocks, textBlock{
				startLine: blockStart + 1,
				endLine:   i,
				text:      strings.Join(lines[blockStart:i], "\n"),
			})
			continue
		}

		// Regular paragraph block: consecutive non-blank lines outside fences.
		blockStart := i
		i++
		for i < endIdx {
			if strings.TrimSpace(lines[i]) == "" {
				break
			}
			if _, _, ok := matchOpeningFence(lines[i]); ok {
				break
			}
			i++
		}
		rawBlocks = append(rawBlocks, textBlock{
			startLine: blockStart + 1,
			endLine:   i,
			text:      strings.Join(lines[blockStart:i], "\n"),
		})
	}

	// Split any block exceeding MaxChunkRunes.
	var blocks []textBlock
	for _, b := range rawBlocks {
		if utf8.RuneCountInString(b.text) <= MaxChunkRunes {
			blocks = append(blocks, b)
			continue
		}
		blocks = append(blocks, splitOverlongBlock(lines, b.startLine, b.endLine)...)
	}
	return blocks
}

func splitOverlongBlock(lines []string, startLine, endLine int) []textBlock {
	var out []textBlock
	curStart := -1
	curEnd := -1
	curRunes := 0

	flushSpan := func() {
		if curStart > 0 {
			out = append(out, textBlock{
				startLine: curStart,
				endLine:   curEnd,
				text:      strings.Join(lines[curStart-1:curEnd], "\n"),
			})
			curStart = -1
			curEnd = -1
			curRunes = 0
		}
	}

	for ln := startLine; ln <= endLine; ln++ {
		line := lines[ln-1]
		lineRunes := utf8.RuneCountInString(line)
		if lineRunes > MaxChunkRunes {
			flushSpan()
			out = append(out, splitOverlongLine(line, ln)...)
			continue
		}

		if curStart < 0 {
			curStart = ln
			curEnd = ln
			curRunes = lineRunes
			continue
		}

		if curRunes+1+lineRunes <= MaxChunkRunes {
			curEnd = ln
			curRunes += 1 + lineRunes
		} else {
			flushSpan()
			curStart = ln
			curEnd = ln
			curRunes = lineRunes
		}
	}
	flushSpan()
	return out
}

func splitOverlongLine(line string, lineNum int) []textBlock {
	runes := []rune(line)
	var out []textBlock

	for len(runes) > 0 {
		if len(runes) <= MaxChunkRunes {
			frag := strings.TrimSpace(string(runes))
			if frag != "" {
				out = append(out, textBlock{
					startLine:  lineNum,
					endLine:    lineNum,
					text:       frag,
					isFragment: true,
				})
			}
			break
		}

		splitAt := MaxChunkRunes
		minBreak := MaxChunkRunes / 2
		for idx := MaxChunkRunes; idx > minBreak; idx-- {
			if unicode.IsSpace(runes[idx-1]) {
				splitAt = idx
				break
			}
		}

		frag := strings.TrimRightFunc(string(runes[:splitAt]), unicode.IsSpace)
		if frag != "" {
			out = append(out, textBlock{
				startLine:  lineNum,
				endLine:    lineNum,
				text:       frag,
				isFragment: true,
			})
		}
		runes = runes[splitAt:]
		for len(runes) > 0 && unicode.IsSpace(runes[0]) {
			runes = runes[1:]
		}
	}

	return out
}

func mergeBlocks(lines []string, blocks []textBlock) []textBlock {
	if len(blocks) == 0 {
		return nil
	}

	combine := func(a, b textBlock) textBlock {
		if a.isFragment || b.isFragment {
			sep := "\n"
			if a.endLine == b.startLine {
				sep = " "
			}
			return textBlock{
				startLine:  a.startLine,
				endLine:    b.endLine,
				text:       a.text + sep + b.text,
				isFragment: true,
			}
		}
		return textBlock{
			startLine: a.startLine,
			endLine:   b.endLine,
			text:      strings.Join(lines[a.startLine-1:b.endLine], "\n"),
		}
	}

	merged := make([]textBlock, 0, len(blocks))
	cur := blocks[0]

	for i := 1; i < len(blocks); i++ {
		next := blocks[i]
		candidate := combine(cur, next)
		curRunes := utf8.RuneCountInString(cur.text)
		candRunes := utf8.RuneCountInString(candidate.text)

		if candRunes <= TargetChunkRunes || (curRunes < MinChunkRunes && candRunes <= MaxChunkRunes) {
			cur = candidate
		} else {
			merged = append(merged, cur)
			cur = next
		}
	}
	merged = append(merged, cur)

	// Merge a short trailing chunk into the previous chunk if it stays within MaxChunkRunes.
	if len(merged) >= 2 {
		lastIdx := len(merged) - 1
		if utf8.RuneCountInString(merged[lastIdx].text) < MinChunkRunes {
			candidate := combine(merged[lastIdx-1], merged[lastIdx])
			if utf8.RuneCountInString(candidate.text) <= MaxChunkRunes {
				merged[lastIdx-1] = candidate
				merged = merged[:lastIdx]
			}
		}
	}

	return merged
}

func formatIndexText(title, headingChain, text string) string {
	var prefix string
	switch {
	case headingChain != "" && headingChain != title:
		if title != "" {
			prefix = title + " › " + headingChain
		} else {
			prefix = headingChain
		}
	case title != "":
		prefix = title
	}
	if prefix == "" {
		return text
	}
	return prefix + "\n" + text
}

func buildChunks(lines []string, bodyStart int, title, summary string) []Chunk {
	sections := splitSections(lines, bodyStart)
	var chunks []Chunk

	for _, sec := range sections {
		blocks := buildSectionBlocks(lines, sec.startIdx, sec.endIdx)
		if len(blocks) == 0 {
			continue
		}
		merged := mergeBlocks(lines, blocks)
		chain := formatHeadingChain(sec.headings, title)

		for _, b := range merged {
			chunks = append(chunks, Chunk{
				Ordinal:      len(chunks),
				StartLine:    b.startLine,
				EndLine:      b.endLine,
				HeadingChain: chain,
				IsSummary:    false,
				Text:         b.text,
				IndexText:    formatIndexText(title, chain, b.text),
			})
		}
	}

	if title != "" || summary != "" {
		var sumText string
		switch {
		case title != "" && summary != "":
			sumText = title + "\n" + summary
		case title != "":
			sumText = title
		default:
			sumText = summary
		}
		chunks = append(chunks, Chunk{
			Ordinal:   len(chunks),
			StartLine: 0,
			EndLine:   0,
			IsSummary: true,
			Text:      sumText,
			IndexText: sumText,
		})
	}

	return chunks
}
