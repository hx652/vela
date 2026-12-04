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
type Config struct {
	Defaults DefaultsConfig
	Targets  []TargetConfig
}

// DefaultsConfig defines fallback settings shared across targets.
type DefaultsConfig struct {
	Debounce   time.Duration
	IgnoreFile string
}

// TargetConfig describes one watched directory and its serial command pipeline.
type TargetConfig struct {
	Name       string
	Path       string // resolved absolute directory path
	Debounce   time.Duration
	IgnoreFile string // relative to Path (e.g. ".watchignore")
	Commands   []string
}

// LoadConfig loads and validates watcher.yaml from path.
//
// Behavior:
//   - Resolves each target's relative Path relative to filepath.Dir(path) and
//     verifies it exists as a directory.
//   - Applies DefaultsConfig (falling back to DefaultDebounce and
//     DefaultIgnoreFile) when target fields are omitted.
//   - Rejects unknown YAML fields, duplicate target names, empty Commands, or
//     non-positive debounce durations fail-fast.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig on any validation failure.
func LoadConfig(path string) (Config, error) {
	panic("not implemented: watcher.LoadConfig")
}

// Runner is an opaque handle to the multi-directory watcher loop.
type Runner struct {
	_ struct{}
}

// NewRunner creates a Runner for cfg. If logger is nil, slog.Default() is used.
func NewRunner(cfg Config, logger *slog.Logger) (*Runner, error) {
	panic("not implemented: watcher.NewRunner")
}

// Run starts recursive directory watching across all configured targets and
// blocks until ctx is cancelled.
//
// Behavior:
//   - Registers existing non-ignored subdirectories on startup and dynamically
//     watches newly created non-ignored subdirectories.
//   - Debounces events per target independently; when a target's debounce timer
//     fires, runs its Commands serially via "sh -c" with cmd.Dir = target.Path.
//   - Stops a target's current round on the first command failure and logs the
//     error (remaining targets are unaffected).
//   - If new non-ignored events arrive while a target's commands are running,
//     records a dirty flag and schedules another debounced round after the
//     current round finishes.
//   - On ctx cancellation, stops watching, cancels running commands, waits for
//     in-flight workers to exit, and returns nil.
func (r *Runner) Run(ctx context.Context) error {
	panic("not implemented: watcher.Runner.Run")
}
