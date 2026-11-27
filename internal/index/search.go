package index

import (
	"math"
	"sort"

	"github.com/hx652/vela/internal/model"
)

const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// HasEmbeddings reports whether the snapshot contains at least one chunk with
// a non-empty embedding vector.
func (s *Snapshot) HasEmbeddings() bool {
	return s != nil && len(s.vecEntries) > 0
}

// SearchBM25 ranks chunks against terms using standard Okapi BM25 (k1=1.2,
// b=0.75) over each chunk's canonical IndexText.
//
// Every element of terms is tokenized with Tokenize (zero query syntax; safe
// for arbitrary punctuation and CJK/ASCII text). Only chunks with a positive
// score are returned, capped to topK, with deterministic tie-breaking by
// (DocPath, Ordinal, ID) and 1-based Rank.
func (s *Snapshot) SearchBM25(terms []string, topK int) []ScoredChunk {
	// Input validation.
	if s == nil || len(s.chunks) == 0 || topK <= 0 || len(terms) == 0 || s.avgDocLen == 0 {
		return nil
	}

	seen := make(map[string]struct{})
	var queryTokens []string
	for _, term := range terms {
		for _, tok := range Tokenize(term) {
			if _, ok := seen[tok]; ok {
				continue
			}
			seen[tok] = struct{}{}
			queryTokens = append(queryTokens, tok)
		}
	}
	if len(queryTokens) == 0 {
		return nil
	}

	n := float64(len(s.chunks))
	scores := make(map[int]float64)

	for _, tok := range queryTokens {
		plist := s.postings[tok]
		if len(plist) == 0 {
			continue
		}
		df := float64(len(plist))
		// Smoothed RSJ IDF stays strictly positive even in small corpora where df > N/2.
		idf := math.Log(1.0 + (n-df+0.5)/(df+0.5))

		for _, p := range plist {
			tf := float64(p.tf)
			dl := float64(s.docLens[p.chunkIdx])
			denom := tf + bm25K1*(1.0-bm25B+bm25B*(dl/s.avgDocLen))
			scores[p.chunkIdx] += idf * (tf * (bm25K1 + 1.0)) / denom
		}
	}

	if len(scores) == 0 {
		return nil
	}

	type candidate struct {
		chunkIdx int
		score    float64
	}
	cands := make([]candidate, 0, len(scores))
	for idx, sc := range scores {
		if sc > 0 {
			cands = append(cands, candidate{chunkIdx: idx, score: sc})
		}
	}
	if len(cands) == 0 {
		return nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return chunkLess(s.chunks[cands[i].chunkIdx], s.chunks[cands[j].chunkIdx])
	})

	if len(cands) > topK {
		cands = cands[:topK]
	}

	out := make([]ScoredChunk, len(cands))
	for i, c := range cands {
		out[i] = ScoredChunk{
			Chunk: cloneChunk(s.chunks[c.chunkIdx]),
			Score: c.score,
			Rank:  i + 1,
		}
	}
	return out
}

// SearchVector ranks chunks by cosine similarity against queryVec over all
// chunks with a matching-dimension, non-zero embedding. For L2-normalized
// embeddings this is numerically equivalent to the exact dot product.
//
// Chunks without embeddings or with mismatched dimensions are skipped. Results
// are capped to topK with deterministic tie-breaking by (DocPath, Ordinal, ID)
// and 1-based Rank.
func (s *Snapshot) SearchVector(queryVec []float32, topK int) []ScoredChunk {
	// Input validation.
	if s == nil || len(s.vecEntries) == 0 || len(queryVec) == 0 || topK <= 0 {
		return nil
	}

	qNorm := l2Norm(queryVec)
	if qNorm == 0 || math.IsNaN(qNorm) || math.IsInf(qNorm, 0) {
		return nil
	}

	type candidate struct {
		chunkIdx int
		score    float64
	}
	cands := make([]candidate, 0, len(s.vecEntries))
	qDim := len(queryVec)

	for _, entry := range s.vecEntries {
		if entry.dim != qDim || entry.norm == 0 || math.IsNaN(entry.norm) || math.IsInf(entry.norm, 0) {
			continue
		}
		dot := dotProduct(queryVec, s.chunks[entry.chunkIdx].Embedding)
		score := dot / (qNorm * entry.norm)
		if math.IsNaN(score) || math.IsInf(score, 0) {
			continue
		}
		cands = append(cands, candidate{chunkIdx: entry.chunkIdx, score: score})
	}

	if len(cands) == 0 {
		return nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return chunkLess(s.chunks[cands[i].chunkIdx], s.chunks[cands[j].chunkIdx])
	})

	if len(cands) > topK {
		cands = cands[:topK]
	}

	out := make([]ScoredChunk, len(cands))
	for i, c := range cands {
		out[i] = ScoredChunk{
			Chunk: cloneChunk(s.chunks[c.chunkIdx]),
			Score: c.score,
			Rank:  i + 1,
		}
	}
	return out
}

func chunkLess(a, b model.Chunk) bool {
	if a.DocPath != b.DocPath {
		return a.DocPath < b.DocPath
	}
	if a.Ordinal != b.Ordinal {
		return a.Ordinal < b.Ordinal
	}
	return a.ID < b.ID
}

func l2Norm(v []float32) float64 {
	var sum float64
	for _, x := range v {
		fx := float64(x)
		sum += fx * fx
	}
	return math.Sqrt(sum)
}

func dotProduct(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}
