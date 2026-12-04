package retrieval_test

import (
	"context"
	"errors"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/hx652/vela/internal/retrieval"
)

func TestTokenize(t *testing.T) {
	t.Run("ascii lowercasing and splitting", func(t *testing.T) {
		got := retrieval.Tokenize("Hello, World! Go1.24_test-case")
		want := []string{"hello", "world", "go1", "24", "test", "case"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Tokenize ASCII = %v, want %v", got, want)
		}
	})

	t.Run("cjk single chars and overlapping bigrams", func(t *testing.T) {
		got := retrieval.Tokenize("数据库")
		counts := make(map[string]int)
		for _, tok := range got {
			counts[tok]++
		}
		for _, wantTok := range []string{"数", "据", "库", "数据", "据库"} {
			if counts[wantTok] != 1 {
				t.Fatalf("expected token %q once in %v", wantTok, got)
			}
		}
		if len(got) != 5 {
			t.Fatalf("expected 5 tokens for 3 CJK chars, got %d: %v", len(got), got)
		}
	})

	t.Run("mixed cjk and ascii", func(t *testing.T) {
		got := retrieval.Tokenize("Go语言2025")
		counts := make(map[string]int)
		for _, tok := range got {
			counts[tok]++
		}
		for _, wantTok := range []string{"go", "语", "言", "语言", "2025"} {
			if counts[wantTok] != 1 {
				t.Fatalf("expected token %q in %v", wantTok, got)
			}
		}
	})

	t.Run("empty and punctuation only", func(t *testing.T) {
		if got := retrieval.Tokenize(""); len(got) != 0 {
			t.Fatalf("expected empty tokens for empty string, got %v", got)
		}
		if got := retrieval.Tokenize("   ---!!!...   "); len(got) != 0 {
			t.Fatalf("expected empty tokens for punctuation, got %v", got)
		}
	})

	t.Run("preserves term frequency", func(t *testing.T) {
		got := retrieval.Tokenize("alpha alpha beta")
		want := []string{"alpha", "alpha", "beta"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Tokenize TF = %v, want %v", got, want)
		}
	})
}

func TestBuildSnapshotEmptyAndMetadata(t *testing.T) {
	meta := retrieval.Meta{
		SchemaVersion:    1,
		RootPath:         "/kb/root",
		EmbedFingerprint: "bge-m3:1024",
		LastSyncUnixNano: 123456789,
	}
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{Meta: meta})

	if got := snap.Meta(); got != meta {
		t.Fatalf("Meta() = %+v, want %+v", got, meta)
	}
	docs, chunks, links := snap.Counts()
	if docs != 0 || chunks != 0 || links != 0 {
		t.Fatalf("Counts() = (%d, %d, %d), want (0, 0, 0)", docs, chunks, links)
	}
	if _, ok := snap.Document("missing.md"); ok {
		t.Fatalf("Document(missing.md) should return false")
	}
	list := snap.ListDocuments("")
	if list == nil || len(list) != 0 {
		t.Fatalf("ListDocuments('') = %#v, want non-nil empty slice", list)
	}
	in, out := snap.LinksFor("missing.md")
	if in == nil || len(in) != 0 || out == nil || len(out) != 0 {
		t.Fatalf("LinksFor(missing) = (%#v, %#v), want non-nil empty slices", in, out)
	}
}

