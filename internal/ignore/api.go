// Package ignore compiles and evaluates .velaignore rule files.
//
// It is the single source of truth for ignore filtering across sync, status,
// and get. The package performs no filesystem I/O; callers read the rule file
// bytes and pass them to Compile.
//
// Supported syntax:
//   - Blank lines and lines starting with '#' are comments.
//   - Leading '/' anchors a rule to the knowledge base root; without a leading
//     '/', a pattern without internal '/' matches the basename at any depth,
//     while a pattern containing '/' is anchored to the root.
//   - Trailing '/' restricts a rule to directories (and implicitly everything
//     under a matched directory when callers prune directory traversal).
//   - Glob wildcards follow path.Match semantics (*, ?, [...]).
//   - Negation ('!') and globstar ('**') are intentionally unsupported and
//     rejected fail-fast by Compile.
//
// In addition to explicit rules, Match always excludes hidden directories
// (path segments starting with '.', except ".") and "node_modules" directories.
package ignore

import "errors"

// ErrUnsupportedSyntax is returned by Compile when a rule uses unsupported
// syntax such as leading negation ('!') or globstar ('**'), or contains an
// invalid path.Match glob pattern.
var ErrUnsupportedSyntax = errors.New("ignore: unsupported rule syntax")

// Matcher is an immutable, concurrency-safe compiled set of ignore rules.
// A zero-value or nil Matcher applies only the built-in exclusions (hidden
// directories and node_modules).
type Matcher struct {
	_ struct{}
}

// Compile parses raw .velaignore bytes into an immutable Matcher.
//
// Behavior:
//   - Normalizes CRLF/CR line endings and strips a leading UTF-8 BOM before
//     parsing rules.
//   - Empty input produces a valid Matcher that applies only built-in exclusions.
//
// Failure:
//   - Returns an error wrapping ErrUnsupportedSyntax (with 1-based line number)
//     if any rule uses '!', '**', or an invalid glob pattern.
func Compile(raw []byte) (*Matcher, error) {
	panic("not implemented: ignore.Compile")
}

// Match reports whether relPath should be ignored.
//
// Behavior:
//   - relPath must be a clean, slash-separated path relative to the knowledge
//     base root (no leading '/').
//   - isDir indicates whether relPath refers to a directory.
//   - Always returns true for hidden directories (any directory segment starting
//     with '.') and for "node_modules" directories (and paths nested beneath them).
//   - Safe for concurrent use by multiple goroutines, including on a nil receiver.
func (m *Matcher) Match(relPath string, isDir bool) bool {
	panic("not implemented: ignore.Matcher.Match")
}
