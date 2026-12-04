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
	Question string
	Keywords []string
	Limit    int // <= 0 uses DefaultSearchLimit; capped at MaxSearchLimit
	// QueryVector is optional; when non-empty, vector recall is enabled.
	QueryVector []float32
	// Rerank is optional; when non-nil, rerank refinement and calibrated
	// low-confidence detection are enabled.
	Rerank                 RerankFunc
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
	Path           string          `json:"path"`
	Title          string          `json:"title"`
	Summary        string          `json:"summary,omitempty"`
	TotalLines     int             `json:"total_lines"`
	HeadingChain   string          `json:"heading_chain,omitempty"`
	StartLine      int             `json:"start_line"`
	EndLine        int             `json:"end_line"`
	Snippet        string          `json:"snippet"`
	OtherLocations []OtherLocation `json:"other_locations,omitempty"`
	Score          float64         `json:"score"`
	MatchedBy      []string        `json:"matched_by"`
}

// SearchOutput is the ranked document-level result of Search.
type SearchOutput struct {
	Hits                []Hit
	ConfidenceCalibrated bool
	LowConfidence       bool
}

// Tokenize splits text into search terms using dictionary-free rules:
// lowercased ASCII alphanumeric words plus overlapping CJK bigrams and single
// CJK characters. Pure function; safe for concurrent use.
func Tokenize(text string) []string {
	panic("not implemented: retrieval.Tokenize")
}

// BuildSnapshot constructs a new immutable Snapshot from SnapshotData.
//
// Behavior:
//   - Indexes all documents by path, builds both outlink and reverse inlink
//     maps (grouped by peer path, sorted deterministically, capped at 2
//     deduplicated context lines per peer), builds the in-memory BM25 inverted
//     index using Tokenize, and retains chunk vectors without duplicating arrays.
//   - Empty SnapshotData produces a valid empty Snapshot.
func BuildSnapshot(data SnapshotData) *Snapshot {
	panic("not implemented: retrieval.BuildSnapshot")
}

// Meta returns the snapshot's KB metadata. Safe for concurrent use.
func (s *Snapshot) Meta() Meta {
	panic("not implemented: retrieval.Snapshot.Meta")
}

// Counts returns (documentCount, chunkCount, linkCount). Safe for concurrent use.
func (s *Snapshot) Counts() (docs, chunks, links int) {
	panic("not implemented: retrieval.Snapshot.Counts")
}

// Document looks up a document archive by normalized relative path.
// Safe for concurrent use.
func (s *Snapshot) Document(path string) (Document, bool) {
	panic("not implemented: retrieval.Snapshot.Document")
}

// ListDocuments returns documents matching filterPath sorted by Path.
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

// LinksFor returns the grouped, deterministically sorted (inlinks, outlinks)
// for docPath. Safe for concurrent use.
func (s *Snapshot) LinksFor(docPath string) (inlinks, outlinks []LinkRef) {
	panic("not implemented: retrieval.Snapshot.LinksFor")
}

// Search executes hybrid retrieval over the immutable Snapshot.
//
// Behavior:
//   - Runs BM25 recall and optional vector recall, merges via RRF (k=60),
//     preserves the full fused pool for OtherLocations, optionally caps per-doc
//     body chunks (excluding IsSummary pseudo-chunks from the 3-chunk cap) and
//     calls params.Rerank, then aggregates to document-level Hits.
//   - Document score may come from an IsSummary pseudo-chunk, but representative
//     Snippet/StartLine/EndLine always prefer the highest-scoring body chunk
//     (falling back to the document's first body chunk when only the summary
//     matched, or (0, 0) for empty files).
//   - Deterministic tie-breaking on equal scores: prefer non-summary body chunk,
//     then (DocPath, Ordinal, ID).
//   - Only sets ConfidenceCalibrated=true when params.Rerank != nil; when
//     LowConfidence is true, retains up to LowConfidenceMaxHits closest hits.
//   - Safe for concurrent use.
//
// Failure:
//   - Propagates context cancellation or any error returned by params.Rerank.
func (s *Snapshot) Search(ctx context.Context, params SearchParams) (SearchOutput, error) {
	panic("not implemented: retrieval.Snapshot.Search")
}
