package markdown

import (
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/hx652/vela/internal/model"
)

const maxContextLineRunes = 150

func extractLinks(docPath string, lines []string, bodyStartIdx int) []model.Link {
	var (
		links []model.Link
		fence fenceState
		seen  = make(map[string]struct{})
	)
	docDir := path.Dir(docPath)

	for i := bodyStartIdx; i < len(lines); i++ {
		line := lines[i]
		if fence.update(line) || fence.active {
			continue
		}
		targets := scanLineLinkTargets(line)
		if len(targets) == 0 {
			continue
		}

		ctxLine := truncateContextLine(line, maxContextLineRunes)
		for _, rawTarget := range targets {
			resolved, ok := resolveMarkdownTarget(docPath, docDir, rawTarget)
			if !ok {
				continue
			}
			key := resolved + "\x00" + ctxLine
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			links = append(links, model.Link{
				FromPath:    docPath,
				ToPath:      resolved,
				ContextLine: ctxLine,
			})
		}
	}
	return links
}

// scanLineLinkTargets extracts raw link destinations from `[label](target)`
// occurrences on a single line, skipping inline code spans and image syntax
// `![alt](src)`.
func scanLineLinkTargets(line string) []string {
	var targets []string
	n := len(line)
	i := 0

	for i < n {
		// Skip escaped characters.
		if line[i] == '\\' && i+1 < n {
			i += 2
			continue
		}

		// Skip inline code spans delimited by matching runs of backticks.
		if line[i] == '`' {
			ticks := 0
			for i+ticks < n && line[i+ticks] == '`' {
				ticks++
			}
			closeIdx := findClosingBackticks(line, i+ticks, ticks)
			if closeIdx >= 0 {
				i = closeIdx + ticks
			} else {
				i += ticks
			}
			continue
		}

		// Skip image links ![alt](src).
		if line[i] == '!' && i+1 < n && line[i+1] == '[' {
			i += 2
			continue
		}

		if line[i] != '[' {
			i++
			continue
		}

		closeBracket, ok := findClosingBracket(line, i)
		if !ok || closeBracket+1 >= n || line[closeBracket+1] != '(' {
			i++
			continue
		}

		dest, nextIdx, ok := parseLinkDestination(line, closeBracket+2)
		if !ok {
			i = closeBracket + 1
			continue
		}
		if dest != "" {
			targets = append(targets, dest)
		}
		i = nextIdx
	}

	return targets
}

func findClosingBackticks(line string, start, ticks int) int {
	n := len(line)
	for i := start; i < n; {
		if line[i] != '`' {
			i++
			continue
		}
		run := 0
		for i+run < n && line[i+run] == '`' {
			run++
		}
		if run == ticks {
			return i
		}
		i += run
	}
	return -1
}

// findClosingBracket finds the ']' matching '[' at openIdx, skipping escaped
// characters, inline code spans, and balanced nested brackets.
func findClosingBracket(line string, openIdx int) (int, bool) {
	n := len(line)
	depth := 0
	for i := openIdx; i < n; {
		if line[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if line[i] == '`' {
			ticks := 0
			for i+ticks < n && line[i+ticks] == '`' {
				ticks++
			}
			if closeIdx := findClosingBackticks(line, i+ticks, ticks); closeIdx >= 0 {
				i = closeIdx + ticks
				continue
			}
			i += ticks
			continue
		}
		switch line[i] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return i, true
			}
		}
		i++
	}
	return -1, false
}

// parseLinkDestination parses the target starting right after "](" up to the
// matching ")". It supports angle-bracketed destinations (<path with spaces.md>)
// and optional link titles after whitespace.
func parseLinkDestination(line string, start int) (dest string, nextIdx int, ok bool) {
	n := len(line)
	i := start
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return "", start, false
	}

	if line[i] == '<' {
		i++
		destStart := i
		for i < n && line[i] != '>' {
			if line[i] == '\\' && i+1 < n {
				i += 2
				continue
			}
			i++
		}
		if i >= n {
			return "", start, false
		}
		dest = line[destStart:i]
		i++ // consume '>'
		for i < n && line[i] != ')' {
			i++
		}
		if i >= n {
			return "", start, false
		}
		return strings.TrimSpace(dest), i + 1, true
	}

	destStart := i
	parenDepth := 0
	destEnd := -1
	for i < n {
		c := line[i]
		if c == '\\' && i+1 < n {
			i += 2
			continue
		}
		if c == '(' {
			parenDepth++
		} else if c == ')' {
			if parenDepth == 0 {
				if destEnd == -1 {
					destEnd = i
				}
				return strings.TrimSpace(line[destStart:destEnd]), i + 1, true
			}
			parenDepth--
		} else if (c == ' ' || c == '\t') && parenDepth == 0 && destEnd == -1 {
			destEnd = i
		}
		i++
	}
	return "", start, false
}

func resolveMarkdownTarget(docPath, docDir, rawTarget string) (string, bool) {
	t := strings.TrimSpace(rawTarget)
	if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
		return "", false
	}
	if hasURIScheme(t) {
		return "", false
	}

	// Strip #fragment and ?query.
	if idx := strings.IndexByte(t, '#'); idx >= 0 {
		t = t[:idx]
	}
	if idx := strings.IndexByte(t, '?'); idx >= 0 {
		t = t[:idx]
	}
	if t == "" {
		return "", false
	}

	if unescaped, err := url.PathUnescape(t); err == nil {
		t = unescaped
	}
	t = strings.ReplaceAll(t, "\\", "/")

	if !strings.EqualFold(path.Ext(t), ".md") {
		return "", false
	}

	var resolved string
	if strings.HasPrefix(t, "/") {
		resolved = path.Clean(strings.TrimPrefix(t, "/"))
	} else {
		resolved = path.Clean(path.Join(docDir, t))
	}

	if resolved == "" || resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return "", false
	}
	if resolved == docPath {
		return "", false
	}
	return resolved, true
}

func hasURIScheme(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
				return false
			}
		}
	}
	return true
}

func truncateContextLine(line string, maxRunes int) string {
	trimmed := strings.TrimSpace(line)
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:maxRunes-1]) + "…"
}
