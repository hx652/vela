package watcher

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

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
	return parseIgnoreRules(string(data))
}

func parseIgnoreRules(content string) (*ignoreMatcher, error) {
	lines := strings.Split(content, "\n")
	var rules []ignoreRule

	for i, raw := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		dirOnly := strings.HasSuffix(line, "/")
		if dirOnly {
			line = strings.TrimSuffix(line, "/")
		}

		anchored := strings.HasPrefix(line, "/")
		if anchored {
			line = strings.TrimPrefix(line, "/")
		}

		if line == "" {
			return nil, fmt.Errorf("line %d: empty ignore pattern", i+1)
		}

		if strings.Contains(line, "/") {
			anchored = true
		}

		if _, err := path.Match(line, ""); err != nil {
			return nil, fmt.Errorf("line %d: invalid pattern %q: %w", i+1, raw, err)
		}

		rules = append(rules, ignoreRule{
			pattern:  line,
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
