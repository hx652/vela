package markdown

import (
	"path"
	"strings"
)

func parse(docPath string, data []byte) ParsedDoc {
	lines := splitLines(data)
	fm, bodyStart := parseFrontmatter(lines)

	title := fm.title
	if title == "" {
		title = firstH1Heading(lines, bodyStart)
	}
	if title == "" {
		title = titleFromPath(docPath)
	}

	var summaryChunk *SummaryChunk
	if fm.summary != "" {
		summaryChunk = &SummaryChunk{
			Text:        fm.summary,
			ContentHash: sha256Hex(fm.summary),
		}
	}

	bodyChunks := buildBodyChunks(lines, bodyStart)
	links, attachments := extractReferencesFromLines(docPath, lines, bodyStart)

	return ParsedDoc{
		Title:        title,
		Summary:      fm.summary,
		Tags:         fm.tags,
		CreatedAt:    fm.createdAt,
		UpdatedAt:    fm.updatedAt,
		LineCount:    len(lines),
		SummaryChunk: summaryChunk,
		BodyChunks:   bodyChunks,
		Links:        links,
		Attachments:  attachments,
	}
}

func firstH1Heading(lines []string, bodyStart int) string {
	var fence fenceState
	for i := bodyStart; i < len(lines); i++ {
		if _, inFence := fence.processLine(lines[i]); inFence {
			continue
		}
		if lvl, text, ok := parseATXHeading(lines[i]); ok && lvl == 1 && text != "" {
			return text
		}
	}
	return ""
}

func titleFromPath(docPath string) string {
	base := path.Base(strings.ReplaceAll(docPath, "\\", "/"))
	if base == "." || base == "/" {
		return ""
	}
	return strings.TrimSuffix(base, path.Ext(base))
}
