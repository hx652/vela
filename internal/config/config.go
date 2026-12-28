package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func loadServerConfig(path string) (ServerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ServerConfig{}, err
	}
	var cfg ServerConfig
	if err := decodeStrictYAML(data, &cfg); err != nil {
		return ServerConfig{}, err
	}
	return validateServerConfig(cfg, filepath.Dir(path))
}

func validateServerConfig(cfg ServerConfig, baseDir string) (ServerConfig, error) {
	out := cfg

	// Validate Listen address and apply default.
	out.Listen = strings.TrimSpace(out.Listen)
	if out.Listen == "" {
		out.Listen = DefaultListenAddr
	} else if err := validateListenAddr(out.Listen); err != nil {
		return ServerConfig{}, err
	}

	// Validate IndexDir and resolve relative paths when baseDir is provided.
	indexDir := strings.TrimSpace(out.IndexDir)
	if indexDir == "" {
		return ServerConfig{}, fmt.Errorf("%w: index_dir must not be empty", ErrInvalidConfig)
	}
	if strings.ContainsRune(indexDir, '\x00') {
		return ServerConfig{}, fmt.Errorf("%w: index_dir contains NUL byte", ErrInvalidConfig)
	}
	if !filepath.IsAbs(indexDir) && baseDir != "" {
		resolved, err := filepath.Abs(filepath.Join(baseDir, indexDir))
		if err != nil {
			return ServerConfig{}, fmt.Errorf("%w: resolve index_dir %q: %v", ErrInvalidConfig, indexDir, err)
		}
		out.IndexDir = resolved
	} else {
		out.IndexDir = filepath.Clean(indexDir)
	}

	// Validate Embedder configuration and apply defaults.
	if err := validateEmbedderConfig(&out.Inference.Embedder); err != nil {
		return ServerConfig{}, err
	}

	// Validate Reranker configuration and apply defaults.
	if err := validateRerankerConfig(&out.Inference.Reranker); err != nil {
		return ServerConfig{}, err
	}

	// Validate and defensively copy HostPathMap entries (preserving declared order).
	mappings, err := normalizePathMappings(cfg.HostPathMap)
	if err != nil {
		return ServerConfig{}, err
	}
	out.HostPathMap = mappings

	return out, nil
}

func loadKBsConfig(path string) (KBsConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return KBsConfig{}, err
	}
	var cfg KBsConfig
	if err := decodeStrictYAML(data, &cfg); err != nil {
		return KBsConfig{}, err
	}
	return validateKBsConfig(cfg, filepath.Dir(path))
}

func validateKBsConfig(cfg KBsConfig, baseDir string) (KBsConfig, error) {
	out := KBsConfig{
		KBs: make([]KBConfig, 0, len(cfg.KBs)),
	}
	seenNames := make(map[string]struct{}, len(cfg.KBs))

	for i, kb := range cfg.KBs {
		// Validate KB name uniqueness and safe identifier rules.
		if !isValidKBName(kb.Name) {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d].name %q is invalid (must start with ASCII alphanumeric and contain only [a-zA-Z0-9._-] without '..')", ErrInvalidConfig, i, kb.Name)
		}
		if _, dup := seenNames[kb.Name]; dup {
			return KBsConfig{}, fmt.Errorf("%w: duplicate kb name %q", ErrInvalidConfig, kb.Name)
		}
		seenNames[kb.Name] = struct{}{}

		// Resolve, canonicalize, and verify KB root directory.
		if strings.TrimSpace(kb.Path) == "" {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).path must not be empty", ErrInvalidConfig, i, kb.Name)
		}
		if strings.ContainsRune(kb.Path, '\x00') {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).path contains NUL byte", ErrInvalidConfig, i, kb.Name)
		}
		candidatePath := kb.Path
		if !filepath.IsAbs(candidatePath) && baseDir != "" {
			candidatePath = filepath.Join(baseDir, candidatePath)
		}
		absPath, err := filepath.Abs(candidatePath)
		if err != nil {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).path abs failed: %v", ErrInvalidConfig, i, kb.Name, err)
		}
		realPath, err := filepath.EvalSymlinks(absPath)
		if err != nil {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).path %q does not exist or cannot be resolved: %v", ErrInvalidConfig, i, kb.Name, kb.Path, err)
		}
		info, err := os.Stat(realPath)
		if err != nil {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).path %q stat failed: %v", ErrInvalidConfig, i, kb.Name, kb.Path, err)
		}
		if !info.IsDir() {
			return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).path %q is not a directory", ErrInvalidConfig, i, kb.Name, kb.Path)
		}

		// Normalize and validate MetaFiles entries while preserving order.
		metaFiles := make([]string, 0, len(kb.MetaFiles))
		seenMeta := make(map[string]struct{}, len(kb.MetaFiles))
		for j, raw := range kb.MetaFiles {
			norm, err := normalizeMetaFile(raw)
			if err != nil {
				return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).meta_files[%d]: %v", ErrInvalidConfig, i, kb.Name, j, err)
			}
			if _, dup := seenMeta[norm]; dup {
				return KBsConfig{}, fmt.Errorf("%w: kbs[%d] (%q).meta_files[%d] duplicate entry %q", ErrInvalidConfig, i, kb.Name, j, norm)
			}
			seenMeta[norm] = struct{}{}
			metaFiles = append(metaFiles, norm)
		}

		out.KBs = append(out.KBs, KBConfig{
			Name:      kb.Name,
			Path:      realPath,
			Summary:   kb.Summary,
			MetaFiles: metaFiles,
		})
	}

	return out, nil
}