func TestListDocumentsFilteringAndOrdering(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "notes/b.md", Title: "B"},
			{Path: "notes/a.md", Title: "A"},
			{Path: "notes-extra/c.md", Title: "C"},
			{Path: "notes", Title: "Exact"},
			{Path: "root.md", Title: "Root"},
		},
	})

	all := snap.ListDocuments("")
	wantAll := []string{"notes", "notes-extra/c.md", "notes/a.md", "notes/b.md", "root.md"}
	if got := docPaths(all); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("ListDocuments('') = %v, want %v", got, wantAll)
	}

	// Trailing slash matches strictly under directory prefix.
	dirOnly := snap.ListDocuments("notes/")
	wantDirOnly := []string{"notes/a.md", "notes/b.md"}
	if got := docPaths(dirOnly); !reflect.DeepEqual(got, wantDirOnly) {
		t.Fatalf("ListDocuments('notes/') = %v, want %v", got, wantDirOnly)
	}

	// Without trailing slash matches exact path or directory prefix (filterPath + "/").
	exactOrDir := snap.ListDocuments("notes")
	wantExactOrDir := []string{"notes", "notes/a.md", "notes/b.md"}
	if got := docPaths(exactOrDir); !reflect.DeepEqual(got, wantExactOrDir) {
		t.Fatalf("ListDocuments('notes') = %v, want %v", got, wantExactOrDir)
	}

	// Exact file path.
	exactFile := snap.ListDocuments("notes/a.md")
	if got := docPaths(exactFile); !reflect.DeepEqual(got, []string{"notes/a.md"}) {
		t.Fatalf("ListDocuments('notes/a.md') = %v, want [notes/a.md]", got)
	}

	// Non-matching filter returns non-nil empty slice.
	none := snap.ListDocuments("nope/")
	if none == nil || len(none) != 0 {
		t.Fatalf("ListDocuments('nope/') = %#v, want non-nil empty slice", none)
	}

	// Caller owns returned slice.
	all[0].Path = "mutated"
	if again := docPaths(snap.ListDocuments("")); !reflect.DeepEqual(again, wantAll) {
		t.Fatalf("ListDocuments mutated internal state: %v", again)
	}
}

func TestLinksGraphFilteringDeduplicationAndDeepCopy(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "a.md"},
			{Path: "b.md"},
			{Path: "c.md"},
		},
		Links: []retrieval.Link{
			// Dangling link must be filtered out.
			{FromPath: "a.md", ToPath: "ghost.md", ContextLine: "dangling"},
			// Valid links from a -> c and a -> b (out of order to verify sorting).
			{FromPath: "a.md", ToPath: "c.md", ContextLine: "ref c 1"},
			{FromPath: "a.md", ToPath: "b.md", ContextLine: "ref b 1"},
			{FromPath: "a.md", ToPath: "b.md", ContextLine: "ref b 1"}, // duplicate
			{FromPath: "a.md", ToPath: "b.md", ContextLine: "ref b 2"},
			{FromPath: "a.md", ToPath: "b.md", ContextLine: "ref b 3"}, // capped at 2
			{FromPath: "c.md", ToPath: "a.md", ContextLine: "backlink from c"},
		},
	})

	docs, chunks, links := snap.Counts()
	if docs != 3 || chunks != 0 || links != 6 {
		t.Fatalf("Counts() = (%d, %d, %d), want (3, 0, 6)", docs, chunks, links)
	}

	inA, outA := snap.LinksFor("a.md")
	wantInA := []retrieval.LinkRef{{Path: "c.md", ContextLines: []string{"backlink from c"}}}
	wantOutA := []retrieval.LinkRef{
		{Path: "b.md", ContextLines: []string{"ref b 1", "ref b 2"}},
		{Path: "c.md", ContextLines: []string{"ref c 1"}},
	}
	if !reflect.DeepEqual(inA, wantInA) {
		t.Fatalf("inlinks(a.md) = %+v, want %+v", inA, wantInA)
	}
	if !reflect.DeepEqual(outA, wantOutA) {
		t.Fatalf("outlinks(a.md) = %+v, want %+v", outA, wantOutA)
	}

	// Verify deep copy: mutating returned slices and nested ContextLines must not affect snapshot.
	outA[0].Path = "mutated.md"
	outA[0].ContextLines[0] = "mutated context"
	_, outA2 := snap.LinksFor("a.md")
	if !reflect.DeepEqual(outA2, wantOutA) {
		t.Fatalf("LinksFor was not deep-copied: got %+v, want %+v", outA2, wantOutA)
	}
}

