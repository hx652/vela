package watcher

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

func loadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("watcher: read config %q: %w", path, err)
	}

	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("%w: empty config file", ErrInvalidConfig)
		}
		return Config{}, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return Config{}, fmt.Errorf("%w: multiple YAML documents are not supported", ErrInvalidConfig)
		}
		return Config{}, fmt.Errorf("%w: trailing YAML content: %v", ErrInvalidConfig, err)
	}

	baseDir := filepath.Dir(path)
	return normalizeAndValidateConfig(cfg, baseDir)
}

// normalizeAndValidateConfig applies defaults, resolves relative paths (when
// baseDir is non-empty), validates all fields, and returns a defensive copy.
func normalizeAndValidateConfig(cfg Config, baseDir string) (Config, error) {
	// Validate and normalize defaults.
	if cfg.Defaults.Debounce < 0 {
		return Config{}, fmt.Errorf("%w: defaults.debounce must be non-negative (got %s)", ErrInvalidConfig, cfg.Defaults.Debounce)
	}
	if cfg.Defaults.Debounce == 0 {
		cfg.Defaults.Debounce = DefaultDebounce
	}
	cfg.Defaults.IgnoreFile = strings.TrimSpace(cfg.Defaults.IgnoreFile)
	if cfg.Defaults.IgnoreFile == "" {
		cfg.Defaults.IgnoreFile = DefaultIgnoreFile
	}

	// Validate targets list.
	if len(cfg.Targets) == 0 {
		return Config{}, fmt.Errorf("%w: targets must not be empty", ErrInvalidConfig)
	}

	seenNames := make(map[string]struct{}, len(cfg.Targets))
	targets := make([]TargetConfig, len(cfg.Targets))

	for i, t := range cfg.Targets {
		t.Name = strings.TrimSpace(t.Name)
		if t.Name == "" {
			return Config{}, fmt.Errorf("%w: target[%d].name must not be empty", ErrInvalidConfig, i)
		}
		if _, dup := seenNames[t.Name]; dup {
			return Config{}, fmt.Errorf("%w: duplicate target name %q", ErrInvalidConfig, t.Name)
		}
		seenNames[t.Name] = struct{}{}

		t.Path = strings.TrimSpace(t.Path)
		if t.Path == "" {
			return Config{}, fmt.Errorf("%w: target %q path must not be empty", ErrInvalidConfig, t.Name)
		}
		if !filepath.IsAbs(t.Path) && baseDir != "" {
			t.Path = filepath.Join(baseDir, t.Path)
		}
		absPath, err := filepath.Abs(t.Path)
		if err != nil {
			return Config{}, fmt.Errorf("%w: target %q resolve path %q: %v", ErrInvalidConfig, t.Name, t.Path, err)
		}
		resolvedPath, err := filepath.EvalSymlinks(absPath)
		if err != nil {
			return Config{}, fmt.Errorf("%w: target %q path %q: %v", ErrInvalidConfig, t.Name, absPath, err)
		}
		t.Path = resolvedPath

		info, err := os.Stat(t.Path)
		if err != nil {
			return Config{}, fmt.Errorf("%w: target %q path %q: %v", ErrInvalidConfig, t.Name, t.Path, err)
		}
		if !info.IsDir() {
			return Config{}, fmt.Errorf("%w: target %q path %q is not a directory", ErrInvalidConfig, t.Name, t.Path)
		}

		if t.Debounce < 0 {
			return Config{}, fmt.Errorf("%w: target %q debounce must be non-negative (got %s)", ErrInvalidConfig, t.Name, t.Debounce)
		}
		if t.Debounce == 0 {
			t.Debounce = cfg.Defaults.Debounce
		}

		t.IgnoreFile = strings.TrimSpace(t.IgnoreFile)
		if t.IgnoreFile == "" {
			t.IgnoreFile = cfg.Defaults.IgnoreFile
		}

		if len(t.Commands) == 0 {
			return Config{}, fmt.Errorf("%w: target %q commands must not be empty", ErrInvalidConfig, t.Name)
		}
		cmds := make([]string, len(t.Commands))
		for j, c := range t.Commands {
			if strings.TrimSpace(c) == "" {
				return Config{}, fmt.Errorf("%w: target %q commands[%d] must not be empty", ErrInvalidConfig, t.Name, j)
			}
			cmds[j] = c
		}
		t.Commands = cmds

		targets[i] = t
	}

	cfg.Targets = targets
	return cfg, nil
}
