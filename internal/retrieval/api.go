// Package retrieval owns the immutable, compact, in-memory search snapshot
// (SearchData) and executes hybrid BM25 + dense vector + cross-encoder rerank
// search with product-level document aggregation and confidence calibration.
//
// SearchData is completely decoupled from SQLite and disk I/O: callers build it
// from pure BuildInput slices and share the resulting *SearchData lock-free
// across unlimited concurrent Search calls.
package retrieval

import (
	"context"
	"errors"

	"github.com/hx652/vela/internal/infer"
)

// Product retrieval policy constants.
const (
	// DefaultSearchLimit is the default maximum number of document hits returned
	// when SearchRequest.Limit is nil.
	DefaultSearchLimit = 10

	// MaxSearchLimit is the upper bound applied to SearchRequest.Limit.
	MaxSearchLimit = 50

	// LowConfidenceThreshold is the calibrated score threshold below which
	// SearchResult.LowConfidence is set to true (when reranker is enabled).
	LowConfidenceThreshold = 0.35

	// LowConfidenceMaxHits is the maximum number of top hits still returned
	// when SearchResult.LowConfidence is true (2–3 hits are retained so callers
	// still receive probe clues rather than an empty list).
	LowConfidenceMaxHits = 3
)

// Sentinel errors returned by BuildSearchData and Search.
// Callers should inspect them with errors.Is.
var (
	// ErrInvalidInput is returned by BuildSearchData when BuildInput contains
	// inconsistent metadata (e.g. duplicate DocID, chunk referencing an unknown
	// DocID, vector dimension mismatch, or non-finite vector values).
	ErrInvalidInput = errors.New("retrieval: invalid build input")

	// ErrInvalidRequest is returned by Search when SearchRequest is invalid
	// (e.g. empty Question, or non-nil Limit <= 0).
	ErrInvalidRequest = errors.New("retrieval: invalid search request")
)

// DocInput provides document-level metadata for BuildSearchData.
// First body chunk metadata is derived directly from BuildInput.Chunks.
type DocInput struct {
	// DocID is the unique numeric identifier linking Chunks to this document.
	DocID int64

	// Path is the normalized KB-relative slash-separated document path.
	Path string

	// Title is the document title.
	Title string
}

// ChunkInput provides one body chunk or summary pseudo-chunk for
// BuildSearchData.
type ChunkInput struct {
	// DocID identifies the owning document in BuildInput.Docs.
	DocID int64

	// IsSummary distinguishes a document-level summary pseudo-chunk (true) from
	// a body chunk (false). Summary pseudo-chunks carry no line range and are
	// stored in separated metadata so they never leak into body anchors or
	// consume per-document body rerank quotas.
	IsSummary bool

	// Ordinal is the 0-based sequential index among body chunks of the owning
	// document (ignored when IsSummary is true).
	Ordinal int

	// HeadingPath is the heading breadcrumb for a body chunk (empty for summary
	// pseudo-chunks).
	HeadingPath string

	// StartLine is the 1-based inclusive start line (0 for summary pseudo-chunks).
	StartLine int

	// EndLine is the 1-based inclusive end line (0 for summary pseudo-chunks).
	EndLine int

	// Text is the chunk text indexed into the compact text arena and BM25
	// inverted index.
	Text string

	// Vector is the optional L2-normalized embedding vector of length
	// BuildInput.VectorDim. Must be empty when VectorDim == 0.
	Vector []float32
}

// BuildInput holds all document and chunk records needed to build an immutable
// SearchData snapshot.
type BuildInput struct {
	// VectorDim is the shared embedding dimension for all chunks, or 0 when
	// dense vectors are unavailable.
	VectorDim int

	// Docs is the list of indexed content documents.
	Docs []DocInput

	// Chunks is the list of body chunks and optional summary pseudo-chunks.
	Chunks []ChunkInput
}

