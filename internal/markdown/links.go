package markdown

import (
	"net/url"
	"path"
	"strings"
	"unicode/utf8"
)

type rawLink struct {
	isImage bool
	target  string
}

func extractOutlinks(normDocPath string, lines []string, bodyStart int) []Outlink {
	var out []Outlink
	var fence fenceState

	type dedupKey struct {
		target string
		ctx    string
	}
	seenPair := make(map[dedupKey]struct{})
	countByTarget := make(map[string]int)

	for i := bodyStart; i < len(lines); i++ {
		line := lines[i]
		if fence.step(line) {
			continue
		}
		links := scanLineLinks(line)
		if len(links) == 0 {
			continue
		}

		ctx := truncateContextLine(line)
		for _, lnk := range links {
			if lnk.isImage {
				continue
			}
			resolved, ok := resolveLinkTarget(normDocPath, lnk.target)
			if !ok || !isMarkdownPath(resolved) || resolved == normDocPath {
				continue
			}
			if countByTarget[resolved] >= MaxContextLinesPerTarget {
				continue
			}
			key := dedupKey{target: resolved, ctx: ctx}
			if _, dup := seenPair[key]; dup {
				continue
			}
			seenPair[key] = struct{}{}
			countByTarget[resolved]++
			out = append(out, Outlink{
				TargetPath:  resolved,
				ContextLine: ctx,
			})
		}
	}

	return out
}

func extractAttachments(docPath string, raw []byte) []string {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return nil
	}
	normDocPath := normalizeDocPath(docPath)
	fm := parseFrontmatter(lines)

	var out []string
	var fence fenceState
	seen := make(map[string]struct{})

	for i := fm.bodyStart; i < len(lines); i++ {
		line := lines[i]
		if fence.step(line) {
			continue
		}
		links := scanLineLinks(line)
		for _, lnk := range links {
			resolved, ok := resolveLinkTarget(normDocPath, lnk.target)
			if !ok || isMarkdownPath(resolved) {
				continue
			}
			if _, dup := seen[resolved]; dup {
				continue
			}
			seen[resolved] = struct{}{}
			out = append(out, resolved)
		}
	}

	return out
}

func isMarkdownPath(p string) bool {
	return strings.HasSuffix(strings.ToLower(p), ".md")
}

func truncateContextLine(line string) string {
	trimmed := strings.TrimSpace(line)
	if utf8.RuneCountInString(trimmed) <= MaxContextLineRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return string(runes[:MaxContextLineRunes-1]) + "…"
}

func scanLineLinks(line string) []rawLink {
	if strings.IndexByte(line, '[') < 0 || strings.IndexByte(line, ']') < 0 || strings.IndexByte(line, '(') < 0 {
		return nil
	}

	matchClose := computeMatchingBrackets(line)

	var links []rawLink
	n := len(line)
	i := 0

	for i < n {
		switch line[i] {
		case '\\':
			if i+1 < n {
				i += 2
			} else {
				i++
			}
			continue

		case '`':
			end := skipInlineCodeSpan(line, i)
			i = end
			continue

		case '!', '[':
			isImage := false
			bracketStart := i
			if line[i] == '!' {
				if i+1 >= n || line[i+1] != '[' {
					i++
					continue
				}
				isImage = true
				bracketStart = i + 1
			}

			closeBracket := matchClose[bracketStart]
			if closeBracket == 0 || closeBracket+1 >= n || line[closeBracket+1] != '(' {
				i++
				continue
			}

			dest, closeParen, ok := parseLinkDestination(line, closeBracket+1)
			if !ok {
				i++
				continue
			}

			links = append(links, rawLink{
				isImage: isImage,
				target:  dest,
			})
			i = closeParen + 1
			continue
		}
		i++
	}

	return links
}

// skipInlineCodeSpan advances past a CommonMark inline code span starting at
// line[start] == '`'. If no matching closing backtick run exists on the line,
// it advances past only the opening backtick run.
func skipInlineCodeSpan(line string, start int) int {
	n := len(line)
	tickEnd := start
	for tickEnd < n && line[tickEnd] == '`' {
		tickEnd++
	}
	tickLen := tickEnd - start

	j := tickEnd
	for j < n {
		if line[j] == '`' {
			closeEnd := j
			for closeEnd < n && line[closeEnd] == '`' {
				closeEnd++
			}
			if closeEnd-j == tickLen {
				return closeEnd
			}
			j = closeEnd
			continue
		}
		j++
	}
	return tickEnd
}

