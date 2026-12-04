package markdown

func parse(docPath string, raw []byte) ParsedDoc {
	normPath := normalizeDocPath(docPath)
	lines := splitLines(raw)

	fm := parseFrontmatter(lines)

	title := fm.title
	if title == "" {
		title = findFirstH1(lines, fm.bodyStart)
	}
	if title == "" {
		title = filenameTitle(normPath)
	}

	chunks := buildChunks(lines, fm.bodyStart, title, fm.summary)
	outlinks := extractOutlinks(normPath, lines, fm.bodyStart)

	return ParsedDoc{
		Path:            normPath,
		Title:           title,
		Summary:         fm.summary,
		FrontmatterJSON: fm.jsonText,
		TotalLines:      len(lines),
		Chunks:          chunks,
		Outlinks:        outlinks,
	}
}
