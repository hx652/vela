package retrieval

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/hx652/vela/internal/infer"
)

const (
	rrfK = 60.0

	// Per-document body chunk quota when selecting rerank candidates.
	// Summary pseudo-chunks never consume this body quota.
	rerankPerDocBodyQuota = 3

	minVectorTopK        = 200
	minRerankCandidates  = 60
	maxSnippetRunes      = 240
	maxOtherLocationsCap = 50
)

func pipelineMode(useVector, useRerank bool) string {
	switch {
	case useVector && useRerank:
		return "hybrid+rerank"
	case useVector:
		return "hybrid"
	case useRerank:
		return "bm25+rerank"
	default:
		return "bm25"
	}
}

func sigmoid(x float64) float64 {
	if x >= 0 {
		return 1.0 / (1.0 + math.Exp(-x))
	}
	e := math.Exp(x)
	return e / (1.0 + e)
}

func search(ctx context.Context, data *SearchData, req SearchRequest, embedder infer.Embedder, reranker infer.Reranker) (SearchResult, error) {
	// Input validation.
	if ctx == nil {
		return SearchResult{}, fmt.Errorf("%w: nil context", ErrInvalidRequest)
	}
	if strings.TrimSpace(req.Question) == "" {
		return SearchResult{}, fmt.Errorf("%w: question must be non-empty", ErrInvalidRequest)
	}
	effectiveLimit := DefaultSearchLimit
	if req.Limit != nil {
		if *req.Limit <= 0 {
			return SearchResult{}, fmt.Errorf("%w: limit must be >= 1, got %d", ErrInvalidRequest, *req.Limit)
		}
		effectiveLimit = *req.Limit
		if effectiveLimit > MaxSearchLimit {
			effectiveLimit = MaxSearchLimit
		}
	}

	if data == nil || data.numChunks == 0 {
		return SearchResult{
			Hits:                 []SearchHit{},
			Mode:                 "bm25",
			ConfidenceCalibrated: false,
			LowConfidence:        false,
		}, nil
	}
	if err := ctx.Err(); err != nil {
		return SearchResult{}, err
	}

	useVector := embedder != nil && embedder.Enabled() && data.vectorDim > 0
	useRerank := reranker != nil && reranker.Enabled()

	perLegCap := max(minVectorTopK, effectiveLimit*10)

	var (
		bm25Hits []scoredChunk
		vecHits  []scoredChunk
	)

	if useVector {
		peerCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var (
			vecErr error
			wg     sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			qVec, err := embedder.EmbedQuery(peerCtx, req.Question)
			if err != nil {
				vecErr = err
				cancel()
				return
			}
			if len(qVec) != data.vectorDim {
				vecErr = fmt.Errorf("retrieval: query vector dimension %d does not match index dimension %d", len(qVec), data.vectorDim)
				cancel()
				return
			}
			for _, v := range qVec {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					vecErr = errors.New("retrieval: query vector contains non-finite value")
					cancel()
					return
				}
			}
			vecHits = data.vectorSearch(peerCtx, qVec, perLegCap)
		}()

		bm25Hits = data.bm25Search(peerCtx, req.Question, req.Keywords)
		wg.Wait()

		if vecErr != nil {
			return SearchResult{}, vecErr
		}
		if err := ctx.Err(); err != nil {
			return SearchResult{}, err
		}
	} else {
		bm25Hits = data.bm25Search(ctx, req.Question, req.Keywords)
		if err := ctx.Err(); err != nil {
			return SearchResult{}, err
		}
	}

	// Monotonic RRF fusion preserving the full fused pool for OtherLocations
	// and fallback body chunk selection.
	fused, rrfByChunk := fuseRRF(bm25Hits, vecHits)
	if len(fused) == 0 {
		return SearchResult{
			Hits:                 []SearchHit{},
			Mode:                 pipelineMode(useVector, false),
			ConfidenceCalibrated: false,
			LowConfidence:        false,
		}, nil
	}

	// Optional cross-encoder reranking with per-doc body chunk quota.
	var (
		confidenceCalibrated bool
		rerankByChunk        map[uint32]float64
	)
	if useRerank {
		rerankMax := max(minRerankCandidates, effectiveLimit*6)
		candidates := data.selectRerankCandidates(fused, rerankMax)
		if len(candidates) > 0 {
			docs := make([]string, len(candidates))
			for i, cid := range candidates {
				docs[i] = data.chunkText(cid)
			}
			scores, err := reranker.Rerank(ctx, req.Question, docs)
			if err != nil {
				return SearchResult{}, err
			}
			if err := ctx.Err(); err != nil {
				return SearchResult{}, err
			}
			rerankByChunk, err = validateAndNormalizeRerank(scores, candidates)
			if err != nil {
				return SearchResult{}, err
			}
			confidenceCalibrated = true
		}
	}

	// Aggregate to document-level hits with strict body-only display evidence.
	hits := data.aggregateHits(fused, rrfByChunk, rerankByChunk, confidenceCalibrated, req.Question, req.Keywords)
	if len(hits) == 0 {
		return SearchResult{
			Hits:                 []SearchHit{},
			Mode:                 pipelineMode(useVector, confidenceCalibrated),
			ConfidenceCalibrated: false,
			LowConfidence:        false,
		}, nil
	}

	lowConfidence := confidenceCalibrated && hits[0].Score < LowConfidenceThreshold
	capHits := effectiveLimit
	if lowConfidence && LowConfidenceMaxHits < capHits {
		capHits = LowConfidenceMaxHits
	}
	if capHits < len(hits) {
		hits = hits[:capHits]
	}

	return SearchResult{
		Hits:                 hits,
		Mode:                 pipelineMode(useVector, confidenceCalibrated),
		ConfidenceCalibrated: confidenceCalibrated,
		LowConfidence:        lowConfidence,
	}, nil
}

