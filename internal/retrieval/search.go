package retrieval

import (
	"context"
	"fmt"
	"math"
	"sort"
)

const (
	minLegTopK  = 120
	ctxPollMask = 0xFF
)

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

type scoredChunk struct {
	chunkIdx int
	score    float64
}

type fusedCandidate struct {
	chunkIdx   int
	fusedScore float64
	fromBM25   bool
	fromVector bool
}

type docAggregate struct {
	docPath     string
	score       float64
	bestChunk   Chunk
	hasBest     bool
	repChunkIdx int
	repScore    float64
	repReranked bool
	hasRep      bool
	fromBM25    bool
	fromVector  bool
	fromRerank  bool
	fusedBody   []fusedCandidate
}

func (s *Snapshot) search(ctx context.Context, params SearchParams) (SearchOutput, error) {
	// Validate context before starting work.
	if err := ctxErr(ctx); err != nil {
		return SearchOutput{}, err
	}

	limit := normalizeLimit(params.Limit)
	legTopK := limit * 25
	if legTopK < minLegTopK {
		legTopK = minLegTopK
	}

	out := SearchOutput{
		Hits:                 []Hit{},
		ConfidenceCalibrated: params.Rerank != nil && params.RerankCalibrated,
	}

	if s == nil || s.impl == nil || len(s.impl.chunks) == 0 {
		if out.ConfidenceCalibrated {
			out.LowConfidence = true
		}
		return out, nil
	}

	impl := s.impl

	// Stage 1: BM25 recall leg.
	bm25Ranked, err := impl.bm25Recall(ctx, params.Question, params.Keywords, legTopK)
	if err != nil {
		return SearchOutput{}, err
	}

	// Stage 2: Optional vector recall leg.
	vecRanked, err := impl.vectorRecall(ctx, params.QueryVector, legTopK)
	if err != nil {
		return SearchOutput{}, err
	}

	// Stage 3: Fuse recall legs (preserving full fused pool for OtherLocations).
	fusedPool := impl.fuseRecall(bm25Ranked, vecRanked)
	if len(fusedPool) == 0 {
		if err := ctxErr(ctx); err != nil {
			return SearchOutput{}, err
		}
		if out.ConfidenceCalibrated {
			out.LowConfidence = true
		}
		return out, nil
	}

	// Stage 4: Optional rerank refinement.
	rerankRan := false
	rerankScores := make(map[int]float64)
	if params.Rerank != nil {
		if err := ctxErr(ctx); err != nil {
			return SearchOutput{}, err
		}

		rerankCands := impl.selectRerankCandidates(fusedPool)
		docs := make([]string, len(rerankCands))
		for i, c := range rerankCands {
			docs[i] = chunkIndexText(impl.chunks[c.chunkIdx])
		}

		scores, err := params.Rerank(ctx, params.Question, docs)
		if err != nil {
			return SearchOutput{}, err
		}
		if len(scores) != len(rerankCands) {
			return SearchOutput{}, fmt.Errorf("retrieval: rerank returned %d scores for %d candidates", len(scores), len(rerankCands))
		}

		rerankRan = true
		for i, c := range rerankCands {
			rerankScores[c.chunkIdx] = scores[i]
		}
	}

	// Stage 5: Aggregate chunks to document-level Hits.
	aggs := impl.aggregateDocs(fusedPool, rerankRan, rerankScores)
	sort.Slice(aggs, func(i, j int) bool {
		if aggs[i].score != aggs[j].score {
			return aggs[i].score > aggs[j].score
		}
		return chunkTieBreakLess(aggs[i].bestChunk, aggs[j].bestChunk)
	})

	if len(aggs) > limit {
		aggs = aggs[:limit]
	}

	hits := make([]Hit, 0, len(aggs))
	for _, agg := range aggs {
		hits = append(hits, impl.buildHit(agg))
	}

	// Stage 6: Calibrated low-confidence detection and hit capping.
	if out.ConfidenceCalibrated && (len(hits) == 0 || hits[0].Score < params.LowConfidenceThreshold) {
		out.LowConfidence = true
		if len(hits) > LowConfidenceMaxHits {
			hits = hits[:LowConfidenceMaxHits]
		}
	}

	if err := ctxErr(ctx); err != nil {
		return SearchOutput{}, err
	}

	out.Hits = hits
	return out, nil
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		return MaxSearchLimit
	}
	return limit
}

