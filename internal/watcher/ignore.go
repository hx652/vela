package watcher

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

type ignoreRule struct {
	pattern  string
	anchored bool
	dirOnly  bool
}

// ignoreMatcher evaluates whether a target-relative path should be ignored.
// It always enforces built-in .git and hidden-directory exclusions on top of
// any parsed .watchignore rules.
type ignoreMatcher struct {
	rules []ignoreRule
}

func newDefaultIgnoreMatcher() *ignoreMatcher {
	return &ignoreMatcher{}
}

// loadIgnoreFile reads and parses an ignore file. If the file does not exist,
// it returns a default matcher (built-in exclusions only) with a nil error.
func loadIgnoreFile(filePath string) (*ignoreMatcher, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return newDefaultIgnoreMatcher(), nil
		}
		return nil, err
	}
	return parseIgnoreRules(data)
}

func parseIgnoreRules(raw []byte) (*ignoreMatcher, error) {
	raw = bytes.TrimPrefix(raw, utf8BOM)

	// Normalize CRLF and lone CR line endings to LF.
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	lines := strings.Split(text, "\n")
	var rules []ignoreRule

	for i, rawLine := range lines {
		lineNum := i + 1
		line := strings.Trim(rawLine, " \t")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Input validation: reject unsupported syntax fail-fast.
		if strings.HasPrefix(line, "!") {
			return nil, fmt.Errorf("line %d: leading negation '!' is not supported", lineNum)
		}
		if strings.Contains(line, "**") {
			return nil, fmt.Errorf("line %d: globstar '**' is not supported", lineNum)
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
			return nil, fmt.Errorf("line %d: invalid glob %q: %w", lineNum, pattern, err)
		}
		for _, seg := range strings.Split(pattern, "/") {
			if _, err := path.Match(seg, ""); err != nil {
				return nil, fmt.Errorf("line %d: invalid glob %q: %w", lineNum, pattern, err)
			}
		}

		rules = append(rules, ignoreRule{
			pattern:  pattern,
			anchored: anchored,
			dirOnly:  dirOnly,
		})
	}

	return &ignoreMatcher{rules: rules}, nil
}

// Match reports whether relPath (relative to the target root) is ignored.
func (m *ignoreMatcher) Match(relPath string, isDir bool) bool {
	p := filepath.ToSlash(relPath)
	p = strings.TrimPrefix(p, "./")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return false
	}

	parts := strings.Split(p, "/")

	// Built-in exclusions: always ignore .git and hidden directories.
	for i, seg := range parts {
		if seg == ".git" {
			return true
		}
		segIsDir := i < len(parts)-1 || isDir
		if segIsDir && strings.HasPrefix(seg, ".") {
			return true
		}
	}

	if m == nil || len(m.rules) == 0 {
		return false
	}

	// Check each path prefix so ignoring a directory ignores everything beneath it.
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		prefixIsDir := i < len(parts)-1 || isDir
		base := parts[i]

		for _, rule := range m.rules {
			if rule.dirOnly && !prefixIsDir {
				continue
			}
			var matched bool
			if rule.anchored {
				matched, _ = path.Match(rule.pattern, prefix)
			} else {
				matched, _ = path.Match(rule.pattern, base)
			}
			if matched {
				return true
			}
		}
	}

	return false
}
