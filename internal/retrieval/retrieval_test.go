package retrieval_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/retrieval"
)

// --- Fake infer.Embedder and infer.Reranker helpers ---

type fakeEmbedder struct {
	enabled     bool
	fingerprint string
	embedFn     func(ctx context.Context, text string) ([]float32, error)
	calls       atomic.Int64
}

func (f *fakeEmbedder) Enabled() bool { return f.enabled }

func (f *fakeEmbedder) Fingerprint() string {
	if !f.enabled {
		return ""
	}
	if f.fingerprint != "" {
		return f.fingerprint
	}
	return "fake:embedder:v1"
}

func (f *fakeEmbedder) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	f.calls.Add(1)
	if !f.enabled {
		return nil, infer.ErrDisabled
	}
	if f.embedFn != nil {
		return f.embedFn(ctx, text)
	}
	return nil, errors.New("fakeEmbedder: embedFn not set")
}

func (f *fakeEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if !f.enabled {
		return nil, infer.ErrDisabled
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, err := f.EmbedQuery(ctx, t)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func (f *fakeEmbedder) Health(_ context.Context) infer.HealthStatus {
	return infer.HealthStatus{Enabled: f.enabled, Healthy: f.enabled}
}

type fakeReranker struct {
	enabled  bool
	rerankFn func(ctx context.Context, query string, docs []string) ([]infer.RerankScore, error)
	calls    atomic.Int64
}

func (f *fakeReranker) Enabled() bool { return f.enabled }

func (f *fakeReranker) Rerank(ctx context.Context, query string, documents []string) ([]infer.RerankScore, error) {
	f.calls.Add(1)
	if !f.enabled {
		return nil, infer.ErrDisabled
	}
	if f.rerankFn != nil {
		return f.rerankFn(ctx, query, documents)
	}
	scores := make([]infer.RerankScore, len(documents))
	for i := range documents {
		scores[i] = infer.RerankScore{Index: i, RawScore: 1.0}
	}
	return scores, nil
}

func (f *fakeReranker) Health(_ context.Context) infer.HealthStatus {
	return infer.HealthStatus{Enabled: f.enabled, Healthy: f.enabled}
}

func intPtr(v int) *int { return &v }

func sigmoid(x float64) float64 {
	if x >= 0 {
		z := math.Exp(-x)
		return 1.0 / (1.0 + z)
	}
	z := math.Exp(x)
	return z / (1.0 + z)
}

func mustBuild(t *testing.T, input retrieval.BuildInput) *retrieval.SearchData {
	t.Helper()
	d, err := retrieval.BuildSearchData(input)
	if err != nil {
		t.Fatalf("BuildSearchData unexpected error: %v", err)
	}
	return d
}

// --- 1. BuildSearchData validation & nil/empty accessors ---

func TestSearchData_NilAndEmpty(t *testing.T) {
	var nilData *retrieval.SearchData
	if got := nilData.DocCount(); got != 0 {
		t.Fatalf("nil.DocCount() = %d, want 0", got)
	}
	if got := nilData.ChunkCount(); got != 0 {
		t.Fatalf("nil.ChunkCount() = %d, want 0", got)
	}
	if got := nilData.VectorDim(); got != 0 {
		t.Fatalf("nil.VectorDim() = %d, want 0", got)
	}

	empty := mustBuild(t, retrieval.BuildInput{})
	if got := empty.DocCount(); got != 0 {
		t.Fatalf("empty.DocCount() = %d, want 0", got)
	}
	if got := empty.ChunkCount(); got != 0 {
		t.Fatalf("empty.ChunkCount() = %d, want 0", got)
	}
	if got := empty.VectorDim(); got != 0 {
		t.Fatalf("empty.VectorDim() = %d, want 0", got)
	}
}

func TestBuildSearchData_ValidationErrors(t *testing.T) {
	validDoc := retrieval.DocInput{DocID: 1, Path: "a.md", Title: "Doc A"}
	validBody := retrieval.ChunkInput{
		DocID:     1,
		IsSummary: false,
		Ordinal:   0,
		StartLine: 1,
		EndLine:   10,
		Text:      "hello world",
	}

	tests := []struct {
		name  string
		input retrieval.BuildInput
	}{
		{
			name: "negative vector dim",
			input: retrieval.BuildInput{
				VectorDim: -1,
				Docs:      []retrieval.DocInput{validDoc},
			},
		},
		{
			name: "duplicate doc ID",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{
					{DocID: 1, Path: "a.md", Title: "A"},
					{DocID: 1, Path: "b.md", Title: "B"},
				},
			},
		},
		{
			name: "chunk references unknown doc ID",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 999, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "orphan"},
				},
			},
		},
		{
			name: "summary with non-zero start line",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, IsSummary: true, StartLine: 1, EndLine: 0, Text: "sum"},
				},
			},
		},
		{
			name: "summary with non-zero end line",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, IsSummary: true, StartLine: 0, EndLine: 5, Text: "sum"},
				},
			},
		},
		{
			name: "summary with negative line range",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, IsSummary: true, StartLine: -1, EndLine: 0, Text: "sum"},
				},
			},
		},
		{
			name: "duplicate summary per doc",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, IsSummary: true, StartLine: 0, EndLine: 0, Text: "sum 1"},
					{DocID: 1, IsSummary: true, StartLine: 0, EndLine: 0, Text: "sum 2"},
				},
			},
		},
		{
			name: "body chunk start line zero",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 0, EndLine: 5, Text: "body"},
				},
			},
		},
		{
			name: "body chunk end line less than start line",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 10, EndLine: 9, Text: "body"},
				},
			},
		},
		{
			name: "body chunk negative ordinal",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: -1, StartLine: 1, EndLine: 5, Text: "body"},
				},
			},
		},
		{
			name: "duplicate body ordinal within same doc",
			input: retrieval.BuildInput{
				Docs: []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "first"},
					{DocID: 1, Ordinal: 0, StartLine: 6, EndLine: 10, Text: "second"},
				},
			},
		},
		{
			name: "vector dim mismatch too short",
			input: retrieval.BuildInput{
				VectorDim: 3,
				Docs:      []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "v", Vector: []float32{1, 0}},
				},
			},
		},
		{
			name: "vector dim mismatch missing vector when VectorDim > 0",
			input: retrieval.BuildInput{
				VectorDim: 3,
				Docs:      []retrieval.DocInput{validDoc},
				Chunks:    []retrieval.ChunkInput{validBody},
			},
		},
		{
			name: "non-empty vector when VectorDim == 0",
			input: retrieval.BuildInput{
				VectorDim: 0,
				Docs:      []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "v", Vector: []float32{1}},
				},
			},
		},
		{
			name: "vector contains NaN",
			input: retrieval.BuildInput{
				VectorDim: 2,
				Docs:      []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "v", Vector: []float32{float32(math.NaN()), 1}},
				},
			},
		},
		{
			name: "vector contains +Inf",
			input: retrieval.BuildInput{
				VectorDim: 2,
				Docs:      []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "v", Vector: []float32{float32(math.Inf(1)), 0}},
				},
			},
		},
		{
			name: "vector contains -Inf",
			input: retrieval.BuildInput{
				VectorDim: 2,
				Docs:      []retrieval.DocInput{validDoc},
				Chunks: []retrieval.ChunkInput{
					{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "v", Vector: []float32{0, float32(math.Inf(-1))}},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := retrieval.BuildSearchData(tc.input)
			if err == nil {
				t.Fatalf("expected ErrInvalidInput, got nil error (data=%v)", data)
			}
			if !errors.Is(err, retrieval.ErrInvalidInput) {
				t.Fatalf("error = %v, want errors.Is(_, ErrInvalidInput)", err)
			}
		})
	}
}