func (impl *snapshotImpl) bm25Recall(ctx context.Context, question string, keywords []string, topK int) ([]scoredChunk, error) {
	queryTerms := collectQueryTerms(question, keywords)
	if len(queryTerms) == 0 || impl.avgDL == 0 {
		return nil, nil
	}

	n := float64(len(impl.chunks))
	scoresByChunk := make(map[int]float64)

	for _, term := range queryTerms {
		if err := ctxErr(ctx); err != nil {
			return nil, err
		}
		plist := impl.postings[term]
		if len(plist) == 0 {
			continue
		}
		df := float64(len(plist))
		idf := math.Log(1.0 + (n-df+0.5)/(df+0.5))
		for j, p := range plist {
			if j&ctxPollMask == 0 {
				if err := ctxErr(ctx); err != nil {
					return nil, err
				}
			}
			tf := float64(p.tf)
			dl := float64(impl.docLens[p.chunkIdx])
			denom := tf + BM25K1*(1.0-BM25B+BM25B*(dl/impl.avgDL))
			scoresByChunk[p.chunkIdx] += idf * (tf * (BM25K1 + 1.0)) / denom
		}
	}

	if len(scoresByChunk) == 0 {
		return nil, nil
	}

	ranked := make([]scoredChunk, 0, len(scoresByChunk))
	for idx, score := range scoresByChunk {
		if score > 0 {
			ranked = append(ranked, scoredChunk{chunkIdx: idx, score: score})
		}
	}
	sortScoredChunks(ranked, impl.chunks)
	if len(ranked) > topK {
		ranked = ranked[:topK]
	}
	return ranked, nil
}

func collectQueryTerms(question string, keywords []string) []string {
	seen := make(map[string]struct{})
	var terms []string

	addText := func(text string) {
		for _, tok := range tokenize(text) {
			if _, ok := seen[tok]; ok {
				continue
			}
			seen[tok] = struct{}{}
			terms = append(terms, tok)
		}
	}

	addText(question)
	for _, kw := range keywords {
		addText(kw)
	}
	return terms
}

func (impl *snapshotImpl) vectorRecall(ctx context.Context, queryVec []float32, topK int) ([]scoredChunk, error) {
	qDim := len(queryVec)
	if qDim == 0 {
		return nil, nil
	}

	var qNormSq float64
	for _, v := range queryVec {
		fv := float64(v)
		qNormSq += fv * fv
	}
	qNorm := math.Sqrt(qNormSq)
	if qNorm == 0 || math.IsNaN(qNorm) || math.IsInf(qNorm, 0) {
		return nil, nil
	}

	var ranked []scoredChunk
	for i := range impl.chunks {
		if i&ctxPollMask == 0 {
			if err := ctxErr(ctx); err != nil {
				return nil, err
			}
		}
		vec := impl.chunks[i].Vector
		if len(vec) != qDim {
			continue
		}
		var dot, cNormSq float64
		for j := 0; j < qDim; j++ {
			qv := float64(queryVec[j])
			cv := float64(vec[j])
			dot += qv * cv
			cNormSq += cv * cv
		}
		cNorm := math.Sqrt(cNormSq)
		if cNorm == 0 {
			continue
		}
		cos := dot / (qNorm * cNorm)
		if cos > 0 && !math.IsNaN(cos) && !math.IsInf(cos, 0) {
			ranked = append(ranked, scoredChunk{chunkIdx: i, score: cos})
		}
	}

	sortScoredChunks(ranked, impl.chunks)
	if len(ranked) > topK {
		ranked = ranked[:topK]
	}
	return ranked, nil
}

