// Package infer wraps the shared external OpenAI-compatible embedding
// (/v1/embeddings) and rerank (/v1/rerank) HTTP services.
//
// Design invariants:
//   - Explicit-switch fail-fast: calling Embed or Rerank when disabled returns
//     ErrDisabled; when enabled, any transport error, timeout, malformed JSON,
//     null/missing field, index mismatch, dimension drift, NaN/Inf, or zero-norm
//     vector returns a clear error without silent zero-fill or fallback.
//   - Concurrency-safe: a single Client instance is shared across all KBs in
//     the harbor.
package infer

import (
	"context"
	"errors"
	"time"
)

// Sentinel errors returned by Client implementations.
var (
	// ErrInvalidOptions is returned by NewHTTPClient when Options fail validation.
	ErrInvalidOptions = errors.New("infer: invalid options")

	// ErrDisabled is returned when Embed or Rerank is invoked while that
	// capability is disabled in configuration.
	ErrDisabled = errors.New("infer: capability disabled")

	// ErrUnavailable is returned when an enabled inference endpoint cannot be
	// reached, returns a non-2xx status, or hits its endpoint timeout while
	// the caller's context is still active (ctx.Err() == nil).
	ErrUnavailable = errors.New("infer: service unavailable")

	// ErrInvalidResponse is returned when an inference response fails strict
	// schema or numerical validation (missing/null fields, out-of-range or
	// duplicate index, dimension mismatch, NaN/Inf, or zero L2 norm).
	ErrInvalidResponse = errors.New("infer: invalid response")
)

// Capabilities reports which external inference features are enabled.
type Capabilities struct {
	// BM25 is always true.
	BM25                   bool    `json:"bm25"`
	Embedding              bool    `json:"embedding"`
	Rerank                 bool    `json:"rerank"`
	// RerankCalibrated is true iff Rerank is enabled and ScoreMode == "sigmoid".
	// Retrieval uses this flag (never raw score presence) to decide whether
	// LowConfidenceThreshold applies.
	RerankCalibrated       bool    `json:"rerank_calibrated"`
	EmbedModel             string  `json:"embed_model,omitempty"`
	RerankModel            string  `json:"rerank_model,omitempty"`
	LowConfidenceThreshold float64 `json:"low_confidence_threshold,omitempty"`
}

// EndpointHealth describes the reachability of one configured inference service.
// When Enabled is false, Healthy is false and Error is empty.
type EndpointHealth struct {
	Enabled   bool   `json:"enabled"`
	Healthy   bool   `json:"healthy"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

// HealthReport summarizes the live reachability of enabled inference endpoints.
type HealthReport struct {
	Embedding EndpointHealth `json:"embedding"`
	Rerank    EndpointHealth `json:"rerank"`
}

// EmbedKind distinguishes query vs document text so the client applies the
// configured QueryPrefix or DocumentPrefix consistently.
type EmbedKind int

const (
	EmbedDocument EmbedKind = iota
	EmbedQuery
)

// Client is the interface consumed by harbor and kb for external inference.
// Implementations must be safe for concurrent use by multiple goroutines.
type Client interface {
	// Capabilities returns the static inference capability summary.
	Capabilities() Capabilities

	// VectorFingerprint returns a deterministic, length-prefixed encoding of
	// the active embedding coordinate space (model, prefixes, normalization).
	// Returns "" when embedding is disabled.
	VectorFingerprint() string

	// Embed computes L2-normalized float32 embeddings for texts in input order.
	//
	// Behavior:
	//   - Applies QueryPrefix (EmbedQuery) or DocumentPrefix (EmbedDocument).
	//   - Batches requests internally according to configured BatchSize.
	//   - Returns an empty slice (nil error) for empty texts when enabled.
	//
	// Failure:
	//   - Returns ErrDisabled if embedding is disabled.
	//   - If ctx is cancelled or expires, returns an error matching ctx.Err()
	//     via errors.Is (never misclassified as ErrUnavailable).
	//   - If the endpoint fails or hits the client's per-request timeout while
	//     ctx.Err() == nil, returns an error wrapping ErrUnavailable.
	//   - Returns ErrInvalidResponse on malformed payload, dimension drift
	//     across batches, NaN/Inf (including float64->float32 overflow), or
	//     zero-norm vector.
	Embed(ctx context.Context, kind EmbedKind, texts []string) ([][]float32, error)

	// Rerank scores each document against query, returning scores in input order.
	//
	// Behavior:
	//   - Applies numerically stable sigmoid when ScoreMode == "sigmoid", or
	//     validates finite scores in "raw" mode.
	//   - Returns an empty slice (nil error) for empty docs when enabled.
	//
	// Failure:
	//   - Returns ErrDisabled if rerank is disabled.
	//   - Preserves errors.Is(err, ctx.Err()) on caller cancellation/deadline;
	//     returns ErrUnavailable on endpoint failure/timeout when ctx.Err()==nil.
	//   - Returns ErrInvalidResponse on missing/null/duplicate/out-of-range
	//     indices or non-finite scores.
	Rerank(ctx context.Context, query string, docs []string) ([]float64, error)

	// Health probes enabled endpoints in parallel (default 500ms budget per
	// endpoint): GET /health, falling back to GET /v1/models on 404/405.
	Health(ctx context.Context) HealthReport
}

// Options configures the HTTP Client constructed by NewHTTPClient.
type Options struct {
	EmbedEnabled           bool
	EmbedBaseURL           string
	EmbedModel             string
	EmbedAPIKey            string
	EmbedQueryPrefix       string
	EmbedDocumentPrefix    string
	EmbedBatchSize         int           // 0 -> default 32; <0 -> ErrInvalidOptions
	EmbedTimeout           time.Duration // 0 -> default 30s; <0 -> ErrInvalidOptions
	RerankEnabled          bool
	RerankBaseURL          string
	RerankModel            string
	RerankAPIKey           string
	RerankScoreMode        string        // "" -> "sigmoid"; must be "sigmoid" or "raw" when enabled
	LowConfidenceThreshold float64       // 0 -> default 0.25; must be finite in (0, 1] when enabled
	RerankTimeout          time.Duration // 0 -> default 30s; <0 -> ErrInvalidOptions
}

// NewHTTPClient constructs a concurrency-safe HTTP Client from Options.
//
// Behavior:
//   - Does not require external services to be reachable at construction time.
//   - Applies defaults for zero BatchSize, Timeout, ScoreMode, and
//     LowConfidenceThreshold; ignores disabled endpoint sub-fields.
//
// Failure:
//   - Returns an error wrapping ErrInvalidOptions when enabled endpoint
//     invariants are violated.
func NewHTTPClient(opts Options) (Client, error) {
	panic("not implemented: infer.NewHTTPClient")
}
