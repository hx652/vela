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
type ServerConfig struct {
	// Listen is the HTTP listen address (default "0.0.0.0:8180").
	Listen string
	// IndexDir is the resolved absolute directory storing <kb>.db files.
	IndexDir string
	// KBsFile is the resolved absolute path to kbs.yaml.
	KBsFile string
	// PathMappings maps container-visible path prefixes to host absolute paths.
	PathMappings []PathMapping
	// Embedding configures the shared external /v1/embeddings endpoint.
	Embedding EmbeddingConfig
	// Rerank configures the shared external /v1/rerank endpoint.
	Rerank RerankConfig
}

// PathMapping translates a container path prefix into a host absolute prefix.
type PathMapping struct {
	// ContainerPrefix is a resolved absolute path inside the container.
	ContainerPrefix string
	// HostPrefix must be an absolute path on the host.
	HostPrefix string
}

// EmbeddingConfig configures the optional shared embedding service.
type EmbeddingConfig struct {
	Enabled        bool
	BaseURL        string
	Model          string
	APIKey         string
	QueryPrefix    string
	DocumentPrefix string
	BatchSize      int           // default 32
	Timeout        time.Duration // default 30s
}

// RerankConfig configures the optional shared reranker service.
type RerankConfig struct {
	Enabled                bool
	BaseURL                string
	Model                  string
	APIKey                 string
	ScoreMode              string        // "sigmoid" (default) or "raw"
	LowConfidenceThreshold float64       // default 0.25, must be in (0, 1]
	Timeout                time.Duration // default 30s
}

// KBEntry describes a single knowledge base declared in kbs.yaml.
type KBEntry struct {
	// Name is the unique KB identifier (ASCII letters, digits, '-', '_').
	Name string
	// Path is the resolved, symlink-evaluated absolute directory path.
	Path string
	// Summary is a concise human-readable description exposed by list_kbs.
	Summary string
}

// KBsConfig holds the validated manifest loaded from kbs.yaml.
type KBsConfig struct {
	KBs []KBEntry
}

// LoadServer loads and validates server.yaml from path.
//
// Behavior:
//   - Applies defaults for Listen, Embedding.BatchSize/Timeout, and
//     Rerank.ScoreMode/LowConfidenceThreshold/Timeout.
//   - Resolves relative IndexDir, KBsFile, and PathMappings[].ContainerPrefix
//     relative to filepath.Dir(path).
//   - Rejects unknown YAML fields fail-fast.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig if the file cannot be read,
//     fails YAML parsing, violates field constraints (including NaN/Inf floats
//     or non-absolute HostPrefix), or if enabled inference endpoints lack
//     BaseURL/Model.
func LoadServer(path string) (ServerConfig, error) {
	panic("not implemented: config.LoadServer")
}

// LoadKBs loads and validates kbs.yaml from path.
//
// Behavior:
//   - Resolves each entry's relative Path relative to filepath.Dir(path), then
//     verifies it exists as a directory and resolves symlinks via EvalSymlinks.
//   - Rejects unknown YAML fields fail-fast.
//   - Enforces unique KB names (matching [A-Za-z0-9_-]+), unique resolved
//     directory paths, and non-empty summaries.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig on any validation failure.
func LoadKBs(path string) (KBsConfig, error) {
	panic("not implemented: config.LoadKBs")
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
	panic("not implemented: config.MapToHostPath")
}