func (impl *snapshotImpl) fuseRecall(bm25Ranked, vecRanked []scoredChunk) []fusedCandidate {
	hasBM25 := len(bm25Ranked) > 0
	hasVec := len(vecRanked) > 0
	if !hasBM25 && !hasVec {
		return nil
	}

	byChunk := make(map[int]*fusedCandidate, len(bm25Ranked)+len(vecRanked))

	if hasBM25 && hasVec {
		for rank, sc := range bm25Ranked {
			c := &fusedCandidate{
				chunkIdx:   sc.chunkIdx,
				fusedScore: 1.0 / (RRFK + float64(rank+1)),
				fromBM25:   true,
			}
			byChunk[sc.chunkIdx] = c
		}
		for rank, sc := range vecRanked {
			contrib := 1.0 / (RRFK + float64(rank+1))
			if c, ok := byChunk[sc.chunkIdx]; ok {
				c.fusedScore += contrib
				c.fromVector = true
			} else {
				byChunk[sc.chunkIdx] = &fusedCandidate{
					chunkIdx:   sc.chunkIdx,
					fusedScore: contrib,
					fromVector: true,
				}
			}
		}
	} else if hasBM25 {
		for _, sc := range bm25Ranked {
			byChunk[sc.chunkIdx] = &fusedCandidate{
				chunkIdx:   sc.chunkIdx,
				fusedScore: sc.score,
				fromBM25:   true,
			}
		}
	} else {
		for _, sc := range vecRanked {
			byChunk[sc.chunkIdx] = &fusedCandidate{
				chunkIdx:   sc.chunkIdx,
				fusedScore: sc.score,
				fromVector: true,
			}
		}
	}

	pool := make([]fusedCandidate, 0, len(byChunk))
	for _, c := range byChunk {
		pool = append(pool, *c)
	}
	sort.Slice(pool, func(i, j int) bool {
		if pool[i].fusedScore != pool[j].fusedScore {
			return pool[i].fusedScore > pool[j].fusedScore
		}
		return chunkTieBreakLess(impl.chunks[pool[i].chunkIdx], impl.chunks[pool[j].chunkIdx])
	})
	return pool
}

func (impl *snapshotImpl) selectRerankCandidates(fusedPool []fusedCandidate) []fusedCandidate {
	bodyPerDoc := make(map[string]int)
	selected := make([]fusedCandidate, 0, min(len(fusedPool), RerankMaxCandidates))

	for _, cand := range fusedPool {
		if len(selected) >= RerankMaxCandidates {
			break
		}
		ch := impl.chunks[cand.chunkIdx]
		if !ch.IsSummary {
			if bodyPerDoc[ch.DocPath] >= RerankMaxPerDoc {
				continue
			}
			bodyPerDoc[ch.DocPath]++
		}
		selected = append(selected, cand)
	}
	return selected
}

func (impl *snapshotImpl) aggregateDocs(
	fusedPool []fusedCandidate,
	rerankRan bool,
	rerankScores map[int]float64,
) []*docAggregate {
	byDoc := make(map[string]*docAggregate)

	for _, cand := range fusedPool {
		ch := impl.chunks[cand.chunkIdx]
		rScore, wasReranked := rerankScores[cand.chunkIdx]

		agg, ok := byDoc[ch.DocPath]
		if !ok {
			agg = &docAggregate{
				docPath:     ch.DocPath,
				repChunkIdx: -1,
			}
			byDoc[ch.DocPath] = agg
		}

		if cand.fromBM25 {
			agg.fromBM25 = true
		}
		if cand.fromVector {
			agg.fromVector = true
		}
		if wasReranked {
			agg.fromRerank = true
		}
		if !ch.IsSummary {
			agg.fusedBody = append(agg.fusedBody, cand)
		}

		// Update document-level score (may come from IsSummary pseudo-chunk).
		if rerankRan {
			if wasReranked {
				if !agg.hasBest || rScore > agg.score || (rScore == agg.score && chunkTieBreakLess(ch, agg.bestChunk)) {
					agg.hasBest = true
					agg.score = rScore
					agg.bestChunk = ch
				}
			}
		} else {
			if !agg.hasBest || cand.fusedScore > agg.score || (cand.fusedScore == agg.score && chunkTieBreakLess(ch, agg.bestChunk)) {
				agg.hasBest = true
				agg.score = cand.fusedScore
				agg.bestChunk = ch
			}
		}

		// Update representative body chunk (never IsSummary).
		if !ch.IsSummary {
			if rerankRan && wasReranked {
				if !agg.hasRep || !agg.repReranked || rScore > agg.repScore || (rScore == agg.repScore && chunkTieBreakLess(ch, impl.chunks[agg.repChunkIdx])) {
					agg.hasRep = true
					agg.repReranked = true
					agg.repScore = rScore
					agg.repChunkIdx = cand.chunkIdx
				}
			} else if !agg.repReranked {
				if !agg.hasRep || cand.fusedScore > agg.repScore || (cand.fusedScore == agg.repScore && chunkTieBreakLess(ch, impl.chunks[agg.repChunkIdx])) {
					agg.hasRep = true
					agg.repScore = cand.fusedScore
					agg.repChunkIdx = cand.chunkIdx
				}
			}
		}
	}

	result := make([]*docAggregate, 0, len(byDoc))
	for _, agg := range byDoc {
		if rerankRan && !agg.hasBest {
			continue
		}
		result = append(result, agg)
	}
	return result
}

