package index_test

import (
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hx652/vela/internal/index"
	"github.com/hx652/vela/internal/model"
)

func TestTokenize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "empty and punctuation only",
			in:   "   !@#$%^&*()_+-=[]{}|;':\",./<>?  ",
			want: nil,
		},
		{
			name: "ascii lowercase and digits",
			in:   "Hello World v2.0 HTTP/2",
			want: []string{"hello", "world", "v2", "0", "http", "2"},
		},
		{
			name: "two-char CJK word produces exact bigram",
			in:   "缓存 密钥",
			want: []string{"缓存", "密钥"},
		},
		{
			name: "longer CJK phrase produces overlapping bigrams",
			in:   "分布式缓存",
			want: []string{"分布", "布式", "式缓", "缓存"},
		},
		{
			name: "single-char CJK runs emit unigrams",
			in:   "在 Go 中",
			want: []string{"在", "go", "中"},
		},
		{
			name: "mixed CJK and ASCII with punctuation",
			in:   "Redis缓存(fail-fast)_v1",
			want: []string{"redis", "缓存", "fail", "fast", "v1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := index.Tokenize(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Tokenize(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildAndMetadataImmutability(t *testing.T) {
	expectedTime := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	syncTime := expectedTime
	docs := []model.Document{
		{
			Path:        "b.md",
			Title:       "Doc B",
			Frontmatter: map[string]any{"tags": []string{"go", "index"}, "nested": map[string]any{"k": "v"}},
		},
		{
			Path:  "a.md",
			Title: "Doc A",
		},
	}
	chunks := []model.Chunk{
		{
			ID:        1,
			DocPath:   "a.md",
			Ordinal:   0,
			IndexText: model.BuildIndexText("Doc A", "", "redis cache"),
			Embedding: []float32{1, 0, 0},
		},
	}
	links := []model.Link{
		{FromPath: "a.md", ToPath: "b.md", ContextLine: "see [Doc B](b.md)"},
	}
	meta := model.Meta{
		SchemaVersion:    2,
		EmbedFingerprint: "fp-1",
		LastSyncAt:       &syncTime,
	}

	snap := index.Build(docs, chunks, links, meta)

	// Mutate all caller-owned inputs after Build.
	docs[0].Title = "MUTATED"
	docs[0].Frontmatter["tags"].([]string)[0] = "MUTATED"
	docs[0].Frontmatter["nested"].(map[string]any)["k"] = "MUTATED"
	chunks[0].Embedding[0] = 999
	links[0].ContextLine = "MUTATED"
	*meta.LastSyncAt = expectedTime.Add(24 * time.Hour)

	if snap.DocCount() != 2 || snap.ChunkCount() != 1 || snap.LinkCount() != 1 {
		t.Fatalf("counts = (%d, %d, %d), want (2, 1, 1)", snap.DocCount(), snap.ChunkCount(), snap.LinkCount())
	}

	gotMeta := snap.Meta()
	if gotMeta.LastSyncAt == nil || !gotMeta.LastSyncAt.Equal(expectedTime) {
		t.Fatalf("Meta().LastSyncAt = %v, want %v", gotMeta.LastSyncAt, expectedTime)
	}
	*gotMeta.LastSyncAt = expectedTime.Add(48 * time.Hour)
	if !snap.Meta().LastSyncAt.Equal(expectedTime) {
		t.Fatalf("mutating returned Meta corrupted Snapshot")
	}

	gotB, ok := snap.Document("b.md")
	if !ok {
		t.Fatalf("Document(b.md) not found")
	}
	if gotB.Title != "Doc B" {
		t.Fatalf("Document(b.md).Title = %q, want %q", gotB.Title, "Doc B")
	}
	if gotB.Frontmatter["tags"].([]string)[0] != "go" {
		t.Fatalf("Frontmatter tags mutated via caller input")
	}
	if gotB.Frontmatter["nested"].(map[string]any)["k"] != "v" {
		t.Fatalf("Frontmatter nested map mutated via caller input")
	}

	// Mutate returned document and verify Snapshot is unaffected.
	gotB.Frontmatter["tags"].([]string)[0] = "MUTATED_AGAIN"
	gotBAgain, _ := snap.Document("b.md")
	if gotBAgain.Frontmatter["tags"].([]string)[0] != "go" {
		t.Fatalf("mutating returned Document corrupted Snapshot")
	}

	// Mutate returned chunk embedding and verify Snapshot is unaffected.
	vecHits := snap.SearchVector([]float32{1, 0, 0}, 1)
	if len(vecHits) != 1 || vecHits[0].Chunk.Embedding[0] != 1 {
		t.Fatalf("unexpected vector hit after caller mutation: %+v", vecHits)
	}
	vecHits[0].Chunk.Embedding[0] = -5
	vecHits2 := snap.SearchVector([]float32{1, 0, 0}, 1)
	if len(vecHits2) != 1 || vecHits2[0].Chunk.Embedding[0] != 1 {
		t.Fatalf("mutating returned ScoredChunk corrupted Snapshot")
	}
}

func TestListDocumentsAndAllDocuments(t *testing.T) {
	docs := []model.Document{
		{Path: "notes/sub/c.md", Title: "C"},
		{Path: "notes-archive/old.md", Title: "Old"},
		{Path: "README.md", Title: "Readme"},
		{Path: "notes/a.md", Title: "A"},
		{Path: "notes/b.md", Title: "B"},
	}
	snap := index.Build(docs, nil, nil, model.Meta{})

	all := snap.AllDocuments()
	wantAll := []string{"README.md", "notes-archive/old.md", "notes/a.md", "notes/b.md", "notes/sub/c.md"}
	if got := docPaths(all); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("AllDocuments paths = %v, want %v", got, wantAll)
	}

	tests := []struct {
		filter string
		want   []string
	}{
		{"", wantAll},
		{".", wantAll},
		{"notes", []string{"notes/a.md", "notes/b.md", "notes/sub/c.md"}},
		{"notes/", []string{"notes/a.md", "notes/b.md", "notes/sub/c.md"}},
		{"./notes/sub", []string{"notes/sub/c.md"}},
		{"notes/a.md", []string{"notes/a.md"}},
		{"notes/a.md/", nil},
		{"missing", nil},
	}

	for _, tc := range tests {
		got := docPaths(snap.ListDocuments(tc.filter))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ListDocuments(%q) = %v, want %v", tc.filter, got, tc.want)
		}
	}
}

