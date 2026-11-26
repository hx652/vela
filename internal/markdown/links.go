package markdown

import (
	"net/url"
	"path"
	"strings"

	"github.com/hx652/vela/internal/model"
)

// extractLinks scans body lines outside fenced code blocks and inline code spans
// for local relative Markdown links "[label](target)", deduplicating results in
// order of appearance.
func extractLinks(docPath string, lines []string, bodyStartIdx int) []model.Link {
	baseDir := path.Dir(docPath)
	seen := make(map[string]struct{})
	var links []model.Link
	var fence fenceState

	for i := bodyStartIdx; i < len(lines); i++ {
		line := lines[i]
		wasInFence := fence.active
		fence.update(line)
		if wasInFence || fence.active {
			continue
		}

		for _, rawTarget := range scanLineLinks(line) {
			resolved, ok := resolveLocalMDLink(baseDir, rawTarget)
			if !ok {
				continue
			}
			if _, dup := seen[resolved]; dup {
				continue
			}
			seen[resolved] = struct{}{}
			links = append(links, model.Link{
				FromPath: docPath,
				ToPath:   resolved,
			})
		}
	}
	return links
}

// scanLineLinks extracts raw link destinations from a single Markdown line,
// skipping inline code spans, escaped characters, and images ("![...](...)").
func scanLineLinks(line string) []string {
	var targets []string
	n := len(line)
	i := 0

	for i < n {
		// Skip escaped characters.
		if line[i] == '\\' && i+1 < n {
			i += 2
			continue
		}

		// Skip inline code spans (`...`, ``...``, etc.).
		if line[i] == '`' {
			i = skipCodeSpan(line, i)
			continue
		}

		// Skip image syntax "![".
		if line[i] == '!' && i+1 < n && line[i+1] == '[' {
			i += 2
			continue
		}

		if line[i] == '[' {
			closeBracket := findClosingBracket(line, i)
			if closeBracket > i && closeBracket+1 < n && line[closeBracket+1] == '(' {
				dest, endParen, ok := parseLinkDestination(line, closeBracket+1)
				if ok {
					targets = append(targets, dest)
					i = endParen + 1
					continue
				}
			}
		}

		i++
	}
	return targets
}

// skipCodeSpan advances past a backtick-delimited inline code span starting at start.
// If no matching closing backtick run is found on the line, it advances past the opening run.
func skipCodeSpan(line string, start int) int {
	n := len(line)
	ticks := 0
	for start+ticks < n && line[start+ticks] == '`' {
		ticks++
	}
	i := start + ticks
	for i < n {
		if line[i] == '`' {
			run := 0
			for i+run < n && line[i+run] == '`' {
				run++
			}
			if run == ticks {
				return i + run
			}
			i += run
			continue
		}
		i++
	}
	return start + ticks
}

// findClosingBracket finds the ']' matching '[' at openIdx, respecting escapes,
// inline code spans, and nested brackets. Returns -1 if unmatched.
func findClosingBracket(line string, openIdx int) int {
	n := len(line)
	depth := 1
	i := openIdx + 1
	for i < n {
		if line[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if line[i] == '`' {
			i = skipCodeSpan(line, i)
			continue
		}
		if line[i] == '[' {
			depth++
		} else if line[i] == ']' {
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return -1
}

// parseLinkDestination parses "(target ...)" starting at openParen.
// Supports angle-bracketed destinations "(<path with spaces.md>)" and optional
// link titles after whitespace. Returns the destination, closing ')' index, and ok.
func parseLinkDestination(line string, openParen int) (string, int, bool) {
	n := len(line)
	i := openParen + 1
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return "", -1, false
	}

	if line[i] == '<' {
		start := i + 1
		i++
		for i < n && line[i] != '>' {
			if line[i] == '\\' && i+1 < n {
				i += 2
				continue
			}
			i++
		}
		if i >= n {
			return "", -1, false
		}
		dest := line[start:i]
		i++ // consume '>'
		closeParen := findClosingParen(line, i)
		if closeParen < 0 {
			return "", -1, false
		}
		return dest, closeParen, true
	}

	start := i
	depth := 0
	for i < n {
		ch := line[i]
		if ch == '\\' && i+1 < n {
			i += 2
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			if depth == 0 {
				return line[start:i], i, true
			}
			depth--
		} else if (ch == ' ' || ch == '\t') && depth == 0 {
			dest := line[start:i]
			closeParen := findClosingParen(line, i)
			if closeParen < 0 {
				return "", -1, false
			}
			return dest, closeParen, true
		}
		i++
	}
	return "", -1, false
}

func findClosingParen(line string, start int) int {
	n := len(line)
	for i := start; i < n; i++ {
		if line[i] == '\\' && i+1 < n {
			i++
			continue
		}
		if line[i] == ')' {
			return i
		}
	}
	return -1
}

// resolveLocalMDLink normalizes a raw Markdown link target relative to baseDir.
// Returns ("", false) for external URLs, anchor-only links, root-absolute or
// drive-qualified paths, non-.md targets, or paths escaping the knowledge base root via "..".
func resolveLocalMDLink(baseDir, rawTarget string) (string, bool) {
	target := strings.TrimSpace(rawTarget)
	if target == "" || strings.HasPrefix(target, "#") {
		return "", false
	}
	if hasURLScheme(target) {
		return "", false
	}

	// Strip fragment and query string.
	if idx := strings.IndexByte(target, '#'); idx >= 0 {
		target = target[:idx]
	}
	if idx := strings.IndexByte(target, '?'); idx >= 0 {
		target = target[:idx]
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", false
	}

	// Decode Markdown backslash escapes before URL percent-decoding and path normalization.
	target = unescapeMarkdownDest(target)
	if unescaped, err := url.PathUnescape(target); err == nil {
		target = unescaped
	}
	target = strings.ReplaceAll(target, "\\", "/")
	if target == "" || isAbsoluteTarget(target) {
		return "", false
	}

	resolved := path.Clean(path.Join(baseDir, target))
	if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return "", false
	}
	if !strings.EqualFold(path.Ext(resolved), ".md") {
		return "", false
	}
	return resolved, true
}

// unescapeMarkdownDest decodes backslash escapes of ASCII punctuation and spaces
// in a Markdown link destination (e.g. \(, \), \ ).
func unescapeMarkdownDest(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isMarkdownEscapable(s[i+1]) {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isMarkdownEscapable(c byte) bool {
	if c == ' ' {
		return true
	}
	return (c >= '!' && c <= '/') ||
		(c >= ':' && c <= '@') ||
		(c >= '[' && c <= '`') ||
		(c >= '{' && c <= '~')
}

func isAbsoluteTarget(target string) bool {
	if strings.HasPrefix(target, "/") {
		return true
	}
	if len(target) >= 2 && target[1] == ':' {
		c := target[0]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

// hasURLScheme reports whether s starts with an RFC 3986 URI scheme such as
// "http:", "https:", or "mailto:".
func hasURLScheme(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}