func (d *SearchData) vectorSearch(ctx context.Context, query []float32, topK int) []scoredChunk {
	if d.vectorDim == 0 || d.numChunks == 0 || topK <= 0 {
		return nil
	}
	dim := d.vectorDim
	_ = query[dim-1]

	all := make([]scoredChunk, 0, d.numChunks)
	for cid := 0; cid < d.numChunks; cid++ {
		if cid&1023 == 0 && ctx.Err() != nil {
			return nil
		}
		v := d.vectors[cid*dim : (cid+1)*dim]
		_ = v[dim-1]
		var sum float64
		j := 0
		for ; j+3 < dim; j += 4 {
			sum += float64(v[j])*float64(query[j]) +
				float64(v[j+1])*float64(query[j+1]) +
				float64(v[j+2])*float64(query[j+2]) +
				float64(v[j+3])*float64(query[j+3])
		}
		for ; j < dim; j++ {
			sum += float64(v[j]) * float64(query[j])
		}
		all = append(all, scoredChunk{chunkID: uint32(cid), score: sum})
	}

	slices.SortFunc(all, func(a, b scoredChunk) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.chunkID, b.chunkID)
	})
	if topK < len(all) {
		return all[:topK]
	}
	return all
}

func fuseRRF(lists ...[]scoredChunk) ([]scoredChunk, map[uint32]float64) {
	total := 0
	for _, list := range lists {
		total += len(list)
	}
	if total == 0 {
		return nil, nil
	}

	scores := make(map[uint32]float64, total)
	for _, list := range lists {
		for rank, sc := range list {
			scores[sc.chunkID] += 1.0 / (rrfK + float64(rank+1))
		}
	}

	fused := make([]scoredChunk, 0, len(scores))
	for cid, sc := range scores {
		fused = append(fused, scoredChunk{chunkID: cid, score: sc})
	}
	slices.SortFunc(fused, func(a, b scoredChunk) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.chunkID, b.chunkID)
	})
	return fused, scores
}

// selectRerankCandidates selects up to maxTotal candidates from fused,
// enforcing rerankPerDocBodyQuota strictly on body chunks so summary
// pseudo-chunks never consume a document's body quota. Documents with zero
// body chunks are skipped because they can never be returned as hits.
func (d *SearchData) selectRerankCandidates(fused []scoredChunk, maxTotal int) []uint32 {
	if maxTotal <= 0 {
		return nil
	}
	selected := make([]uint32, 0, min(len(fused), maxTotal))
	bodyCounts := make(map[uint32]int)

	for _, sc := range fused {
		if len(selected) >= maxTotal {
			break
		}
		docIdx := d.chunkDoc[sc.chunkID]
		if d.docs[docIdx].firstBodyIdx < 0 {
			continue
		}
		if d.isSummary(sc.chunkID) {
			selected = append(selected, sc.chunkID)
			continue
		}
		if bodyCounts[docIdx] >= rerankPerDocBodyQuota {
			continue
		}
		bodyCounts[docIdx]++
		selected = append(selected, sc.chunkID)
	}
	return selected
}

