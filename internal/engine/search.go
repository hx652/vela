package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hx652/vela/internal/index"
	"github.com/hx652/vela/internal/model"
)

const (
	defaultSearchLimit    = 5
	maxSearchLimit        = 50
	minRetrievalLegTopK   = 120
	retrievalLegTopKScale = 25
	rrfK                  = 60.0
	maxChunksPerDoc       = 3
	maxRerankCandidates   = 25
	rerankLowConfThresh   = 0.25
	bm25LowConfThresh     = 0.50
	vectorLowConfThresh   = 0.30
	lowConfidenceMaxHits  = 3
)

type chunkKey struct {
	docPath string
	ordinal int
}

type fusedCandidate struct {
	chunk       model.Chunk
	bm25Score   float64
	vecScore    float64
	rrfScore    float64
	rerankScore float64
	hasBM25     bool
	hasVector   bool
	hasRerank   bool
}

func (c *fusedCandidate) matchedBy() []string {
	out := make([]string, 0, 3)
	if c.hasBM25 {
		out = append(out, "bm25")
	}
	if c.hasVector {
		out = append(out, "vector")
	}
	if c.hasRerank {
		out = append(out, "rerank")
	}
	return out
}

// Search retrieves document-level hits from the current immutable snapshot.
// It fails fast if an enabled Embedder or Reranker returns an error.
func (e *Engine) Search(ctx context.Context, req model.SearchRequest) (model.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return model.SearchResult{}, err
	}

	// Input validation & normalization.
	question := strings.TrimSpace(req.Question)
	keywords := make([]string, 0, len(req.Keywords))
	for _, kw := range req.Keywords {
		if trimmed := strings.TrimSpace(kw); trimmed != "" {
			keywords = append(keywords, trimmed)
		}
	}
	if question == "" && len(keywords) == 0 {
		return model.SearchResult{}, errors.New("engine: search requires a non-empty question or keywords")
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	} else if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	snap := e.snap.Load()
	if e.embedder != nil && snap.DocCount() > 0 && snap.Meta().EmbedFingerprint != e.embedder.Fingerprint() {
		return model.SearchResult{}, errors.New("engine: embedding fingerprint mismatch; run sync before searching")
	}
	caps := e.capabilities()
	legTopK := max(minRetrievalLegTopK, limit*retrievalLegTopKScale)

	// BM25 leg.
	bm25Terms := keywords
	if len(bm25Terms) == 0 {
		bm25Terms = []string{question}
	}
	bm25Hits := snap.SearchBM25(bm25Terms, legTopK)

	// Vector leg (strict fail-fast).
	var vecHits []index.ScoredChunk
	if e.embedder != nil {
		vecQuery := question
		if vecQuery == "" {
			vecQuery = strings.Join(keywords, " ")
		}
		qVec, err := e.embedder.EmbedQuery(ctx, vecQuery)
		if err != nil {
			return model.SearchResult{}, fmt.Errorf("engine: embed query: %w", err)
		}
		if len(qVec) == 0 {
			return model.SearchResult{}, errors.New("engine: embedder returned empty query vector")
		}
		vecHits = snap.SearchVector(qVec, legTopK)
	}

	candidates := fuseCandidates(bm25Hits, vecHits, e.embedder != nil)
	if len(candidates) == 0 {
		return model.SearchResult{
			Hits:                []model.SearchHit{},
			LowConfidence:       true,
			LowConfidenceReason: "no matching documents found",
			Capabilities:        caps,
		}, nil
	}

	// Cap chunks per document before reranking (or final collapse) so long
	// documents cannot crowd out shorter notes.
	candidates = capChunksPerDoc(candidates, maxChunksPerDoc)

	// Reranker leg (strict fail-fast).
	if e.reranker != nil {
		if len(candidates) > maxRerankCandidates {
			candidates = candidates[:maxRerankCandidates]
		}
		rerankQuery := question
		if rerankQuery == "" {
			rerankQuery = strings.Join(keywords, " ")
		}
		docTexts := make([]string, len(candidates))
		for i, c := range candidates {
			docTexts[i] = c.chunk.IndexText
		}
		scores, err := e.reranker.Rerank(ctx, rerankQuery, docTexts)
		if err != nil {
			return model.SearchResult{}, fmt.Errorf("engine: rerank: %w", err)
		}
		if len(scores) != len(candidates) {
			return model.SearchResult{}, fmt.Errorf("engine: reranker returned %d scores for %d candidates", len(scores), len(candidates))
		}
		for i := range candidates {
			candidates[i].rerankScore = scores[i]
			candidates[i].hasRerank = true
		}
		sort.Slice(candidates, func(i, j int) bool {
			return compareReranked(candidates[i], candidates[j])
		})
	}

	// Collapse chunk candidates to document-level SearchHits.
	hits, topCand := collapseToDocuments(snap, candidates, limit, e.embedder != nil, e.reranker != nil)

	lowConf, reason := assessConfidence(hits, topCand, e.embedder != nil, e.reranker != nil)
	if lowConf && len(hits) > lowConfidenceMaxHits {
		hits = hits[:lowConfidenceMaxHits]
	}

	return model.SearchResult{
		Hits:                hits,
		LowConfidence:       lowConf,
		LowConfidenceReason: reason,
		Capabilities:        caps,
	}, nil
}