// computeMatchingBrackets maps each matched '[' byte index in line to its
// corresponding ']' index in a single linear pass, respecting backslash
// escapes and inline code spans. Unmatched '[' entries remain 0 (valid closing
// indices are always > 0).
func computeMatchingBrackets(line string) []int {
	n := len(line)
	matchClose := make([]int, n)
	var stack []int

	for i := 0; i < n; {
		switch line[i] {
		case '\\':
			i += 2
			continue
		case '`':
			i = skipInlineCodeSpan(line, i)
			continue
		case '[':
			stack = append(stack, i)
		case ']':
			if len(stack) > 0 {
				openIdx := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				matchClose[openIdx] = i
			}
		}
		i++
	}
	return matchClose
}

// parseLinkDestination parses "(destination [title])" starting at openParen.
func parseLinkDestination(line string, openParen int) (string, int, bool) {
	n := len(line)
	i := openParen + 1
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return "", -1, false
	}

	// Angle-bracketed destination: <...>
	if line[i] == '<' {
		destStart := i + 1
		i++
		for i < n {
			if line[i] == '\\' && i+1 < n {
				i += 2
				continue
			}
			if line[i] == '>' {
				dest := line[destStart:i]
				closeParen := findClosingParenAfterTitle(line, i+1)
				if closeParen < 0 {
					return "", -1, false
				}
				return dest, closeParen, true
			}
			i++
		}
		return "", -1, false
	}

	// Bare destination with balanced parentheses.
	destStart := i
	parenDepth := 0
	for i < n {
		ch := line[i]
		if ch == '\\' && i+1 < n {
			i += 2
			continue
		}
		if ch == ' ' || ch == '\t' {
			dest := line[destStart:i]
			closeParen := findClosingParenAfterTitle(line, i)
			if closeParen < 0 {
				return "", -1, false
			}
			return dest, closeParen, true
		}
		if ch == '(' {
			parenDepth++
		} else if ch == ')' {
			if parenDepth == 0 {
				return line[destStart:i], i, true
			}
			parenDepth--
		}
		i++
	}

	return "", -1, false
}

func findClosingParenAfterTitle(line string, start int) int {
	n := len(line)
	i := start
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return -1
	}
	if line[i] == ')' {
		return i
	}

	// Optional quoted or parenthesized title.
	var closeQuote byte
	switch line[i] {
	case '"':
		closeQuote = '"'
	case '\'':
		closeQuote = '\''
	case '(':
		closeQuote = ')'
	default:
		return -1
	}

	i++
	for i < n {
		if line[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if line[i] == closeQuote {
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			if i < n && line[i] == ')' {
				return i
			}
			return -1
		}
		i++
	}
	return -1
}

// hasRFC3986Scheme reports whether s starts with a valid RFC 3986 URI scheme
// followed by ':' (ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ) ":").
func hasRFC3986Scheme(s string) bool {
	if len(s) < 2 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == ':' {
			return true
		}
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return false
}

func stripQueryAndFragment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '#' || s[i] == '?' {
			return s[:i]
		}
	}
	return s
}

func isASCIIPunctuationOrSpace(b byte) bool {
	if b == ' ' {
		return true
	}
	return (b >= '!' && b <= '/') ||
		(b >= ':' && b <= '@') ||
		(b >= '[' && b <= '`') ||
		(b >= '{' && b <= '~')
}

func markdownBackslashUnescape(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isASCIIPunctuationOrSpace(s[i+1]) {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func resolveLinkTarget(normDocPath, rawTarget string) (string, bool) {
	s := strings.TrimSpace(rawTarget)
	if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "//") || hasRFC3986Scheme(s) {
		return "", false
	}

	s = stripQueryAndFragment(s)
	if s == "" {
		return "", false
	}

	// Strict decode order: Markdown backslash unescape -> url.PathUnescape -> backslash-to-slash.
	s = markdownBackslashUnescape(s)
	if unescaped, err := url.PathUnescape(s); err == nil {
		s = unescaped
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if s == "" {
		return "", false
	}

	var parts []string
	if strings.HasPrefix(s, "/") {
		s = strings.TrimPrefix(s, "/")
	} else {
		docDir := path.Dir(normDocPath)
		if docDir != "." && docDir != "" && docDir != "/" {
			parts = strings.Split(docDir, "/")
		}
	}

	for _, seg := range strings.Split(s, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, seg)
		}
	}

	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}