func TestBuildSearchData_SummaryAndBodyOrdinalZeroCoexist(t *testing.T) {
	// Ordinal is ignored for summary pseudo-chunks, so Ordinal: 0 on both
	// summary and first body chunk of the same doc must succeed.
	data := mustBuild(t, retrieval.BuildInput{
		VectorDim: 2,
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "doc1.md", Title: "Doc 1"},
			{DocID: 2, Path: "doc2.md", Title: "Doc 2"},
		},
		Chunks: []retrieval.ChunkInput{
			{DocID: 1, IsSummary: true, Ordinal: 0, StartLine: 0, EndLine: 0, Text: "summary one", Vector: []float32{1, 0}},
			{DocID: 1, IsSummary: false, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "body one", Vector: []float32{1, 0}},
			{DocID: 2, IsSummary: false, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "body two", Vector: []float32{0, 1}},
		},
	})
	if data.DocCount() != 2 || data.ChunkCount() != 3 || data.VectorDim() != 2 {
		t.Fatalf("counts = (docs=%d, chunks=%d, dim=%d), want (2, 3, 2)",
			data.DocCount(), data.ChunkCount(), data.VectorDim())
	}
}

func TestBuildSearchData_ReadOnlyBorrow(t *testing.T) {
	vecA := []float32{1, 0, 0}
	vecB := []float32{0, 1, 0}
	docs := []retrieval.DocInput{
		{DocID: 1, Path: "alpha.md", Title: "Alpha Original"},
		{DocID: 2, Path: "beta.md", Title: "Beta Original"},
	}
	chunks := []retrieval.ChunkInput{
		{
			DocID:       1,
			Ordinal:     0,
			HeadingPath: "Section Alpha",
			StartLine:   1,
			EndLine:     10,
			Text:        "quantum entanglement protocol",
			Vector:      vecA,
		},
		{
			DocID:       2,
			Ordinal:     0,
			HeadingPath: "Section Beta",
			StartLine:   20,
			EndLine:     30,
			Text:        "classical thermodynamics notes",
			Vector:      vecB,
		},
	}

	data := mustBuild(t, retrieval.BuildInput{
		VectorDim: 3,
		Docs:      docs,
		Chunks:    chunks,
	})

	// Mutate every caller-owned slice and backing vector after BuildSearchData returns.
	docs[0].Path = "mutated.md"
	docs[0].Title = "Mutated Title"
	docs[1].Path = "mutated2.md"
	chunks[0].HeadingPath = "Mutated Heading"
	chunks[0].StartLine = 999
	chunks[0].EndLine = 1000
	chunks[0].Text = "completely overwritten text"
	vecA[0], vecA[1] = 0, 1
	vecB[0], vecB[1] = 1, 0

	// 1. Verify BM25 text and metadata were snapshotted.
	resBM25, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "quantum entanglement",
	}, nil, nil)
	if err != nil {
		t.Fatalf("BM25 Search error: %v", err)
	}
	if len(resBM25.Hits) != 1 {
		t.Fatalf("BM25 hits = %d, want 1", len(resBM25.Hits))
	}
	h := resBM25.Hits[0]
	if h.Path != "alpha.md" || h.Title != "Alpha Original" {
		t.Fatalf("hit doc = (%q, %q), want (alpha.md, Alpha Original)", h.Path, h.Title)
	}
	if h.Anchor.HeadingPath != "Section Alpha" || h.Anchor.StartLine != 1 || h.Anchor.EndLine != 10 {
		t.Fatalf("hit anchor = %+v, want {Section Alpha 1 10}", h.Anchor)
	}
	if !strings.Contains(h.Snippet, "quantum") {
		t.Fatalf("snippet %q lost original text", h.Snippet)
	}

	// 2. Verify vector data was snapshotted (query [1,0,0] must still prefer alpha.md).
	emb := &fakeEmbedder{
		enabled: true,
		embedFn: func(context.Context, string) ([]float32, error) {
			return []float32{1, 0, 0}, nil
		},
	}
	resVec, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "unmatchedlexicalquery",
	}, emb, nil)
	if err != nil {
		t.Fatalf("Vector Search error: %v", err)
	}
	if len(resVec.Hits) == 0 || resVec.Hits[0].Path != "alpha.md" {
		t.Fatalf("vector top hit = %+v, want alpha.md (vectors were mutated)", resVec.Hits)
	}
}

// --- 2. Request validation, empty data, and Limit clamping ---

