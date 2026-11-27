// Package model defines the pure data structures and canonical text/key helpers
// shared across all vela packages. It has zero dependencies on other internal packages.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// Document represents indexed metadata for a single Markdown file.
type Document struct {
	Path          string         `json:"path"`
	ContentHash   string         `json:"content_hash"`
	Title         string         `json:"title"`
	Summary       string         `json:"summary,omitempty"`
	Frontmatter   map[string]any `json:"frontmatter,omitempty"`
	MtimeUnixNano int64          `json:"mtime_unix_nano"`
	Size          int64          `json:"size"`
	TotalLines    int            `json:"total_lines"`
}

// Chunk is the internal retrieval unit derived from a Document.
// Chunks never leak as a top-level concept to external callers; search results
// collapse chunks back to document-level hits with line ranges and snippets.
type Chunk struct {
	ID           int64     `json:"id"`
	DocPath      string    `json:"doc_path"`
	Ordinal      int       `json:"ordinal"`
	IsSummary    bool      `json:"is_summary"`
	HeadingChain string    `json:"heading_chain,omitempty"`
	StartLine    int       `json:"start_line"`
	EndLine      int       `json:"end_line"`
	Text         string    `json:"text"`
	IndexText    string    `json:"index_text"`
	CacheKey     string    `json:"cache_key"`
	Embedding    []float32 `json:"-"`
}

// Link represents a document-to-document relative Markdown link along with
// a trimmed excerpt of the source line where the link appeared.
type Link struct {
	FromPath    string `json:"from_path"`
	ToPath      string `json:"to_path"`
	ContextLine string `json:"context_line,omitempty"`
}

// Meta records index-level persistence state stored in SQLite.
type Meta struct {
	SchemaVersion    int        `json:"schema_version"`
	VaultRoot        string     `json:"vault_root,omitempty"`
	EmbedFingerprint string     `json:"embed_fingerprint"`
	LastSyncAt       *time.Time `json:"last_sync_at,omitempty"`
}

// Capabilities describes which retrieval legs are enabled in this vela instance.
type Capabilities struct {
	BM25        bool   `json:"bm25"`
	Embedding   bool   `json:"embedding"`
	Rerank      bool   `json:"rerank"`
	EmbedModel  string `json:"embed_model,omitempty"`
	RerankModel string `json:"rerank_model,omitempty"`
}

// HealthState reports the live reachability of an optional external inference service.
type HealthState struct {
	Enabled bool   `json:"enabled"`
	Healthy bool   `json:"healthy"`
	Error   string `json:"error,omitempty"`
}

// ListRequest filters documents by optional relative directory prefix or exact file path.
type ListRequest struct {
	Path string `json:"path,omitempty"`
}

// ListItem is a compact document entry returned by List.
type ListItem struct {
	Path          string         `json:"path"`
	Title         string         `json:"title"`
	Summary       string         `json:"summary,omitempty"`
	MtimeUnixNano int64          `json:"mtime_unix_nano"`
	Size          int64          `json:"size"`
	Frontmatter   map[string]any `json:"frontmatter,omitempty"`
}

// ListResult is the response payload for List.
type ListResult struct {
	Root  string     `json:"root"`
	Count int        `json:"count"`
	Items []ListItem `json:"items"`
}

// SearchRequest specifies a retrieval query.
// Question feeds vector and reranker legs (and BM25 fallback when Keywords is empty);
// Keywords is a list of plain terms fed directly to BM25 with zero query syntax.
type SearchRequest struct {
	Question string   `json:"question"`
	Keywords []string `json:"keywords,omitempty"`
	Limit    int      `json:"limit,omitempty"`
}

