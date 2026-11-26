package model

import "time"

// Document represents a single indexed Markdown file in the knowledge base.
// Path is always a clean, slash-separated path relative to the knowledge base root.
type Document struct {
	Path        string    `json:"path"`
	ContentHash string    `json:"content_hash"`
	Title       string    `json:"title"`
	Summary     string    `json:"summary,omitempty"`
	Created     string    `json:"created,omitempty"`
	Updated     string    `json:"updated,omitempty"`
	SyncedAt    time.Time `json:"synced_at"`
}

// Chunk represents a retrievable section of a Document with exact 1-based line bounds.
// Content holds the raw section text; ContentHash is the SHA-256 hex digest of Content
// for future vector reuse across edits.
type Chunk struct {
	ID          int64  `json:"id,omitempty"`
	DocPath     string `json:"doc_path"`
	ChunkIndex  int    `json:"chunk_index"`
	HeadingPath string `json:"heading_path"`
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	Content     string `json:"content"`
	ContentHash string `json:"content_hash"`
}

// Link represents a directed local Markdown relative link between two paths
// normalized relative to the knowledge base root.
type Link struct {
	FromPath string `json:"from_path"`
	ToPath   string `json:"to_path"`
}

// DocumentBundle groups a parsed Document with its Chunks and outgoing Links
// for atomic persistence during sync.
type DocumentBundle struct {
	Document Document
	Chunks   []Chunk
	Links    []Link
}

// PendingChanges summarizes unsynced differences between disk and the SQLite index.
type PendingChanges struct {
	Added    int  `json:"added"`
	Modified int  `json:"modified"`
	Deleted  int  `json:"deleted"`
	Stale    bool `json:"stale"`
}

// SyncCoverage reports index freshness alongside search results so callers
// know whether the index reflects the latest files on disk.
type SyncCoverage struct {
	LastSyncAt string         `json:"last_sync_at,omitempty"`
	Pending    PendingChanges `json:"pending"`
}

// Capabilities reports which retrieval stages are enabled on this instance.
type Capabilities struct {
	BM25      bool `json:"bm25"`
	Embedding bool `json:"embedding"`
	Rerank    bool `json:"rerank"`
}

// StatusResponse is returned by the status endpoint/service.
type StatusResponse struct {
	Root         string         `json:"root"`
	DocCount     int            `json:"doc_count"`
	ChunkCount   int            `json:"chunk_count"`
	LastSyncAt   string         `json:"last_sync_at,omitempty"`
	Capabilities Capabilities   `json:"capabilities"`
	Pending      PendingChanges `json:"pending"`
}

// ListItem describes one document in the directory overview returned by list.
type ListItem struct {
	Path     string   `json:"path"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary,omitempty"`
	Created  string   `json:"created,omitempty"`
	Updated  string   `json:"updated,omitempty"`
	OutLinks []string `json:"out_links,omitempty"`
	InLinks  []string `json:"in_links,omitempty"`
}

// ListResponse is returned by the list endpoint/service.
type ListResponse struct {
	Items []ListItem `json:"items"`
}

// SearchRequest holds inputs for search. Question is the natural-language query
// and Keywords is an optional list of plain terms (never parsed as query syntax).
type SearchRequest struct {
	Question string   `json:"question"`
	Keywords []string `json:"keywords,omitempty"`
	Limit    int      `json:"limit,omitempty"`
}

// SearchHit is a single document-deduplicated clue returned by search.
type SearchHit struct {
	Path        string  `json:"path"`
	Title       string  `json:"title"`
	HeadingPath string  `json:"heading_path"`
	StartLine   int     `json:"start_line"`
	EndLine     int     `json:"end_line"`
	Snippet     string  `json:"snippet"`
	Score       float64 `json:"score"`
}

// SearchResponse is returned by the search endpoint/service.
// Even when scores are low, search returns up to a few closest hits with
// LowConfidence set to true so the caller retains final judgment.
type SearchResponse struct {
	Hits              []SearchHit  `json:"hits"`
	LowConfidence     bool         `json:"low_confidence"`
	LowConfidenceHint string       `json:"low_confidence_hint,omitempty"`
	SyncCoverage      SyncCoverage `json:"sync_coverage"`
}

// GetResult holds raw file lines read directly from disk within the root directory.
type GetResult struct {
	Path       string `json:"path"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	TotalLines int    `json:"total_lines"`
	Content    string `json:"content"`
	Stale      bool   `json:"stale"`
}

// SyncResult summarizes the outcome of one sync pass.
type SyncResult struct {
	Added     int       `json:"added"`
	Updated   int       `json:"updated"`
	Deleted   int       `json:"deleted"`
	Unchanged int       `json:"unchanged"`
	SyncedAt  time.Time `json:"synced_at"`
}