func TestSearch_InvalidRequest(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		Docs:   []retrieval.DocInput{{DocID: 1, Path: "a.md", Title: "A"}},
		Chunks: []retrieval.ChunkInput{{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "hello"}},
	})

	tests := []struct {
		name string
		req  retrieval.SearchRequest
	}{
		{name: "empty question", req: retrieval.SearchRequest{Question: ""}},
		{name: "whitespace question", req: retrieval.SearchRequest{Question: "   \t\n  "}},
		{name: "zero limit", req: retrieval.SearchRequest{Question: "hello", Limit: intPtr(0)}},
		{name: "negative limit", req: retrieval.SearchRequest{Question: "hello", Limit: intPtr(-5)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := retrieval.Search(context.Background(), data, tc.req, nil, nil)
			if !errors.Is(err, retrieval.ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
		})
	}
}

func TestSearch_NilAndEmptyDataSkipsInference(t *testing.T) {
	empty := mustBuild(t, retrieval.BuildInput{})
	cases := []struct {
		name string
		data *retrieval.SearchData
	}{
		{name: "nil data", data: nil},
		{name: "empty data", data: empty},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emb := &fakeEmbedder{
				enabled: true,
				embedFn: func(context.Context, string) ([]float32, error) {
					t.Errorf("EmbedQuery must not be called on %s", tc.name)
					return []float32{1}, nil
				},
			}
			rr := &fakeReranker{
				enabled: true,
				rerankFn: func(context.Context, string, []string) ([]infer.RerankScore, error) {
					t.Errorf("Rerank must not be called on %s", tc.name)
					return nil, nil
				},
			}
			res, err := retrieval.Search(context.Background(), tc.data, retrieval.SearchRequest{
				Question: "anything",
			}, emb, rr)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Hits == nil || len(res.Hits) != 0 {
				t.Fatalf("Hits = %#v, want non-nil empty slice", res.Hits)
			}
			if res.ConfidenceCalibrated || res.LowConfidence {
				t.Fatalf("flags = (calibrated=%v, low=%v), want (false, false)",
					res.ConfidenceCalibrated, res.LowConfidence)
			}
			if emb.calls.Load() != 0 || rr.calls.Load() != 0 {
				t.Fatalf("inference calls = (emb=%d, rr=%d), want (0, 0)", emb.calls.Load(), rr.calls.Load())
			}
		})
	}
}

func TestSearch_LimitDefaultAndClamp(t *testing.T) {
	const totalDocs = 60
	docs := make([]retrieval.DocInput, totalDocs)
	chunks := make([]retrieval.ChunkInput, totalDocs)
	for i := range totalDocs {
		id := int64(i + 1)
		docs[i] = retrieval.DocInput{DocID: id, Path: fmt.Sprintf("doc-%02d.md", i), Title: fmt.Sprintf("Doc %d", i)}
		chunks[i] = retrieval.ChunkInput{
			DocID:     id,
			Ordinal:   0,
			StartLine: 1,
			EndLine:   5,
			Text:      fmt.Sprintf("commonterm document number %d", i),
		}
	}
	data := mustBuild(t, retrieval.BuildInput{Docs: docs, Chunks: chunks})

	// Default limit (nil) -> DefaultSearchLimit (10).
	resDefault, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "commonterm",
	}, nil, nil)
	if err != nil {
		t.Fatalf("default limit search error: %v", err)
	}
	if len(resDefault.Hits) != retrieval.DefaultSearchLimit {
		t.Fatalf("default limit hits = %d, want %d", len(resDefault.Hits), retrieval.DefaultSearchLimit)
	}

	// Over-max limit (100) -> clamped to MaxSearchLimit (50).
	resClamped, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "commonterm",
		Limit:    intPtr(100),
	}, nil, nil)
	if err != nil {
		t.Fatalf("clamped limit search error: %v", err)
	}
	if len(resClamped.Hits) != retrieval.MaxSearchLimit {
		t.Fatalf("clamped limit hits = %d, want %d", len(resClamped.Hits), retrieval.MaxSearchLimit)
	}
}

// --- 3. Small-KB BM25, CJK bigram + ASCII, Keywords, Special Characters ---

func TestSearch_BM25_SmallKBNonNegativeIDF(t *testing.T) {
	// Term "deployment" appears in 3 out of 3 docs (100% > 50%).
	// BM25 must use a non-negative IDF formula so all matching docs still score > 0.
	data := mustBuild(t, retrieval.BuildInput{
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "d1.md", Title: "D1"},
			{DocID: 2, Path: "d2.md", Title: "D2"},
			{DocID: 3, Path: "d3.md", Title: "D3"},
		},
		Chunks: []retrieval.ChunkInput{
			{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "deployment guide"},
			{DocID: 2, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "deployment deployment deployment checklist"},
			{DocID: 3, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "deployment notes"},
		},
	})

	res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "deployment",
	}, nil, nil)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if res.Mode != "bm25" {
		t.Fatalf("Mode = %q, want %q", res.Mode, "bm25")
	}
	if len(res.Hits) != 3 {
		t.Fatalf("hits = %d, want 3 (common term in >50%% docs must still match)", len(res.Hits))
	}
	for i, h := range res.Hits {
		if h.Score <= 0 || math.IsNaN(h.Score) || math.IsInf(h.Score, 0) {
			t.Fatalf("hit[%d] (%s) score = %v, want finite > 0", i, h.Path, h.Score)
		}
	}
	if res.Hits[0].Path != "d2.md" {
		t.Fatalf("top hit = %q, want d2.md (highest term frequency)", res.Hits[0].Path)
	}
}

func TestSearch_BM25_CJKBigramAndMixedASCII(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "raft.md", Title: "Raft 共识"},
			{DocID: 2, Path: "sql.md", Title: "SQLite 索引"},
			{DocID: 3, Path: "net.md", Title: "网络传输"},
		},
		Chunks: []retrieval.ChunkInput{
			{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 10, Text: "分布式共识算法 Raft 协议用于保证强一致性与日志复制"},
			{DocID: 2, Ordinal: 0, StartLine: 1, EndLine: 10, Text: "SQLite WAL 模式支持高并发读操作和事务持久化"},
			{DocID: 3, Ordinal: 0, StartLine: 1, EndLine: 10, Text: "HTTP/2 多路复用降低网络延迟"},
		},
	})

	tests := []struct {
		name     string
		question string
		keywords []string
		wantTop  string
	}{
		{
			name:     "pure CJK phrase",
			question: "共识算法",
			wantTop:  "raft.md",
		},
		{
			name:     "ASCII case-insensitive",
			question: "SQLITE wal",
			wantTop:  "sql.md",
		},
		{
			name:     "mixed CJK and ASCII",
			question: "RAFT 日志复制",
			wantTop:  "raft.md",
		},
		{
			name:     "keywords boost lexical match",
			question: "并发",
			keywords: []string{"WAL", "持久化"},
			wantTop:  "sql.md",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
				Question: tc.question,
				Keywords: tc.keywords,
			}, nil, nil)
			if err != nil {
				t.Fatalf("Search error: %v", err)
			}
			if len(res.Hits) == 0 {
				t.Fatalf("expected >= 1 hit for %q", tc.question)
			}
			if res.Hits[0].Path != tc.wantTop {
				t.Fatalf("top hit = %q, want %q (all hits: %+v)", res.Hits[0].Path, tc.wantTop, res.Hits)
			}
		})
	}
}

