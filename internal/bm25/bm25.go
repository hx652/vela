package bm25

import (
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hx652/vela/internal/model"
)

const (
	bm25K1                    = 1.2
	bm25B                     = 0.75
	defaultSearchLimit        = 10
	lowConfidenceMaxHits      = 3
	lowConfidenceScoreFloor   = 0.5
	lowConfidenceMinCorpusN   = 4
	lowConfidenceMinCoverage  = 0.25
	defaultSnippetMaxRunes    = 200
	hintNoHits                = "知识库中未找到与查询相关的内容，该问题的答案可能不在当前知识库中。"
	hintLowRelevance          = "检索结果相关性较低，以下为最接近的少量候选片段，问题的答案可能不在当前知识库中。"
	hintEmptyQuery            = "查询未包含有效检索词，无法在知识库中匹配相关内容。"
	hintEmptyIndex            = "当前知识库索引为空，尚未同步任何文档。"
)

type posting struct {
	docIdx int
	tf     int
}

type indexedChunk struct {
	chunk  model.Chunk
	title  string
	length int
}

// Index is an immutable, in-memory BM25 inverted index over document chunks.
// Because Index is never mutated after Build returns, Search is safe for concurrent
// calls from multiple goroutines without locking.
type Index struct {
	docs     []indexedChunk
	postings map[string][]posting
	avgDL    float64
}

// ScoredChunk pairs a matched chunk with its document title, BM25 relevance score,
// and the deduplicated query terms that matched it.
type ScoredChunk struct {
	Chunk        model.Chunk
	Title        string
	Score        float64
	MatchedTerms []string
}

// SearchResult holds ranked, document-deduplicated search hits together with a
// low-confidence signal for the caller.
type SearchResult struct {
	Hits              []ScoredChunk
	LowConfidence     bool
	LowConfidenceHint string
}

// Build constructs an immutable BM25 Index from chunks and a map of DocPath to document title.
// Each chunk is indexed over the concatenation: docTitle + "\n" + chunk.HeadingPath + "\n" + chunk.Content.
// Passing nil or an empty slice produces a valid empty Index.
func Build(chunks []model.Chunk, docTitles map[string]string) *Index {
	if len(chunks) == 0 {
		return &Index{}
	}

	docs := make([]indexedChunk, len(chunks))
	postings := make(map[string][]posting)
	totalLen := 0

	for i, ch := range chunks {
		title := docTitles[ch.DocPath]
		text := title + "\n" + ch.HeadingPath + "\n" + ch.Content
		tokens := Tokenize(text)

		docs[i] = indexedChunk{
			chunk:  ch,
			title:  title,
			length: len(tokens),
		}
		totalLen += len(tokens)

		if len(tokens) == 0 {
			continue
		}
		tfMap := make(map[string]int, len(tokens))
		for _, tok := range tokens {
			tfMap[tok]++
		}
		for term, tf := range tfMap {
			postings[term] = append(postings[term], posting{docIdx: i, tf: tf})
		}
	}

	avgDL := float64(totalLen) / float64(len(chunks))
	return &Index{
		docs:     docs,
		postings: postings,
		avgDL:    avgDL,
	}
}