func TestSearchBM25FormulaAndKeywords(t *testing.T) {
	// Single-term doc with exact smoothed RSJ IDF verification.
	// N = 2 chunks, df("alpha") = 1:
	// idf = ln(1 + (2 - 1 + 0.5) / (1 + 0.5)) = ln(1 + 1.5/1.5) = ln(2)
	// doc0: "alpha beta" (dl=2), doc1: "gamma delta" (dl=2), avgDL = 2
	// tf=1, k1=1.2, b=0.75 => tf*(k1+1)/(tf + k1*(1-b+b*dl/avgDL)) = 2.2 / 2.2 = 1.0
	// score = ln(2)
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "doc1.md", Title: "Doc 1", TotalLines: 10},
			{Path: "doc2.md", Title: "Doc 2", TotalLines: 10},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "doc1.md", Ordinal: 0, StartLine: 1, EndLine: 5, Text: "alpha beta", IndexText: "alpha beta"},
			{ID: 2, DocPath: "doc2.md", Ordinal: 0, StartLine: 1, EndLine: 5, Text: "gamma delta", IndexText: "gamma delta"},
		},
	})

	out, err := snap.Search(context.Background(), retrieval.SearchParams{
		Question: "alpha",
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(out.Hits) != 1 {
		t.Fatalf("len(Hits) = %d, want 1", len(out.Hits))
	}
	wantScore := math.Log(2.0)
	if math.Abs(out.Hits[0].Score-wantScore) > 1e-9 {
		t.Fatalf("BM25 score = %.12f, want %.12f", out.Hits[0].Score, wantScore)
	}
	if !reflect.DeepEqual(out.Hits[0].MatchedBy, []string{"bm25"}) {
		t.Fatalf("MatchedBy = %v, want [bm25]", out.Hits[0].MatchedBy)
	}

	// Keywords are combined with Question (deduplicated) for BM25 scoring.
	outKW, err := snap.Search(context.Background(), retrieval.SearchParams{
		Question: "alpha",
		Keywords: []string{"alpha", "gamma"},
	})
	if err != nil {
		t.Fatalf("Search with keywords error: %v", err)
	}
	if len(outKW.Hits) != 2 {
		t.Fatalf("expected 2 hits with keywords, got %d", len(outKW.Hits))
	}
	// Deduplicated "alpha" should still give exact ln(2), not 2*ln(2).
	if math.Abs(outKW.Hits[0].Score-wantScore) > 1e-9 {
		t.Fatalf("deduplicated keyword score = %.12f, want %.12f", outKW.Hits[0].Score, wantScore)
	}
}

func TestSearchVectorAndDimensionMismatch(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "match.md", Title: "Match"},
			{Path: "nilvec.md", Title: "Nil"},
			{Path: "wrongdim.md", Title: "WrongDim"},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "match.md", Ordinal: 0, StartLine: 1, EndLine: 3, Text: "body", IndexText: "body", Vector: []float32{0.6, 0.8}},
			{ID: 2, DocPath: "nilvec.md", Ordinal: 0, StartLine: 1, EndLine: 3, Text: "nil", IndexText: "nil", Vector: nil},
			{ID: 3, DocPath: "wrongdim.md", Ordinal: 0, StartLine: 1, EndLine: 3, Text: "dim", IndexText: "dim", Vector: []float32{1, 0, 0}},
		},
	})

	out, err := snap.Search(context.Background(), retrieval.SearchParams{
		QueryVector: []float32{0.6, 0.8},
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(out.Hits) != 1 || out.Hits[0].Path != "match.md" {
		t.Fatalf("Hits = %+v, want only match.md", out.Hits)
	}
	if math.Abs(out.Hits[0].Score-1.0) > 1e-6 {
		t.Fatalf("cosine score = %f, want 1.0", out.Hits[0].Score)
	}
	if !reflect.DeepEqual(out.Hits[0].MatchedBy, []string{"vector"}) {
		t.Fatalf("MatchedBy = %v, want [vector]", out.Hits[0].MatchedBy)
	}
}

func TestSearchRRFFusion(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "both.md", Title: "Both"},
			{Path: "bm25only.md", Title: "BM25Only"},
			{Path: "veconly.md", Title: "VecOnly"},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "both.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "raft consensus", IndexText: "raft consensus", Vector: []float32{0.8, 0.6}},
			{ID: 2, DocPath: "bm25only.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "raft raft raft", IndexText: "raft raft raft", Vector: []float32{0, 1}},
			{ID: 3, DocPath: "veconly.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "unrelated words", IndexText: "unrelated words", Vector: []float32{1, 0}},
		},
	})

	out, err := snap.Search(context.Background(), retrieval.SearchParams{
		Question:    "raft",
		QueryVector: []float32{1, 0},
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(out.Hits) != 3 {
		t.Fatalf("len(Hits) = %d, want 3", len(out.Hits))
	}
	// both.md appears in both legs (BM25 rank 2, Vector rank 2) => 2/(60+2) > 1/(60+1).
	if out.Hits[0].Path != "both.md" {
		t.Fatalf("top hit = %s, want both.md", out.Hits[0].Path)
	}
	wantRRF := 1.0/(retrieval.RRFK+2.0) + 1.0/(retrieval.RRFK+2.0)
	if math.Abs(out.Hits[0].Score-wantRRF) > 1e-9 {
		t.Fatalf("RRF score = %.12f, want %.12f", out.Hits[0].Score, wantRRF)
	}
	if !reflect.DeepEqual(out.Hits[0].MatchedBy, []string{"bm25", "vector"}) {
		t.Fatalf("MatchedBy = %v, want [bm25 vector]", out.Hits[0].MatchedBy)
	}
}

func TestSearchSummaryNeverExposedAsRepresentative(t *testing.T) {
	t.Run("summary matched only falls back to first body chunk", func(t *testing.T) {
		snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
			Documents: []retrieval.Document{
				{Path: "guide.md", Title: "Guide", Summary: "quantum summary", TotalLines: 30},
			},
			Chunks: []retrieval.Chunk{
				{ID: 1, DocPath: "guide.md", Ordinal: 0, StartLine: 0, EndLine: 0, IsSummary: true, Text: "quantum summary", IndexText: "quantum summary"},
				{ID: 2, DocPath: "guide.md", Ordinal: 2, StartLine: 11, EndLine: 20, HeadingChain: "Part 2", Text: "second body", IndexText: "second body"},
				{ID: 3, DocPath: "guide.md", Ordinal: 1, StartLine: 1, EndLine: 10, HeadingChain: "Part 1", Text: "first body", IndexText: "first body"},
			},
		})

		out, err := snap.Search(context.Background(), retrieval.SearchParams{
			Question: "quantum",
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(out.Hits) != 1 {
			t.Fatalf("len(Hits) = %d, want 1", len(out.Hits))
		}
		h := out.Hits[0]
		if h.Snippet != "first body" || h.StartLine != 1 || h.EndLine != 10 || h.HeadingChain != "Part 1" {
			t.Fatalf("representative chunk = (%q, %d-%d, %q), want first body chunk", h.Snippet, h.StartLine, h.EndLine, h.HeadingChain)
		}
	})

	t.Run("empty file with only summary chunk returns 0-0 lines", func(t *testing.T) {
		snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
			Documents: []retrieval.Document{
				{Path: "empty.md", Title: "Empty", Summary: "special summary", TotalLines: 0},
			},
			Chunks: []retrieval.Chunk{
				{ID: 1, DocPath: "empty.md", Ordinal: 0, StartLine: 0, EndLine: 0, IsSummary: true, Text: "special summary", IndexText: "special summary"},
			},
		})

		out, err := snap.Search(context.Background(), retrieval.SearchParams{
			Question: "special",
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(out.Hits) != 1 {
			t.Fatalf("len(Hits) = %d, want 1", len(out.Hits))
		}
		h := out.Hits[0]
		if h.StartLine != 0 || h.EndLine != 0 || h.Snippet != "" {
			t.Fatalf("empty file hit = (%q, %d-%d), want empty snippet and 0-0", h.Snippet, h.StartLine, h.EndLine)
		}
	})
}

func TestSearchRerankPerDocCapExcludesSummaryAndPreservesOtherLocations(t *testing.T) {
	// 1 document with 1 summary chunk + 5 body chunks, all matching "token".
	// Rerank cap is 3 body chunks per doc, EXCLUDING IsSummary, so 4 chunks
	// (3 body + 1 summary) must be sent to Rerank, and OtherLocations must still
	// see all 5 body chunks from the full fused pool (1 representative + up to 3 OtherLocations).
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "big.md", Title: "Big", TotalLines: 100},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "big.md", Ordinal: 0, StartLine: 0, EndLine: 0, IsSummary: true, Text: "sum token", IndexText: "sum token"},
			{ID: 2, DocPath: "big.md", Ordinal: 1, StartLine: 1, EndLine: 10, HeadingChain: "H1", Text: "token token token token token", IndexText: "token token token token token"},
			{ID: 3, DocPath: "big.md", Ordinal: 2, StartLine: 11, EndLine: 20, HeadingChain: "H2", Text: "token token token token", IndexText: "token token token token"},
			{ID: 4, DocPath: "big.md", Ordinal: 3, StartLine: 21, EndLine: 30, HeadingChain: "H3", Text: "token token token", IndexText: "token token token"},
			{ID: 5, DocPath: "big.md", Ordinal: 4, StartLine: 31, EndLine: 40, HeadingChain: "H4", Text: "token token", IndexText: "token token"},
			{ID: 6, DocPath: "big.md", Ordinal: 5, StartLine: 41, EndLine: 50, HeadingChain: "H5", Text: "token", IndexText: "token"},
		},
	})

	var receivedQuery string
	var receivedDocs []string
	rerank := func(ctx context.Context, query string, docs []string) ([]float64, error) {
		receivedQuery = query
		receivedDocs = append([]string(nil), docs...)
		scores := make([]float64, len(docs))
		for i, d := range docs {
			if d == "sum token" {
				scores[i] = 0.99 // highest score on summary
			} else if d == "token token token" {
				scores[i] = 0.80 // highest body chunk
			} else {
				scores[i] = 0.50
			}
		}
		return scores, nil
	}

	out, err := snap.Search(context.Background(), retrieval.SearchParams{
		Question:               "token",
		Keywords:               []string{"extra_keyword_not_for_rerank"},
		Rerank:                 rerank,
		RerankCalibrated:       true,
		LowConfidenceThreshold: 0.4,
	})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if receivedQuery != "token" {
		t.Fatalf("Rerank query = %q, want verbatim Question %q", receivedQuery, "token")
	}
	if len(receivedDocs) != 4 {
		t.Fatalf("Rerank received %d docs (%v), want 4 (3 body + 1 summary)", len(receivedDocs), receivedDocs)
	}
	if len(out.Hits) != 1 {
		t.Fatalf("len(Hits) = %d, want 1", len(out.Hits))
	}
	h := out.Hits[0]
	// Document score comes from summary (0.99), but representative is highest-scoring body chunk (H3).
	if math.Abs(h.Score-0.99) > 1e-9 {
		t.Fatalf("Hit.Score = %f, want 0.99", h.Score)
	}
	if h.HeadingChain != "H3" || h.StartLine != 21 || h.EndLine != 30 {
		t.Fatalf("representative = (%q, %d-%d), want H3 (21-30)", h.HeadingChain, h.StartLine, h.EndLine)
	}
	// OtherLocations must have MaxOtherLocations (3) body chunks from full fused pool (including uncapped ones).
	if len(h.OtherLocations) != retrieval.MaxOtherLocations {
		t.Fatalf("len(OtherLocations) = %d (%+v), want %d", len(h.OtherLocations), h.OtherLocations, retrieval.MaxOtherLocations)
	}
	for _, loc := range h.OtherLocations {
		if loc.StartLine == 0 && loc.EndLine == 0 {
			t.Fatalf("OtherLocations leaked summary chunk: %+v", h.OtherLocations)
		}
		if loc.HeadingChain == "H3" {
			t.Fatalf("OtherLocations duplicated representative chunk: %+v", h.OtherLocations)
		}
	}
	if !reflect.DeepEqual(h.MatchedBy, []string{"bm25", "rerank"}) {
		t.Fatalf("MatchedBy = %v, want [bm25 rerank]", h.MatchedBy)
	}
	if !out.ConfidenceCalibrated || out.LowConfidence {
		t.Fatalf("Confidence = (%v, %v), want (true, false)", out.ConfidenceCalibrated, out.LowConfidence)
	}
}