func TestSearch_BM25_SpecialCharsNoSyntaxError(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "ops.md", Title: "Ops"},
		},
		Chunks: []retrieval.ChunkInput{
			{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "kubernetes pod crashloopbackoff troubleshooting"},
		},
	})

	queries := []string{
		`foo:bar (baz) [qux] "unterminated * + - ~ ^ ! ? / \ AND OR NOT`,
		`!!! ??? *** ((( ))) ::: ---`,
		`kubernetes: "pod" (crashloopbackoff) *AND* NOT [broken`,
	}
	for _, q := range queries {
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: q,
		}, nil, nil)
		if err != nil {
			t.Fatalf("query %q returned unexpected error: %v", q, err)
		}
		if res.Hits == nil {
			t.Fatalf("query %q returned nil Hits slice, want non-nil", q)
		}
	}
}

// --- 4. Exact vector dot product ranking ---

func TestSearch_ExactVectorDotProductRanking(t *testing.T) {
	// All chunks have zero lexical overlap with the query so ranking is purely
	// driven by exact dot product against query vector [1, 0, 0, 0]:
	//   doc1: [1.0, 0.0, 0.0, 0.0] -> dot =  1.0
	//   doc2: [0.8, 0.6, 0.0, 0.0] -> dot =  0.8
	//   doc3: [0.6, 0.8, 0.0, 0.0] -> dot =  0.6
	//   doc4: [0.0, 0.0, 1.0, 0.0] -> dot =  0.0 (orthogonal)
	//   doc5: [-1., 0.0, 0.0, 0.0] -> dot = -1.0 (opposite)
	data := mustBuild(t, retrieval.BuildInput{
		VectorDim: 4,
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "dot10.md", Title: "Dot 1.0"},
			{DocID: 2, Path: "dot08.md", Title: "Dot 0.8"},
			{DocID: 3, Path: "dot06.md", Title: "Dot 0.6"},
			{DocID: 4, Path: "ortho.md", Title: "Ortho 0.0"},
			{DocID: 5, Path: "neg10.md", Title: "Neg -1.0"},
		},
		Chunks: []retrieval.ChunkInput{
			{DocID: 4, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "apple", Vector: []float32{0, 0, 1, 0}},
			{DocID: 5, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "banana", Vector: []float32{-1, 0, 0, 0}},
			{DocID: 3, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "cherry", Vector: []float32{0.6, 0.8, 0, 0}},
			{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "date", Vector: []float32{1, 0, 0, 0}},
			{DocID: 2, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "elderberry", Vector: []float32{0.8, 0.6, 0, 0}},
		},
	})

	emb := &fakeEmbedder{
		enabled: true,
		embedFn: func(_ context.Context, _ string) ([]float32, error) {
			return []float32{1, 0, 0, 0}, nil
		},
	}

	res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "zzz_no_lexical_match_zzz",
	}, emb, nil)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if res.Mode != "hybrid" {
		t.Fatalf("Mode = %q, want %q", res.Mode, "hybrid")
	}
	if res.ConfidenceCalibrated || res.LowConfidence {
		t.Fatalf("expected uncalibrated result without reranker, got %+v", res)
	}
	if len(res.Hits) < 3 {
		t.Fatalf("got %d hits, want at least 3 positive-dot docs", len(res.Hits))
	}
	wantTop3 := []string{"dot10.md", "dot08.md", "dot06.md"}
	gotTop3 := []string{res.Hits[0].Path, res.Hits[1].Path, res.Hits[2].Path}
	if !slices.Equal(gotTop3, wantTop3) {
		t.Fatalf("top 3 = %v, want %v", gotTop3, wantTop3)
	}
	if !(res.Hits[0].Score > res.Hits[1].Score && res.Hits[1].Score > res.Hits[2].Score) {
		t.Fatalf("scores not strictly decreasing: %v, %v, %v",
			res.Hits[0].Score, res.Hits[1].Score, res.Hits[2].Score)
	}
}

func TestSearch_EmbedderSkippedWhenDisabledOrNoVectors(t *testing.T) {
	t.Run("disabled embedder not called", func(t *testing.T) {
		data := mustBuild(t, retrieval.BuildInput{
			VectorDim: 2,
			Docs:      []retrieval.DocInput{{DocID: 1, Path: "a.md", Title: "A"}},
			Chunks:    []retrieval.ChunkInput{{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "golang", Vector: []float32{1, 0}}},
		})
		emb := &fakeEmbedder{enabled: false}
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "golang"}, emb, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if emb.calls.Load() != 0 {
			t.Fatalf("disabled embedder was called %d times, want 0", emb.calls.Load())
		}
		if res.Mode != "bm25" {
			t.Fatalf("Mode = %q, want bm25", res.Mode)
		}
	})

	t.Run("enabled embedder skipped when VectorDim == 0", func(t *testing.T) {
		data := mustBuild(t, retrieval.BuildInput{
			VectorDim: 0,
			Docs:      []retrieval.DocInput{{DocID: 1, Path: "a.md", Title: "A"}},
			Chunks:    []retrieval.ChunkInput{{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 2, Text: "golang"}},
		})
		emb := &fakeEmbedder{
			enabled: true,
			embedFn: func(context.Context, string) ([]float32, error) {
				return []float32{1, 0}, nil
			},
		}
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "golang"}, emb, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if emb.calls.Load() != 0 {
			t.Fatalf("embedder was called %d times when VectorDim==0, want 0", emb.calls.Load())
		}
		if len(res.Hits) != 1 || res.Hits[0].Path != "a.md" {
			t.Fatalf("unexpected hits: %+v", res.Hits)
		}
	})
}

