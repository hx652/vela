// Package index provides an immutable, lock-free in-memory Snapshot for
// document metadata lookup, grouped link queries, BM25 lexical search,
// and exact vector similarity search.
package index

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hx652/vela/internal/model"
)

const maxContextLinesPerPeer = 2

// ScoredChunk pairs a retrieved Chunk with its retrieval score and 1-based Rank.
type ScoredChunk struct {
	Chunk model.Chunk
	Score float64
	Rank  int
}

type posting struct {
	chunkIdx int
	tf       int
}

type vecEntry struct {
	chunkIdx int
	dim      int
	norm     float64
}

// Snapshot is an immutable, read-only in-memory index built from a consistent
// set of documents, chunks, links, and metadata. Once constructed by Build,
// Snapshot is never mutated and is safe for unlimited concurrent reads with
// zero locks.
type Snapshot struct {
	meta       model.Meta
	docsByPath map[string]model.Document
	sortedDocs []model.Document

	chunks    []model.Chunk
	postings  map[string][]posting
	docLens   []int
	avgDocLen float64

	vecEntries []vecEntry

	linkCount     int
	inlinksByDoc  map[string][]model.GetLink
	outlinksByDoc map[string][]model.GetLink
}

// Build constructs a new immutable Snapshot from docs, chunks, links, and meta.
// All mutable inputs (slices, maps, pointers) are defensively copied so later
// mutations by the caller cannot affect the Snapshot.
//
// Duplicate document paths in docs are resolved by last-write-wins so DocCount,
// Document, ListDocuments, and AllDocuments remain consistent.
func Build(docs []model.Document, chunks []model.Chunk, links []model.Link, meta model.Meta) *Snapshot {
	s := &Snapshot{
		meta:          cloneMeta(meta),
		docsByPath:    make(map[string]model.Document, len(docs)),
		chunks:        make([]model.Chunk, len(chunks)),
		postings:      make(map[string][]posting),
		docLens:       make([]int, len(chunks)),
		linkCount:     len(links),
		inlinksByDoc:  make(map[string][]model.GetLink),
		outlinksByDoc: make(map[string][]model.GetLink),
	}

	for _, d := range docs {
		s.docsByPath[d.Path] = cloneDocument(d)
	}

	s.sortedDocs = make([]model.Document, 0, len(s.docsByPath))
	for _, d := range s.docsByPath {
		s.sortedDocs = append(s.sortedDocs, d)
	}
	sort.Slice(s.sortedDocs, func(i, j int) bool {
		return s.sortedDocs[i].Path < s.sortedDocs[j].Path
	})

	// Build BM25 inverted index and vector lookup table over chunks.
	var totalTokens int
	for i, c := range chunks {
		cloned := cloneChunk(c)
		s.chunks[i] = cloned

		tokens := Tokenize(cloned.IndexText)
		s.docLens[i] = len(tokens)
		totalTokens += len(tokens)

		if len(tokens) > 0 {
			tfMap := make(map[string]int, len(tokens))
			for _, tok := range tokens {
				tfMap[tok]++
			}
			for tok, tf := range tfMap {
				s.postings[tok] = append(s.postings[tok], posting{
					chunkIdx: i,
					tf:       tf,
				})
			}
		}

		if len(cloned.Embedding) > 0 {
			s.vecEntries = append(s.vecEntries, vecEntry{
				chunkIdx: i,
				dim:      len(cloned.Embedding),
				norm:     l2Norm(cloned.Embedding),
			})
		}
	}

	if len(s.chunks) > 0 {
		s.avgDocLen = float64(totalTokens) / float64(len(s.chunks))
	}

	buildLinkIndexes(links, s.inlinksByDoc, s.outlinksByDoc)

	return s
}

// Meta returns a defensive copy of the snapshot's index metadata.
func (s *Snapshot) Meta() model.Meta {
	if s == nil {
		return model.Meta{}
	}
	return cloneMeta(s.meta)
}

// DocCount returns the number of indexed documents.
func (s *Snapshot) DocCount() int {
	if s == nil {
		return 0
	}
	return len(s.sortedDocs)
}

// ChunkCount returns the number of indexed chunks.
func (s *Snapshot) ChunkCount() int {
	if s == nil {
		return 0
	}
	return len(s.chunks)
}

// LinkCount returns the total number of raw links indexed in the snapshot.
func (s *Snapshot) LinkCount() int {
	if s == nil {
		return 0
	}
	return s.linkCount
}

// Document returns a defensive copy of the document with the exact relative path.
func (s *Snapshot) Document(path string) (model.Document, bool) {
	if s == nil {
		return model.Document{}, false
	}
	doc, ok := s.docsByPath[path]
	if !ok {
		return model.Document{}, false
	}
	return cloneDocument(doc), true
}

