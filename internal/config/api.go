// Package config loads and validates vela's two declarative configuration files:
//   - server.yaml: static harbor startup settings (requires restart on change);
//   - kbs.yaml: knowledge base manifest (hot-reloaded via Harbor.Reload).
//
// Relative paths in both files are resolved relative to the directory containing
// the respective config file (never the process working directory). The only
// exception is PathMapping.HostPrefix, which must be an absolute path.
package config

import (
	"errors"
	"time"
)

// Sentinel errors returned by config loading and validation.
var (
	// ErrInvalidConfig indicates a syntax error, missing required field,
	// invalid value, duplicate KB name/path, or non-existent directory.
	ErrInvalidConfig = errors.New("config: invalid configuration")
)

// ServerConfig holds static harbor settings loaded from server.yaml.
//
// Example server.yaml:
//
//	listen: "0.0.0.0:8180"
//	index_dir: "./indexes"
//	kbs_file: "./kbs.yaml"
//	path_mappings:
//	  - container_prefix: "/kbs"
//	    host_prefix: "/home/user/kbs"
//	embedding:
//	  enabled: true
//	  base_url: "http://llama-embed:8080"
//	  model: "Qwen3-Embedding-0.6B"
//	rerank:
//	  enabled: true
//	  base_url: "http://llama-rerank:8080"
//	  model: "bge-reranker-v2-m3"
type ServerConfig struct {
	// Listen is the HTTP listen address (default "0.0.0.0:8180").
	Listen string `yaml:"listen"`
	// IndexDir is required; resolved absolute directory storing <kb>.db files.
	IndexDir string `yaml:"index_dir"`
	// KBsFile is required; resolved absolute path to kbs.yaml.
	KBsFile string `yaml:"kbs_file"`
	// PathMappings maps container-visible path prefixes to host absolute paths.
	PathMappings []PathMapping `yaml:"path_mappings"`
	// Embedding configures the shared external /v1/embeddings endpoint.
	Embedding EmbeddingConfig `yaml:"embedding"`
	// Rerank configures the shared external /v1/rerank endpoint.
	Rerank RerankConfig `yaml:"rerank"`
}

// PathMapping translates a container path prefix into a host absolute prefix.
type PathMapping struct {
	// ContainerPrefix is required; resolved relative to server.yaml if relative.
	ContainerPrefix string `yaml:"container_prefix"`
	// HostPrefix is required and MUST be an absolute path on the host.
	HostPrefix string `yaml:"host_prefix"`
}

// EmbeddingConfig configures the optional shared embedding service.
// When Enabled is false, sub-fields are ignored during validation.
type EmbeddingConfig struct {
	Enabled        bool          `yaml:"enabled"`
	BaseURL        string        `yaml:"base_url"`
	Model          string        `yaml:"model"`
	APIKey         string        `yaml:"api_key"`
	QueryPrefix    string        `yaml:"query_prefix"`
	DocumentPrefix string        `yaml:"document_prefix"`
	BatchSize      int           `yaml:"batch_size"` // 0 -> default 32; <0 -> invalid
	Timeout        time.Duration `yaml:"timeout"`    // 0 -> default 30s; <0 -> invalid (YAML duration string e.g. "30s")
}

// RerankConfig configures the optional shared reranker service.
// When Enabled is false, sub-fields are ignored during validation.
type RerankConfig struct {
	Enabled                bool          `yaml:"enabled"`
	BaseURL                string        `yaml:"base_url"`
	Model                  string        `yaml:"model"`
	APIKey                 string        `yaml:"api_key"`
	ScoreMode              string        `yaml:"score_mode"`               // "" -> "sigmoid"; must be "sigmoid" or "raw"
	LowConfidenceThreshold float64       `yaml:"low_confidence_threshold"` // 0 -> default 0.25; must be finite in (0, 1]
	Timeout                time.Duration `yaml:"timeout"`                  // 0 -> default 30s; <0 -> invalid
}