// --- 5. Parallel BM25 + EmbedQuery & Strict Fail-Fast ---

func TestSearch_EmbedQueryControlAndCancellation(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		VectorDim: 2,
		Docs:      []retrieval.DocInput{{DocID: 1, Path: "a.md", Title: "A"}},
		Chunks:    []retrieval.ChunkInput{{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "parallel execution test", Vector: []float32{1, 0}}},
	})

	// Verify EmbedQuery receives req.Question and honors context cancellation while blocked.
	started := make(chan string, 1)
	emb := &fakeEmbedder{
		enabled: true,
		embedFn: func(ctx context.Context, text string) ([]float32, error) {
			started <- text
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := retrieval.Search(ctx, data, retrieval.SearchRequest{
			Question: "parallel execution",
		}, emb, nil)
		errCh <- err
	}()

	gotText := <-started
	if gotText != "parallel execution" {
		t.Fatalf("EmbedQuery text = %q, want %q", gotText, "parallel execution")
	}
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Search err = %v, want context.Canceled", err)
	}
}

func TestSearch_StrictFailFastOnInferenceErrors(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		VectorDim: 2,
		Docs:      []retrieval.DocInput{{DocID: 1, Path: "a.md", Title: "A"}},
		Chunks:    []retrieval.ChunkInput{{DocID: 1, Ordinal: 0, StartLine: 1, EndLine: 5, Text: "strong lexical match", Vector: []float32{1, 0}}},
	})

	t.Run("enabled embedder failure fails search cleanly", func(t *testing.T) {
		emb := &fakeEmbedder{
			enabled: true,
			embedFn: func(context.Context, string) ([]float32, error) {
				return nil, fmt.Errorf("upstream down: %w", infer.ErrUnavailable)
			},
		}
		_, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: "strong lexical match",
		}, emb, nil)
		if !errors.Is(err, infer.ErrUnavailable) {
			t.Fatalf("err = %v, want errors.Is(_, infer.ErrUnavailable)", err)
		}
	})

	t.Run("enabled reranker failure fails search cleanly", func(t *testing.T) {
		rr := &fakeReranker{
			enabled: true,
			rerankFn: func(context.Context, string, []string) ([]infer.RerankScore, error) {
				return nil, fmt.Errorf("bad rerank payload: %w", infer.ErrInvalidResponse)
			},
		}
		_, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: "strong lexical match",
		}, nil, rr)
		if !errors.Is(err, infer.ErrInvalidResponse) {
			t.Fatalf("err = %v, want errors.Is(_, infer.ErrInvalidResponse)", err)
		}
	})

	t.Run("reranker context cancellation preserved", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		rr := &fakeReranker{
			enabled: true,
			rerankFn: func(ctx context.Context, _ string, _ []string) ([]infer.RerankScore, error) {
				cancel()
				return nil, ctx.Err()
			},
		}
		_, err := retrieval.Search(ctx, data, retrieval.SearchRequest{
			Question: "strong lexical match",
		}, nil, rr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

// --- 6. Adversarial summary pseudo-chunk tests ---

func TestSearch_AdversarialSummaryNeverLeaksIntoAnchorOrSnippet(t *testing.T) {
	const summarySentinel = "SUMMARY_ONLY_SENTINEL_NEVER_LEAK"

	t.Run("summary ranks #1 with matching body candidate -> uses best body chunk", func(t *testing.T) {
		data := mustBuild(t, retrieval.BuildInput{
			VectorDim: 2,
			Docs: []retrieval.DocInput{
				{DocID: 1, Path: "guide.md", Title: "Guide"},
			},
			Chunks: []retrieval.ChunkInput{
				{
					DocID:     1,
					IsSummary: true,
					StartLine: 0,
					EndLine:   0,
					Text:      summarySentinel + " kubernetes ingress tls certificate rotation",
					Vector:    []float32{1, 0},
				},
				{
					DocID:       1,
					IsSummary:   false,
					Ordinal:     0,
					HeadingPath: "Intro",
					StartLine:   1,
					EndLine:     10,
					Text:        "BODY_ZERO general overview of cluster setup",
					Vector:      []float32{0, 1},
				},
				{
					DocID:       1,
					IsSummary:   false,
					Ordinal:     1,
					HeadingPath: "Ingress > TLS",
					StartLine:   20,
					EndLine:     35,
					Text:        "BODY_ONE ingress tls certificate configuration steps",
					Vector:      []float32{0.8, 0.6},
				},
			},
		})

		emb := &fakeEmbedder{
			enabled: true,
			embedFn: func(context.Context, string) ([]float32, error) {
				return []float32{1, 0}, nil
			},
		}
		rr := &fakeReranker{
			enabled: true,
			rerankFn: func(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
				scores := make([]infer.RerankScore, len(docs))
				for i, d := range docs {
					switch {
					case strings.Contains(d, summarySentinel):
						scores[i] = infer.RerankScore{Index: i, RawScore: 5.0} // Summary wins #1
					case strings.Contains(d, "BODY_ONE"):
						scores[i] = infer.RerankScore{Index: i, RawScore: 1.5}
					default:
						scores[i] = infer.RerankScore{Index: i, RawScore: -1.0}
					}
				}
				return scores, nil
			},
		}

		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: "kubernetes ingress tls certificate",
		}, emb, rr)
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(res.Hits) != 1 {
			t.Fatalf("hits = %d, want 1", len(res.Hits))
		}
		h := res.Hits[0]
		if h.Anchor.StartLine != 20 || h.Anchor.EndLine != 35 || h.Anchor.HeadingPath != "Ingress > TLS" {
			t.Fatalf("Anchor = %+v, want best body chunk {Ingress > TLS 20 35}", h.Anchor)
		}
		if strings.Contains(h.Snippet, summarySentinel) {
			t.Fatalf("Snippet leaked summary text: %q", h.Snippet)
		}
		if !strings.Contains(h.Snippet, "BODY_ONE") {
			t.Fatalf("Snippet %q does not come from selected Anchor body chunk BODY_ONE", h.Snippet)
		}
	})

	t.Run("summary wins with zero matching body candidates -> falls back to first body chunk (lowest Ordinal)", func(t *testing.T) {
		data := mustBuild(t, retrieval.BuildInput{
			Docs: []retrieval.DocInput{
				{DocID: 1, Path: "fallback.md", Title: "Fallback Doc"},
			},
			Chunks: []retrieval.ChunkInput{
				// Intentionally supply Ordinal 2 before Ordinal 0 to verify lowest Ordinal selection.
				{
					DocID:       1,
					IsSummary:   false,
					Ordinal:     2,
					HeadingPath: "Chapter 2",
					StartLine:   50,
					EndLine:     70,
					Text:        "BODY_SECOND unrelated content",
				},
				{
					DocID:     1,
					IsSummary: true,
					StartLine: 0,
					EndLine:   0,
					Text:      summarySentinel + " unique_summary_only_keyword",
				},
				{
					DocID:       1,
					IsSummary:   false,
					Ordinal:     0,
					HeadingPath: "Chapter 0",
					StartLine:   1,
					EndLine:     15,
					Text:        "BODY_FIRST opening paragraph",
				},
			},
		})

		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: "unique_summary_only_keyword",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Search error: %v", err)
		}
		if len(res.Hits) != 1 {
			t.Fatalf("hits = %d, want 1", len(res.Hits))
		}
		h := res.Hits[0]
		if h.Anchor.StartLine != 1 || h.Anchor.EndLine != 15 || h.Anchor.HeadingPath != "Chapter 0" {
			t.Fatalf("Anchor = %+v, want first body chunk {Chapter 0 1 15}", h.Anchor)
		}
		if strings.Contains(h.Snippet, summarySentinel) {
			t.Fatalf("Snippet leaked summary text: %q", h.Snippet)
		}
		if !strings.Contains(h.Snippet, "BODY_FIRST") {
			t.Fatalf("Snippet %q does not come from first body chunk BODY_FIRST", h.Snippet)
		}
	})
}