func TestLinksForGroupingDedupAndCap(t *testing.T) {
	links := []model.Link{
		// Outlinks from a.md
		{FromPath: "a.md", ToPath: "c.md", ContextLine: "  first context to c  "},
		{FromPath: "a.md", ToPath: "c.md", ContextLine: "first context to c"}, // duplicate after trim
		{FromPath: "a.md", ToPath: "c.md", ContextLine: "   "},                // empty after trim
		{FromPath: "a.md", ToPath: "c.md", ContextLine: "second context to c"},
		{FromPath: "a.md", ToPath: "c.md", ContextLine: "third context should be capped"},
		{FromPath: "a.md", ToPath: "b.md", ContextLine: ""}, // empty context still keeps peer

		// Inlinks to a.md
		{FromPath: "z.md", ToPath: "a.md", ContextLine: "from z"},
		{FromPath: "d.md", ToPath: "a.md", ContextLine: "from d 1"},
		{FromPath: "d.md", ToPath: "a.md", ContextLine: "from d 2"},
		{FromPath: "d.md", ToPath: "a.md", ContextLine: "from d 3"},
	}

	snap := index.Build(nil, nil, links, model.Meta{})
	inlinks, outlinks := snap.LinksFor("a.md")

	wantIn := []model.GetLink{
		{Path: "d.md", ContextLines: []string{"from d 1", "from d 2"}},
		{Path: "z.md", ContextLines: []string{"from z"}},
	}
	wantOut := []model.GetLink{
		{Path: "b.md", ContextLines: nil},
		{Path: "c.md", ContextLines: []string{"first context to c", "second context to c"}},
	}

	if !reflect.DeepEqual(inlinks, wantIn) {
		t.Fatalf("inlinks = %#v, want %#v", inlinks, wantIn)
	}
	if !reflect.DeepEqual(outlinks, wantOut) {
		t.Fatalf("outlinks = %#v, want %#v", outlinks, wantOut)
	}

	// Mutating returned slices must not affect subsequent calls.
	outlinks[1].ContextLines[0] = "MUTATED"
	_, outlinks2 := snap.LinksFor("a.md")
	if !reflect.DeepEqual(outlinks2, wantOut) {
		t.Fatalf("mutating LinksFor result corrupted Snapshot")
	}
}

