// Package infer defines the external embedding and reranking service interfaces,
// their HTTP client constructors, health probes, and canonical vector
// coordinate fingerprinting.
//
// Responsibility boundary:
//   - infer owns transport encoding/decoding, strict response validation,
//     unit-norm vector enforcement, sync batch concurrency throttling, and
//     health probing.
//   - infer does NOT own product retrieval policy (such as confidence
//     calibration flags, sigmoid scoring, or low-confidence thresholds); those
//     belong in internal/retrieval.
package infer

import (
	"context"
	"errors"
	"time"
)

// Sentinel errors returned by Embedder, Reranker, and constructors.
// Callers should inspect them with errors.Is.
var (
	// ErrDisabled is returned when an operation (EmbedQuery, EmbedBatch, Rerank)
	// is invoked on a disabled Embedder or Reranker (Enabled() == false).
	ErrDisabled = errors.New("infer: service is disabled")

	// ErrInvalidConfig is returned by NewHTTPEmbedder or NewHTTPReranker when
	// an enabled service has invalid options (e.g. missing BaseURL or Model,
	// invalid URL scheme, or negative limits).
	ErrInvalidConfig = errors.New("infer: invalid client configuration")

	// ErrInvalidResponse is returned when an external inference server returns
	// malformed JSON, null/missing required fields (checked via strict pointer
	// decoding with no silent zero-fill), inconsistent vector dimensions,
	// missing/duplicate/out-of-range indices, NaN/Inf values, or zero-norm
	// vectors.
	ErrInvalidResponse = errors.New("infer: invalid upstream response")

	// ErrUnavailable is returned when an upstream inference service fails to
	// respond, times out, or returns a non-2xx HTTP status.
	ErrUnavailable = errors.New("infer: upstream service unavailable")
)

// HealthStatus reports the liveness and configuration state of an inference
// service.
type HealthStatus struct {
	// Enabled reports whether this service is enabled in server configuration.
	Enabled bool `json:"enabled"`

	// Healthy reports whether the upstream health probe succeeded. Always false
	// when Enabled is false.
	Healthy bool `json:"healthy"`

	// Model is the configured model identifier (empty when disabled).
	Model string `json:"model,omitempty"`

	// LatencyMs is the probe round-trip duration in milliseconds.
	LatencyMs int64 `json:"latency_ms,omitempty"`

	// Error contains a concise diagnostic message when Enabled is true and
	// Healthy is false.
	Error string `json:"error,omitempty"`
}

// RerankScore is one raw relevance score returned by a Reranker for a candidate
// document. Product-level score normalization (e.g. sigmoid) is performed by
// internal/retrieval, not here.
type RerankScore struct {
	// Index is the 0-based index into the input documents slice.
	Index int

	// RawScore is the finite raw score returned by the reranker model.
	RawScore float64
}

// EmbedderOptions configures an HTTP-backed Embedder.
type EmbedderOptions struct {
	Enabled            bool
	BaseURL            string
	Model              string
	APIKey             string
	Timeout            time.Duration
	MaxBatchSize       int
	MaxSyncConcurrency int
}

// RerankerOptions configures an HTTP-backed Reranker.
type RerankerOptions struct {
	Enabled bool
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
}

// Embedder computes dense text embeddings for queries and document chunks.
//
// Implementations must be safe for concurrent use by multiple goroutines.
// When Enabled() is true, implementations must fail fast on upstream errors or
// invalid responses rather than silently returning zero vectors.
type Embedder interface {
	// Enabled reports whether semantic embedding is active.
	Enabled() bool

	// Fingerprint returns the length-prefixed canonical vector coordinate
	// fingerprint identifying the embedding space (e.g. provider/baseURL/model).
	// Returns "" when Enabled() is false.
	// Stored in SQLite to detect embedding-space changes requiring full re-embed.
	Fingerprint() string

	// EmbedQuery embeds a single search query text and returns a freshly
	// allocated, independently owned, finite, non-zero, L2-normalized unit
	// vector.
	//
	// Behavior:
	//   - Requires ctx != nil.
	//   - Runs outside the sync batch concurrency semaphore so live search
	//     queries are never starved by background sync batches.
	//   - Respects ctx cancellation and configured Timeout.
	//
	// Failure:
	//   - Returns ErrDisabled if Enabled() is false.
	//   - Preserves caller context.Canceled / context.DeadlineExceeded when
	//     ctx.Err() != nil (never masked as ErrUnavailable).
	//   - Returns ErrInvalidResponse if the upstream payload has null/missing
	//     fields, non-finite values (NaN/Inf), empty vector, or zero norm.
	//   - Returns ErrUnavailable on transport errors, internal client timeout
	//     (when ctx.Err() == nil), or non-2xx HTTP status.
	EmbedQuery(ctx context.Context, text string) ([]float32, error)

	// EmbedBatch embeds a slice of document/chunk texts and returns one finite,
	// non-zero, L2-normalized unit vector per input text in matching order, all
	// sharing the exact same dimension.
	//
	// Behavior:
	//   - Requires ctx != nil.
	//   - Borrows texts read-only; returns freshly allocated independent vector
	//     slices owned by the caller.
	//   - Returns nil, nil for an empty texts slice when Enabled() is true.
	//   - Splits large inputs according to MaxBatchSize and acquires the sync
	//     concurrency semaphore (bounded by MaxSyncConcurrency) per HTTP batch
	//     so batch sync cannot starve live EmbedQuery calls.
	//   - Respects ctx cancellation while waiting on the semaphore or HTTP I/O.
	//
	// Failure:
	//   - All-or-nothing: on any partial batch failure, returns nil, err (never
	//     partial vectors).
	//   - Returns ErrDisabled if Enabled() is false.
	//   - Preserves caller context.Canceled / context.DeadlineExceeded when
	//     ctx.Err() != nil (never masked as ErrUnavailable).
	//   - Returns ErrInvalidResponse on missing/duplicate/out-of-range indices,
	//     null/missing fields, dimension mismatch across items or batches,
	//     NaN/Inf values, or zero-norm vectors.
	//   - Returns ErrUnavailable on transport errors, internal client timeout
	//     (when ctx.Err() == nil), or non-2xx HTTP status.
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)

	// Health probes the upstream embedding service and returns its current
	// HealthStatus. Requires ctx != nil. Never returns an error; probe failures
	// are reported via Healthy=false and Error.
	Health(ctx context.Context) HealthStatus
}

