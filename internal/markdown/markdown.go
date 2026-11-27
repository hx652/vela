// Package markdown implements stateless Markdown parsing for vela, turning raw
// file bytes into normalized Document metadata, retrieval Chunks, and resolved
// document-to-document Links.
package markdown

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/hx652/vela/internal/model"
	"gopkg.in/yaml.v3"
)

// Parse parses a Markdown file at relPath into its Document metadata, retrieval
// chunks (including a summary pseudo-chunk when title or summary is present),
// and resolved relative .md links.
//
// relPath is normalized to a clean forward-slash relative path; an empty or
// root-escaping path returns an error. Line numbers on returned chunks are
// 1-based inclusive offsets into the original file, and doc.TotalLines records
// the total LF-normalized line count.
func Parse(relPath string, raw []byte, mtimeUnixNano int64, embedFingerprint string) (model.Document, []model.Chunk, []model.Link, error) {
	normPath, err := normalizeRelPath(relPath)
	if err != nil {
		return model.Document{}, nil, nil, err
	}

	lines := splitLines(raw)
	fm, fmEndLine, bodyStartIdx := parseFrontmatter(lines)

	title := extractFrontmatterString(fm, "title")
	summary := extractFrontmatterString(fm, "summary")
	if title == "" {
		title = findFirstH1(lines, bodyStartIdx)
	}
	if title == "" {
		title = titleFromFilename(normPath)
	}

	doc := model.Document{
		Path:          normPath,
		ContentHash:   model.SHA256Hex(raw),
		Title:         title,
		Summary:       summary,
		Frontmatter:   fm,
		MtimeUnixNano: mtimeUnixNano,
		Size:          int64(len(raw)),
		TotalLines:    len(lines),
	}

	chunks := buildChunks(doc, lines, fmEndLine, bodyStartIdx, embedFingerprint)
	links := extractLinks(doc.Path, lines, bodyStartIdx)

	return doc, chunks, links, nil
}

// Input validation and path normalization.
func normalizeRelPath(relPath string) (string, error) {
	p := strings.TrimSpace(relPath)
	if p == "" {
		return "", errors.New("markdown: relPath must not be empty")
	}
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	p = path.Clean(p)
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("markdown: invalid relPath %q", relPath)
	}
	return p, nil
}

// splitLines splits raw bytes into lines while preserving exact 1-based line
// numbering (lines[i] is line i+1). Trailing final newline does not create an
// extra empty line.
func splitLines(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimPrefix(s, "\uFEFF")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// parseFrontmatter extracts an optional YAML frontmatter block delimited by
// "---" on line 1 and "---" or "..." on a subsequent line.
// It returns the parsed mapping, the 1-based closing line number (0 if none),
// and the 0-based line index where the Markdown body begins.
func parseFrontmatter(lines []string) (map[string]any, int, int) {
	if len(lines) < 2 {
		return nil, 0, 0
	}
	if strings.TrimRight(lines[0], " \t") != "---" {
		return nil, 0, 0
	}

	endIdx := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimRight(lines[i], " \t")
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx == -1 {
		return nil, 0, 0
	}

	fmBody := strings.Join(lines[1:endIdx], "\n")
	if strings.TrimSpace(fmBody) == "" {
		return nil, endIdx + 1, endIdx + 1
	}

	var node yaml.Node
	if err := yaml.Unmarshal([]byte(fmBody), &node); err != nil {
		return nil, 0, 0
	}
	if node.Kind != yaml.DocumentNode || len(node.Content) == 0 || node.Content[0].Kind != yaml.MappingNode {
		return nil, 0, 0
	}

	var fm map[string]any
	if err := node.Decode(&fm); err != nil {
		return nil, 0, 0
	}
	if len(fm) == 0 {
		return nil, endIdx + 1, endIdx + 1
	}
	return fm, endIdx + 1, endIdx + 1
}

func extractFrontmatterString(fm map[string]any, key string) string {
	if len(fm) == 0 {
		return ""
	}
	val, ok := fm[key]
	if !ok || val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		return strings.TrimSpace(v)
	case fmt.Stringer:
		return strings.TrimSpace(v.String())
	case int, int64, uint64, float64, bool:
		return strings.TrimSpace(fmt.Sprint(v))
	default:
		return ""
	}
}

func titleFromFilename(normPath string) string {
	base := path.Base(normPath)
	ext := path.Ext(base)
	if strings.EqualFold(ext, ".md") {
		base = base[:len(base)-len(ext)]
	}
	return strings.TrimSpace(base)
}

// fenceState tracks whether the line scanner is currently inside a CommonMark
// fenced code block (``` or ~~~).
type fenceState struct {
	active bool
	char   byte
	length int
}

// update inspects a single line and updates the fence state.
// It returns true if the line itself is an opening or closing fence delimiter.
func (f *fenceState) update(line string) bool {
	ch, count, rest, ok := parseFenceLine(line)
	if !ok {
		return false
	}
	if !f.active {
		// Opening backtick fences must not contain backticks in the info string.
		if ch == '`' && strings.ContainsRune(rest, '`') {
			return false
		}
		f.active = true
		f.char = ch
		f.length = count
		return true
	}
	// Closing fence: same character, at least as long, only optional trailing spaces/tabs.
	if ch == f.char && count >= f.length && strings.Trim(rest, " \t") == "" {
		f.active = false
		f.char = 0
		f.length = 0
		return true
	}
	return false
}

func parseFenceLine(line string) (char byte, count int, rest string, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, "", false
	}
	ch := line[i]
	start := i
	for i < len(line) && line[i] == ch {
		i++
	}
	count = i - start
	if count < 3 {
		return 0, 0, "", false
	}
	return ch, count, line[i:], true
}

// parseATXHeading parses a CommonMark ATX heading (# through ######).
func parseATXHeading(line string) (level int, text string, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	start := i
	for i < len(line) && line[i] == '#' {
		i++
	}
	level = i - start
	if level < 1 || level > 6 {
		return 0, "", false
	}
	if i < len(line) && line[i] != ' ' && line[i] != '\t' {
		return 0, "", false
	}
	rest := strings.TrimSpace(line[i:])
	// Strip optional closing sequence of '#' preceded by whitespace.
	trimmed := strings.TrimRight(rest, "#")
	if len(trimmed) < len(rest) && (trimmed == "" || trimmed[len(trimmed)-1] == ' ' || trimmed[len(trimmed)-1] == '\t') {
		rest = strings.TrimSpace(trimmed)
	}
	return level, rest, true
}

func findFirstH1(lines []string, startIdx int) string {
	var fence fenceState
	for i := startIdx; i < len(lines); i++ {
		line := lines[i]
		if fence.update(line) || fence.active {
			continue
		}
		if level, text, ok := parseATXHeading(line); ok && level == 1 && text != "" {
			return text
		}
	}
	return ""
}
