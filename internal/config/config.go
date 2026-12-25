package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	stdpath "path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultListen                 = "0.0.0.0:8180"
	defaultEmbeddingBatchSize     = 32
	defaultInferenceTimeout       = 30 * time.Second
	defaultRerankScoreMode        = "sigmoid"
	defaultLowConfidenceThreshold = 0.25
)

var validKBNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func decodeStrictYAML(raw []byte, dst any) error {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty YAML document")
		}
		return err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("trailing YAML content: %w", err)
		}
		return errors.New("unexpected trailing YAML document")
	}
	return nil
}

func resolveFromDir(baseDir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func loadServer(path string) (ServerConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ServerConfig{}, fmt.Errorf("%w: read server config %q: %v", ErrInvalidConfig, path, err)
	}

	var cfg ServerConfig
	if err := decodeStrictYAML(raw, &cfg); err != nil {
		return ServerConfig{}, fmt.Errorf("%w: parse server config %q: %v", ErrInvalidConfig, path, err)
	}

	absCfgPath, err := filepath.Abs(path)
	if err != nil {
		return ServerConfig{}, fmt.Errorf("%w: resolve server config path %q: %v", ErrInvalidConfig, path, err)
	}
	baseDir := filepath.Dir(absCfgPath)

	// Input validation: required fields.
	if strings.TrimSpace(cfg.IndexDir) == "" {
		return ServerConfig{}, fmt.Errorf("%w: index_dir is required", ErrInvalidConfig)
	}
	if strings.TrimSpace(cfg.KBsFile) == "" {
		return ServerConfig{}, fmt.Errorf("%w: kbs_file is required", ErrInvalidConfig)
	}

	// Apply defaults and resolve relative paths.
	if strings.TrimSpace(cfg.Listen) == "" {
		cfg.Listen = defaultListen
	}
	cfg.IndexDir = resolveFromDir(baseDir, cfg.IndexDir)
	cfg.KBsFile = resolveFromDir(baseDir, cfg.KBsFile)

	// Input validation: path mappings.
	for i := range cfg.PathMappings {
		pm := &cfg.PathMappings[i]
		if strings.TrimSpace(pm.ContainerPrefix) == "" {
			return ServerConfig{}, fmt.Errorf("%w: path_mappings[%d].container_prefix is required", ErrInvalidConfig, i)
		}
		if strings.TrimSpace(pm.HostPrefix) == "" {
			return ServerConfig{}, fmt.Errorf("%w: path_mappings[%d].host_prefix is required", ErrInvalidConfig, i)
		}
		if !filepath.IsAbs(pm.HostPrefix) {
			return ServerConfig{}, fmt.Errorf("%w: path_mappings[%d].host_prefix %q must be an absolute path", ErrInvalidConfig, i, pm.HostPrefix)
		}
		pm.ContainerPrefix = resolveFromDir(baseDir, pm.ContainerPrefix)
		pm.HostPrefix = filepath.Clean(pm.HostPrefix)
	}

	// Input validation & defaults: embedding config.
	if cfg.Embedding.Enabled {
		if strings.TrimSpace(cfg.Embedding.BaseURL) == "" {
			return ServerConfig{}, fmt.Errorf("%w: embedding.base_url is required when embedding is enabled", ErrInvalidConfig)
		}
		if strings.TrimSpace(cfg.Embedding.Model) == "" {
			return ServerConfig{}, fmt.Errorf("%w: embedding.model is required when embedding is enabled", ErrInvalidConfig)
		}
		if cfg.Embedding.BatchSize < 0 {
			return ServerConfig{}, fmt.Errorf("%w: embedding.batch_size must be >= 0", ErrInvalidConfig)
		}
		if cfg.Embedding.Timeout < 0 {
			return ServerConfig{}, fmt.Errorf("%w: embedding.timeout must be >= 0", ErrInvalidConfig)
		}
	}
	if cfg.Embedding.BatchSize == 0 {
		cfg.Embedding.BatchSize = defaultEmbeddingBatchSize
	}
	if cfg.Embedding.Timeout == 0 {
		cfg.Embedding.Timeout = defaultInferenceTimeout
	}

	// Input validation & defaults: rerank config.
	if cfg.Rerank.Enabled {
		if strings.TrimSpace(cfg.Rerank.BaseURL) == "" {
			return ServerConfig{}, fmt.Errorf("%w: rerank.base_url is required when rerank is enabled", ErrInvalidConfig)
		}
		if strings.TrimSpace(cfg.Rerank.Model) == "" {
			return ServerConfig{}, fmt.Errorf("%w: rerank.model is required when rerank is enabled", ErrInvalidConfig)
		}
		if cfg.Rerank.ScoreMode != "" && cfg.Rerank.ScoreMode != "sigmoid" && cfg.Rerank.ScoreMode != "raw" {
			return ServerConfig{}, fmt.Errorf("%w: rerank.score_mode %q must be \"sigmoid\" or \"raw\"", ErrInvalidConfig, cfg.Rerank.ScoreMode)
		}
		thresh := cfg.Rerank.LowConfidenceThreshold
		if math.IsNaN(thresh) || math.IsInf(thresh, 0) || thresh < 0 || thresh > 1 {
			return ServerConfig{}, fmt.Errorf("%w: rerank.low_confidence_threshold must be finite in (0, 1]", ErrInvalidConfig)
		}
		if cfg.Rerank.Timeout < 0 {
			return ServerConfig{}, fmt.Errorf("%w: rerank.timeout must be >= 0", ErrInvalidConfig)
		}
	}
	if cfg.Rerank.ScoreMode == "" {
		cfg.Rerank.ScoreMode = defaultRerankScoreMode
	}
	if cfg.Rerank.LowConfidenceThreshold == 0 {
		cfg.Rerank.LowConfidenceThreshold = defaultLowConfidenceThreshold
	}
	if cfg.Rerank.Timeout == 0 {
		cfg.Rerank.Timeout = defaultInferenceTimeout
	}

	return cfg, nil
}

