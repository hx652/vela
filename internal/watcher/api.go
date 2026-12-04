// Package watcher implements the standalone, zero-coupling multi-directory
// file watcher companion to vela.
//
// It watches a declarative list of directories, applies per-directory ignore
// rules (.watchignore + built-in .git/hidden exclusions), debounces bursts of
// filesystem events per directory, and runs each directory's configured shell
// commands serially (marking dirty and re-scheduling if new events arrive
// while commands are running).
//
// This package must not import any other internal/* package of vela.
package watcher

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// DefaultDebounce is used when neither defaults.debounce nor target.debounce
// is specified in watcher.yaml.
const DefaultDebounce = 30 * time.Second

// DefaultIgnoreFile is the default ignore filename resolved relative to each
// target directory root.
const DefaultIgnoreFile = ".watchignore"

// ErrInvalidConfig is returned by LoadConfig on syntax or validation errors.
var ErrInvalidConfig = errors.New("watcher: invalid configuration")

// Config holds the validated watcher.yaml configuration.
//
// Example watcher.yaml:
//
//	defaults:
//	  debounce: 30s
//	  ignore_file: ".watchignore"
//	targets:
//	  - name: personal-kb
//	    path: ./personal-kb
//	    commands:
//	      - "git add -A && (git diff --cached --quiet || git commit -m 'auto')"
//	      - "curl -fsS -X POST http://vela:8180/kbs/personal-kb/sync"
type Config struct {
	Defaults DefaultsConfig `yaml:"defaults"`
	Targets  []TargetConfig `yaml:"targets"`
}

// DefaultsConfig defines fallback settings shared across targets.
type DefaultsConfig struct {
	Debounce   time.Duration `yaml:"debounce"`    // 0 -> DefaultDebounce; <0 -> ErrInvalidConfig
	IgnoreFile string        `yaml:"ignore_file"` // "" -> DefaultIgnoreFile
}

// TargetConfig describes one watched directory and its serial command pipeline.
type TargetConfig struct {
	Name       string        `yaml:"name"`
	Path       string        `yaml:"path"` // resolved relative to watcher.yaml if relative
	Debounce   time.Duration `yaml:"debounce"`
	IgnoreFile string        `yaml:"ignore_file"` // relative to Path (default ".watchignore")
	Commands   []string      `yaml:"commands"`
}

// LoadConfig loads and validates watcher.yaml from path.
//
// Behavior:
//   - Resolves each target's relative Path relative to filepath.Dir(path),
//     evaluates symlinks via filepath.EvalSymlinks, and verifies it exists as a
//     directory.
//   - Applies DefaultsConfig (falling back to DefaultDebounce and
//     DefaultIgnoreFile) when target fields are omitted.
//   - Rejects unknown YAML fields, trailing/multiple YAML documents, empty
//     Targets, duplicate target names, empty Commands, or non-positive debounce
//     durations fail-fast.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig on any validation failure.
func LoadConfig(path string) (Config, error) {
	return loadConfig(path)
}

// RunnerOptions configures optional Runner hooks (such as startup readiness
// notification for deterministic black-box tests).
type RunnerOptions struct {
	Logger *slog.Logger
	// OnReady, if non-nil, is called once initial recursive watch registration
	// across all targets succeeds and the event loop is active.
	OnReady func()
}

// Runner is an opaque, single-use handle to the multi-directory watcher loop.
type Runner struct {
	impl *runnerImpl
}

// NewRunner validates cfg and constructs a Runner without starting OS watches.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig if cfg is invalid.
func NewRunner(cfg Config, opts RunnerOptions) (*Runner, error) {
	return newRunner(cfg, opts)
}

// Run starts recursive directory watching across all configured targets and
// blocks until ctx is cancelled or startup initialization fails.
//
// Behavior:
//   - Reads each target's IgnoreFile (if present) using the same rule subset as
//     .velaignore (UTF-8 BOM stripped, CRLF/CR normalized, comments,
//     root-anchored '/', trailing '/' dirs, path.Match globs; leading '!',
//     globstar '**', and invalid globs are rejected fail-fast; always ignoring
//     .git and hidden directories; missing IgnoreFile is allowed). If an
//     existing IgnoreFile fails to parse on startup, Run returns an error.
//     Edits to IgnoreFile reload rules dynamically; invalid syntax on live
//     reload logs an error and keeps prior valid rules.
//   - Registers existing non-ignored subdirectories on startup, calls
//     opts.OnReady (if set), and dynamically watches newly created non-ignored
//     subdirectories.
//   - On fsnotify queue overflow (fsnotify.ErrEventOverflow), reconciles
//     directory watches across all targets and marks every target dirty so a
//     debounced round runs and no edits are silently lost.
//   - Debounces events per target independently; when a target's debounce timer
//     fires, runs its Commands serially via "sh -c" in its own process group
//     with cmd.Dir = target.Path, capturing bounded diagnostic output (64 KiB)
//     and terminating any remaining process-group members after each command
//     finishes so background children cannot linger.
//   - Stops a target's current round on the first command failure and logs the
//     error (remaining targets are unaffected).
//   - If new non-ignored events arrive while a target's commands are running
//     (whether that round succeeds or fails), records a dirty flag and
//     schedules another debounced round after the current round finishes.
//   - On ctx cancellation, stops scheduling new rounds, terminates active
//     command process groups (preventing orphaned child processes), waits for
//     all workers to exit, and returns nil.
func (r *Runner) Run(ctx context.Context) error {
	if r == nil || r.impl == nil {
		return errors.New("watcher: runner is not initialized")
	}
	return r.impl.run(ctx)
}
