package markdown

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return []string{}
	}
	// Strip a single leading UTF-8 BOM.
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		data = data[3:]
	}
	if len(data) == 0 {
		return []string{}
	}

	s := string(data)
	if strings.ContainsRune(s, '\r') {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// fenceState tracks CommonMark fenced code blocks (backticks and tildes).
type fenceState struct {
	active bool
	ch     byte
	length int
}

// processLine updates the fence state for line and reports whether line is a
// fence delimiter and whether line should be treated as inside a fenced block
// (both opening and closing delimiter lines report inFence == true).
func (f *fenceState) processLine(line string) (isFence, inFence bool) {
	if !f.active {
		if ch, n, ok := matchFenceOpen(line); ok {
			f.active = true
			f.ch = ch
			f.length = n
			return true, true
		}
		return false, false
	}

	if matchFenceClose(line, f.ch, f.length) {
		f.active = false
		f.ch = 0
		f.length = 0
		return true, true
	}
	return false, true
}

func countLeadingSpaces(line string, limit int) (int, bool) {
	n := 0
	for n < len(line) && line[n] == ' ' {
		n++
		if n > limit {
			return n, false
		}
	}
	return n, true
}

func matchFenceOpen(line string) (ch byte, length int, ok bool) {
	i, ok := countLeadingSpaces(line, 3)
	if !ok || i >= len(line) {
		return 0, 0, false
	}
	c := line[i]
	if c != '`' && c != '~' {
		return 0, 0, false
	}
	j := i
	for j < len(line) && line[j] == c {
		j++
	}
	count := j - i
	if count < 3 {
		return 0, 0, false
	}
	// Backtick info strings must not contain backticks (otherwise it's inline code).
	if c == '`' && strings.IndexByte(line[j:], '`') >= 0 {
		return 0, 0, false
	}
	return c, count, true
}

func matchFenceClose(line string, ch byte, minLen int) bool {
	i, ok := countLeadingSpaces(line, 3)
	if !ok || i >= len(line) || line[i] != ch {
		return false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < minLen {
		return false
	}
	for k := j; k < len(line); k++ {
		if line[k] != ' ' && line[k] != '\t' {
			return false
		}
	}
	return true
}

func parseATXHeading(line string) (level int, text string, ok bool) {
	i, ok := countLeadingSpaces(line, 3)
	if !ok || i >= len(line) || line[i] != '#' {
		return 0, "", false
	}
	j := i
	for j < len(line) && line[j] == '#' {
		j++
	}
	lvl := j - i
	if lvl > 6 {
		return 0, "", false
	}
	if j < len(line) && line[j] != ' ' && line[j] != '\t' {
		return 0, "", false
	}

	content := strings.TrimSpace(line[j:])
	// Strip optional CommonMark closing '#' sequence preceded by space/tab.
	trimmed := strings.TrimRight(content, "#")
	if len(trimmed) < len(content) {
		if trimmed == "" || trimmed[len(trimmed)-1] == ' ' || trimmed[len(trimmed)-1] == '\t' {
			content = strings.TrimSpace(trimmed)
		}
	}
	return lvl, content, true
}

func isBlankLine(line string) bool {
	for i := 0; i < len(line); i++ {
		if line[i] != ' ' && line[i] != '\t' {
			return false
		}
	}
	return true
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
