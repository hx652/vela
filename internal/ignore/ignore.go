package ignore

import (
	"bytes"
	"fmt"
	"path"
	"strings"
)

type rule struct {
	pattern  string
	anchored bool
	dirOnly  bool
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

func compile(raw []byte) (*Matcher, error) {
	raw = bytes.TrimPrefix(raw, utf8BOM)

	// Normalize CRLF and lone CR line endings to LF.
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	lines := strings.Split(text, "\n")
	rules := make([]rule, 0)

	for i, rawLine := range lines {
		lineNum := i + 1
		line := strings.Trim(rawLine, " \t")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Input validation: reject unsupported syntax fail-fast.
		if strings.HasPrefix(line, "!") {
			return nil, fmt.Errorf("%w: line %d: leading negation '!' is not supported", ErrUnsupportedSyntax, lineNum)
		}
		if strings.Contains(line, "**") {
			return nil, fmt.Errorf("%w: line %d: globstar '**' is not supported", ErrUnsupportedSyntax, lineNum)
		}

		dirOnly := strings.HasSuffix(line, "/")
		pattern := strings.TrimSuffix(line, "/")

		anchored := strings.HasPrefix(pattern, "/")
		pattern = strings.TrimPrefix(pattern, "/")
		if pattern == "" {
			continue
		}

		if strings.Contains(pattern, "/") {
			anchored = true
		}

		// Validate glob syntax on the whole pattern and each path segment so
		// path.Match cannot short-circuit before inspecting a later segment.
		if _, err := path.Match(pattern, ""); err != nil {
			return nil, fmt.Errorf("%w: line %d: invalid glob %q: %v", ErrUnsupportedSyntax, lineNum, pattern, err)
		}
		for _, seg := range strings.Split(pattern, "/") {
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("%w: line %d: invalid glob %q: %v", ErrUnsupportedSyntax, lineNum, pattern, err)
			}
		}

		rules = append(rules, rule{
			pattern:  pattern,
			anchored: anchored,
			dirOnly:  dirOnly,
		})
	}

	return &Matcher{rules: rules}, nil
}

func (m *Matcher) match(relPath string, isDir bool) bool {
	if relPath == "" || relPath == "." {
		return false
	}

	cleaned := strings.TrimPrefix(path.Clean(relPath), "/")
	if cleaned == "" || cleaned == "." {
		return false
	}

	// Evaluate every ancestor directory first, then the target path itself,
	// slicing directly into cleaned to avoid per-depth allocations.
	segStart := 0
	for {
		slashIdx := strings.IndexByte(cleaned[segStart:], '/')
		var candidatePath, base string
		var candidateIsDir bool
		if slashIdx < 0 {
			candidatePath = cleaned
			base = cleaned[segStart:]
			candidateIsDir = isDir
		} else {
			segEnd := segStart + slashIdx
			candidatePath = cleaned[:segEnd]
			base = cleaned[segStart:segEnd]
			candidateIsDir = true
		}

		if isBuiltinIgnored(base, candidateIsDir) {
			return true
		}
		if m != nil && m.matchRules(candidatePath, base, candidateIsDir) {
			return true
		}

		if slashIdx < 0 {
			break
		}
		segStart += slashIdx + 1
	}

	return false
}

func isBuiltinIgnored(base string, isDir bool) bool {
	if strings.HasPrefix(base, ".") && base != "." {
		return true
	}
	if isDir && base == "node_modules" {
		return true
	}
	return false
}

func (m *Matcher) matchRules(candidatePath, base string, isDir bool) bool {
	for _, r := range m.rules {
		if r.dirOnly && !isDir {
			continue
		}
		target := base
		if r.anchored {
			target = candidatePath
		}
		if ok, err := path.Match(r.pattern, target); err == nil && ok {
			return true
		}
	}
	return false
}