func TestSearch_SummaryDoesNotConsumePerDocBodyRerankQuota(t *testing.T) {
	// Compare two otherwise identical docs:
	// - Doc 1 has 1 summary pseudo-chunk + 6 matching body chunks.
	// - Doc 2 has 0 summary pseudo-chunks + 6 identical matching body chunks.
	// Both must receive the exact same number of body chunks in reranker.Rerank.
	const numBodyChunks = 6
	var chunks []retrieval.ChunkInput
	chunks = append(chunks, retrieval.ChunkInput{
		DocID:     1,
		IsSummary: true,
		StartLine: 0,
		EndLine:   0,
		Text:      "DOC1_SUMMARY quota_probe_term quota_probe_term quota_probe_term",
	})
	for i := range numBodyChunks {
		chunks = append(chunks,
			retrieval.ChunkInput{
				DocID:       1,
				IsSummary:   false,
				Ordinal:     i,
				HeadingPath: fmt.Sprintf("D1 S%d", i),
				StartLine:   i*10 + 1,
				EndLine:     i*10 + 8,
				Text:        fmt.Sprintf("DOC1_BODY_%d quota_probe_term details", i),
			},
			retrieval.ChunkInput{
				DocID:       2,
				IsSummary:   false,
				Ordinal:     i,
				HeadingPath: fmt.Sprintf("D2 S%d", i),
				StartLine:   i*10 + 1,
				EndLine:     i*10 + 8,
				Text:        fmt.Sprintf("DOC2_BODY_%d quota_probe_term details", i),
			},
		)
	}

	data := mustBuild(t, retrieval.BuildInput{
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "with_summary.md", Title: "With Summary"},
			{DocID: 2, Path: "without_summary.md", Title: "Without Summary"},
		},
		Chunks: chunks,
	})

	var doc1Bodies, doc2Bodies, doc1Summaries int
	rr := &fakeReranker{
		enabled: true,
		rerankFn: func(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
			scores := make([]infer.RerankScore, len(docs))
			for i, d := range docs {
				switch {
				case strings.Contains(d, "DOC1_SUMMARY"):
					doc1Summaries++
				case strings.Contains(d, "DOC1_BODY_"):
					doc1Bodies++
				case strings.Contains(d, "DOC2_BODY_"):
					doc2Bodies++
				}
				scores[i] = infer.RerankScore{Index: i, RawScore: 1.0}
			}
			return scores, nil
		},
	}

	_, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "quota_probe_term",
	}, nil, rr)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if doc1Bodies == 0 || doc2Bodies == 0 {
		t.Fatalf("expected body chunks sent to reranker, got doc1Bodies=%d doc2Bodies=%d", doc1Bodies, doc2Bodies)
	}
	if doc1Bodies != doc2Bodies {
		t.Fatalf("summary consumed body rerank quota: doc1Bodies=%d (with %d summary) != doc2Bodies=%d (without summary)",
			doc1Bodies, doc1Summaries, doc2Bodies)
	}
}

func TestSearch_SummaryOnlyDocExcludedFromHits(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "summary_only.md", Title: "Summary Only"},
			{DocID: 2, Path: "has_body.md", Title: "Has Body"},
		},
		Chunks: []retrieval.ChunkInput{
			{
				DocID:     1,
				IsSummary: true,
				StartLine: 0,
				EndLine:   0,
				Text:      "zqxsummaryonly sharedbodyprobe",
			},
			{
				DocID:     2,
				IsSummary: false,
				Ordinal:   0,
				StartLine: 1,
				EndLine:   10,
				Text:      "sharedbodyprobe unrelatedbodyword content",
			},
		},
	})

	// Query matching only the summary-only doc -> excluded, 0 hits.
	resOnly, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "zqxsummaryonly",
	}, nil, nil)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(resOnly.Hits) != 0 {
		t.Fatalf("summary-only doc must be excluded, got hits: %+v", resOnly.Hits)
	}

	// Query matching both -> only has_body.md is returned.
	resBoth, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "sharedbodyprobe",
	}, nil, nil)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(resBoth.Hits) != 1 || resBoth.Hits[0].Path != "has_body.md" {
		t.Fatalf("hits = %+v, want only has_body.md", resBoth.Hits)
	}
}