func TestSearchBM25RankingAndSpecialCharSafety(t *testing.T) {
	chunks := []model.Chunk{
		{
			ID:        1,
			DocPath:   "zh-cache.md",
			Ordinal:   0,
			IndexText: model.BuildIndexText("缓存设计", "分布式缓存", "本地缓存与密钥管理策略，缓存命中率优化"),
		},
		{
			ID:        2,
			DocPath:   "zh-secret.md",
			Ordinal:   0,
			IndexText: model.BuildIndexText("密钥轮换", "", "定期轮换签名密钥以降低泄露风险"),
		},
		{
			ID:        3,
			DocPath:   "en-auth.md",
			Ordinal:   0,
			IndexText: model.BuildIndexText("Auth Guide", "OAuth2", "Validate JWT tokens and rotate signing keys regularly"),
		},
		{
			ID:        4,
			DocPath:   "tie-b.md",
			Ordinal:   0,
			IndexText: "identical tie token",
		},
		{
			ID:        5,
			DocPath:   "tie-a.md",
			Ordinal:   0,
			IndexText: "identical tie token",
		},
	}

	snap := index.Build(nil, chunks, nil, model.Meta{})

	// Chinese 2-char word search.
	hits := snap.SearchBM25([]string{"缓存"}, 5)
	if len(hits) != 1 || hits[0].Chunk.DocPath != "zh-cache.md" || hits[0].Rank != 1 {
		t.Fatalf("SearchBM25(缓存) = %+v, want zh-cache.md at rank 1", hits)
	}

	// Multi-term query: zh-cache.md matches both 缓存 and 密钥, zh-secret.md matches 密钥 only.
	hits = snap.SearchBM25([]string{"缓存", "密钥"}, 5)
	if len(hits) != 2 {
		t.Fatalf("SearchBM25(缓存, 密钥) len = %d, want 2", len(hits))
	}
	if hits[0].Chunk.DocPath != "zh-cache.md" || hits[1].Chunk.DocPath != "zh-secret.md" {
		t.Fatalf("unexpected ranking order: %s, %s", hits[0].Chunk.DocPath, hits[1].Chunk.DocPath)
	}
	if hits[0].Rank != 1 || hits[1].Rank != 2 || hits[0].Score <= hits[1].Score {
		t.Fatalf("unexpected ranks/scores: %+v", hits)
	}

	// Special characters / FTS-like syntax must never error or break matching.
	hits = snap.SearchBM25([]string{`"JWT"* OR (tokens): NOT [missing]?`}, 5)
	if len(hits) != 1 || hits[0].Chunk.DocPath != "en-auth.md" {
		t.Fatalf("SearchBM25 with special chars = %+v, want en-auth.md", hits)
	}

	// Deterministic tie-breaking by DocPath ascending.
	hits = snap.SearchBM25([]string{"identical", "tie", "token"}, 5)
	if len(hits) != 2 || hits[0].Chunk.DocPath != "tie-a.md" || hits[1].Chunk.DocPath != "tie-b.md" {
		t.Fatalf("tie-breaking order = %+v, want tie-a.md then tie-b.md", hits)
	}

	// topK cap and empty/non-matching queries.
	if got := snap.SearchBM25([]string{"identical"}, 1); len(got) != 1 {
		t.Fatalf("topK=1 returned %d hits", len(got))
	}
	if got := snap.SearchBM25([]string{"nonexistent"}, 5); len(got) != 0 {
		t.Fatalf("nonexistent query returned %d hits", len(got))
	}
	if got := snap.SearchBM25([]string{"!!!"}, 5); len(got) != 0 {
		t.Fatalf("punctuation-only query returned %d hits", len(got))
	}
	if got := snap.SearchBM25([]string{"缓存"}, 0); len(got) != 0 {
		t.Fatalf("topK=0 returned %d hits", len(got))
	}
}