func newHostPathMapper(mappings []PathMapping) (HostPathMapper, error) {
	normalized, err := normalizePathMappings(mappings)
	if err != nil {
		return HostPathMapper{}, err
	}
	if len(normalized) == 0 {
		return HostPathMapper{}, nil
	}
	sort.Slice(normalized, func(i, j int) bool {
		if len(normalized[i].ContainerPrefix) != len(normalized[j].ContainerPrefix) {
			return len(normalized[i].ContainerPrefix) > len(normalized[j].ContainerPrefix)
		}
		return normalized[i].ContainerPrefix < normalized[j].ContainerPrefix
	})
	return HostPathMapper{mappings: normalized}, nil
}

func (m HostPathMapper) mapPath(p string) string {
	for _, entry := range m.mappings {
		cp := entry.ContainerPrefix
		if cp == "/" {
			if !strings.HasPrefix(p, "/") {
				continue
			}
			if p == "/" {
				return entry.HostPrefix
			}
			if entry.HostPrefix == "/" {
				return p
			}
			return entry.HostPrefix + p
		}
		if p == cp {
			return entry.HostPrefix
		}
		if len(p) > len(cp) && strings.HasPrefix(p, cp) && p[len(cp)] == '/' {
			suffix := p[len(cp):]
			if entry.HostPrefix == "/" {
				return suffix
			}
			return entry.HostPrefix + suffix
		}
	}
	return p
}

// decodeStrictYAML decodes a single YAML document with unknown-field rejection
// and rejects trailing/multiple documents. Empty input leaves out unchanged.
func decodeStrictYAML(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("%w: multiple YAML documents are not allowed", ErrInvalidConfig)
		}
		return fmt.Errorf("%w: trailing YAML content: %v", ErrInvalidConfig, err)
	}
	return nil
}

func validateListenAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%w: invalid listen address %q: %v", ErrInvalidConfig, addr, err)
	}
	if port == "" {
		return fmt.Errorf("%w: invalid listen address %q: port must not be empty", ErrInvalidConfig, addr)
	}
	if p, err := strconv.Atoi(port); err == nil && (p < 0 || p > 65535) {
		return fmt.Errorf("%w: invalid listen address %q: port %d out of range", ErrInvalidConfig, addr, p)
	}
	return nil
}

func validateEmbedderConfig(e *EmbedderConfig) error {
	if e.Timeout < 0 {
		return fmt.Errorf("%w: inference.embedder.timeout must not be negative", ErrInvalidConfig)
	}
	if e.Timeout == 0 {
		e.Timeout = DefaultInferTimeout
	}
	if e.MaxBatchSize < 0 {
		return fmt.Errorf("%w: inference.embedder.max_batch_size must not be negative", ErrInvalidConfig)
	}
	if e.MaxBatchSize == 0 {
		e.MaxBatchSize = DefaultEmbedBatchSize
	}
	if e.MaxSyncConcurrency < 0 {
		return fmt.Errorf("%w: inference.embedder.max_sync_concurrency must not be negative", ErrInvalidConfig)
	}
	if e.MaxSyncConcurrency == 0 {
		e.MaxSyncConcurrency = DefaultMaxSyncConcurrency
	}
	if !e.Enabled {
		return nil
	}
	e.BaseURL = strings.TrimSpace(e.BaseURL)
	if err := validateHTTPURL(e.BaseURL); err != nil {
		return fmt.Errorf("%w: inference.embedder.base_url: %v", ErrInvalidConfig, err)
	}
	e.Model = strings.TrimSpace(e.Model)
	if e.Model == "" {
		return fmt.Errorf("%w: inference.embedder.model must not be empty when enabled", ErrInvalidConfig)
	}
	return nil
}