// SearchData is an immutable, compact, self-contained in-memory search index
// storing flat []float32 vectors, a flat CSR BM25 inverted index (using CJK
// bigram + ASCII tokenization), a flat []byte chunk text arena, and separated
// summary vs body chunk metadata.
//
// SearchData holds no OS resources or goroutines (no Close required) and is
// safe for lock-free concurrent reads by unlimited goroutines.
type SearchData struct {
	// Immutable flat storage with pointer-free hot arrays for GC efficiency
	// and cache locality. Body chunks occupy chunkIDs [0, numBody) and summary
	// pseudo-chunks occupy [numBody, numChunks).
	vectorDim int
	numBody   int
	numChunks int

	docs     []docMeta
	bodyMeta []bodyChunkMeta

	// chunkDoc maps every chunkID in [0, numChunks) to its dense doc index.
	chunkDoc []uint32

	// metaArena stores copied Path, Title, and HeadingPath strings.
	metaArena string

	// textArena stores contiguous copied chunk texts indexed by textSpans.
	textArena []byte
	textSpans []textSpan

	// vectors stores flat L2-normalized embeddings of length numChunks*vectorDim.
	vectors []float32

	// Flat CSR BM25 inverted index.
	termArena string
	vocab     map[string]uint32
	termSpans []termSpan
	postings  []posting
	chunkLen  []uint32
	avgDL     float64
}

// BuildSearchData constructs an immutable *SearchData snapshot from input.
//
// Behavior:
//   - Borrows input.Docs, input.Chunks, and each ChunkInput.Vector read-only;
//     callers may mutate or reuse input slices immediately after return.
//   - Tokenizes chunk text using CJK bigrams + lowercased ASCII tokens into a
//     flat CSR BM25 inverted index.
//   - Packs chunk texts into a contiguous []byte arena and vectors into a flat
//     []float32 matrix.
//   - Keeps summary pseudo-chunk metadata separated from body chunk metadata
//     and derives each document's first body chunk directly from input.Chunks.
//   - Accepts empty Docs/Chunks and returns a valid empty *SearchData.
//
// Failure:
//   - Returns an error wrapping ErrInvalidInput if:
//     * VectorDim < 0;
//     * any DocID is duplicated or any chunk references an unknown DocID;
//     * a summary chunk (IsSummary == true) has StartLine != 0 or EndLine != 0,
//       or a document has more than one summary chunk;
//     * a body chunk (IsSummary == false) has StartLine < 1, EndLine < StartLine,
//       Ordinal < 0, or a duplicate Ordinal within the same DocID;
//     * VectorDim > 0 and len(chunk.Vector) != VectorDim, or VectorDim == 0 and
//       len(chunk.Vector) != 0, or any vector element is NaN/Inf.
func BuildSearchData(input BuildInput) (*SearchData, error) {
	return buildSearchData(input)
}

// DocCount returns the number of documents indexed in d. Safe for concurrent
// calls. Returns 0 if d is nil.
func (d *SearchData) DocCount() int {
	if d == nil {
		return 0
	}
	return len(d.docs)
}

// ChunkCount returns the total number of chunks (body + summary) indexed in d.
// Safe for concurrent calls. Returns 0 if d is nil.
func (d *SearchData) ChunkCount() int {
	if d == nil {
		return 0
	}
	return d.numChunks
}

// VectorDim returns the dense vector dimension stored in d (0 if none).
// Safe for concurrent calls. Returns 0 if d is nil.
func (d *SearchData) VectorDim() int {
	if d == nil {
		return 0
	}
	return d.vectorDim
}

// SearchRequest specifies a document-level search query.
type SearchRequest struct {
	// Question is the required natural-language search question (must be
	// non-empty after whitespace trimming).
	Question string `json:"question"`

	// Keywords is an optional list of additional keyword terms boosted in BM25
	// lexical matching.
	Keywords []string `json:"keywords,omitempty"`

	// Limit is an optional maximum number of document hits to return.
	// Nil defaults to DefaultSearchLimit; values > MaxSearchLimit are clamped to
	// MaxSearchLimit; non-nil values <= 0 return ErrInvalidRequest.
	Limit *int `json:"limit,omitempty"`
}

// Location identifies a body chunk anchor within a document.
type Location struct {
	// HeadingPath is the heading breadcrumb at this location, if any.
	HeadingPath string `json:"heading_path,omitempty"`

	// StartLine is the 1-based inclusive start line of the selected body chunk.
	StartLine int `json:"start_line"`

	// EndLine is the 1-based inclusive end line of the selected body chunk.
	EndLine int `json:"end_line"`
}