func validateAndNormalizeRerank(scores []infer.RerankScore, candidates []uint32) (map[uint32]float64, error) {
	// Validate reranker response integrity.
	if len(scores) != len(candidates) {
		return nil, fmt.Errorf("retrieval: reranker returned %d scores for %d candidates", len(scores), len(candidates))
	}
	seen := make([]bool, len(candidates))
	out := make(map[uint32]float64, len(candidates))
	for _, s := range scores {
		if s.Index < 0 || s.Index >= len(candidates) {
			return nil, fmt.Errorf("retrieval: reranker returned out-of-range index %d", s.Index)
		}
		if seen[s.Index] {
			return nil, fmt.Errorf("retrieval: reranker returned duplicate index %d", s.Index)
		}
		if math.IsNaN(s.RawScore) || math.IsInf(s.RawScore, 0) {
			return nil, fmt.Errorf("retrieval: reranker returned non-finite score for index %d", s.Index)
		}
		seen[s.Index] = true
		out[candidates[s.Index]] = sigmoid(s.RawScore)
	}
	return out, nil
}

func (d *SearchData) aggregateHits(
	fused []scoredChunk,
	rrfByChunk map[uint32]float64,
	rerankByChunk map[uint32]float64,
	confidenceCalibrated bool,
	question string,
	keywords []string,
) []SearchHit {
	type docAgg struct {
		docIdx       uint32
		docPath      string
		score        float64
		bestBodyID   int32 // best-scoring body chunk in the active scoring scale, or -1
		bestBodySc   float64
		bestBodyRRF  float64
		fusedBodies  []uint32 // all body chunks of this doc in fused order
		rerankBodies []scoredChunk
	}

	byDoc := make(map[uint32]*docAgg)
	getAgg := func(docIdx uint32) *docAgg {
		agg, ok := byDoc[docIdx]
		if !ok {
			agg = &docAgg{
				docIdx:     docIdx,
				docPath:    d.docPath(docIdx),
				score:      math.Inf(-1),
				bestBodyID: -1,
			}
			byDoc[docIdx] = agg
		}
		return agg
	}

	// Collect all body chunks from the full fused pool (never summaries).
	for _, sc := range fused {
		docIdx := d.chunkDoc[sc.chunkID]
		if d.docs[docIdx].firstBodyIdx < 0 {
			continue
		}
		if !confidenceCalibrated {
			agg := getAgg(docIdx)
			if sc.score > agg.score {
				agg.score = sc.score
			}
			if !d.isSummary(sc.chunkID) {
				agg.fusedBodies = append(agg.fusedBodies, sc.chunkID)
				if agg.bestBodyID < 0 || d.betterBody(sc.chunkID, sc.score, sc.score, uint32(agg.bestBodyID), agg.bestBodySc, agg.bestBodyRRF) {
					agg.bestBodyID = int32(sc.chunkID)
					agg.bestBodySc = sc.score
					agg.bestBodyRRF = sc.score
				}
			}
			continue
		}

		// When calibrated, preserve fused body chunks only for docs admitted to rerank.
		if _, ok := rerankByChunk[sc.chunkID]; ok {
			agg := getAgg(docIdx)
			rScore := rerankByChunk[sc.chunkID]
			if rScore > agg.score {
				agg.score = rScore
			}
			if !d.isSummary(sc.chunkID) {
				agg.rerankBodies = append(agg.rerankBodies, scoredChunk{chunkID: sc.chunkID, score: rScore})
				if agg.bestBodyID < 0 || d.betterBody(sc.chunkID, rScore, sc.score, uint32(agg.bestBodyID), agg.bestBodySc, agg.bestBodyRRF) {
					agg.bestBodyID = int32(sc.chunkID)
					agg.bestBodySc = rScore
					agg.bestBodyRRF = sc.score
				}
			}
		}
	}

	if confidenceCalibrated {
		// Second pass over full fused pool to attach sibling body chunks for
		// OtherLocations and fallback anchor selection.
		for _, sc := range fused {
			docIdx := d.chunkDoc[sc.chunkID]
			agg, ok := byDoc[docIdx]
			if !ok || d.isSummary(sc.chunkID) {
				continue
			}
			agg.fusedBodies = append(agg.fusedBodies, sc.chunkID)
		}
	}

	if len(byDoc) == 0 {
		return nil
	}

	aggs := make([]*docAgg, 0, len(byDoc))
	for _, agg := range byDoc {
		aggs = append(aggs, agg)
	}
	slices.SortFunc(aggs, func(a, b *docAgg) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.docPath, b.docPath)
	})

	queryTerms := collectSnippetTerms(question, keywords)
	hits := make([]SearchHit, 0, len(aggs))

	for _, agg := range aggs {
		var anchorBodyID uint32
		switch {
		case agg.bestBodyID >= 0:
			anchorBodyID = uint32(agg.bestBodyID)
		case len(agg.fusedBodies) > 0:
			anchorBodyID = agg.fusedBodies[0]
		default:
			anchorBodyID = uint32(d.docs[agg.docIdx].firstBodyIdx)
		}

		anchor := d.bodyLocation(anchorBodyID)
		snippet := extractSnippet(d.chunkText(anchorBodyID), queryTerms)

		var others []Location
		seenLoc := make(map[Location]struct{}, 4)
		seenLoc[anchor] = struct{}{}
		addOther := func(bodyID uint32) {
			if bodyID == anchorBodyID || len(others) >= maxOtherLocationsCap {
				return
			}
			loc := d.bodyLocation(bodyID)
			if _, dup := seenLoc[loc]; dup {
				return
			}
			seenLoc[loc] = struct{}{}
			others = append(others, loc)
		}

		if len(agg.rerankBodies) > 0 {
			slices.SortFunc(agg.rerankBodies, func(a, b scoredChunk) int {
				if c := cmp.Compare(b.score, a.score); c != 0 {
					return c
				}
				if c := cmp.Compare(rrfByChunk[b.chunkID], rrfByChunk[a.chunkID]); c != 0 {
					return c
				}
				return cmp.Compare(d.bodyMeta[a.chunkID].ordinal, d.bodyMeta[b.chunkID].ordinal)
			})
			for _, rb := range agg.rerankBodies {
				addOther(rb.chunkID)
			}
		}
		for _, fb := range agg.fusedBodies {
			addOther(fb)
		}

		hits = append(hits, SearchHit{
			Path:           agg.docPath,
			Title:          d.docTitle(agg.docIdx),
			Score:          agg.score,
			Anchor:         anchor,
			OtherLocations: others,
			Snippet:        snippet,
		})
	}
	return hits
}