func validateRerankerConfig(r *RerankerConfig) error {
	if r.Timeout < 0 {
		return fmt.Errorf("%w: inference.reranker.timeout must not be negative", ErrInvalidConfig)
	}
	if r.Timeout == 0 {
		r.Timeout = DefaultInferTimeout
	}
	if !r.Enabled {
		return nil
	}
	r.BaseURL = strings.TrimSpace(r.BaseURL)
	if err := validateHTTPURL(r.BaseURL); err != nil {
		return fmt.Errorf("%w: inference.reranker.base_url: %v", ErrInvalidConfig, err)
	}
	r.Model = strings.TrimSpace(r.Model)
	if r.Model == "" {
		return fmt.Errorf("%w: inference.reranker.model must not be empty when enabled", ErrInvalidConfig)
	}
	return nil
}

func validateHTTPURL(raw string) error {
	if raw == "" {
		return errors.New("must not be empty when enabled")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %v", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("invalid URL scheme %q (must be http or https)", u.Scheme)
	}
	if u.Hostname() == "" || strings.ContainsAny(u.Host, " \t\r\n") {
		return fmt.Errorf("invalid URL %q: missing or invalid host", raw)
	}
	return nil
}

func normalizePathMappings(mappings []PathMapping) ([]PathMapping, error) {
	if len(mappings) == 0 {
		return nil, nil
	}
	out := make([]PathMapping, 0, len(mappings))
	seen := make(map[string]struct{}, len(mappings))
	for i, m := range mappings {
		cp := strings.TrimSpace(m.ContainerPrefix)
		hp := strings.TrimSpace(m.HostPrefix)
		if cp == "" {
			return nil, fmt.Errorf("%w: host_path_map[%d].container_prefix must not be empty", ErrInvalidConfig, i)
		}
		if hp == "" {
			return nil, fmt.Errorf("%w: host_path_map[%d].host_prefix must not be empty", ErrInvalidConfig, i)
		}
		if strings.ContainsRune(cp, '\x00') || strings.ContainsRune(hp, '\x00') {
			return nil, fmt.Errorf("%w: host_path_map[%d] contains NUL byte", ErrInvalidConfig, i)
		}
		if !strings.HasPrefix(cp, "/") {
			return nil, fmt.Errorf("%w: host_path_map[%d].container_prefix %q must be absolute", ErrInvalidConfig, i, m.ContainerPrefix)
		}
		cp = cleanPrefix(cp)
		hp = cleanPrefix(hp)
		if _, dup := seen[cp]; dup {
			return nil, fmt.Errorf("%w: duplicate host_path_map container_prefix %q", ErrInvalidConfig, cp)
		}
		seen[cp] = struct{}{}
		out = append(out, PathMapping{
			ContainerPrefix: cp,
			HostPrefix:      hp,
		})
	}
	return out, nil
}

func cleanPrefix(p string) string {
	cleaned := path.Clean(p)
	if cleaned == "/" {
		return "/"
	}
	return strings.TrimRight(cleaned, "/")
}

func isValidKBName(name string) bool {
	if name == "" {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	if !isASCIIAlnum(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !isASCIIAlnum(c) && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func normalizeMetaFile(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("entry must not be empty")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("entry contains NUL byte")
	}
	s := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(s, "/") || (len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':') {
		return "", fmt.Errorf("entry %q must be a relative path", raw)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", fmt.Errorf("entry %q must not contain '..' traversal", raw)
		}
	}
	cleaned := path.Clean(s)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("entry %q is invalid after normalization", raw)
	}
	if !strings.EqualFold(path.Ext(cleaned), ".md") {
		return "", fmt.Errorf("entry %q must have a .md extension", raw)
	}
	return cleaned, nil
}
