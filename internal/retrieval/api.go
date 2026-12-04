// Package retrieval implements pure, in-memory indexing and hybrid retrieval
// over an immutable Snapshot.
//
// It performs no filesystem or database I/O. It is the single source of truth
// for:
//   - Dictionary-free tokenization (overlapping CJK bigrams + single CJK chars +
//     lowercased ASCII tokens), shared by index construction and query scoring;
//   - Smoothed RSJ BM25, cosine vector scan, RRF fusion, per-doc rerank
//     capping, and document-level aggregation (never leaking IsSummary
//     pseudo-chunks as representative body line ranges);
//   - In-memory forward and reverse document link graphs.
package retrieval

import "context"

// Retrieval defaults validated on the golden_v3 benchmark.
const (
	BM25K1 = 1.2
	BM25B  = 0.75
	RRFK   = 60.0

	DefaultSearchLimit   = 5
	MaxSearchLimit       = 50
	RerankMaxPerDoc      = 3
	RerankMaxCandidates  = 36
	MaxOtherLocations    = 3
	LowConfidenceMaxHits = 3
)

// Meta stores KB-level metadata persisted in SQLite and mirrored in Snapshot.
type Meta struct {
	SchemaVersion    int
	RootPath         string
	EmbedFingerprint string
	LastSyncUnixNano int64
}

// Document is the pure-data archive record for an indexed Markdown file.
type Document struct {
	Path            string
	Title           string
	Summary         string
	FrontmatterJSON string
	TotalLines      int
	MtimeUnixNano   int64
	Size            int64
	ContentHash     string
}

// Chunk is an indexed chunk record loaded into Snapshot.
type Chunk struct {
	ID           int64
	DocPath      string
	Ordinal      int
	StartLine    int
	EndLine      int
	HeadingChain string
	IsSummary    bool
	Text         string
	IndexText    string
	// Vector holds the L2-normalized embedding when available (nil otherwise).
	Vector []float32
}

// Link is a directed outlink record between two indexed Markdown documents.
type Link struct {
	FromPath    string
	ToPath      string
	ContextLine string
}

// SnapshotData is the complete set of records loaded from store to build a
// fresh immutable Snapshot.
type SnapshotData struct {
	Meta      Meta
	Documents []Document
	Chunks    []Chunk
	Links     []Link
}

// LinkRef groups link context lines by peer document path for Get responses.
type LinkRef struct {
	Path         string   `json:"path"`
	ContextLines []string `json:"context_lines"`
}

// Snapshot is an immutable, concurrency-safe in-memory index of a single KB.
// Readers acquire an atomic pointer to a Snapshot and run completely lock-free.
type Snapshot struct {
	_ struct{}
}

// RerankFunc scores candidate chunk IndexText strings against a query.
type RerankFunc func(ctx context.Context, query string, docs []string) ([]float64, error)

// SearchParams configures one Search execution against a Snapshot.
type SearchParams struct {
	// Question is the natural-language query used for BM25 and (when enabled)
	// passed verbatim to Rerank.
	Question string
	// Keywords are optional plain BM25 terms combined with Question tokens
	// (deduplicated) for BM25 scoring only; Keywords are not sent to Rerank.
	Keywords []string
	// Limit is the maximum number of document Hits to return.
	// <= 0 uses DefaultSearchLimit; values > MaxSearchLimit are clamped.
	Limit int
	// QueryVector is optional; when non-empty, vector recall is enabled.
	// Chunks with nil vectors or mismatched dimensions are skipped during scan.
	QueryVector []float32
	// Rerank is optional; when non-nil and recall produces at least 1 candidate,
	// rerank refinement is executed.
	Rerank RerankFunc
	// RerankCalibrated indicates whether scores returned by Rerank are
	// calibrated probabilities in [0, 1] (i.e. ScoreMode == "sigmoid").
	// LowConfidence is computed ONLY when Rerank != nil && RerankCalibrated.
	RerankCalibrated       bool
	LowConfidenceThreshold float64
}

// OtherLocation is a compact pointer to an additional matching section within
// an already-matched document.
type OtherLocation struct {
	HeadingChain string `json:"heading_chain,omitempty"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
}

// Hit is a single document-level search probe returned to callers.
type Hit struct {
	Path         string `json:"path"`
	Title        string `json:"title"`
	Summary      string `json:"summary,omitempty"`
	TotalLines   int    `json:"total_lines"`
	HeadingChain string `json:"heading_chain,omitempty"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
	// Snippet is the verbatim Chunk.Text of the chosen representative body chunk
	// (never an IsSummary pseudo-chunk).
	Snippet string `json:"snippet"`
	// OtherLocations lists up to MaxOtherLocations additional matching body
	// sections from the fused pool, ordered by descending fused score (tie-break
	// by StartLine ascending).
	OtherLocations []OtherLocation `json:"other_locations,omitempty"`
	// Score is the document's final ranking score (rerank score when Rerank ran;
	// RRF score when both BM25 and Vector ran; BM25 or cosine score for single-leg).
	Score float64 `json:"score"`
	// MatchedBy lists recall/refinement stages that contributed to this document,
	// in canonical subset order of ["bm25", "vector", "rerank"].
	MatchedBy []string `json:"matched_by"`
}