func loadKBs(path string) (KBsConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return KBsConfig{}, fmt.Errorf("%w: read kbs config %q: %v", ErrInvalidConfig, path, err)
	}

	var rawCfg struct {
		KBs *[]KBEntry `yaml:"kbs"`
	}
	if err := decodeStrictYAML(raw, &rawCfg); err != nil {
		return KBsConfig{}, fmt.Errorf("%w: parse kbs config %q: %v", ErrInvalidConfig, path, err)
	}
	if rawCfg.KBs == nil {
		return KBsConfig{}, fmt.Errorf("%w: kbs config %q must declare an explicit kbs list (use \"kbs: []\" for an empty roster)", ErrInvalidConfig, path)
	}
	cfg := KBsConfig{KBs: *rawCfg.KBs}

	absCfgPath, err := filepath.Abs(path)
	if err != nil {
		return KBsConfig{}, fmt.Errorf("%w: resolve kbs config path %q: %v", ErrInvalidConfig, path, err)
	}
	baseDir := filepath.Dir(absCfgPath)

	seenNames := make(map[string]struct{}, len(cfg.KBs))
	seenPaths := make(map[string]struct{}, len(cfg.KBs))

	// Input validation: each KB entry.
	for i := range cfg.KBs {
		entry := &cfg.KBs[i]
		if !validKBNameRe.MatchString(entry.Name) {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d].name %q must match ^[A-Za-z0-9_-]+$", ErrInvalidConfig, i, entry.Name)
		}
		if _, dup := seenNames[entry.Name]; dup {
			return KBsConfig{}, fmt.Errorf("%w: duplicate kb name %q", ErrInvalidConfig, entry.Name)
		}
		seenNames[entry.Name] = struct{}{}

		entry.Summary = strings.TrimSpace(entry.Summary)
		if entry.Summary == "" {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%s) summary is required", ErrInvalidConfig, i, entry.Name)
		}

		if strings.TrimSpace(entry.Path) == "" {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%s) path is required", ErrInvalidConfig, i, entry.Name)
		}
		resolved := resolveFromDir(baseDir, entry.Path)
		resolved, err = filepath.EvalSymlinks(resolved)
		if err != nil {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%s) path %q: %v", ErrInvalidConfig, i, entry.Name, entry.Path, err)
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%s) abs path %q: %v", ErrInvalidConfig, i, entry.Name, resolved, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%s) stat %q: %v", ErrInvalidConfig, i, entry.Name, resolved, err)
		}
		if !info.IsDir() {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%s) path %q is not a directory", ErrInvalidConfig, i, entry.Name, resolved)
		}

		if _, dup := seenPaths[resolved]; dup {
			return KBsConfig{}, fmt.Errorf("%w: duplicate kb path %q", ErrInvalidConfig, resolved)
		}
		seenPaths[resolved] = struct{}{}
		entry.Path = resolved

		// Input validation: optional meta_files.
		metaFiles, err := validateMetaFiles(i, entry.Name, entry.MetaFiles)
		if err != nil {
			return KBsConfig{}, err
		}
		entry.MetaFiles = metaFiles
	}

	return cfg, nil
}