func TestSearchLowConfidenceAndRerankSkippedOnEmptyRecall(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "d1.md"}, {Path: "d2.md"}, {Path: "d3.md"}, {Path: "d4.md"}, {Path: "d5.md"},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "d1.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "common", IndexText: "common"},
			{ID: 2, DocPath: "d2.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "common", IndexText: "common"},
			{ID: 3, DocPath: "d3.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "common", IndexText: "common"},
			{ID: 4, DocPath: "d4.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "common", IndexText: "common"},
			{ID: 5, DocPath: "d5.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "common", IndexText: "common"},
		},
	})

	t.Run("low confidence caps hits at LowConfidenceMaxHits", func(t *testing.T) {
		out, err := snap.Search(context.Background(), retrieval.SearchParams{
			Question: "common",
			Limit:    5,
			Rerank: func(ctx context.Context, query string, docs []string) ([]float64, error) {
				scores := make([]float64, len(docs))
				for i := range scores {
					scores[i] = 0.2
				}
				return scores, nil
			},
			RerankCalibrated:       true,
			LowConfidenceThreshold: 0.5,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if !out.ConfidenceCalibrated || !out.LowConfidence {
			t.Fatalf("Confidence = (%v, %v), want (true, true)", out.ConfidenceCalibrated, out.LowConfidence)
		}
		if len(out.Hits) != retrieval.LowConfidenceMaxHits {
			t.Fatalf("len(Hits) = %d, want %d", len(out.Hits), retrieval.LowConfidenceMaxHits)
		}
	})

	t.Run("uncalibrated rerank never sets LowConfidence", func(t *testing.T) {
		out, err := snap.Search(context.Background(), retrieval.SearchParams{
			Question: "common",
			Limit:    5,
			Rerank: func(ctx context.Context, query string, docs []string) ([]float64, error) {
				scores := make([]float64, len(docs))
				for i := range scores {
					scores[i] = -5.0
				}
				return scores, nil
			},
			RerankCalibrated:       false,
			LowConfidenceThreshold: 0.5,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if out.ConfidenceCalibrated || out.LowConfidence {
			t.Fatalf("Confidence = (%v, %v), want (false, false)", out.ConfidenceCalibrated, out.LowConfidence)
		}
		if len(out.Hits) != 5 {
			t.Fatalf("len(Hits) = %d, want 5", len(out.Hits))
		}
	})

	t.Run("rerank skipped when recall yields 0 candidates", func(t *testing.T) {
		called := false
		out, err := snap.Search(context.Background(), retrieval.SearchParams{
			Question: "nonexistentterm",
			Rerank: func(ctx context.Context, query string, docs []string) ([]float64, error) {
				called = true
				return nil, errors.New("should not be called")
			},
			RerankCalibrated:       true,
			LowConfidenceThreshold: 0.5,
		})
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if called {
			t.Fatalf("Rerank was called despite 0 recall candidates")
		}
		if out.Hits == nil || len(out.Hits) != 0 {
			t.Fatalf("Hits = %#v, want non-nil empty slice", out.Hits)
		}
		if !out.ConfidenceCalibrated || !out.LowConfidence {
			t.Fatalf("Confidence = (%v, %v), want (true, true)", out.ConfidenceCalibrated, out.LowConfidence)
		}
	})
}

func TestSearchErrorsAndDeterministicTieBreaking(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "b.md"},
			{Path: "a.md"},
			{Path: "c.md"},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "b.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "same", IndexText: "same"},
			{ID: 2, DocPath: "a.md", Ordinal: 0, StartLine: 1, EndLine: 2, Text: "same", IndexText: "same"},
			{ID: 3, DocPath: "c.md", Ordinal: 0, StartLine: 0, EndLine: 0, IsSummary: true, Text: "same", IndexText: "same"},
		},
	})

	// Tie-break: non-summary body chunks before summary, then DocPath ascending.
	out, err := snap.Search(context.Background(), retrieval.SearchParams{Question: "same"})
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	gotPaths := make([]string, len(out.Hits))
	for i, h := range out.Hits {
		gotPaths[i] = h.Path
	}
	wantPaths := []string{"a.md", "b.md", "c.md"}
	if !reflect.DeepEqual(gotPaths, wantPaths) {
		t.Fatalf("tie-broken order = %v, want %v", gotPaths, wantPaths)
	}

	// Context cancellation propagates.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := snap.Search(ctx, retrieval.SearchParams{Question: "same"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Rerank error propagates.
	wantErr := errors.New("rerank boom")
	_, err = snap.Search(context.Background(), retrieval.SearchParams{
		Question: "same",
		Rerank: func(ctx context.Context, query string, docs []string) ([]float64, error) {
			return nil, wantErr
		},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected rerank error, got %v", err)
	}
}

type cancelAfterNContext struct {
	context.Context
	failAfter int
	calls     int
}

func (c *cancelAfterNContext) Err() error {
	c.calls++
	if c.calls > c.failAfter {
		return context.Canceled
	}
	return nil
}

func TestSearchMidFlightCancellation(t *testing.T) {
	const numChunks = 600
	docs := make([]retrieval.Document, numChunks)
	chunks := make([]retrieval.Chunk, numChunks)
	for i := 0; i < numChunks; i++ {
		p := "doc.md"
		docs[i] = retrieval.Document{Path: p}
		chunks[i] = retrieval.Chunk{
			ID:        int64(i + 1),
			DocPath:   p,
			Ordinal:   i,
			StartLine: i + 1,
			EndLine:   i + 1,
			Text:      "alpha beta",
			IndexText: "alpha beta",
			Vector:    []float32{1, 0},
		}
	}
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: docs[:1],
		Chunks:    chunks,
	})

	t.Run("cancels during BM25 postings traversal", func(t *testing.T) {
		ctx := &cancelAfterNContext{Context: context.Background(), failAfter: 2}
		_, err := snap.Search(ctx, retrieval.SearchParams{Question: "alpha"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during BM25 traversal, got %v", err)
		}
	})

	t.Run("cancels during vector scan loop", func(t *testing.T) {
		ctx := &cancelAfterNContext{Context: context.Background(), failAfter: 2}
		_, err := snap.Search(ctx, retrieval.SearchParams{QueryVector: []float32{1, 0}})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during vector scan, got %v", err)
		}
	})

	t.Run("cancels before returning success if canceled during rerank", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		_, err := snap.Search(ctx, retrieval.SearchParams{
			Question: "alpha",
			Rerank: func(ctx context.Context, query string, docs []string) ([]float64, error) {
				cancel()
				scores := make([]float64, len(docs))
				for i := range scores {
					scores[i] = 0.9
				}
				return scores, nil
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled before returning success, got %v", err)
		}
	})
}

