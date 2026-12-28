package kb

import (
	"context"
	"fmt"
	"strings"

	"github.com/hx652/vela/internal/retrieval"
)

func (k *KB) search(ctx context.Context, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	// Input validation.
	if ctx == nil {
		return retrieval.SearchResult{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := k.beginOp(); err != nil {
		return retrieval.SearchResult{}, err
	}
	defer k.endOp()

	if strings.TrimSpace(req.Question) == "" {
		return retrieval.SearchResult{}, fmt.Errorf("%w: empty question", retrieval.ErrInvalidRequest)
	}
	if req.Limit != nil && *req.Limit <= 0 {
		return retrieval.SearchResult{}, fmt.Errorf("%w: limit must be >= 1, got %d", retrieval.ErrInvalidRequest, *req.Limit)
	}
	if err := ctx.Err(); err != nil {
		return retrieval.SearchResult{}, err
	}

	data, err := k.acquireSearchData(ctx)
	if err != nil {
		return retrieval.SearchResult{}, err
	}

	// Execute hybrid retrieval completely lock-free on the immutable snapshot.
	return retrieval.Search(ctx, data, req, k.embedder, k.reranker)
}

func (k *KB) acquireSearchData(ctx context.Context) (*retrieval.SearchData, error) {
	// Fast hot path: zero SQLite hits once SearchData is loaded.
	k.searchMu.Lock()
	if k.searchLoaded {
		data := k.searchData
		k.searchMu.Unlock()
		return data, nil
	}
	k.searchMu.Unlock()

	// Cold load path serialized against Sync commit via commitMu.RLock and
	// coalesced across concurrent cold callers via searchMu.Lock.
	// Lock order: commitMu -> searchMu.
	k.commitMu.RLock()
	defer k.commitMu.RUnlock()

	k.searchMu.Lock()
	defer k.searchMu.Unlock()

	if k.searchLoaded {
		return k.searchData, nil
	}

	loaded, err := k.buildSearchDataFromStore(ctx)
	if err != nil {
		return nil, err
	}

	if loaded.ver >= k.searchVer {
		k.searchData = loaded.data
		k.searchLoaded = true
		k.searchVer = loaded.ver
	}
	return k.searchData, nil
}