func validateMetaFiles(kbIdx int, kbName string, files []string) ([]string, error) {
	if len(files) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(files))
	for j, p := range files {
		if err := validateMetaFilePath(p); err != nil {
			return nil, fmt.Errorf("%w: kbs[%d] (%s) meta_files[%d] %q: %v", ErrInvalidConfig, kbIdx, kbName, j, p, err)
		}
		if _, dup := seen[p]; dup {
			return nil, fmt.Errorf("%w: kbs[%d] (%s) meta_files[%d] %q is a duplicate path", ErrInvalidConfig, kbIdx, kbName, j, p)
		}
		seen[p] = struct{}{}
	}
	return files, nil
}

// Input validation: canonical KB-relative .md path without trimming or rewriting.
func validateMetaFilePath(p string) error {
	if p == "" {
		return errors.New("path must not be empty")
	}
	if strings.TrimSpace(p) != p {
		return errors.New("path must not have leading or trailing whitespace")
	}
	if strings.ContainsRune(p, '\\') {
		return errors.New(`path must use '/' separators, not '\'`)
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("path must be relative, not absolute")
	}
	if hasWindowsDrivePrefix(p) {
		return errors.New("path must not have a Windows drive prefix")
	}
	if strings.ContainsAny(p, "*?[]") {
		return errors.New("path must not contain glob characters")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			return errors.New("path must not contain empty segments")
		}
		if seg == "." || seg == ".." {
			return errors.New("path must not contain '.' or '..' segments")
		}
	}
	if stdpath.Clean(p) != p {
		return errors.New("path must be in canonical form")
	}
	if !strings.EqualFold(stdpath.Ext(p), ".md") {
		return errors.New("path must have a .md extension")
	}
	return nil
}

func hasWindowsDrivePrefix(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func mapToHostPath(mappings []PathMapping, containerPath string) (string, bool) {
	if len(mappings) == 0 || containerPath == "" {
		return "", false
	}

	cleanContainer := filepath.Clean(containerPath)

	bestLen := -1
	bestHost := ""
	bestRem := ""

	for _, pm := range mappings {
		if pm.ContainerPrefix == "" || pm.HostPrefix == "" {
			continue
		}
		cleanPrefix := filepath.Clean(pm.ContainerPrefix)
		cleanHost := filepath.Clean(pm.HostPrefix)

		var rem string
		matched := false
		switch {
		case cleanContainer == cleanPrefix:
			matched = true
			rem = ""
		case cleanPrefix == "/" && strings.HasPrefix(cleanContainer, "/"):
			matched = true
			rem = strings.TrimPrefix(cleanContainer, "/")
		case strings.HasPrefix(cleanContainer, cleanPrefix+"/"):
			matched = true
			rem = strings.TrimPrefix(cleanContainer, cleanPrefix+"/")
		}

		if matched && len(cleanPrefix) > bestLen {
			bestLen = len(cleanPrefix)
			bestHost = cleanHost
			bestRem = rem
		}
	}

	if bestLen < 0 {
		return "", false
	}
	if bestRem == "" {
		return bestHost, true
	}
	return filepath.Join(bestHost, bestRem), true
}
