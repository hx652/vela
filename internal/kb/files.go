package kb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/hx652/vela/internal/ignore"
)

const (
	// maxFileSize caps the size of any single file read from the KB root.
	maxFileSize = 16 << 20 // 16 MiB

	ignoreFileName = ".velaignore"

	// maxSymlinkHops bounds symlink chain expansion when resolving in-root paths.
	maxSymlinkHops = 40
)

var errNotRegularFile = errors.New("kb: not a regular file")

type diskFileStat struct {
	mtimeUnixNano int64
	size          int64
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 {
		return false
	}
	c := p[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && p[1] == ':'
}

func isMarkdownPath(p string) bool {
	return strings.EqualFold(path.Ext(p), ".md")
}

func hasParentTraversal(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// validateFilterPath validates and normalizes a filterPath for KB.List,
// preserving a trailing '/' when present.
func validateFilterPath(filterPath string) (string, error) {
	if filterPath == "" {
		return "", nil
	}
	if strings.ContainsRune(filterPath, '\x00') ||
		strings.HasPrefix(filterPath, "/") ||
		strings.HasPrefix(filterPath, "\\") ||
		hasWindowsDrivePrefix(filterPath) {
		return "", fmt.Errorf("%w: invalid filter path %q", ErrInvalidInput, filterPath)
	}
	if hasParentTraversal(filterPath) {
		return "", fmt.Errorf("%w: filter path %q must not contain '..'", ErrInvalidInput, filterPath)
	}

	trailingSlash := strings.HasSuffix(filterPath, "/")
	cleaned := path.Clean(filterPath)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: filter path %q escapes root", ErrInvalidInput, filterPath)
	}
	if trailingSlash {
		return cleaned + "/", nil
	}
	return cleaned, nil
}

// validateDocPath validates and normalizes a Markdown document path for KB.Get.
func validateDocPath(docPath string) (string, error) {
	if docPath == "" ||
		strings.ContainsRune(docPath, '\x00') ||
		strings.HasPrefix(docPath, "/") ||
		strings.HasPrefix(docPath, "\\") ||
		strings.HasSuffix(docPath, "/") ||
		hasWindowsDrivePrefix(docPath) {
		return "", fmt.Errorf("%w: invalid document path %q", ErrInvalidInput, docPath)
	}
	if hasParentTraversal(docPath) {
		return "", fmt.Errorf("%w: document path %q must not contain '..'", ErrInvalidInput, docPath)
	}

	cleaned := path.Clean(docPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: invalid document path %q", ErrInvalidInput, docPath)
	}
	if !isMarkdownPath(cleaned) {
		return "", fmt.Errorf("%w: document path %q must have a .md extension", ErrInvalidInput, docPath)
	}
	return cleaned, nil
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// readFileSafe reads a regular file confined inside rootFS using double Stat
// checks (rootFS.Stat before Open and f.Stat after Open) and a strict
// maxFileSize cap.
func readFileSafe(rootFS *os.Root, relPath string) ([]byte, fs.FileInfo, error) {
	st1, err := rootFS.Stat(relPath)
	if err != nil {
		return nil, nil, err
	}
	if !st1.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %q", errNotRegularFile, relPath)
	}
	if st1.Size() > maxFileSize {
		return nil, nil, fmt.Errorf("kb: file %q exceeds max size (%d > %d)", relPath, st1.Size(), maxFileSize)
	}

	f, err := rootFS.Open(relPath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	st2, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !st2.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %q", errNotRegularFile, relPath)
	}
	if st2.Size() > maxFileSize {
		return nil, nil, fmt.Errorf("kb: file %q exceeds max size (%d > %d)", relPath, st2.Size(), maxFileSize)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxFileSize {
		return nil, nil, fmt.Errorf("kb: file %q grew past max size (%d)", relPath, maxFileSize)
	}
	return data, st2, nil
}

// loadIgnoreMatcher reads .velaignore from rootFS if present and compiles it.
// Missing .velaignore compiles an empty matcher with built-in exclusions only.
func loadIgnoreMatcher(rootFS *os.Root) (*ignore.Matcher, error) {
	raw, _, err := readFileSafe(rootFS, ignoreFileName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ignore.Compile(nil)
		}
		return nil, fmt.Errorf("kb: read %s: %w", ignoreFileName, err)
	}
	return ignore.Compile(raw)
}

// resolveInRootPath resolves any symbolic link components in relPath within
// rootFS, returning the clean KB-relative target path, the target's FileInfo,
// and whether any symlink was traversed. Escaping symlinks (absolute targets
// or ".." above root) and symlink loops return an error.
func resolveInRootPath(rootFS *os.Root, relPath string) (string, fs.FileInfo, bool, error) {
	parts := strings.Split(relPath, "/")
	resolved := make([]string, 0, len(parts))
	hops := 0
	hadSymlink := false
	var lastInfo fs.FileInfo

	for len(parts) > 0 {
		seg := parts[0]
		parts = parts[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(resolved) == 0 {
				return "", nil, hadSymlink, fmt.Errorf("kb: symlink %q escapes root", relPath)
			}
			resolved = resolved[:len(resolved)-1]
			lastInfo = nil
			continue
		}

		candidate := seg
		if len(resolved) > 0 {
			candidate = strings.Join(resolved, "/") + "/" + seg
		}
		info, err := rootFS.Lstat(candidate)
		if err != nil {
			return "", nil, hadSymlink, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			hadSymlink = true
			hops++
			if hops > maxSymlinkHops {
				return "", nil, true, fmt.Errorf("kb: too many symlink levels resolving %q", relPath)
			}
			target, err := os.Readlink(filepath.Join(rootFS.Name(), filepath.FromSlash(candidate)))
			if err != nil {
				return "", nil, true, err
			}
			targetSlash := filepath.ToSlash(target)
			if filepath.IsAbs(target) || strings.HasPrefix(targetSlash, "/") || hasWindowsDrivePrefix(targetSlash) {
				return "", nil, true, fmt.Errorf("kb: symlink %q escapes root via absolute target %q", relPath, target)
			}
			targetParts := strings.Split(targetSlash, "/")
			parts = append(targetParts, parts...)
			lastInfo = nil
			continue
		}

		resolved = append(resolved, seg)
		lastInfo = info
	}

	targetRel := strings.Join(resolved, "/")
	if lastInfo == nil {
		statPath := "."
		if targetRel != "" {
			statPath = targetRel
		}
		info, err := rootFS.Lstat(statPath)
		if err != nil {
			return "", nil, hadSymlink, err
		}
		lastInfo = info
	}
	return targetRel, lastInfo, hadSymlink, nil
}

// scanDiskFiles walks rootFS to collect lightweight stat metadata for all
// non-ignored, non-metadata Markdown files. Broken symlinks and in-root
// symlinks targeting ignored, metadata, or non-Markdown files are skipped;
// root-escaping symlinks and other walk errors abort the walk.
func scanDiskFiles(ctx context.Context, rootFS *os.Root, matcher *ignore.Matcher, metaSet map[string]struct{}) (map[string]diskFileStat, error) {
	files := make(map[string]diskFileStat)
	err := fs.WalkDir(rootFS.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if rel != "." && errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if rel == "." {
			return nil
		}

		isDir := d.IsDir()
		if matcher.Match(rel, isDir) {
			if isDir {
				return fs.SkipDir
			}
			return nil
		}
		if isDir {
			return nil
		}

		if !isMarkdownPath(rel) {
			return nil
		}
		if isMetaPath(metaSet, rel) {
			return nil
		}

		mode := d.Type()
		if mode&fs.ModeSymlink != 0 {
			targetRel, info, _, err := resolveInRootPath(rootFS, rel)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					// Broken symlink: skip without aborting sync.
					return nil
				}
				// Escaping symlink, symlink loop, or other stat error aborts walk.
				return fmt.Errorf("kb: stat symlink %q: %w", rel, err)
			}
			if isMetaPath(metaSet, targetRel) {
				return nil
			}
			if targetRel != "" && matcher.Match(targetRel, info.IsDir()) {
				return nil
			}
			if !info.Mode().IsRegular() || !isMarkdownPath(targetRel) {
				return nil
			}
			files[rel] = diskFileStat{
				mtimeUnixNano: info.ModTime().UnixNano(),
				size:          info.Size(),
			}
			return nil
		}

		if !mode.IsRegular() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		files[rel] = diskFileStat{
			mtimeUnixNano: info.ModTime().UnixNano(),
			size:          info.Size(),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}