// KBEntry describes a single knowledge base declared in kbs.yaml.
type KBEntry struct {
	// Name is the unique KB identifier matching ^[A-Za-z0-9_-]+$.
	Name string `yaml:"name"`
	// Path is the resolved, symlink-evaluated absolute directory path.
	Path string `yaml:"path"`
	// Summary is a non-empty concise description exposed by list_kbs.
	Summary string `yaml:"summary"`
	// MetaFiles is an optional ordered list of canonical KB-relative Markdown
	// paths (using '/' separators) declared as KB metadata/convention files.
	// Always normalized to a non-nil slice when loaded (empty if omitted).
	MetaFiles []string `yaml:"meta_files"`
}

// KBsConfig holds the validated manifest loaded from kbs.yaml.
//
// Example kbs.yaml:
//
//	kbs:
//	  - name: personal-kb
//	    path: ./personal-kb
//	    summary: Personal knowledge base
//
// An explicit empty list (`kbs: []`) is valid (harbor starts with zero KBs until reloaded).
type KBsConfig struct {
	KBs []KBEntry `yaml:"kbs"`
}

// LoadServer loads and validates server.yaml from path.
//
// Behavior:
//   - Applies defaults for Listen ("0.0.0.0:8180"), Embedding.BatchSize (32),
//     Embedding.Timeout (30s), Rerank.ScoreMode ("sigmoid"),
//     Rerank.LowConfidenceThreshold (0.25), and Rerank.Timeout (30s) when zero.
//   - Resolves relative IndexDir, KBsFile, and PathMappings[].ContainerPrefix
//     relative to filepath.Dir(path).
//   - Rejects unknown YAML fields, empty files, and trailing YAML documents fail-fast.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig if the file cannot be read,
//     fails YAML parsing, misses required fields (IndexDir, KBsFile), has
//     negative BatchSize/Timeout, NaN/Inf/out-of-range LowConfidenceThreshold,
//     non-absolute HostPrefix, or enabled inference endpoints lacking BaseURL/Model.
func LoadServer(path string) (ServerConfig, error) {
	return loadServer(path)
}

// LoadKBs loads and validates kbs.yaml from path.
//
// Behavior:
//   - Resolves each entry's relative Path relative to filepath.Dir(path), then
//     verifies it exists as a directory and resolves symlinks via EvalSymlinks.
//   - Rejects unknown YAML fields, empty/comments-only files, missing `kbs` keys,
//     and trailing YAML documents fail-fast.
//   - Enforces unique KB names (matching ^[A-Za-z0-9_-]+$), unique resolved
//     directory paths, and non-empty trimmed summaries.
//   - Validates optional MetaFiles per entry (omitted, null, or `[]` yields an
//     empty non-nil slice): each entry must be a canonical KB-relative Markdown
//     path using '/' separators (not relative to kbs.yaml). Rejects empty or
//     whitespace-padded strings, absolute paths, Windows drive prefixes,
//     backslashes, empty segments, '.' or '..' segments, non-canonical forms
//     (e.g. "./AGENTS.md" or "a//b.md"), glob characters ('*', '?', '[', ']'),
//     non-.md extensions (case-insensitive check on ".md"), and exact duplicate
//     paths within the same KB. Paths are never silently trimmed or rewritten.
//     Filesystem existence, symlink, .velaignore, UTF-8, and combined size
//     checks are performed by internal/kb.
//   - Only an explicit empty list (`kbs: []`) is allowed as an empty roster.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig on any validation failure.
func LoadKBs(path string) (KBsConfig, error) {
	return loadKBs(path)
}

// MapToHostPath translates containerPath to a host path using the longest
// matching PathMapping prefix.
//
// Behavior:
//   - Matches only on clean directory boundaries (so "/kbs" matches "/kbs/a"
//     and "/kbs", but not "/kbs2/a").
//   - Returns ("", false) if mappings is empty or no prefix matches.
//   - Pure function; safe for concurrent use.
func MapToHostPath(mappings []PathMapping, containerPath string) (string, bool) {
	return mapToHostPath(mappings, containerPath)
}