func fuseCandidates(bm25Hits, vecHits []index.ScoredChunk, useRRF bool) []*fusedCandidate {
	byKey := make(map[chunkKey]*fusedCandidate, len(bm25Hits)+len(vecHits))
	getOrCreate := func(c model.Chunk) *fusedCandidate {
		k := chunkKey{docPath: c.DocPath, ordinal: c.Ordinal}
		fc, ok := byKey[k]
		if !ok {
			fc = &fusedCandidate{chunk: c}
			byKey[k] = fc
		}
		return fc
	}

	for _, h := range bm25Hits {
		fc := getOrCreate(h.Chunk)
		fc.bm25Score = h.Score
		fc.hasBM25 = true
		if useRRF {
			fc.rrfScore += 1.0 / (rrfK + float64(h.Rank))
		}
	}
	for _, h := range vecHits {
		fc := getOrCreate(h.Chunk)
		fc.vecScore = h.Score
		fc.hasVector = true
		if useRRF {
			fc.rrfScore += 1.0 / (rrfK + float64(h.Rank))
		}
	}

	candidates := make([]*fusedCandidate, 0, len(byKey))
	for _, fc := range byKey {
		candidates = append(candidates, fc)
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if useRRF {
			if a.rrfScore != b.rrfScore {
				return a.rrfScore > b.rrfScore
			}
			if a.vecScore != b.vecScore {
				return a.vecScore > b.vecScore
			}
		}
		if a.bm25Score != b.bm25Score {
			return a.bm25Score > b.bm25Score
		}
		return compareChunkTieBreak(a.chunk, b.chunk)
	})
	return candidates
}

func compareReranked(a, b *fusedCandidate) bool {
	if a.rerankScore != b.rerankScore {
		return a.rerankScore > b.rerankScore
	}
	if a.rrfScore != b.rrfScore {
		return a.rrfScore > b.rrfScore
	}
	if a.bm25Score != b.bm25Score {
		return a.bm25Score > b.bm25Score
	}
	return compareChunkTieBreak(a.chunk, b.chunk)
}

// compareChunkTieBreak breaks equal-score ties deterministically, preferring
// non-summary body chunks over summary pseudo-chunks.
func compareChunkTieBreak(a, b model.Chunk) bool {
	if a.IsSummary != b.IsSummary {
		return !a.IsSummary
	}
	if a.DocPath != b.DocPath {
		return a.DocPath < b.DocPath
	}
	if a.Ordinal != b.Ordinal {
		return a.Ordinal < b.Ordinal
	}
	return a.ID < b.ID
}

func capChunksPerDoc(candidates []*fusedCandidate, maxPerDoc int) []*fusedCandidate {
	counts := make(map[string]int, len(candidates))
	out := make([]*fusedCandidate, 0, len(candidates))
	for _, c := range candidates {
		if counts[c.chunk.DocPath] >= maxPerDoc {
			continue
		}
		counts[c.chunk.DocPath]++
		out = append(out, c)
	}
	return out
}

func collapseToDocuments(
	snap *index.Snapshot,
	candidates []*fusedCandidate,
	limit int,
	useEmbedding bool,
	useRerank bool,
) ([]model.SearchHit, *fusedCandidate) {
	seen := make(map[string]struct{}, limit)
	hits := make([]model.SearchHit, 0, min(limit, len(candidates)))
	var topCand *fusedCandidate

	for _, c := range candidates {
		if _, ok := seen[c.chunk.DocPath]; ok {
			continue
		}
		seen[c.chunk.DocPath] = struct{}{}

		doc, _ := snap.Document(c.chunk.DocPath)
		score := c.bm25Score
		if useRerank {
			score = c.rerankScore
		} else if useEmbedding {
			score = c.rrfScore
		}

		if topCand == nil {
			topCand = c
		}
		hits = append(hits, model.SearchHit{
			Path:         c.chunk.DocPath,
			Title:        doc.Title,
			HeadingChain: c.chunk.HeadingChain,
			StartLine:    c.chunk.StartLine,
			EndLine:      c.chunk.EndLine,
			Snippet:      c.chunk.Text,
			Score:        score,
			MatchedBy:    c.matchedBy(),
		})
		if len(hits) >= limit {
			break
		}
	}

	return hits, topCand
}

func assessConfidence(hits []model.SearchHit, topCand *fusedCandidate, useEmbedding, useRerank bool) (bool, string) {
	if len(hits) == 0 || topCand == nil {
		return true, "no matching documents found"
	}
	if useRerank {
		if hits[0].Score < rerankLowConfThresh {
			return true, fmt.Sprintf("top rerank score %.3f is below confidence threshold %.2f", hits[0].Score, rerankLowConfThresh)
		}
		return false, ""
	}
	if useEmbedding {
		if topCand.bm25Score < bm25LowConfThresh && topCand.vecScore < vectorLowConfThresh {
			return true, fmt.Sprintf("weak lexical (%.3f) and vector (%.3f) match", topCand.bm25Score, topCand.vecScore)
		}
		return false, ""
	}
	if topCand.bm25Score < bm25LowConfThresh {
		return true, fmt.Sprintf("top bm25 score %.3f is below confidence threshold %.2f", topCand.bm25Score, bm25LowConfThresh)
	}
	return false, ""
}