func TestSearch_OtherLocationsBodyOnlyAndNoDuplicateAnchor(t *testing.T) {
	data := mustBuild(t, retrieval.BuildInput{
		Docs: []retrieval.DocInput{
			{DocID: 1, Path: "multi.md", Title: "Multi-chunk Doc"},
		},
		Chunks: []retrieval.ChunkInput{
			{DocID: 1, IsSummary: true, StartLine: 0, EndLine: 0, Text: "arch_token summary overview"},
			{DocID: 1, Ordinal: 0, HeadingPath: "H1", StartLine: 1, EndLine: 10, Text: "arch_token arch_token arch_token primary section"},
			{DocID: 1, Ordinal: 1, HeadingPath: "H2", StartLine: 11, EndLine: 20, Text: "arch_token secondary section"},
			{DocID: 1, Ordinal: 2, HeadingPath: "H3", StartLine: 21, EndLine: 30, Text: "arch_token tertiary section"},
			{DocID: 1, Ordinal: 3, HeadingPath: "H4", StartLine: 31, EndLine: 40, Text: "arch_token fourth section"},
		},
	})

	res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
		Question: "arch_token",
	}, nil, nil)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("hits = %d, want 1", len(res.Hits))
	}
	h := res.Hits[0]
	if h.Anchor.StartLine < 1 || h.Anchor.EndLine < h.Anchor.StartLine {
		t.Fatalf("invalid Anchor: %+v", h.Anchor)
	}
	if len(h.OtherLocations) == 0 {
		t.Fatalf("expected non-empty OtherLocations for multi-chunk matching doc")
	}
	seen := map[retrieval.Location]bool{h.Anchor: true}
	for _, loc := range h.OtherLocations {
		if loc.StartLine < 1 || loc.EndLine < loc.StartLine {
			t.Fatalf("OtherLocations contains non-body/summary location: %+v", loc)
		}
		if loc == h.Anchor {
			t.Fatalf("OtherLocations duplicates Anchor: %+v", loc)
		}
		if seen[loc] {
			t.Fatalf("OtherLocations contains duplicate entry: %+v", loc)
		}
		seen[loc] = true
	}
}

// --- 7. ConfidenceCalibrated, Sigmoid scoring, LowConfidence cap ---

func TestSearch_ConfidenceCalibratedAndLowConfidenceCap(t *testing.T) {
	const numDocs = 6
	docs := make([]retrieval.DocInput, numDocs)
	chunks := make([]retrieval.ChunkInput, numDocs)
	for i := range numDocs {
		id := int64(i + 1)
		docs[i] = retrieval.DocInput{DocID: id, Path: fmt.Sprintf("d%d.md", i+1), Title: fmt.Sprintf("Doc %d", i+1)}
		chunks[i] = retrieval.ChunkInput{
			DocID:     id,
			Ordinal:   0,
			StartLine: 1,
			EndLine:   5,
			Text:      fmt.Sprintf("calib_term doc_%d", i+1),
		}
	}
	data := mustBuild(t, retrieval.BuildInput{Docs: docs, Chunks: chunks})

	t.Run("reranker nil -> ConfidenceCalibrated false", func(t *testing.T) {
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "calib_term"}, nil, nil)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("got (cal=%v, low=%v), want (false, false)", res.ConfidenceCalibrated, res.LowConfidence)
		}
	})

	t.Run("reranker disabled -> ConfidenceCalibrated false and not called", func(t *testing.T) {
		rr := &fakeReranker{enabled: false}
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "calib_term"}, nil, rr)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if rr.calls.Load() != 0 {
			t.Fatalf("disabled reranker called %d times", rr.calls.Load())
		}
		if res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("got (cal=%v, low=%v), want (false, false)", res.ConfidenceCalibrated, res.LowConfidence)
		}
	})

	t.Run("reranker enabled but 0 candidates -> ConfidenceCalibrated false", func(t *testing.T) {
		rr := &fakeReranker{enabled: true}
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "no_such_token_anywhere"}, nil, rr)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if rr.calls.Load() != 0 {
			t.Fatalf("reranker called %d times on 0 candidates, want 0", rr.calls.Load())
		}
		if res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("got (cal=%v, low=%v), want (false, false)", res.ConfidenceCalibrated, res.LowConfidence)
		}
	})

	t.Run("high confidence calibrated sigmoid score", func(t *testing.T) {
		rr := &fakeReranker{
			enabled: true,
			rerankFn: func(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
				scores := make([]infer.RerankScore, len(docs))
				for i, d := range docs {
					if strings.Contains(d, "doc_3") {
						scores[i] = infer.RerankScore{Index: i, RawScore: 2.0}
					} else {
						scores[i] = infer.RerankScore{Index: i, RawScore: 0.0}
					}
				}
				return scores, nil
			},
		}
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "calib_term"}, nil, rr)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if res.Mode != "bm25+rerank" {
			t.Fatalf("Mode = %q, want bm25+rerank", res.Mode)
		}
		if !res.ConfidenceCalibrated || res.LowConfidence {
			t.Fatalf("got (cal=%v, low=%v), want (true, false)", res.ConfidenceCalibrated, res.LowConfidence)
		}
		if len(res.Hits) != numDocs {
			t.Fatalf("hits = %d, want %d", len(res.Hits), numDocs)
		}
		if res.Hits[0].Path != "d3.md" {
			t.Fatalf("top hit = %q, want d3.md", res.Hits[0].Path)
		}
		wantScore := sigmoid(2.0)
		if math.Abs(res.Hits[0].Score-wantScore) > 1e-6 {
			t.Fatalf("top score = %v, want sigmoid(2.0) ≈ %v", res.Hits[0].Score, wantScore)
		}
	})

	t.Run("extreme logits numerically stable", func(t *testing.T) {
		rr := &fakeReranker{
			enabled: true,
			rerankFn: func(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
				scores := make([]infer.RerankScore, len(docs))
				for i := range docs {
					if i == 0 {
						scores[i] = infer.RerankScore{Index: i, RawScore: 1000.0}
					} else {
						scores[i] = infer.RerankScore{Index: i, RawScore: -1000.0}
					}
				}
				return scores, nil
			},
		}
		res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{Question: "calib_term"}, nil, rr)
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		for _, h := range res.Hits {
			if math.IsNaN(h.Score) || math.IsInf(h.Score, 0) || h.Score < 0 || h.Score > 1 {
				t.Fatalf("unstable score for %s: %v", h.Path, h.Score)
			}
		}
	})

	t.Run("low confidence cap min(effectiveLimit, LowConfidenceMaxHits, availableHits)", func(t *testing.T) {
		lowRR := &fakeReranker{
			enabled: true,
			rerankFn: func(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
				scores := make([]infer.RerankScore, len(docs))
				for i := range docs {
					// sigmoid(-2.0) ≈ 0.1192 < LowConfidenceThreshold (0.35)
					scores[i] = infer.RerankScore{Index: i, RawScore: -2.0 - float64(i)*0.2}
				}
				return scores, nil
			},
		}

		// Case 1: effectiveLimit=10, LowConfidenceMaxHits=3, availableHits=6 -> 3
		res1, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: "calib_term",
		}, nil, lowRR)
		if err != nil {
			t.Fatalf("case 1 err: %v", err)
		}
		if !res1.ConfidenceCalibrated || !res1.LowConfidence {
			t.Fatalf("case 1 flags = (cal=%v, low=%v), want (true, true)", res1.ConfidenceCalibrated, res1.LowConfidence)
		}
		if len(res1.Hits) != retrieval.LowConfidenceMaxHits {
			t.Fatalf("case 1 hits = %d, want %d", len(res1.Hits), retrieval.LowConfidenceMaxHits)
		}

		// Case 2: effectiveLimit=2, LowConfidenceMaxHits=3, availableHits=6 -> 2
		res2, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
			Question: "calib_term",
			Limit:    intPtr(2),
		}, nil, lowRR)
		if err != nil {
			t.Fatalf("case 2 err: %v", err)
		}
		if !res2.ConfidenceCalibrated || !res2.LowConfidence {
			t.Fatalf("case 2 flags = (cal=%v, low=%v), want (true, true)", res2.ConfidenceCalibrated, res2.LowConfidence)
		}
		if len(res2.Hits) != 2 {
			t.Fatalf("case 2 hits = %d, want 2", len(res2.Hits))
		}

		// Case 3: effectiveLimit=10, LowConfidenceMaxHits=3, availableHits=2 -> 2
		smallData := mustBuild(t, retrieval.BuildInput{
			Docs:   docs[:2],
			Chunks: chunks[:2],
		})
		res3, err := retrieval.Search(context.Background(), smallData, retrieval.SearchRequest{
			Question: "calib_term",
		}, nil, lowRR)
		if err != nil {
			t.Fatalf("case 3 err: %v", err)
		}
		if !res3.ConfidenceCalibrated || !res3.LowConfidence {
			t.Fatalf("case 3 flags = (cal=%v, low=%v), want (true, true)", res3.ConfidenceCalibrated, res3.LowConfidence)
		}
		if len(res3.Hits) != 2 {
			t.Fatalf("case 3 hits = %d, want 2", len(res3.Hits))
		}
	})
}

