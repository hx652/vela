// Package scope is the single source of truth for knowledge base file scope,
// .velaignore rule matching, path normalization, symlink escape rejection, and
// mutually exclusive file classification (Ignored, Meta, Content).
//
// Every subsystem that walks, indexes, reads, or checks files inside a
// knowledge base (Sync, Get, GetMeta, Status) must classify paths through
// Classifier so access boundaries and ignore rules can never drift.
package scope

import "errors"

// DefaultIgnoreFile is the ignore filename resolved at the knowledge base root.
const DefaultIgnoreFile = ".velaignore"

// Sentinel errors returned by Classifier construction and path resolution.
// Callers should inspect them with errors.Is.
var (
	// ErrInvalidIgnoreRule indicates unsupported or syntactically invalid rules
	// in .velaignore (such as leading negation '!', globstar '**', or invalid
	// path.Match glob syntax).
	ErrInvalidIgnoreRule = errors.New("scope: invalid ignore rule")

	// ErrMetaIgnoredConflict indicates that a declared meta_files entry is
	// matched by .velaignore or built-in ignore rules.
	ErrMetaIgnoredConflict = errors.New("scope: meta file matched by ignore rules")

	// ErrPathEscape indicates that a path is empty, absolute, contains ".."
	// traversal outside the KB root, or resolves via symlink outside the
	// canonical KB root.
	ErrPathEscape = errors.New("scope: path escapes knowledge base root")
)

// FileClass is the mutually exclusive classification of a path within a
// knowledge base.
type FileClass int

const (
	// ClassIgnored denotes a path excluded by built-in rules (such as .git or
	// hidden dot-prefixed entries) or by .velaignore. Ignored rules govern live
	// access immediately (rejected by get) and exclude matching paths on the
	// next Sync; previously synced snapshots remain unchanged until the next
	// successful Sync.
	ClassIgnored FileClass = iota

	// ClassMeta denotes a file explicitly declared in the KB's meta_files list.
	// Meta files govern live access immediately (readable exclusively via
	// get_meta and rejected by get) and are excluded from content snapshots on
	// the next Sync; previously synced snapshots remain unchanged until the
	// next successful Sync.
	ClassMeta

	// ClassContent denotes a non-ignored, non-meta path that is eligible within
	// the KB's content scope. Whether a ClassContent file is indexed as a
	// Markdown document (e.g. ".md" extension filtering) is owned by internal/kb.
	ClassContent
)

// String returns the canonical lowercase name of c ("ignored", "meta",
// "content", or "unknown").
func (c FileClass) String() string {
	switch c {
	case ClassIgnored:
		return "ignored"
	case ClassMeta:
		return "meta"
	case ClassContent:
		return "content"
	default:
		return "unknown"
	}
}

// ResolvedPath is the result of validating and resolving a KB-relative path
// against the canonical KB root on disk.
type ResolvedPath struct {
	// RelPath is the normalized lexical KB-relative slash-separated path.
	RelPath string

	// AbsPath is the canonical on-disk path after symlink resolution,
	// guaranteed to lie within Classifier.Root().
	AbsPath string

	// TargetRelPath is the KB-relative slash-separated path of AbsPath.
	// It equals RelPath when no symlink indirection occurred.
	TargetRelPath string

	// Class is the effective mutually exclusive classification taking both
	// RelPath and TargetRelPath into account: if either is ClassIgnored, Class
	// is ClassIgnored; else if either is ClassMeta, Class is ClassMeta; else
	// ClassContent.
	Class FileClass
}

// Classifier is an immutable, concurrency-safe scope and access classifier for
// a single knowledge base root.
type Classifier struct {
	rootDir   string
	metaFiles []string
	rules     *compiledScope
}

// NormalizeRelPath converts a KB-relative path to a clean, slash-separated
// relative path without leading "./" or "/".
//
// Behavior:
//   - Replaces backslashes '\' with '/'.
//   - Cleans redundant slashes and '.' segments.
//
// Failure:
//   - Returns an error wrapping ErrPathEscape if rel is empty, ".", absolute,
//     or escapes above root via "..".
func NormalizeRelPath(rel string) (string, error) {
	return normalizeRelPath(rel)
}