// AllDocuments returns defensive copies of all indexed documents sorted by Path.
func (s *Snapshot) AllDocuments() []model.Document {
	if s == nil || len(s.sortedDocs) == 0 {
		return nil
	}
	out := make([]model.Document, len(s.sortedDocs))
	for i, d := range s.sortedDocs {
		out[i] = cloneDocument(d)
	}
	return out
}

// ListDocuments returns defensive copies of all indexed documents matching
// prefixOrFile (either an exact file path or a directory prefix), sorted
// deterministically by Path. An empty or "." filter returns all documents.
func (s *Snapshot) ListDocuments(prefixOrFile string) []model.Document {
	if s == nil || len(s.sortedDocs) == 0 {
		return nil
	}

	// Normalize filter path for prefix/exact matching.
	raw := strings.TrimSpace(strings.ReplaceAll(prefixOrFile, "\\", "/"))
	dirOnly := strings.HasSuffix(raw, "/")
	clean := strings.TrimPrefix(raw, "./")
	clean = strings.Trim(clean, "/")

	if clean == "" || clean == "." {
		return s.AllDocuments()
	}

	dirPrefix := clean + "/"
	var out []model.Document
	for _, d := range s.sortedDocs {
		if strings.HasPrefix(d.Path, dirPrefix) || (!dirOnly && d.Path == clean) {
			out = append(out, cloneDocument(d))
		}
	}
	return out
}

// LinksFor returns the grouped inlinks and outlinks for path, each sorted by
// peer Path and capped to at most 2 deduplicated non-empty ContextLines per peer.
func (s *Snapshot) LinksFor(path string) (inlinks []model.GetLink, outlinks []model.GetLink) {
	if s == nil {
		return nil, nil
	}
	return cloneGetLinks(s.inlinksByDoc[path]), cloneGetLinks(s.outlinksByDoc[path])
}

func buildLinkIndexes(links []model.Link, inDst, outDst map[string][]model.GetLink) {
	type peerAcc struct {
		lines []string
		seen  map[string]struct{}
	}

	inAcc := make(map[string]map[string]*peerAcc)
	outAcc := make(map[string]map[string]*peerAcc)

	addEdge := func(acc map[string]map[string]*peerAcc, owner, peer, ctxLine string) {
		peers, ok := acc[owner]
		if !ok {
			peers = make(map[string]*peerAcc)
			acc[owner] = peers
		}
		entry, ok := peers[peer]
		if !ok {
			entry = &peerAcc{seen: make(map[string]struct{})}
			peers[peer] = entry
		}
		trimmed := strings.TrimSpace(ctxLine)
		if trimmed == "" || len(entry.lines) >= maxContextLinesPerPeer {
			return
		}
		if _, exists := entry.seen[trimmed]; exists {
			return
		}
		entry.seen[trimmed] = struct{}{}
		entry.lines = append(entry.lines, trimmed)
	}

	for _, l := range links {
		addEdge(outAcc, l.FromPath, l.ToPath, l.ContextLine)
		addEdge(inAcc, l.ToPath, l.FromPath, l.ContextLine)
	}

	finalize := func(src map[string]map[string]*peerAcc, dst map[string][]model.GetLink) {
		for owner, peers := range src {
			list := make([]model.GetLink, 0, len(peers))
			for peerPath, entry := range peers {
				var lines []string
				if len(entry.lines) > 0 {
					lines = slices.Clone(entry.lines)
				}
				list = append(list, model.GetLink{
					Path:         peerPath,
					ContextLines: lines,
				})
			}
			sort.Slice(list, func(i, j int) bool {
				return list[i].Path < list[j].Path
			})
			dst[owner] = list
		}
	}

	finalize(inAcc, inDst)
	finalize(outAcc, outDst)
}

func cloneMeta(m model.Meta) model.Meta {
	if m.LastSyncAt != nil {
		t := *m.LastSyncAt
		m.LastSyncAt = &t
	}
	return m
}

func cloneDocument(d model.Document) model.Document {
	if d.Frontmatter != nil {
		d.Frontmatter = cloneMap(d.Frontmatter)
	}
	return d
}

func cloneChunk(c model.Chunk) model.Chunk {
	if c.Embedding != nil {
		c.Embedding = slices.Clone(c.Embedding)
	}
	return c
}

func cloneGetLinks(src []model.GetLink) []model.GetLink {
	if len(src) == 0 {
		return nil
	}
	out := make([]model.GetLink, len(src))
	for i, gl := range src {
		out[i] = model.GetLink{
			Path:         gl.Path,
			ContextLines: slices.Clone(gl.ContextLines),
		}
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = cloneAny(item)
		}
		return cp
	case []string:
		return slices.Clone(x)
	case time.Time:
		return x
	default:
		return v
	}
}