func (d *SearchData) betterBody(aID uint32, aScore, aRRF float64, bID uint32, bScore, bRRF float64) bool {
	if aScore != bScore {
		return aScore > bScore
	}
	if aRRF != bRRF {
		return aRRF > bRRF
	}
	return d.bodyMeta[aID].ordinal < d.bodyMeta[bID].ordinal
}

func collectSnippetTerms(question string, keywords []string) []string {
	seen := make(map[string]struct{})
	var terms []string
	var scratch []byte
	add := func(text string) {
		scratch = tokenize(text, scratch, func(tok []byte) {
			s := string(tok)
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				terms = append(terms, s)
			}
		})
	}
	add(question)
	for _, kw := range keywords {
		add(kw)
	}
	return terms
}

// extractSnippet collapses whitespace and returns a rune-safe window of at
// most maxSnippetRunes from the exact selected body chunk text. When a query
// term appears past the opening window, the slice centers on the earliest match.
func extractSnippet(text string, queryTerms []string) string {
	collapsed := collapseWhitespace(text)
	if collapsed == "" {
		return ""
	}
	if utf8.RuneCountInString(collapsed) <= maxSnippetRunes {
		return collapsed
	}

	lower := strings.ToLower(collapsed)
	bestByte := -1
	for _, term := range queryTerms {
		if idx := strings.Index(lower, term); idx >= 0 && (bestByte < 0 || idx < bestByte) {
			bestByte = idx
		}
	}

	runes := []rune(collapsed)
	start := 0
	if bestByte >= 0 {
		matchRune := utf8.RuneCountInString(lower[:bestByte])
		if matchRune > maxSnippetRunes/2 {
			start = matchRune - maxSnippetRunes/3
		}
	}
	if start+maxSnippetRunes > len(runes) {
		start = len(runes) - maxSnippetRunes
	}
	if start < 0 {
		start = 0
	}
	end := min(len(runes), start+maxSnippetRunes)

	var b strings.Builder
	if start > 0 {
		b.WriteString("...")
	}
	b.WriteString(string(runes[start:end]))
	if end < len(runes) {
		b.WriteString("...")
	}
	return b.String()
}

func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	out := b.String()
	return strings.TrimSuffix(out, " ")
}