// NewClassifier builds an immutable Classifier from a KB root directory,
// declared meta_files, and raw .velaignore bytes (nil or empty means no user
// rules beyond built-in exclusions).
//
// Behavior:
//   - Borrows metaFiles and ignoreFileContent read-only; callers may mutate or
//     reuse input slices immediately after return.
//   - Canonicalizes rootDir via filepath.Abs and filepath.EvalSymlinks and
//     verifies it is an existing directory.
//   - Parses .velaignore rules: strips UTF-8 BOM, normalizes CRLF/CR, ignores
//     blank lines and '#' comments, supports root-anchored '/' patterns,
//     trailing '/' directory-only patterns, and path.Match globs.
//   - Always applies built-in ignore rules (.git and hidden dot-prefixed
//     directories/files).
//   - Normalizes metaFiles while preserving order and checks that no meta file
//     (nor any of its parent directories, nor its symlink target if the meta
//     file currently exists on disk as a symlink) is matched by the ignore rules
//     or escapes rootDir.
//
// Failure:
//   - Returns an error wrapping ErrInvalidIgnoreRule on unsupported leading '!',
//     globstar '**', or invalid glob syntax.
//   - Returns an error wrapping ErrMetaIgnoredConflict if any meta_files entry
//     (or its resolved symlink target on disk) overlaps with ignore rules.
//   - Returns an error wrapping ErrPathEscape if any meta_files entry is invalid
//     or escapes the KB root (including via symlink).
//   - Returns an OS error if rootDir does not exist or is not a directory.
func NewClassifier(rootDir string, metaFiles []string, ignoreFileContent []byte) (*Classifier, error) {
	return newClassifier(rootDir, metaFiles, ignoreFileContent)
}

// LoadClassifier reads <rootDir>/.velaignore if present (a missing file is
// treated as empty rules) and constructs a Classifier via NewClassifier.
//
// Failure:
//   - Returns any non-ENOENT error encountered reading .velaignore.
//   - Returns any validation error from NewClassifier (ErrInvalidIgnoreRule,
//     ErrMetaIgnoredConflict, ErrPathEscape).
func LoadClassifier(rootDir string, metaFiles []string) (*Classifier, error) {
	return loadClassifier(rootDir, metaFiles)
}

// Root returns the canonical (symlink-resolved) absolute root directory path.
// Safe for concurrent calls.
func (c *Classifier) Root() string {
	return c.rootDir
}

// MetaFiles returns a defensive copy of the normalized meta_files list in its
// declared order. Safe for concurrent calls.
func (c *Classifier) MetaFiles() []string {
	out := make([]string, len(c.metaFiles))
	copy(out, c.metaFiles)
	return out
}

// IsIgnored reports whether the normalized KB-relative path relPath should be
// ignored (either by built-in rules or .velaignore).
//
// Intended for directory pruning during filesystem walks and fast ignore
// checks. Returns true for invalid/escaping paths. Safe for concurrent calls.
func (c *Classifier) IsIgnored(relPath string, isDir bool) bool {
	norm, err := normalizeRelPath(relPath)
	if err != nil {
		return true
	}
	return c.rules.match(norm, isDir)
}

// ClassifyPath performs pure lexical classification of relPath (without disk
// stat or symlink resolution) into ClassIgnored, ClassMeta, or ClassContent.
//
// Behavior:
//   - Normalizes relPath via NormalizeRelPath.
//   - Checks ignore rules first, then declared meta_files (for non-directory
//     paths), otherwise returns ClassContent.
//
// Failure:
//   - Returns an error wrapping ErrPathEscape if relPath is invalid or escapes
//     the KB root.
//   - Safe for concurrent calls.
func (c *Classifier) ClassifyPath(relPath string, isDir bool) (FileClass, error) {
	norm, err := normalizeRelPath(relPath)
	if err != nil {
		return ClassIgnored, err
	}
	return c.classifyNormalized(norm, isDir), nil
}

// Resolve validates relPath, resolves symlinks on disk against Classifier.Root,
// rejects targets outside the canonical KB root, and classifies both the
// lexical path and the resolved target path.
//
// Behavior:
//   - Normalizes relPath via NormalizeRelPath.
//   - Resolves the full path with filepath.EvalSymlinks and verifies the target
//     remains within Classifier.Root() at a directory boundary.
//   - Classifies both RelPath and TargetRelPath so a symlink pointing to an
//     ignored or meta file cannot bypass access rules.
//
// Failure:
//   - Returns an error wrapping ErrPathEscape if relPath is invalid or its
//     symlink target escapes Classifier.Root().
//   - Returns an OS error (e.g. fs.ErrNotExist) if the path does not exist on
//     disk.
//   - Safe for concurrent calls.
func (c *Classifier) Resolve(relPath string) (ResolvedPath, error) {
	return c.resolve(relPath)
}

// ContentScopeFingerprint returns a deterministic digest representing the
// effective content-scope definition (normalized ignore rules and meta_files
// set). Two classifiers with different fingerprints have different content
// scopes and require a sync to reconcile the index.
//
// Safe for concurrent calls.
func (c *Classifier) ContentScopeFingerprint() string {
	return c.rules.fingerprint
}
