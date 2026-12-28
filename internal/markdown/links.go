package markdown

import (
	"net/url"
	"path"
	"strings"
	"unicode/utf8"
)

func extractReferences(docPath string, data []byte) ([]Link, []Attachment) {
	lines := splitLines(data)
	_, bodyStart := parseFrontmatter(lines)
	return extractReferencesFromLines(docPath, lines, bodyStart)
}

func extractReferencesFromLines(docPath string, lines []string, startLine int) ([]Link, []Attachment) {
	normDoc := path.Clean(strings.ReplaceAll(docPath, "\\", "/"))
	docDir := path.Dir(normDoc)

	var links []Link
	var attachments []Attachment
	var fence fenceState

	for i := startLine; i < len(lines); i++ {
		line := lines[i]
		if _, inFence := fence.processLine(line); inFence {
			continue
		}
		if !strings.ContainsRune(line, '[') {
			continue
		}
		ctxLine := truncateRunes(line, MaxContextLineRunes)
		scanLineForReferences(line, docDir, i+1, ctxLine, &links, &attachments)
	}

	return links, attachments
}

func scanLineForReferences(s string, docDir string, lineNum int, ctxLine string, links *[]Link, attachments *[]Attachment) {
	for i := 0; i < len(s); {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i += 2
			} else {
				i++
			}
		case '`':
			if end, ok := findCodeSpanEnd(s, i); ok {
				i = end
			} else {
				// Unmatched backtick run is literal text; skip the entire run.
				j := i
				for j < len(s) && s[j] == '`' {
					j++
				}
				i = j
			}
		case '!', '[':
			isImage := s[i] == '!'
			bracketStart := i
			if isImage {
				if i+1 >= len(s) || s[i+1] != '[' {
					i++
					continue
				}
				bracketStart = i + 1
			}

			bracketEnd, ok := findMatchingBracket(s, bracketStart)
			if !ok || bracketEnd+1 >= len(s) || s[bracketEnd+1] != '(' {
				i++
				continue
			}

			rawDest, afterClose, ok := parseLinkDestination(s, bracketEnd+1)
			if !ok {
				i++
				continue
			}

			label := s[bracketStart+1 : bracketEnd]
			emitReference(docDir, isImage, label, rawDest, lineNum, ctxLine, links, attachments)

			// Recurse into label so constructs like [![alt](img.png)](page.md)
			// capture the inner image reference too.
			if strings.ContainsRune(label, '[') {
				scanLineForReferences(label, docDir, lineNum, ctxLine, links, attachments)
			}
			i = afterClose
		default:
			i++
		}
	}
}

func emitReference(docDir string, isImage bool, label, rawDest string, lineNum int, ctxLine string, links *[]Link, attachments *[]Attachment) {
	targetPath, fragment, ok := normalizeAndResolveTarget(docDir, rawDest)
	if !ok {
		return
	}

	if isImage {
		*attachments = append(*attachments, Attachment{
			TargetPath:  targetPath,
			RawTarget:   rawDest,
			Text:        label,
			Line:        lineNum,
			ContextLine: ctxLine,
			IsImage:     true,
		})
		return
	}

	ext := strings.ToLower(path.Ext(targetPath))
	if ext == ".md" || ext == ".markdown" {
		*links = append(*links, Link{
			TargetPath:  targetPath,
			Fragment:    fragment,
			RawTarget:   rawDest,
			Text:        label,
			Line:        lineNum,
			ContextLine: ctxLine,
		})
		return
	}

	*attachments = append(*attachments, Attachment{
		TargetPath:  targetPath,
		RawTarget:   rawDest,
		Text:        label,
		Line:        lineNum,
		ContextLine: ctxLine,
		IsImage:     false,
	})
}

// findCodeSpanEnd matches an opening backtick string at openStart with the next
// backtick run of exact same length per CommonMark inline code span rules.
func findCodeSpanEnd(s string, openStart int) (end int, ok bool) {
	openEnd := openStart
	for openEnd < len(s) && s[openEnd] == '`' {
		openEnd++
	}
	want := openEnd - openStart

	for j := openEnd; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		runEnd := j
		for runEnd < len(s) && s[runEnd] == '`' {
			runEnd++
		}
		if runEnd-j == want {
			return runEnd, true
		}
		j = runEnd
	}
	return 0, false
}

// findMatchingBracket finds the closing ']' matching s[openBracket] == '[',
// respecting backslash escapes, inline code spans, and nested brackets.
func findMatchingBracket(s string, openBracket int) (int, bool) {
	depth := 1
	for i := openBracket + 1; i < len(s); {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i += 2
			} else {
				i++
			}
		case '`':
			if end, ok := findCodeSpanEnd(s, i); ok {
				i = end
			} else {
				j := i
				for j < len(s) && s[j] == '`' {
					j++
				}
				i = j
			}
		case '[':
			depth++
			i++
		case ']':
			depth--
			if depth == 0 {
				return i, true
			}
			i++
		default:
			i++
		}
	}
	return 0, false
}

