// Package config loads, validates, and normalizes vela's static server
// configuration (server.yaml) and hot-reloadable knowledge base roster
// configuration (kbs.yaml), and provides host path prefix mapping.
//
// This package holds only pure data types, pure validation/loading functions,
// and the immutable HostPathMapper value type. It owns no background goroutines
// or OS handles.
package config

import (
	"errors"
	"time"
)

// DefaultListenAddr is the default HTTP listen address when ServerConfig.Listen
// is omitted.
const DefaultListenAddr = ":8180"

// DefaultInferTimeout is the default HTTP timeout for external embedder and
// reranker requests when omitted.
const DefaultInferTimeout = 30 * time.Second

// DefaultEmbedBatchSize is the default batch size for document embedding calls
// when EmbedderConfig.MaxBatchSize is omitted.
const DefaultEmbedBatchSize = 32

// DefaultMaxSyncConcurrency is the default maximum number of concurrent
// embedding batch requests issued by background sync operations so batch sync
// does not starve live search queries.
const DefaultMaxSyncConcurrency = 2

// ErrInvalidConfig is returned (wrapped) by LoadServerConfig,
// ValidateServerConfig, LoadKBsConfig, ValidateKBsConfig, and
// NewHostPathMapper when configuration syntax or semantics are invalid.
// Callers should check with errors.Is(err, config.ErrInvalidConfig).
var ErrInvalidConfig = errors.New("config: invalid configuration")

// ServerConfig holds the static server-wide settings loaded from server.yaml.
// Changes to ServerConfig require a process restart.
type ServerConfig struct {
	// Listen is the TCP address the HTTP/MCP server binds to (e.g. ":8180").
	// Empty defaults to DefaultListenAddr. Invalid host:port values fail
	// validation.
	Listen string `yaml:"listen" json:"listen"`

	// IndexDir is the directory where per-KB SQLite index files (<kb>.db) are
	// stored. Must be non-empty. Relative paths are resolved against the
	// directory containing server.yaml.
	IndexDir string `yaml:"index_dir" json:"index_dir"`

	// Inference configures the shared external embedding and reranking services.
	Inference InferenceConfig `yaml:"inference" json:"inference"`

	// HostPathMap defines optional container-to-host path prefix mappings used
	// to present host-accessible paths alongside KB-relative paths.
	HostPathMap []PathMapping `yaml:"host_path_map" json:"host_path_map,omitempty"`
}

// InferenceConfig groups external embedding and reranking service settings.
// Each service has an explicit Enabled switch; when Enabled is false, the
// service is treated as disabled even if BaseURL or Model is populated.
type InferenceConfig struct {
	Embedder EmbedderConfig `yaml:"embedder" json:"embedder"`
	Reranker RerankerConfig `yaml:"reranker" json:"reranker"`
}

// EmbedderConfig configures the external text embedding service.
type EmbedderConfig struct {
	// Enabled explicitly turns semantic embedding on or off.
	Enabled bool `yaml:"enabled" json:"enabled"`

	// BaseURL is the base HTTP URL of the embedding endpoint. Required when
	// Enabled is true.
	BaseURL string `yaml:"base_url" json:"base_url,omitempty"`

	// Model is the embedding model identifier. Required when Enabled is true.
	Model string `yaml:"model" json:"model,omitempty"`

	// QueryPrefix is an optional instruction prefix prepended only to search
	// query texts in EmbedQuery (never to document chunks in EmbedBatch).
	QueryPrefix string `yaml:"query_prefix" json:"query_prefix,omitempty"`

	// APIKey is an optional bearer token sent in the Authorization header.
	APIKey string `yaml:"api_key" json:"-"`

	// Timeout is the per-request HTTP timeout. Zero defaults to
	// DefaultInferTimeout; negative values fail validation.
	Timeout time.Duration `yaml:"timeout" json:"timeout,omitempty"`

	// MaxBatchSize caps the number of texts per batch embedding HTTP call.
	// Zero defaults to DefaultEmbedBatchSize; negative values fail validation.
	MaxBatchSize int `yaml:"max_batch_size" json:"max_batch_size,omitempty"`

	// MaxSyncConcurrency caps concurrent batch embedding requests issued during
	// sync so background indexing does not starve live search queries.
	// Zero defaults to DefaultMaxSyncConcurrency; negative values fail validation.
	MaxSyncConcurrency int `yaml:"max_sync_concurrency" json:"max_sync_concurrency,omitempty"`
}

// RerankerConfig configures the external cross-encoder reranking service.
type RerankerConfig struct {
	// Enabled explicitly turns reranking on or off.
	Enabled bool `yaml:"enabled" json:"enabled"`

	// BaseURL is the base HTTP URL of the reranking endpoint. Required when
	// Enabled is true.
	BaseURL string `yaml:"base_url" json:"base_url,omitempty"`

	// Model is the reranker model identifier. Required when Enabled is true.
	Model string `yaml:"model" json:"model,omitempty"`

	// APIKey is an optional bearer token sent in the Authorization header.
	APIKey string `yaml:"api_key" json:"-"`

	// Timeout is the per-request HTTP timeout. Zero defaults to
	// DefaultInferTimeout; negative values fail validation.
	Timeout time.Duration `yaml:"timeout" json:"timeout,omitempty"`
}

// PathMapping maps a path prefix inside the vela runtime (e.g. a container
// mount point) to its corresponding prefix on the host filesystem.
type PathMapping struct {
	// ContainerPrefix is the absolute path prefix seen by vela (e.g. "/data/kbs").
	ContainerPrefix string `yaml:"container_prefix" json:"container_prefix"`

	// HostPrefix is the corresponding path prefix on the host machine
	// (e.g. "/home/user/data/kbs").
	HostPrefix string `yaml:"host_prefix" json:"host_prefix"`
}