// Reranker scores candidate documents against a search query.
//
// Implementations must be safe for concurrent use by multiple goroutines.
// When Enabled() is true, implementations must fail fast on upstream errors or
// invalid responses rather than silently returning fabricated scores.
type Reranker interface {
	// Enabled reports whether cross-encoder reranking is active.
	Enabled() bool

	// Rerank scores documents against query and returns exactly len(documents)
	// RerankScore entries covering every index 0..len(documents)-1 exactly once,
	// with finite RawScore values.
	//
	// Behavior:
	//   - Requires ctx != nil.
	//   - Borrows documents read-only; returns a freshly allocated slice owned by
	//     the caller.
	//   - Returns nil, nil for an empty documents slice when Enabled() is true.
	//   - Validates upstream JSON via strict pointer decoding (no silent
	//     zero-fill on null/missing index or score fields).
	//   - Respects ctx cancellation and configured Timeout.
	//
	// Failure:
	//   - Returns ErrDisabled if Enabled() is false.
	//   - Preserves caller context.Canceled / context.DeadlineExceeded when
	//     ctx.Err() != nil (never masked as ErrUnavailable).
	//   - Returns ErrInvalidResponse on null/missing fields, duplicate or
	//     out-of-range indices, incomplete index coverage, or NaN/Inf scores.
	//   - Returns ErrUnavailable on transport errors, internal client timeout
	//     (when ctx.Err() == nil), or non-2xx HTTP status.
	Rerank(ctx context.Context, query string, documents []string) ([]RerankScore, error)

	// Health probes the upstream reranking service and returns its current
	// HealthStatus. Requires ctx != nil. Never returns an error; probe failures
	// are reported via Healthy=false and Error.
	Health(ctx context.Context) HealthStatus
}

// CoordinateFingerprint encodes parts into an unambiguous length-prefixed
// canonical string (e.g. "<len>:<part>|...") so delimiters inside individual
// parts can never produce hash/coordinate collisions.
//
// Pure function; safe for concurrent calls.
func CoordinateFingerprint(parts ...string) string {
	panic("not implemented: CoordinateFingerprint")
}

// NewHTTPEmbedder constructs an Embedder from opts.
//
// Behavior:
//   - When opts.Enabled is false, returns a valid disabled Embedder whose
//     Enabled() is false and Fingerprint() is "".
//   - When opts.Enabled is true, validates BaseURL, Model, Timeout,
//     MaxBatchSize, and MaxSyncConcurrency fail-fast.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig if opts.Enabled is true and any
//     option is invalid.
func NewHTTPEmbedder(opts EmbedderOptions) (Embedder, error) {
	panic("not implemented: NewHTTPEmbedder")
}

// NewHTTPReranker constructs a Reranker from opts.
//
// Behavior:
//   - When opts.Enabled is false, returns a valid disabled Reranker whose
//     Enabled() is false.
//   - When opts.Enabled is true, validates BaseURL, Model, and Timeout
//     fail-fast.
//
// Failure:
//   - Returns an error wrapping ErrInvalidConfig if opts.Enabled is true and any
//     option is invalid.
func NewHTTPReranker(opts RerankerOptions) (Reranker, error) {
	panic("not implemented: NewHTTPReranker")
}
