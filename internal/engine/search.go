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
	maxRerankCandidates   = 36
	maxOtherLocations     = 3
	defaultLowConfThresh  = 0.25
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

	allCandidates := fuseCandidates(bm25Hits, vecHits, e.embedder != nil)
	if len(allCandidates) == 0 {
		return model.SearchResult{
			Hits:                 []model.SearchHit{},
			ConfidenceCalibrated: e.reranker != nil,
			LowConfidence:        true,
			LowConfidenceReason:  "no matching documents found",
			Capabilities:         caps,
		}, nil
	}

	candidates := allCandidates
	var extraCandidates []*fusedCandidate

	// Reranker leg (strict fail-fast).
	if e.reranker != nil {
		// Cap chunks per document before reranking so long documents cannot
		// crowd out shorter notes within the reranker candidate budget.
		candidates = capChunksPerDoc(allCandidates, maxChunksPerDoc)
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
		extraCandidates = allCandidates
	}

	// Collapse chunk candidates to document-level SearchHits.
	hits := collapseToDocuments(snap, candidates, extraCandidates, limit, e.embedder != nil, e.reranker != nil)

	calibrated, lowConf, reason := assessConfidence(hits, e.reranker != nil, e.lowConfidenceThreshold)
	if lowConf && len(hits) > lowConfidenceMaxHits {
		hits = hits[:lowConfidenceMaxHits]
	}

	return model.SearchResult{
		Hits:                 hits,
		ConfidenceCalibrated: calibrated,
		LowConfidence:        lowConf,
		LowConfidenceReason:  reason,
		Capabilities:         caps,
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

type docCandidateGroup struct {
	best       *fusedCandidate
	bodyChunks []model.Chunk
	hasBM25    bool
	hasVector  bool
	hasRerank  bool
}

func (g *docCandidateGroup) matchedBy() []string {
	out := make([]string, 0, 3)
	if g.hasBM25 {
		out = append(out, "bm25")
	}
	if g.hasVector {
		out = append(out, "vector")
	}
	if g.hasRerank {
		out = append(out, "rerank")
	}
	return out
}

func collapseToDocuments(
	snap *engineSnapshot,
	candidates []*fusedCandidate,
	extraCandidates []*fusedCandidate,
	limit int,
	useEmbedding bool,
	useRerank bool,
) []model.SearchHit {
	docOrder := make([]string, 0, min(limit, len(candidates)))
	groups := make(map[string]*docCandidateGroup, min(limit, len(candidates)))

	for _, c := range candidates {
		g, ok := groups[c.chunk.DocPath]
		if !ok {
			if len(docOrder) >= limit {
				continue
			}
			g = &docCandidateGroup{best: c}
			groups[c.chunk.DocPath] = g
			docOrder = append(docOrder, c.chunk.DocPath)
		}
		g.hasBM25 = g.hasBM25 || c.hasBM25
		g.hasVector = g.hasVector || c.hasVector
		g.hasRerank = g.hasRerank || c.hasRerank
		if !c.chunk.IsSummary {
			g.bodyChunks = append(g.bodyChunks, c.chunk)
		}
	}

	// Supplement body chunks from the pre-cap fused pool so long documents with
	// more than maxChunksPerDoc matching sections can still surface up to
	// maxOtherLocations additional ranges.
	for _, c := range extraCandidates {
		if c.chunk.IsSummary {
			continue
		}
		g, ok := groups[c.chunk.DocPath]
		if !ok {
			continue
		}
		g.bodyChunks = append(g.bodyChunks, c.chunk)
	}

	type lineRange struct {
		start int
		end   int
	}

	hits := make([]model.SearchHit, 0, len(docOrder))
	for _, docPath := range docOrder {
		g := groups[docPath]
		doc, _ := snap.Document(docPath)

		score := g.best.bm25Score
		if useRerank {
			score = g.best.rerankScore
		} else if useEmbedding {
			score = g.best.rrfScore
		}

		// Pick the highest-scoring body chunk as representative position; fall
		// back to the document's first body chunk in snap if only the summary
		// matched, and only to the summary chunk if the doc has no body chunks.
		var primary model.Chunk
		if len(g.bodyChunks) > 0 {
			primary = g.bodyChunks[0]
		} else if fb, ok := snap.firstBodyChunk(docPath); ok {
			primary = fb
		} else {
			primary = g.best.chunk
		}

		seenRanges := map[lineRange]struct{}{
			{start: primary.StartLine, end: primary.EndLine}: {},
		}
		var otherLocations []model.HitLocation
		for _, bc := range g.bodyChunks {
			r := lineRange{start: bc.StartLine, end: bc.EndLine}
			if _, exists := seenRanges[r]; exists {
				continue
			}
			seenRanges[r] = struct{}{}
			otherLocations = append(otherLocations, model.HitLocation{
				HeadingChain: bc.HeadingChain,
				StartLine:    bc.StartLine,
				EndLine:      bc.EndLine,
			})
			if len(otherLocations) >= maxOtherLocations {
				break
			}
		}

		hits = append(hits, model.SearchHit{
			Path:           docPath,
			Title:          doc.Title,
			Summary:        doc.Summary,
			TotalLines:     doc.TotalLines,
			HeadingChain:   primary.HeadingChain,
			StartLine:      primary.StartLine,
			EndLine:        primary.EndLine,
			Snippet:        primary.Text,
			OtherLocations: otherLocations,
			Score:          score,
			MatchedBy:      g.matchedBy(),
		})
	}

	return hits
}

func assessConfidence(hits []model.SearchHit, useRerank bool, threshold float64) (calibrated bool, lowConf bool, reason string) {
	if len(hits) == 0 {
		return useRerank, true, "no matching documents found"
	}
	if useRerank {
		if hits[0].Score < threshold {
			return true, true, fmt.Sprintf("top rerank score %.3f is below confidence threshold %.2f", hits[0].Score, threshold)
		}
		return true, false, ""
	}
	return false, false, "reranker disabled; scores are relative and not confidence-calibrated"
}