func (impl *snapshotImpl) buildHit(agg *docAggregate) Hit {
	doc := impl.docsByPath[agg.docPath]
	hit := Hit{
		Path:       agg.docPath,
		Title:      doc.Title,
		Summary:    doc.Summary,
		TotalLines: doc.TotalLines,
		Score:      agg.score,
	}

	repIdx := agg.repChunkIdx
	if repIdx < 0 {
		if firstIdx, ok := impl.firstBodyChunkByDoc[agg.docPath]; ok {
			repIdx = firstIdx
		}
	}
	if repIdx >= 0 {
		rep := impl.chunks[repIdx]
		hit.HeadingChain = rep.HeadingChain
		hit.StartLine = rep.StartLine
		hit.EndLine = rep.EndLine
		hit.Snippet = rep.Text
	}

	// Build OtherLocations from the full fused pool, excluding the representative chunk.
	if len(agg.fusedBody) > 0 {
		others := make([]fusedCandidate, 0, len(agg.fusedBody))
		for _, cand := range agg.fusedBody {
			if cand.chunkIdx == repIdx {
				continue
			}
			others = append(others, cand)
		}
		sort.Slice(others, func(i, j int) bool {
			if others[i].fusedScore != others[j].fusedScore {
				return others[i].fusedScore > others[j].fusedScore
			}
			ci := impl.chunks[others[i].chunkIdx]
			cj := impl.chunks[others[j].chunkIdx]
			if ci.StartLine != cj.StartLine {
				return ci.StartLine < cj.StartLine
			}
			if ci.EndLine != cj.EndLine {
				return ci.EndLine < cj.EndLine
			}
			return chunkTieBreakLess(ci, cj)
		})
		if len(others) > MaxOtherLocations {
			others = others[:MaxOtherLocations]
		}
		if len(others) > 0 {
			hit.OtherLocations = make([]OtherLocation, len(others))
			for i, cand := range others {
				ch := impl.chunks[cand.chunkIdx]
				hit.OtherLocations[i] = OtherLocation{
					HeadingChain: ch.HeadingChain,
					StartLine:    ch.StartLine,
					EndLine:      ch.EndLine,
				}
			}
		}
	}

	matchedBy := make([]string, 0, 3)
	if agg.fromBM25 {
		matchedBy = append(matchedBy, "bm25")
	}
	if agg.fromVector {
		matchedBy = append(matchedBy, "vector")
	}
	if agg.fromRerank {
		matchedBy = append(matchedBy, "rerank")
	}
	hit.MatchedBy = matchedBy

	return hit
}

func sortScoredChunks(items []scoredChunk, chunks []Chunk) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return chunkTieBreakLess(chunks[items[i].chunkIdx], chunks[items[j].chunkIdx])
	})
}

func chunkTieBreakLess(a, b Chunk) bool {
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