// HitLocation identifies an additional matching section/line range within a document.
type HitLocation struct {
	HeadingChain string `json:"heading_chain,omitempty"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
}

// SearchHit is a document-level retrieval clue backed by its strongest body probe chunk,
// enriched with document summary, total line count, and additional matching locations.
type SearchHit struct {
	Path           string        `json:"path"`
	Title          string        `json:"title"`
	Summary        string        `json:"summary,omitempty"`
	TotalLines     int           `json:"total_lines,omitempty"`
	HeadingChain   string        `json:"heading_chain,omitempty"`
	StartLine      int           `json:"start_line"`
	EndLine        int           `json:"end_line"`
	Snippet        string        `json:"snippet"`
	OtherLocations []HitLocation `json:"other_locations,omitempty"`
	Score          float64       `json:"score"`
	MatchedBy      []string      `json:"matched_by"`
}

// SearchResult is the response payload for Search.
type SearchResult struct {
	Hits                 []SearchHit  `json:"hits"`
	ConfidenceCalibrated bool         `json:"confidence_calibrated"`
	LowConfidence        bool         `json:"low_confidence"`
	LowConfidenceReason  string       `json:"low_confidence_reason,omitempty"`
	Capabilities         Capabilities `json:"capabilities"`
	IndexStale           bool         `json:"index_stale,omitempty"`
}

// GetRequest reads a Markdown document by relative path and optional 1-based inclusive line range.
type GetRequest struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

// GetLink groups link context lines by peer document path.
type GetLink struct {
	Path         string   `json:"path"`
	ContextLines []string `json:"context_lines,omitempty"`
}

// GetResult is the response payload for Get.
type GetResult struct {
	Path              string    `json:"path"`
	Title             string    `json:"title,omitempty"`
	Content           string    `json:"content"`
	TotalLines        int       `json:"total_lines"`
	StartLine         int       `json:"start_line"`
	EndLine           int       `json:"end_line"`
	ModifiedSinceSync bool      `json:"modified_since_sync,omitempty"`
	NotIndexed        bool      `json:"not_indexed,omitempty"`
	StaleNotice       string    `json:"stale_notice,omitempty"`
	Inlinks           []GetLink `json:"inlinks,omitempty"`
	Outlinks          []GetLink `json:"outlinks,omitempty"`
}

// StatusResult reports index scale, staleness, enabled capabilities, and inference health.
type StatusResult struct {
	Root            string       `json:"root"`
	DocCount        int          `json:"doc_count"`
	ChunkCount      int          `json:"chunk_count"`
	LinkCount       int          `json:"link_count"`
	LastSyncAt      *time.Time   `json:"last_sync_at,omitempty"`
	Syncing         bool         `json:"syncing"`
	Capabilities    Capabilities `json:"capabilities"`
	EmbedderHealth  HealthState  `json:"embedder_health"`
	RerankerHealth  HealthState  `json:"reranker_health"`
	PendingAdded    int          `json:"pending_added"`
	PendingModified int          `json:"pending_modified"`
	PendingDeleted  int          `json:"pending_deleted"`
}

// SyncResult summarizes the outcome of a completed sync pass.
type SyncResult struct {
	Added          int   `json:"added"`
	Modified       int   `json:"modified"`
	Deleted        int   `json:"deleted"`
	Unchanged      int   `json:"unchanged"`
	ChunksTotal    int   `json:"chunks_total"`
	ChunksEmbedded int   `json:"chunks_embedded"`
	ChunksReused   int   `json:"chunks_reused"`
	FullReembed    bool  `json:"full_reembed"`
	DurationMs     int64 `json:"duration_ms"`
}

// BuildIndexText produces the single canonical retrieval text for a chunk.
// BM25, Embedding, and Reranker all consume this exact string so title/heading
// context is always consistent across retrieval legs and vector caching.
func BuildIndexText(title, headingChain, text string) string {
	title = strings.TrimSpace(title)
	headingChain = strings.TrimSpace(headingChain)
	text = strings.TrimSpace(text)

	var prefix string
	switch {
	case title != "" && headingChain != "" && headingChain != title:
		prefix = title + " › " + headingChain
	case title != "":
		prefix = title
	case headingChain != "":
		prefix = headingChain
	}

	if prefix == "" {
		return text
	}
	if text == "" {
		return prefix
	}
	return prefix + "\n" + text
}

// EmbeddingCacheKey computes the deterministic cache key for a chunk's vector
// from both its canonical IndexText (including title/heading prefix) and the
// active embedder coordinate-system fingerprint.
func EmbeddingCacheKey(indexText, embedFingerprint string) string {
	sum := sha256.Sum256([]byte(embedFingerprint + "\x00" + indexText))
	return hex.EncodeToString(sum[:])
}

// SHA256Hex returns the lowercase hex-encoded SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
