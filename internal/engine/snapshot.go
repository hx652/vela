package engine

import (
	"context"
	"fmt"

	"github.com/hx652/vela/internal/index"
	"github.com/hx652/vela/internal/model"
)

// loadSnapshotFromStore reads a consistent state from SQLite and constructs a
// fresh immutable index.Snapshot along with a vector cache keyed by chunk.CacheKey.
func (e *Engine) loadSnapshotFromStore(ctx context.Context) (*index.Snapshot, map[string][]float32, error) {
	docs, chunks, links, meta, err := e.store.LoadAll(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load index from store: %w", err)
	}
	snap := index.Build(docs, chunks, links, meta)
	vecCache := buildVectorCache(chunks)
	return snap, vecCache, nil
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
