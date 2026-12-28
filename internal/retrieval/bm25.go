package retrieval

import (
	"cmp"
	"context"
	"math"
	"slices"
)

const (
	bm25K1 = 1.2
	bm25B  = 0.75

	// Weight boost applied to terms originating from SearchRequest.Keywords.
	keywordTermBoost = 1.5
)

// posting is one entry in the flat CSR BM25 inverted index.
type posting struct {
	chunkID uint32
	tf      uint32
}

// termSpan locates one term's contiguous posting slice within SearchData.postings.
type termSpan struct {
	start uint32
	count uint32
}

// bm25IDF computes the smoothed non-negative IDF so small KBs never produce
// negative IDF values (even when df == N == 1).
func bm25IDF(totalDocs, df int) float64 {
	return math.Log(1.0 + (float64(totalDocs)-float64(df)+0.5)/(float64(df)+0.5))
}

type scoredChunk struct {
	chunkID uint32
	score   float64
}

func (d *SearchData) bm25Search(ctx context.Context, question string, keywords []string) []scoredChunk {
	if d.numChunks == 0 || len(d.vocab) == 0 {
		return nil
	}

	qWeights := make(map[uint32]float64)
	var scratch []byte
	addQueryText := func(text string, weight float64) {
		scratch = tokenize(text, scratch, func(tok []byte) {
			if id, ok := d.vocab[string(tok)]; ok {
				qWeights[id] += weight
			}
		})
	}

	addQueryText(question, 1.0)
	for _, kw := range keywords {
		addQueryText(kw, keywordTermBoost)
	}
	if len(qWeights) == 0 {
		return nil
	}

	var totalPostings int
	for tid := range qWeights {
		totalPostings += int(d.termSpans[tid].count)
	}
	if totalPostings == 0 {
		return nil
	}

	var results []scoredChunk
	if totalPostings*4 < d.numChunks {
		acc := make(map[uint32]float64, totalPostings)
		var iter int
		for tid, qw := range qWeights {
			span := d.termSpans[tid]
			idf := bm25IDF(d.numChunks, int(span.count))
			plist := d.postings[span.start : span.start+span.count]
			for _, p := range plist {
				iter++
				if iter&1023 == 0 && ctx.Err() != nil {
					return nil
				}
				acc[p.chunkID] += qw * idf * bm25TFScore(float64(p.tf), float64(d.chunkLen[p.chunkID]), d.avgDL)
			}
		}
		results = make([]scoredChunk, 0, len(acc))
		for cid, sc := range acc {
			if sc > 0 {
				results = append(results, scoredChunk{chunkID: cid, score: sc})
			}
		}
	} else {
		scores := make([]float64, d.numChunks)
		touched := make([]uint32, 0, min(d.numChunks, totalPostings))
		var iter int
		for tid, qw := range qWeights {
			span := d.termSpans[tid]
			idf := bm25IDF(d.numChunks, int(span.count))
			plist := d.postings[span.start : span.start+span.count]
			for _, p := range plist {
				iter++
				if iter&1023 == 0 && ctx.Err() != nil {
					return nil
				}
				if scores[p.chunkID] == 0 {
					touched = append(touched, p.chunkID)
				}
				scores[p.chunkID] += qw * idf * bm25TFScore(float64(p.tf), float64(d.chunkLen[p.chunkID]), d.avgDL)
			}
		}
		results = make([]scoredChunk, 0, len(touched))
		for _, cid := range touched {
			if sc := scores[cid]; sc > 0 {
				results = append(results, scoredChunk{chunkID: cid, score: sc})
			}
		}
	}

	slices.SortFunc(results, func(a, b scoredChunk) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.chunkID, b.chunkID)
	})
	return results
}

func bm25TFScore(tf, dl, avgDL float64) float64 {
	if avgDL <= 0 {
		return 0
	}
	return (tf * (bm25K1 + 1.0)) / (tf + bm25K1*(1.0-bm25B+bm25B*dl/avgDL))
}
