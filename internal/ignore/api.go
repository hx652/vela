// Package ignore compiles and evaluates .velaignore rule files.
//
// It is the single source of truth for ignore filtering across sync, status,
// and get. The package performs no filesystem I/O; callers read the rule file
// bytes and pass them to Compile.
//
// Supported syntax:
//   - Blank lines, whitespace-only lines, and lines starting with '#' (after
//     optional leading spaces/tabs) are ignored.
//   - Leading '/' anchors a rule to the knowledge base root; without a leading
//     '/', a pattern without internal '/' matches any path segment at any depth,
//     while a pattern containing '/' is anchored to the root.
//   - Trailing '/' restricts a rule to directories; Match(relPath, false) also
//     evaluates every ancestor directory of relPath against directory rules so
//     direct Get calls and recursive Sync walks always agree.
//   - Glob wildcards follow path.Match semantics (*, ?, [...]).
//   - Leading negation ('!') and globstar ('**') are intentionally unsupported
//     and rejected fail-fast by Compile.
//
// Built-in exclusions (always active, even on a nil Matcher):
//   - Hidden directories (any directory segment starting with '.', except ".")
//     and all paths beneath them.
//   - Hidden files (basename starting with '.', such as ".velaignore" or
//     ".hidden.md").
//   - "node_modules" directories and all paths beneath them.
package ignore

import "errors"

// ErrUnsupportedSyntax is returned by Compile when a rule uses unsupported
// syntax such as leading negation ('!'), globstar ('**'), or an invalid
// path.Match glob pattern.
var ErrUnsupportedSyntax = errors.New("ignore: unsupported rule syntax")

// Matcher is an immutable, concurrency-safe compiled set of ignore rules.
// A zero-value or nil Matcher applies only the built-in exclusions.
type Matcher struct {
	_ struct{}
}

// Compile parses raw .velaignore bytes into an immutable Matcher.
//
// Behavior:
//   - Normalizes CRLF/CR line endings and strips a leading UTF-8 BOM before
//     parsing rules.
//   - Trims leading/trailing ASCII spaces and tabs on each rule line.
//   - Empty input produces a valid Matcher applying only built-in exclusions.
//
// Failure:
//   - Returns an error wrapping ErrUnsupportedSyntax (with 1-based line number)
//     if any rule starts with '!', contains '**', or has an invalid glob.
func Compile(raw []byte) (*Matcher, error) {
	panic("not implemented: ignore.Compile")
}

// Match reports whether relPath should be ignored.
//
// Behavior:
//   - relPath must be a clean, slash-separated path relative to the knowledge
//     base root (no leading '/'); "." or "" returns false.
//   - isDir indicates whether relPath itself refers to a directory.
//   - Evaluates built-in exclusions and explicit rules against relPath AND
//     every ancestor directory of relPath, ensuring direct single-file checks
//     (Get) match recursive directory traversal (Sync/Status) identically.
//   - Safe for concurrent use by multiple goroutines, including on a nil receiver.
func (m *Matcher) Match(relPath string, isDir bool) bool {
	panic("not implemented: ignore.Matcher.Match")
}
