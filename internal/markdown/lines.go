package markdown

import (
	"bytes"
	"path"
	"strings"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

func splitLines(raw []byte) []string {
	raw = bytes.TrimPrefix(raw, utf8BOM)
	if len(raw) == 0 {
		return nil
	}

	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSuffix(text, "\n")

	return strings.Split(text, "\n")
}

func normalizeDocPath(docPath string) string {
	if docPath == "" {
		return ""
	}
	p := strings.ReplaceAll(docPath, "\\", "/")
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func filenameTitle(normPath string) string {
	if normPath == "" {
		return ""
	}
	base := path.Base(normPath)
	if base == "." || base == "/" {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(base), ".md") {
		base = base[:len(base)-3]
	}
	return base
}