// SearchHit represents one ranked candidate document and its anchor pointers.
type SearchHit struct {
	// Path is the KB-relative slash-separated document path.
	Path string `json:"path"`

	// Title is the document title.
	Title string `json:"title"`

	// Score is the final ranking score. When ConfidenceCalibrated is true, Score
	// is the numerically stable sigmoid of the winning reranker logit in (0, 1).
	Score float64 `json:"score"`

	// Anchor is the primary body chunk location to read via get. Anchor and
	// Snippet always come from the same selected body chunk (never from a
	// summary pseudo-chunk). If a document's summary pseudo-chunk wins scoring,
	// Anchor/Snippet fall back to the document's best-scoring body candidate or
	// its first body chunk (lowest Ordinal). Documents with zero body chunks
	// are excluded from returned hits.
	Anchor Location `json:"anchor"`

	// OtherLocations lists additional relevant body chunk locations in the same
	// document preserved from the full fused RRF candidate pool. Never includes
	// summary pseudo-chunks and never duplicates Anchor.
	OtherLocations []Location `json:"other_locations,omitempty"`

	// Snippet is a concise text probe clue extracted from the exact same body
	// chunk selected for Anchor (never from a summary pseudo-chunk).
	Snippet string `json:"snippet"`
}

// SearchResult is the document-level output of Search.
type SearchResult struct {
	// Hits is the ranked list of candidate documents (always non-nil; empty
	// slice [] if no matches).
	Hits []SearchHit `json:"hits"`

	// Mode describes the active retrieval pipeline (e.g. "hybrid+rerank",
	// "hybrid", "bm25+rerank", "bm25").
	Mode string `json:"mode"`

	// ConfidenceCalibrated is true ONLY when reranker != nil &&
	// reranker.Enabled() AND reranking actually ran on at least one candidate.
	// When no candidates are found, ConfidenceCalibrated is false and
	// LowConfidence is false.
	ConfidenceCalibrated bool `json:"confidence_calibrated"`

	// LowConfidence is true when ConfidenceCalibrated is true and the top hit's
	// calibrated score falls below LowConfidenceThreshold. Even when
	// LowConfidence is true, Search still returns up to
	// min(effectiveLimit, LowConfidenceMaxHits, availableHits) top hits as probe
	// clues rather than an empty list.
	LowConfidence bool `json:"low_confidence"`
}

// Search executes hybrid retrieval over an immutable *SearchData snapshot.
//
// Behavior:
//   - Requires ctx != nil.
//   - Validates req (non-empty Question; Limit == nil || *Limit >= 1).
//   - When data is nil or has zero chunks, returns an empty SearchResult
//     (Hits: [], ConfidenceCalibrated: false, LowConfidence: false) without
//     calling embedder or reranker.
//   - Runs BM25 (over Question + Keywords) and embedder.EmbedQuery(ctx,
//     req.Question) in parallel when embedder != nil && embedder.Enabled() and
//     data.VectorDim() > 0.
//   - Scores dense candidates via exact dot product over the flat []float32
//     vector matrix.
//   - Combines lexical and vector rankings via monotonic Reciprocal Rank Fusion
//     (RRF), preserving the full fused candidate pool so OtherLocations can be
//     populated across sibling body chunks of each returned document.
//   - When reranker != nil && reranker.Enabled() and >= 1 candidate exists,
//     selects rerank candidates with a per-document body chunk quota where a
//     document's summary pseudo-chunk never consumes its body chunk quota,
//     scores them via reranker.Rerank, and converts raw logits with a
//     numerically stable sigmoid.
//   - Aggregates chunk scores to document-level SearchHits where display
//     evidence (Anchor, Snippet, OtherLocations) is strictly body-only: Anchor
//     and Snippet always come from the same selected body chunk (best body
//     candidate or first body chunk if summary won), OtherLocations never
//     includes summary or duplicates Anchor, and documents with zero body chunks
//     are excluded from returned hits.
//   - Sets ConfidenceCalibrated = true ONLY when reranker is enabled and ran on
//     >= 1 candidate; when LowConfidence is true, caps results to
//     min(effectiveLimit, LowConfidenceMaxHits, availableHits).
//   - Safe for concurrent calls sharing the same *SearchData.
//
// Failure:
//   - Returns an error wrapping ErrInvalidRequest on invalid req.
//   - Strict fail-fast: if an enabled embedder or reranker returns an error (or
//     ctx is cancelled/expires), preserves and returns that error rather than
//     silently degrading.
func Search(ctx context.Context, data *SearchData, req SearchRequest, embedder infer.Embedder, reranker infer.Reranker) (SearchResult, error) {
	return search(ctx, data, req, embedder, reranker)
}
