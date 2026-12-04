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
	// ErrDisabled is returned when Embed or Rerank is invoked while that
	// capability is disabled in configuration.
	ErrDisabled = errors.New("infer: capability disabled")

	// ErrUnavailable is returned when an enabled inference endpoint cannot be
	// reached, returns a non-2xx status, or times out.
	ErrUnavailable = errors.New("infer: service unavailable")

	// ErrInvalidResponse is returned when an inference response fails strict
	// schema or numerical validation (missing/null fields, out-of-range or
	// duplicate index, dimension mismatch, NaN/Inf, or zero L2 norm).
	ErrInvalidResponse = errors.New("infer: invalid response")
)

// Capabilities reports which external inference features are enabled.
type Capabilities struct {
	BM25                   bool    `json:"bm25"`
	Embedding              bool    `json:"embedding"`
	Rerank                 bool    `json:"rerank"`
	EmbedModel             string  `json:"embed_model,omitempty"`
	RerankModel            string  `json:"rerank_model,omitempty"`
	LowConfidenceThreshold float64 `json:"low_confidence_threshold,omitempty"`
}

// EndpointHealth describes the reachability of one configured inference service.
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

// EmbedInput distinguishes query vs document text so the client applies the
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
	//   - Returns ErrUnavailable on network/HTTP/timeout failure.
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
	//   - Returns ErrUnavailable on network/HTTP/timeout failure.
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
	EmbedBatchSize         int
	EmbedTimeout           time.Duration
	RerankEnabled          bool
	RerankBaseURL          string
	RerankModel            string
	RerankAPIKey           string
	RerankScoreMode        string
	LowConfidenceThreshold float64
	RerankTimeout          time.Duration
}

// NewHTTPClient constructs a concurrency-safe HTTP Client from Options.
//
// Behavior:
//   - Does not require external services to be reachable at construction time.
//   - Validates configuration invariants (e.g., enabled endpoints must specify
//     BaseURL and Model; LowConfidenceThreshold in (0, 1]; ScoreMode valid).
func NewHTTPClient(opts Options) (Client, error) {
	panic("not implemented: infer.NewHTTPClient")
}
