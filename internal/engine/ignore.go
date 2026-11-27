package engine

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

const (
	velaIgnoreFile     = ".velaignore"
	maxVelaIgnoreBytes = 1 << 20 // 1 MiB
)

type ignoreRule struct {
	pattern  string
	dirOnly  bool
	anchored bool
}

// ignoreMatcher evaluates .velaignore patterns against normalized
// slash-separated relative paths.
type ignoreMatcher struct {
	rules []ignoreRule
}

func newIgnoreMatcher(patterns []string) (*ignoreMatcher, error) {
	rules := make([]ignoreRule, 0, len(patterns))
	for _, raw := range patterns {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "!") {
			return nil, fmt.Errorf("unsupported negation pattern %q in %s: '!' rules are not supported", raw, velaIgnoreFile)
		}
		if strings.Contains(line, "**") {
			return nil, fmt.Errorf("unsupported globstar pattern %q in %s: '**' is not supported", raw, velaIgnoreFile)
		}
		line = strings.ReplaceAll(line, "\\", "/")
		leadingSlash := strings.HasPrefix(line, "/")
		dirOnly := strings.HasSuffix(line, "/")
		line = strings.TrimPrefix(line, "/")
		line = strings.TrimSuffix(line, "/")
		line = path.Clean(line)
		if line == "" || line == "." || line == ".." || strings.HasPrefix(line, "../") {
			continue
		}
		// Validate glob syntax upfront so malformed patterns fail fast.
		if _, err := path.Match(line, "probe"); err != nil {
			return nil, fmt.Errorf("invalid ignore pattern %q: %w", raw, err)
		}
		rules = append(rules, ignoreRule{
			pattern:  line,
			dirOnly:  dirOnly,
			anchored: leadingSlash || strings.Contains(line, "/"),
		})
	}
	return &ignoreMatcher{rules: rules}, nil
}

// loadIgnoreMatcher reads optional .velaignore from rootFS.
// Reading on demand means edits to .velaignore take effect on the next
// sync/status/get without restarting vela serve.
func (e *Engine) loadIgnoreMatcher() (*ignoreMatcher, error) {
	var patterns []string

	if e.rootFS != nil {
		// Stat before Open so non-regular files (such as FIFOs or directories)
		// never block Open or get silently skipped.
		preInfo, statErr := e.rootFS.Stat(velaIgnoreFile)
		if statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) && !errors.Is(statErr, fs.ErrNotExist) {
				return nil, fmt.Errorf("engine: stat %s: %w", velaIgnoreFile, statErr)
			}
		} else {
			if !preInfo.Mode().IsRegular() {
				return nil, fmt.Errorf("engine: %s is not a regular file", velaIgnoreFile)
			}
			f, err := e.rootFS.Open(velaIgnoreFile)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, fs.ErrNotExist) {
					return nil, fmt.Errorf("engine: open %s: %w", velaIgnoreFile, err)
				}
			} else {
				defer f.Close()
				info, fStatErr := f.Stat()
				if fStatErr != nil {
					return nil, fmt.Errorf("engine: stat %s: %w", velaIgnoreFile, fStatErr)
				}
				if !info.Mode().IsRegular() {
					return nil, fmt.Errorf("engine: %s is not a regular file", velaIgnoreFile)
				}
				data, readErr := io.ReadAll(io.LimitReader(f, maxVelaIgnoreBytes+1))
				if readErr != nil {
					return nil, fmt.Errorf("engine: read %s: %w", velaIgnoreFile, readErr)
				}
				if len(data) > maxVelaIgnoreBytes {
					return nil, fmt.Errorf("engine: %s exceeds maximum size (%d bytes)", velaIgnoreFile, maxVelaIgnoreBytes)
				}
				sc := bufio.NewScanner(bytes.NewReader(data))
				for sc.Scan() {
					patterns = append(patterns, sc.Text())
				}
				if err := sc.Err(); err != nil {
					return nil, fmt.Errorf("engine: scan %s: %w", velaIgnoreFile, err)
				}
			}
		}
	}

	return newIgnoreMatcher(patterns)
}

// MatchDir reports whether a normalized relative directory path (e.g. "docker"
// or "topics/drafts") should be skipped during traversal.
func (m *ignoreMatcher) MatchDir(relDirSlash string) bool {
	if m == nil || len(m.rules) == 0 || relDirSlash == "" || relDirSlash == "." {
		return false
	}
	base := path.Base(relDirSlash)
	for _, r := range m.rules {
		if r.anchored {
			if matched, _ := path.Match(r.pattern, relDirSlash); matched {
				return true
			}
			continue
		}
		if matched, _ := path.Match(r.pattern, relDirSlash); matched {
			return true
		}
		if matched, _ := path.Match(r.pattern, base); matched {
			return true
		}
	}
	return false
}

// MatchFile reports whether a normalized relative file path (e.g. "AGENTS.md"
// or "docker/README.md") is ignored.
func (m *ignoreMatcher) MatchFile(relFileSlash string) bool {
	if m == nil || len(m.rules) == 0 || relFileSlash == "" {
		return false
	}
	parts := strings.Split(relFileSlash, "/")
	// Check every ancestor directory prefix first.
	for i := 1; i < len(parts); i++ {
		prefix := strings.Join(parts[:i], "/")
		if m.MatchDir(prefix) {
			return true
		}
	}

	base := parts[len(parts)-1]
	for _, r := range m.rules {
		if r.dirOnly {
			continue
		}
		if r.anchored {
			if matched, _ := path.Match(r.pattern, relFileSlash); matched {
				return true
			}
			continue
		}
		if matched, _ := path.Match(r.pattern, relFileSlash); matched {
			return true
		}
		if matched, _ := path.Match(r.pattern, base); matched {
			return true
		}
	}
	return false
}