// parseLinkDestination parses "(dest [title])" starting at openParen ('(').
// Supports <angle bracket> destinations, nested balanced parentheses, backslash
// escapes (including "\(" "\)" "\ "), and optional link titles.
func parseLinkDestination(s string, openParen int) (rawDest string, afterClose int, ok bool) {
	i := skipSpacesAndTabs(s, openParen+1)
	if i >= len(s) {
		return "", 0, false
	}

	if s[i] == '<' {
		destStart := i + 1
		i = destStart
		closed := false
		for i < len(s) {
			switch s[i] {
			case '\\':
				if i+1 < len(s) {
					i += 2
				} else {
					i++
				}
			case '<':
				return "", 0, false
			case '>':
				rawDest = s[destStart:i]
				i++
				closed = true
			default:
				i++
			}
			if closed {
				break
			}
		}
		if !closed {
			return "", 0, false
		}
		i = skipSpacesAndTabs(s, i)
		if i >= len(s) {
			return "", 0, false
		}
		if s[i] == ')' {
			return rawDest, i + 1, true
		}
		afterTitle, ok := skipLinkTitle(s, i)
		if !ok {
			return "", 0, false
		}
		i = skipSpacesAndTabs(s, afterTitle)
		if i >= len(s) || s[i] != ')' {
			return "", 0, false
		}
		return rawDest, i + 1, true
	}

	// Unbracketed destination with balanced parentheses and backslash escapes.
	destStart := i
	parenDepth := 0
	for i < len(s) {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i += 2
			} else {
				i++
			}
		case '(':
			parenDepth++
			i++
		case ')':
			if parenDepth == 0 {
				return s[destStart:i], i + 1, true
			}
			parenDepth--
			i++
		case ' ', '\t':
			rawDest = s[destStart:i]
			next := skipSpacesAndTabs(s, i)
			if next >= len(s) {
				return "", 0, false
			}
			if s[next] == ')' {
				return rawDest, next + 1, true
			}
			afterTitle, ok := skipLinkTitle(s, next)
			if !ok {
				return "", 0, false
			}
			next = skipSpacesAndTabs(s, afterTitle)
			if next >= len(s) || s[next] != ')' {
				return "", 0, false
			}
			return rawDest, next + 1, true
		default:
			i++
		}
	}
	return "", 0, false
}

func skipLinkTitle(s string, start int) (int, bool) {
	if start >= len(s) {
		return 0, false
	}
	var closeCh byte
	switch s[start] {
	case '"':
		closeCh = '"'
	case '\'':
		closeCh = '\''
	case '(':
		closeCh = ')'
	default:
		return 0, false
	}
	for i := start + 1; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == closeCh {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func skipSpacesAndTabs(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

// normalizeAndResolveTarget applies the canonical decode order:
//  1. Markdown backslash unescape (\( \) \ etc.)
//  2. url.PathUnescape
//  3. '\' -> '/' normalization
//
// then resolves relative to docDir. External URIs and pure fragments are rejected.
func normalizeAndResolveTarget(docDir, rawTarget string) (targetPath, fragment string, ok bool) {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}
	if hasExternalScheme(trimmed) {
		return "", "", false
	}

	pathPart, fragRaw := splitFragment(trimmed)
	if pathPart == "" {
		return "", "", false
	}

	// Step 1: Markdown backslash unescape.
	decoded := markdownUnescape(pathPart)
	// Step 2: URL path unescape (preserve value if malformed % sequence).
	if unescaped, err := url.PathUnescape(decoded); err == nil {
		decoded = unescaped
	}
	// Step 3: Normalize backslashes to forward slashes.
	decoded = strings.ReplaceAll(decoded, "\\", "/")

	if fragRaw != "" {
		if u, err := url.PathUnescape(fragRaw); err == nil {
			fragment = u
		} else {
			fragment = fragRaw
		}
	}

	if decoded == "" {
		return "", "", false
	}

	var resolved string
	if strings.HasPrefix(decoded, "/") {
		// Trim leading '/' before Clean so "/../escape.md" preserves the escape marker.
		resolved = path.Clean(strings.TrimLeft(decoded, "/"))
	} else {
		resolved = path.Join(docDir, decoded)
	}
	if resolved == "" || resolved == "." {
		return "", "", false
	}

	return resolved, fragment, true
}

func splitFragment(s string) (pathPart, fragment string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '#' {
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

// markdownUnescape unescapes ASCII punctuation escapes and "\ " while leaving
// non-punctuation backslashes intact (so Windows paths like sub\doc.md survive
// for later '\' -> '/' normalization).
func markdownUnescape(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == ' ' || isASCIIPunct(next) {
				b.WriteByte(next)
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isASCIIPunct(c byte) bool {
	return (c >= '!' && c <= '/') ||
		(c >= ':' && c <= '@') ||
		(c >= '[' && c <= '`') ||
		(c >= '{' && c <= '~')
}

func hasExternalScheme(s string) bool {
	if strings.HasPrefix(s, "//") {
		return true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ':' {
			// Require length >= 2 so Windows drive letters (e.g. C:\...) are not treated as URI schemes.
			return i >= 2
		}
		if c == '/' || c == '?' || c == '#' || c == '\\' {
			return false
		}
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}