// SearchOutput is the ranked document-level result of Search.
type SearchOutput struct {
	// Hits is always non-nil (empty slice when no matches).
	Hits []Hit
	// ConfidenceCalibrated is true iff params.Rerank != nil && params.RerankCalibrated.
	ConfidenceCalibrated bool
	// LowConfidence is true iff ConfidenceCalibrated && (len(Hits) == 0 ||
	// Hits[0].Score < params.LowConfidenceThreshold). When true, Hits is capped
	// at LowConfidenceMaxHits closest hits.
	LowConfidence bool
}

// Tokenize splits text into search terms using dictionary-free rules:
// lowercased ASCII alphanumeric words plus overlapping CJK bigrams and single
// CJK characters. Pure function; safe for concurrent use.
func Tokenize(text string) []string {
	panic("not implemented: retrieval.Tokenize")
}

// BuildSnapshot constructs a new immutable Snapshot from SnapshotData.
//
// Ownership & Behavior:
//   - Transfers ownership of SnapshotData.Chunks[i].Vector backing arrays to
//     the Snapshot (avoiding duplicate vector allocations); callers MUST NOT
//     mutate SnapshotData slices after passing them to BuildSnapshot.
//   - Indexes all documents by path, filters dangling links whose ToPath is not
//     an indexed document, builds both outlink and reverse inlink maps (grouped
//     by peer path, sorted deterministically, capped at 2 deduplicated context
//     lines per peer), and builds the in-memory BM25 inverted index using Tokenize.
//   - Empty SnapshotData produces a valid empty Snapshot.
func BuildSnapshot(data SnapshotData) *Snapshot {
	panic("not implemented: retrieval.BuildSnapshot")
}

// Meta returns the snapshot's KB metadata. Safe for concurrent use.
func (s *Snapshot) Meta() Meta {
	panic("not implemented: retrieval.Snapshot.Meta")
}

// Counts returns (documentCount, chunkCount, validLinkCount). Safe for concurrent use.
func (s *Snapshot) Counts() (docs, chunks, links int) {
	panic("not implemented: retrieval.Snapshot.Counts")
}

// Document looks up a document archive by normalized relative path.
// Safe for concurrent use.
func (s *Snapshot) Document(path string) (Document, bool) {
	panic("not implemented: retrieval.Snapshot.Document")
}

// ListDocuments returns a caller-owned slice of documents matching filterPath,
// sorted by Path ascending (always non-nil).
//
// Behavior:
//   - Empty filterPath returns all indexed documents.
//   - A filterPath ending with '/' matches only documents strictly under that
//     directory prefix.
//   - Otherwise matches either an exact document path or a directory prefix
//     (filterPath + "/").
//   - Safe for concurrent use.
func (s *Snapshot) ListDocuments(filterPath string) []Document {
	panic("not implemented: retrieval.Snapshot.ListDocuments")
}

// LinksFor returns caller-owned deep copies (including nested ContextLines) of
// the grouped, deterministically sorted (inlinks, outlinks) for docPath.
// Both returned slices are always non-nil (empty slice when none).
// Safe for concurrent use.
func (s *Snapshot) LinksFor(docPath string) (inlinks, outlinks []LinkRef) {
	panic("not implemented: retrieval.Snapshot.LinksFor")
}

// Search executes hybrid retrieval over the immutable Snapshot.
//
// Behavior:
//   - Runs BM25 recall and optional vector recall, merges via RRF (k=60),
//     preserves the full fused pool for OtherLocations, optionally caps per-doc
//     body chunks (excluding IsSummary pseudo-chunks from the 3-chunk cap) and
//     calls params.Rerank (skipped when recall yields 0 candidates), then
//     aggregates to document-level Hits.
//   - Document score may come from an IsSummary pseudo-chunk, but representative
//     Snippet/StartLine/EndLine always prefer the highest-scoring body chunk
//     (falling back to the document's first body chunk when only the summary
//     matched, or (0, 0) for empty files).
//   - Deterministic tie-breaking on equal scores: prefer non-summary body chunk,
//     then (DocPath, Ordinal, ID).
//   - Safe for concurrent use.
//
// Failure:
//   - Propagates context cancellation or any error returned by params.Rerank.
func (s *Snapshot) Search(ctx context.Context, params SearchParams) (SearchOutput, error) {
	panic("not implemented: retrieval.Snapshot.Search")
}
