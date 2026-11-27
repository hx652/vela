package engine

import (
	"context"
	"fmt"

	"github.com/hx652/vela/internal/index"
	"github.com/hx652/vela/internal/model"
)

// engineSnapshot pairs an immutable index.Snapshot with a lock-free lookup of
// each document's first non-summary body chunk (lowest Ordinal), used as a
// fallback representative position when only a document's summary chunk matches.
type engineSnapshot struct {
	*index.Snapshot
	firstBodyByDoc map[string]model.Chunk
}

func (s *engineSnapshot) firstBodyChunk(docPath string) (model.Chunk, bool) {
	if s == nil {
		return model.Chunk{}, false
	}
	c, ok := s.firstBodyByDoc[docPath]
	return c, ok
}

// loadSnapshotFromStore reads a consistent state from SQLite and constructs a
// fresh immutable engineSnapshot along with a vector cache keyed by chunk.CacheKey.
func (e *Engine) loadSnapshotFromStore(ctx context.Context) (*engineSnapshot, map[string][]float32, error) {
	docs, chunks, links, meta, err := e.store.LoadAll(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load index from store: %w", err)
	}
	snap := &engineSnapshot{
		Snapshot:       index.Build(docs, chunks, links, meta),
		firstBodyByDoc: buildFirstBodyByDoc(chunks),
	}
	vecCache := buildVectorCache(chunks)
	return snap, vecCache, nil
}

func buildFirstBodyByDoc(chunks []model.Chunk) map[string]model.Chunk {
	first := make(map[string]model.Chunk)
	for _, c := range chunks {
		if c.IsSummary {
			continue
		}
		existing, ok := first[c.DocPath]
		if !ok || c.Ordinal < existing.Ordinal {
			c.Embedding = nil
			first[c.DocPath] = c
		}
	}
	return first
}

// buildVectorCache extracts non-empty chunk embeddings indexed by CacheKey.
// Returned slices are copied so they are isolated from any later mutations.
func buildVectorCache(chunks []model.Chunk) map[string][]float32 {
	cache := make(map[string][]float32)
	for _, c := range chunks {
		if c.CacheKey == "" || len(c.Embedding) == 0 {
			continue
		}
		if _, exists := cache[c.CacheKey]; exists {
			continue
		}
		cp := make([]float32, len(c.Embedding))
		copy(cp, c.Embedding)
		cache[c.CacheKey] = cp
	}
	return cache
}