func TestSearchVectorAndHasEmbeddings(t *testing.T) {
	emptySnap := index.Build(nil, []model.Chunk{{ID: 1, DocPath: "a.md", IndexText: "hello"}}, nil, model.Meta{})
	if emptySnap.HasEmbeddings() {
		t.Fatalf("HasEmbeddings() = true for snapshot without embeddings")
	}
	if got := emptySnap.SearchVector([]float32{1, 0}, 5); len(got) != 0 {
		t.Fatalf("SearchVector on snapshot without embeddings returned %d hits", len(got))
	}

	chunks := []model.Chunk{
		{ID: 1, DocPath: "no-vec.md", Ordinal: 0, IndexText: "no embedding"},
		{ID: 2, DocPath: "wrong-dim.md", Ordinal: 0, Embedding: []float32{1, 0}},
		{ID: 3, DocPath: "exact.md", Ordinal: 0, Embedding: []float32{2, 0, 0}},       // cosine 1.0 with [1,0,0]
		{ID: 4, DocPath: "diag-b.md", Ordinal: 0, Embedding: []float32{1, 1, 0}},      // cosine ~0.7071
		{ID: 5, DocPath: "diag-a.md", Ordinal: 0, Embedding: []float32{1, 1, 0}},      // tie with diag-b.md
		{ID: 6, DocPath: "orthogonal.md", Ordinal: 0, Embedding: []float32{0, 1, 0}},  // cosine 0.0
		{ID: 7, DocPath: "opposite.md", Ordinal: 0, Embedding: []float32{-1, 0, 0}},   // cosine -1.0
		{ID: 8, DocPath: "zero-vec.md", Ordinal: 0, Embedding: []float32{0, 0, 0}},    // zero norm skipped
	}

	snap := index.Build(nil, chunks, nil, model.Meta{})
	if !snap.HasEmbeddings() {
		t.Fatalf("HasEmbeddings() = false, want true")
	}

	hits := snap.SearchVector([]float32{1, 0, 0}, 4)
	if len(hits) != 4 {
		t.Fatalf("SearchVector returned %d hits, want 4", len(hits))
	}

	wantOrder := []string{"exact.md", "diag-a.md", "diag-b.md", "orthogonal.md"}
	for i, wantPath := range wantOrder {
		if hits[i].Chunk.DocPath != wantPath || hits[i].Rank != i+1 {
			t.Errorf("hit[%d] = (%s, rank=%d), want (%s, rank=%d)",
				i, hits[i].Chunk.DocPath, hits[i].Rank, wantPath, i+1)
		}
	}

	if math.Abs(hits[0].Score-1.0) > 1e-6 {
		t.Errorf("exact match score = %f, want 1.0", hits[0].Score)
	}
	if math.Abs(hits[1].Score-math.Sqrt2/2) > 1e-6 {
		t.Errorf("diag match score = %f, want %f", hits[1].Score, math.Sqrt2/2)
	}

	// Zero query vector returns nil.
	if got := snap.SearchVector([]float32{0, 0, 0}, 5); len(got) != 0 {
		t.Fatalf("zero query vector returned %d hits", len(got))
	}
}

func TestConcurrentReadSafety(t *testing.T) {
	now := time.Now().UTC()
	docs := []model.Document{
		{Path: "dir/a.md", Title: "A", Frontmatter: map[string]any{"tag": "x"}},
		{Path: "dir/b.md", Title: "B"},
	}
	chunks := []model.Chunk{
		{ID: 1, DocPath: "dir/a.md", Ordinal: 0, IndexText: "缓存 redis cache", Embedding: []float32{1, 0, 0}},
		{ID: 2, DocPath: "dir/b.md", Ordinal: 0, IndexText: "密钥 oauth jwt", Embedding: []float32{0, 1, 0}},
	}
	links := []model.Link{
		{FromPath: "dir/a.md", ToPath: "dir/b.md", ContextLine: "link to b"},
	}
	snap := index.Build(docs, chunks, links, model.Meta{SchemaVersion: 2, LastSyncAt: &now})

	const workers = 16
	const iters = 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				_ = snap.Meta()
				_ = snap.DocCount()
				_ = snap.ChunkCount()
				_ = snap.LinkCount()
				_ = snap.HasEmbeddings()
				if d, ok := snap.Document("dir/a.md"); !ok || d.Title != "A" {
					t.Errorf("worker %d: unexpected Document result", id)
					return
				}
				if list := snap.ListDocuments("dir"); len(list) != 2 {
					t.Errorf("worker %d: ListDocuments len = %d", id, len(list))
					return
				}
				if all := snap.AllDocuments(); len(all) != 2 {
					t.Errorf("worker %d: AllDocuments len = %d", id, len(all))
					return
				}
				_, out := snap.LinksFor("dir/a.md")
				if len(out) != 1 {
					t.Errorf("worker %d: LinksFor out len = %d", id, len(out))
					return
				}
				if bm := snap.SearchBM25([]string{"缓存", "redis"}, 2); len(bm) != 1 {
					t.Errorf("worker %d: SearchBM25 len = %d", id, len(bm))
					return
				}
				if vec := snap.SearchVector([]float32{1, 0, 0}, 2); len(vec) != 2 {
					t.Errorf("worker %d: SearchVector len = %d", id, len(vec))
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

func docPaths(docs []model.Document) []string {
	if len(docs) == 0 {
		return nil
	}
	out := make([]string, len(docs))
	for i, d := range docs {
		out[i] = d.Path
	}
	return out
}
