package kb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/hx652/vela/internal/ignore"
)

func buildMetaSet(scope ContentScope) map[string]struct{} {
	if len(scope.MetaFiles) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(scope.MetaFiles))
	for _, p := range scope.MetaFiles {
		set[p] = struct{}{}
	}
	return set
}

func isMetaPath(metaSet map[string]struct{}, relPath string) bool {
	if len(metaSet) == 0 {
		return false
	}
	_, ok := metaSet[relPath]
	return ok
}

func cloneContentScope(scope ContentScope) ContentScope {
	out := ContentScope{Generation: scope.Generation}
	if len(scope.MetaFiles) > 0 {
		out.MetaFiles = make([]string, len(scope.MetaFiles))
		copy(out.MetaFiles, scope.MetaFiles)
	}
	return out
}

// validateMetaFilePath verifies that p is a canonical KB-relative Markdown path
// without whitespace padding, backslashes, wildcards, or traversal segments.
func validateMetaFilePath(p string) error {
	// Input validation.
	if p == "" || strings.TrimSpace(p) != p {
		return fmt.Errorf("%w: invalid meta file path %q", ErrInvalidInput, p)
	}
	if strings.ContainsRune(p, '\x00') ||
		strings.HasPrefix(p, "/") ||
		strings.Contains(p, "\\") ||
		hasWindowsDrivePrefix(p) ||
		strings.ContainsAny(p, "*?[]") {
		return fmt.Errorf("%w: invalid meta file path %q", ErrInvalidInput, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: meta file path %q must be a canonical KB-relative path", ErrInvalidInput, p)
		}
	}
	if path.Clean(p) != p {
		return fmt.Errorf("%w: meta file path %q must be canonical", ErrInvalidInput, p)
	}
	if !isMarkdownPath(p) {
		return fmt.Errorf("%w: meta file path %q must have a .md extension", ErrInvalidInput, p)
	}
	return nil
}

// readMetaFileRaw validates that relPath has no symlink directory components,
// is a regular non-symlink file inside rootFS, fits within remainingBytes, and
// contains valid UTF-8.
func readMetaFileRaw(rootFS *os.Root, relPath string, remainingBytes int64) ([]byte, error) {
	parts := strings.Split(relPath, "/")
	for i := 0; i < len(parts)-1; i++ {
		dir := strings.Join(parts[:i+1], "/")
		info, err := rootFS.Lstat(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s", ErrDocNotFound, relPath)
			}
			return nil, fmt.Errorf("kb: stat meta file directory %q for %q: %w", dir, relPath, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %s traverses symlink directory %q", ErrInvalidMetaFile, relPath, dir)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: %s traverses non-directory %q", ErrInvalidMetaFile, relPath, dir)
		}
	}

	st1, err := rootFS.Lstat(relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrDocNotFound, relPath)
		}
		return nil, fmt.Errorf("kb: stat meta file %q: %w", relPath, err)
	}
	if st1.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is a symlink", ErrInvalidMetaFile, relPath)
	}
	if !st1.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidMetaFile, relPath)
	}

	f, err := rootFS.Open(relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrDocNotFound, relPath)
		}
		return nil, fmt.Errorf("kb: open meta file %q: %w", relPath, err)
	}
	defer f.Close()

	st2, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("kb: stat open meta file %q: %w", relPath, err)
	}
	if !st2.Mode().IsRegular() || !os.SameFile(st1, st2) {
		return nil, fmt.Errorf("%w: %s is not a regular non-symlink file", ErrInvalidMetaFile, relPath)
	}
	if st2.Size() > remainingBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d byte limit", ErrMetaTooLarge, relPath, MaxMetaBytes)
	}

	raw, err := io.ReadAll(io.LimitReader(f, remainingBytes+1))
	if err != nil {
		return nil, fmt.Errorf("kb: read meta file %q: %w", relPath, err)
	}
	if int64(len(raw)) > remainingBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d byte limit", ErrMetaTooLarge, relPath, MaxMetaBytes)
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalidMetaFile, relPath)
	}
	return raw, nil
}

func (e *engine) readMetaFiles(ctx context.Context, scope ContentScope) ([]MetaFile, error) {
	if !e.beginOp() {
		return nil, ErrClosed
	}
	defer e.endOp()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(scope.MetaFiles) == 0 {
		return []MetaFile{}, nil
	}

	var (
		matcher       *ignore.Matcher
		matcherLoaded bool
		totalBytes    int64
	)
	seen := make(map[string]struct{}, len(scope.MetaFiles))
	files := make([]MetaFile, 0, len(scope.MetaFiles))

	for _, relPath := range scope.MetaFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// 1. Canonical KB-relative .md path syntax and no duplicates.
		if err := validateMetaFilePath(relPath); err != nil {
			return nil, err
		}
		if _, dup := seen[relPath]; dup {
			return nil, fmt.Errorf("%w: duplicate meta file path %q", ErrInvalidInput, relPath)
		}
		seen[relPath] = struct{}{}

		// 2. Built-in exclusions and .velaignore rules.
		if !matcherLoaded {
			var err error
			matcher, err = loadIgnoreMatcher(e.rootFS)
			if err != nil {
				return nil, err
			}
			matcherLoaded = true
		}
		if matcher.Match(relPath, false) {
			return nil, fmt.Errorf("%w: %s", ErrIgnored, relPath)
		}

		// 3-5. Non-symlink regular file, combined MaxMetaBytes cap, valid UTF-8.
		raw, err := readMetaFileRaw(e.rootFS, relPath, int64(MaxMetaBytes)-totalBytes)
		if err != nil {
			return nil, err
		}
		totalBytes += int64(len(raw))

		hostPath := ""
		if e.hostRootPath != "" {
			hostPath = filepath.Join(e.hostRootPath, filepath.FromSlash(relPath))
		}
		files = append(files, MetaFile{
			Path:     relPath,
			HostPath: hostPath,
			Content:  string(raw),
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return files, nil
}

func (e *engine) validateMeta(ctx context.Context, scope ContentScope) error {
	_, err := e.readMetaFiles(ctx, scope)
	return err
}

func (e *engine) getMeta(ctx context.Context, scope ContentScope) (GetMetaResult, error) {
	files, err := e.readMetaFiles(ctx, scope)
	if err != nil {
		return GetMetaResult{}, err
	}
	return GetMetaResult{
		KB:    e.name,
		Files: files,
	}, nil
}