func TestSnapshotConcurrency(t *testing.T) {
	snap := retrieval.BuildSnapshot(retrieval.SnapshotData{
		Documents: []retrieval.Document{
			{Path: "a.md", Title: "A"},
			{Path: "b.md", Title: "B"},
		},
		Chunks: []retrieval.Chunk{
			{ID: 1, DocPath: "a.md", Ordinal: 0, StartLine: 1, EndLine: 5, Text: "concurrent search test", IndexText: "concurrent search test", Vector: []float32{1, 0}},
			{ID: 2, DocPath: "b.md", Ordinal: 0, StartLine: 1, EndLine: 5, Text: "another document", IndexText: "another document", Vector: []float32{0, 1}},
		},
		Links: []retrieval.Link{
			{FromPath: "a.md", ToPath: "b.md", ContextLine: "see b"},
		},
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = snap.Meta()
				_, _, _ = snap.Counts()
				_, _ = snap.Document("a.md")
				_ = snap.ListDocuments("")
				_, _ = snap.LinksFor("a.md")
				_, err := snap.Search(context.Background(), retrieval.SearchParams{
					Question:    "concurrent",
					QueryVector: []float32{1, 0},
				})
				if err != nil {
					t.Errorf("concurrent Search failed: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

func docPaths(docs []retrieval.Document) []string {
	out := make([]string, len(docs))
	for i, d := range docs {
		out[i] = d.Path
	}
	return out
}
