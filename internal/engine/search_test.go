package engine

import (
	"testing"

	"github.com/hx652/vela/internal/index"
	"github.com/hx652/vela/internal/model"
)

func TestCollapseToDocumentsTotalLinesSummaryAndFallbacks(t *testing.T) {
	docs := []model.Document{
		{
			Path:       "full.md",
			Title:      "Full Doc",
			Summary:    "High-level doc summary",
			TotalLines: 140,
		},
		{
			Path:       "summary_only_doc.md",
			Title:      "Summary Only Doc",
			Summary:    "Only a summary exists",
			TotalLines: 5,
		},
	}

	chunks := []model.Chunk{
		{DocPath: "full.md", Ordinal: 0, IsSummary: true, StartLine: 1, EndLine: 1, Text: "High-level doc summary"},
		{DocPath: "full.md", Ordinal: 1, IsSummary: false, HeadingChain: "Intro", StartLine: 5, EndLine: 20, Text: "Intro body"},
		{DocPath: "full.md", Ordinal: 2, IsSummary: false, HeadingChain: "Details", StartLine: 22, EndLine: 50, Text: "Details body"},
		{DocPath: "full.md", Ordinal: 3, IsSummary: false, HeadingChain: "Ops", StartLine: 52, EndLine: 80, Text: "Ops body"},
		{DocPath: "full.md", Ordinal: 4, IsSummary: false, HeadingChain: "FAQ", StartLine: 82, EndLine: 110, Text: "FAQ body"},
		{DocPath: "full.md", Ordinal: 5, IsSummary: false, HeadingChain: "Appendix", StartLine: 112, EndLine: 140, Text: "Appendix body"},
		{DocPath: "summary_only_doc.md", Ordinal: 0, IsSummary: true, StartLine: 1, EndLine: 1, Text: "Only a summary exists"},
	}

	snap := &engineSnapshot{
		Snapshot:       index.Build(docs, chunks, nil, model.Meta{}),
		firstBodyByDoc: buildFirstBodyByDoc(chunks),
	}

	// Simulate reranked candidates where full.md's summary chunk scored highest (0.92),
	// followed by Details (0.81), Ops (0.72), and summary_only_doc.md's summary (0.60).
	candidates := []*fusedCandidate{
		{chunk: chunks[0], rerankScore: 0.92, hasBM25: true, hasRerank: true},
		{chunk: chunks[2], rerankScore: 0.81, hasBM25: true, hasRerank: true},
		{chunk: chunks[3], rerankScore: 0.72, hasBM25: true, hasRerank: true},
		{chunk: chunks[6], rerankScore: 0.60, hasBM25: true, hasRerank: true},
	}
	// Extra fused candidates include FAQ and Appendix (plus a duplicate range of Ops).
	extraCandidates := []*fusedCandidate{
		{chunk: chunks[3], bm25Score: 3.0, hasBM25: true},
		{chunk: chunks[4], bm25Score: 2.5, hasBM25: true},
		{chunk: chunks[5], bm25Score: 2.0, hasBM25: true},
	}

	hits := collapseToDocuments(snap, candidates, extraCandidates, 5, false, true)
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}

	fullHit := hits[0]
	if fullHit.Path != "full.md" || fullHit.Score != 0.92 {
		t.Fatalf("expected full.md with summary score 0.92, got %+v", fullHit)
	}
	if fullHit.Summary != "High-level doc summary" || fullHit.TotalLines != 140 {
		t.Fatalf("expected Summary and TotalLines=140 propagated, got summary=%q totalLines=%d", fullHit.Summary, fullHit.TotalLines)
	}
	if fullHit.HeadingChain != "Details" || fullHit.StartLine != 22 || fullHit.EndLine != 50 || fullHit.Snippet != "Details body" {
		t.Fatalf("expected best body chunk (Details) as primary, got %+v", fullHit)
	}
	if len(fullHit.OtherLocations) != 3 {
		t.Fatalf("expected 3 OtherLocations, got %+v", fullHit.OtherLocations)
	}
	wantHeadings := []string{"Ops", "FAQ", "Appendix"}
	for i, want := range wantHeadings {
		if fullHit.OtherLocations[i].HeadingChain != want {
			t.Fatalf("OtherLocations[%d] = %+v, want heading %q", i, fullHit.OtherLocations[i], want)
		}
	}

	// Doc with literally no body chunks falls back to its summary chunk.
	sumOnlyHit := hits[1]
	if sumOnlyHit.Path != "summary_only_doc.md" || sumOnlyHit.TotalLines != 5 || sumOnlyHit.Snippet != "Only a summary exists" {
		t.Fatalf("unexpected summary-only fallback hit: %+v", sumOnlyHit)
	}
}