// Search queries the index using plain natural-language text (question) and optional
// plain keywords. Inputs are tokenized via Tokenize and are never parsed as query syntax.
//
// Behavior:
//   - Defaults limit to 10 when limit <= 0.
//   - Scores matching chunks using standard BM25 (k1=1.2, b=0.75) with smooth IDF
//     log((N - df + 0.5)/(df + 0.5) + 1).
//   - Deduplicates hits by DocPath, keeping the single highest-scoring chunk per document.
//   - Sets LowConfidence=true with a Chinese LowConfidenceHint when the index is empty,
//     the query yields no tokens, no chunks match, or the top match is weak (low score on
//     a non-trivial corpus or very few query terms matched). In the weak-match case, returns
//     at most min(limit, 3) closest hits so the caller retains final judgment.
func (idx *Index) Search(question string, keywords []string, limit int) SearchResult {
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if idx == nil || len(idx.docs) == 0 {
		return SearchResult{
			LowConfidence:     true,
			LowConfidenceHint: hintEmptyIndex,
		}
	}

	queryTerms := collectQueryTerms(question, keywords)
	if len(queryTerms) == 0 {
		return SearchResult{
			LowConfidence:     true,
			LowConfidenceHint: hintEmptyQuery,
		}
	}

	n := float64(len(idx.docs))
	avgDL := idx.avgDL
	if avgDL == 0 {
		avgDL = 1
	}

	type accum struct {
		score        float64
		matchedTerms []string
	}
	scores := make(map[int]*accum)

	for _, term := range queryTerms {
		plist := idx.postings[term]
		if len(plist) == 0 {
			continue
		}
		df := float64(len(plist))
		idf := math.Log((n-df+0.5)/(df+0.5) + 1.0)

		for _, p := range plist {
			dl := float64(idx.docs[p.docIdx].length)
			tf := float64(p.tf)
			tfNorm := (tf * (bm25K1 + 1.0)) / (tf + bm25K1*(1.0-bm25B+bm25B*(dl/avgDL)))

			acc := scores[p.docIdx]
			if acc == nil {
				acc = &accum{}
				scores[p.docIdx] = acc
			}
			acc.score += idf * tfNorm
			acc.matchedTerms = append(acc.matchedTerms, term)
		}
	}

	if len(scores) == 0 {
		return SearchResult{
			LowConfidence:     true,
			LowConfidenceHint: hintNoHits,
		}
	}

	candidates := make([]ScoredChunk, 0, len(scores))
	for docIdx, acc := range scores {
		d := idx.docs[docIdx]
		candidates = append(candidates, ScoredChunk{
			Chunk:        d.chunk,
			Title:        d.title,
			Score:        acc.score,
			MatchedTerms: acc.matchedTerms,
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		if candidates[i].Chunk.DocPath != candidates[j].Chunk.DocPath {
			return candidates[i].Chunk.DocPath < candidates[j].Chunk.DocPath
		}
		return candidates[i].Chunk.ChunkIndex < candidates[j].Chunk.ChunkIndex
	})

	// Deduplicate by DocPath, preserving the highest-scoring chunk per document.
	seenDocs := make(map[string]struct{}, len(candidates))
	deduped := make([]ScoredChunk, 0, min(limit, len(candidates)))
	for _, cand := range candidates {
		if _, exists := seenDocs[cand.Chunk.DocPath]; exists {
			continue
		}
		seenDocs[cand.Chunk.DocPath] = struct{}{}
		deduped = append(deduped, cand)
		if len(deduped) >= limit {
			break
		}
	}

	lowConf := isLowConfidence(len(idx.docs), len(queryTerms), deduped[0])
	if lowConf {
		capLimit := min(limit, lowConfidenceMaxHits)
		if len(deduped) > capLimit {
			deduped = deduped[:capLimit]
		}
		return SearchResult{
			Hits:              deduped,
			LowConfidence:     true,
			LowConfidenceHint: hintLowRelevance,
		}
	}

	return SearchResult{
		Hits: deduped,
	}
}

func collectQueryTerms(question string, keywords []string) []string {
	seen := make(map[string]struct{})
	var terms []string
	add := func(s string) {
		for _, tok := range Tokenize(s) {
			if _, ok := seen[tok]; ok {
				continue
			}
			seen[tok] = struct{}{}
			terms = append(terms, tok)
		}
	}
	add(question)
	for _, kw := range keywords {
		add(kw)
	}
	return terms
}

func isLowConfidence(corpusSize, queryTermCount int, top ScoredChunk) bool {
	if queryTermCount <= 0 {
		return true
	}
	coverage := float64(len(top.MatchedTerms)) / float64(queryTermCount)
	if queryTermCount >= 3 && (len(top.MatchedTerms) <= 1 || coverage < lowConfidenceMinCoverage) {
		return true
	}
	if corpusSize >= lowConfidenceMinCorpusN && coverage < 1.0 && top.Score < lowConfidenceScoreFloor {
		return true
	}
	return false
}

// BuildSnippet extracts a compact, single-line snippet of at most maxRunes Unicode runes
// centered near the earliest occurrence of any term in matchedTerms (case-insensitive),
// or from the start of content when no matched term is found.
//
// Behavior:
//   - Collapses consecutive whitespace/newlines into single spaces.
//   - Defaults maxRunes to 200 when maxRunes <= 0.
//   - Adds "..." markers when text is trimmed from the beginning or end.
func BuildSnippet(content string, matchedTerms []string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = defaultSnippetMaxRunes
	}
	normalized := collapseWhitespace(content)
	if normalized == "" {
		return ""
	}

	runes := []rune(normalized)
	if len(runes) <= maxRunes {
		return normalized
	}

	matchRunePos := findFirstMatchRuneIndex(normalized, matchedTerms)
	start := 0
	if matchRunePos > 0 {
		contextBefore := maxRunes / 4
		start = matchRunePos - contextBefore
		if start < 0 {
			start = 0
		}
	}

	// Reserve room for leading/trailing ellipsis when maxRunes is large enough.
	const ellipsis = "..."
	const ellipsisRunes = 3

	needPrefix := start > 0
	end := start + maxRunes
	if end >= len(runes) {
		end = len(runes)
		start = max(0, end-maxRunes)
		needPrefix = start > 0
	}
	needSuffix := end < len(runes)

	if maxRunes > ellipsisRunes*2+1 {
		budget := maxRunes
		if needPrefix {
			budget -= ellipsisRunes
		}
		if needSuffix {
			budget -= ellipsisRunes
		}
		if end-start > budget {
			if needPrefix && !needSuffix {
				start = end - budget
			} else {
				end = start + budget
			}
		}
	}

	var b strings.Builder
	if needPrefix {
		b.WriteString(ellipsis)
	}
	b.WriteString(strings.TrimSpace(string(runes[start:end])))
	if needSuffix {
		b.WriteString(ellipsis)
	}
	return b.String()
}

func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if b.Len() > 0 && !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimSpace(b.String())
}

func findFirstMatchRuneIndex(normalized string, matchedTerms []string) int {
	if len(matchedTerms) == 0 {
		return -1
	}
	lower := strings.ToLower(normalized)
	bestByteIdx := -1
	for _, term := range matchedTerms {
		t := strings.ToLower(term)
		if t == "" {
			continue
		}
		if idx := strings.Index(lower, t); idx >= 0 {
			if bestByteIdx < 0 || idx < bestByteIdx {
				bestByteIdx = idx
			}
		}
	}
	if bestByteIdx < 0 {
		return -1
	}
	return utf8.RuneCountInString(lower[:bestByteIdx])
}