// --- 8. Concurrent Search calls on shared *SearchData (for -race) ---

func TestSearch_ConcurrentSharedSearchData(t *testing.T) {
	const numDocs = 20
	docs := make([]retrieval.DocInput, numDocs)
	var chunks []retrieval.ChunkInput
	for i := range numDocs {
		id := int64(i + 1)
		docs[i] = retrieval.DocInput{
			DocID: id,
			Path:  fmt.Sprintf("concurrent/doc-%02d.md", i),
			Title: fmt.Sprintf("Concurrent Doc %d", i),
		}
		angle := float64(i) * math.Pi / float64(numDocs)
		vec := []float32{float32(math.Cos(angle)), float32(math.Sin(angle))}
		chunks = append(chunks,
			retrieval.ChunkInput{
				DocID:     id,
				IsSummary: true,
				StartLine: 0,
				EndLine:   0,
				Text:      fmt.Sprintf("摘要 topic_%d distributed consensus 分布式", i%5),
				Vector:    vec,
			},
			retrieval.ChunkInput{
				DocID:       id,
				IsSummary:   false,
				Ordinal:     0,
				HeadingPath: "Overview",
				StartLine:   1,
				EndLine:     15,
				Text:        fmt.Sprintf("body topic_%d distributed consensus 分布式系统", i%5),
				Vector:      vec,
			},
			retrieval.ChunkInput{
				DocID:       id,
				IsSummary:   false,
				Ordinal:     1,
				HeadingPath: "Details",
				StartLine:   16,
				EndLine:     30,
				Text:        fmt.Sprintf("details topic_%d storage engine 存储引擎", i%5),
				Vector:      vec,
			},
		)
	}
	data := mustBuild(t, retrieval.BuildInput{
		VectorDim: 2,
		Docs:      docs,
		Chunks:    chunks,
	})

	emb := &fakeEmbedder{
		enabled: true,
		embedFn: func(_ context.Context, _ string) ([]float32, error) {
			return []float32{1, 0}, nil
		},
	}
	rr := &fakeReranker{
		enabled: true,
		rerankFn: func(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
			scores := make([]infer.RerankScore, len(docs))
			for i := range docs {
				scores[i] = infer.RerankScore{Index: i, RawScore: 1.0 - float64(i)*0.05}
			}
			return scores, nil
		},
	}

	const goroutines = 16
	const itersPerGoroutine = 40
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := range goroutines {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for it := range itersPerGoroutine {
				q := fmt.Sprintf("topic_%d 分布式", (gid+it)%5)
				var e infer.Embedder
				var r infer.Reranker
				switch (gid + it) % 4 {
				case 0:
					// BM25 only
				case 1:
					e = emb
				case 2:
					r = rr
				case 3:
					e = emb
					r = rr
				}
				res, err := retrieval.Search(context.Background(), data, retrieval.SearchRequest{
					Question: q,
					Limit:    intPtr(5),
				}, e, r)
				if err != nil {
					errCh <- fmt.Errorf("goroutine %d iter %d: %w", gid, it, err)
					return
				}
				if len(res.Hits) == 0 {
					errCh <- fmt.Errorf("goroutine %d iter %d: expected hits for %q", gid, it, q)
					return
				}
				for _, h := range res.Hits {
					if h.Anchor.StartLine < 1 {
						errCh <- fmt.Errorf("goroutine %d iter %d: summary leaked into anchor %+v", gid, it, h.Anchor)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
}