// KBsConfig holds the hot-reloadable knowledge base roster loaded from kbs.yaml.
type KBsConfig struct {
	// KBs is the ordered list of configured knowledge bases. May be empty.
	KBs []KBConfig `yaml:"kbs" json:"kbs"`
}

// KBConfig declares a single knowledge base entry in kbs.yaml.
type KBConfig struct {
	// Name is the unique identifier for this knowledge base. Must be non-empty,
	// contain only safe identifier characters ([a-zA-Z0-9._-], starting with an
	// alphanumeric character), and must not contain path separators or "..".
	Name string `yaml:"name" json:"name"`

	// Path is the root directory of the knowledge base on disk. Relative paths
	// are resolved relative to the directory containing kbs.yaml, then
	// canonicalized with filepath.EvalSymlinks and verified to exist as a
	// directory.
	Path string `yaml:"path" json:"path"`

	// Summary is a concise human- and agent-readable description returned by
	// list_kbs.
	Summary string `yaml:"summary" json:"summary"`

	// MetaFiles is an ordered list of KB-relative slash-separated .md file
	// paths declaring metadata and convention documents (e.g. rules, structure
	// guides). Duplicates, empty entries, non-.md entries (case-insensitive),
	// leading "/", and ".." traversal segments are rejected. MetaFiles governs
	// live access immediately (served exclusively via get_meta and rejected by
	// get) and takes effect on synced content snapshots (list, search) after
	// the next successful Sync.
	MetaFiles []string `yaml:"meta_files" json:"meta_files"`
}

// HostPathMapper translates runtime filesystem paths to host paths using
// longest-prefix, path-boundary-aware matching.
//
// HostPathMapper is immutable after construction and safe for concurrent use by
// multiple goroutines. A zero-value HostPathMapper is valid and acts as an
// identity mapping.
type HostPathMapper struct {
	mappings []PathMapping
}

// LoadServerConfig reads, parses, normalizes, and validates server.yaml at path.
//
// Behavior:
//   - Parses YAML strictly (unknown fields and multiple/trailing YAML documents
//     are rejected).
//   - Delegates normalization and validation to ValidateServerConfig with
//     baseDir = filepath.Dir(path).
//
// Failure:
//   - Returns an OS read error if the file cannot be read.
//   - Returns an error wrapping ErrInvalidConfig on syntax or validation errors.
func LoadServerConfig(path string) (ServerConfig, error) {
	return loadServerConfig(path)
}

// ValidateServerConfig applies defaults, resolves relative paths (when baseDir
// is non-empty), validates all fields of cfg, and returns a defensive copy.
//
// Behavior:
//   - Applies DefaultListenAddr, DefaultInferTimeout, DefaultEmbedBatchSize,
//     and DefaultMaxSyncConcurrency when the corresponding fields are zero.
//   - Requires IndexDir to be non-empty.
//   - When Embedder.Enabled or Reranker.Enabled is true, requires valid non-empty
//     BaseURL (http/https scheme) and Model.
//   - Rejects negative durations, negative batch/concurrency limits, and invalid
//     HostPathMap entries.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig on any validation failure.
func ValidateServerConfig(cfg ServerConfig, baseDir string) (ServerConfig, error) {
	return validateServerConfig(cfg, baseDir)
}

// LoadKBsConfig reads, parses, normalizes, and validates kbs.yaml at path.
//
// Behavior:
//   - Parses YAML strictly (unknown fields and multiple/trailing YAML documents
//     are rejected).
//   - Delegates normalization and validation to ValidateKBsConfig with
//     baseDir = filepath.Dir(path).
//
// Failure:
//   - Returns an OS read error if the file cannot be read.
//   - Returns an error wrapping ErrInvalidConfig on syntax or validation errors.
func LoadKBsConfig(path string) (KBsConfig, error) {
	return loadKBsConfig(path)
}

// ValidateKBsConfig normalizes and validates cfg, resolving relative KB paths
// against baseDir (when non-empty), and returns a defensive copy.
//
// Behavior:
//   - Validates unique, safe KB names.
//   - Resolves each KB Path with filepath.Abs and filepath.EvalSymlinks and
//     verifies it exists and is a directory.
//   - Normalizes each MetaFiles entry to clean slash-separated relative paths
//     while preserving declared order; rejects duplicates, empty entries,
//     non-.md entries (case-insensitive), absolute paths, and ".." traversal.
//   - Preserves an empty non-nil MetaFiles slice when none are declared.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig on any validation failure.
func ValidateKBsConfig(cfg KBsConfig, baseDir string) (KBsConfig, error) {
	return validateKBsConfig(cfg, baseDir)
}

// NewHostPathMapper validates mappings and builds an immutable HostPathMapper
// sorted for longest-prefix matching.
//
// Behavior:
//   - Borrows mappings read-only and copies normalized entries internally;
//     callers may mutate or reuse the input slice immediately after return.
//   - Cleans ContainerPrefix and HostPrefix and strips trailing slashes (except
//     root "/").
//   - Rejects empty prefixes, non-absolute ContainerPrefix entries, or
//     duplicate ContainerPrefix entries.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig if any mapping is invalid.
func NewHostPathMapper(mappings []PathMapping) (HostPathMapper, error) {
	return newHostPathMapper(mappings)
}

// Map translates path using the longest matching ContainerPrefix at a path
// segment boundary (so "/data/kb" does not match "/data/kb2").
//
// Behavior:
//   - Returns the mapped host path if a prefix matches.
//   - Returns path unchanged if no mapping matches or if m is the zero value.
//   - Safe for concurrent calls.
func (m HostPathMapper) Map(path string) string {
	return m.mapPath(path)
}
