package retrieval_test

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/retrieval"
)

const (
	benchNumChunks = 10_000
	benchVectorDim = 1024
	benchNumDocs   = 2_000 // 5 chunks per doc (1 summary + 4 body chunks)
)

// makeBenchBuildInput builds a deterministic 10,000-chunk, 1024-dim corpus with
// mixed CJK and ASCII text and unit-normalized dense vectors.
func makeBenchBuildInput() retrieval.BuildInput {
	rng := rand.New(rand.NewPCG(42, 1337))

	asciiVocab := []string{
		"raft", "consensus", "sqlite", "wal", "index", "vector", "bm25", "rerank",
		"hybrid", "snapshot", "cache", "latency", "memory", "goroutine", "context",
		"timeout", "http", "grpc", "storage", "engine", "query", "token", "chunk",
		"document", "summary", "anchor", "snippet", "calibration", "sigmoid", "quota",
	}
	cjkVocab := []string{
		"分布式", "共识算法", "倒排索引", "向量检索", "混合排序", "重排模型",
		"内存快照", "并发安全", "持久化", "日志复制", "性能优化", "置信度校准",
	}

	docs := make([]retrieval.DocInput, benchNumDocs)
	chunks := make([]retrieval.ChunkInput, 0, benchNumChunks)

	// Allocate one contiguous backing slice for all vectors to keep benchmark
	// fixture setup fast and low-overhead; BuildSearchData copies what it needs.
	allVecs := make([]float32, benchNumChunks*benchVectorDim)
	for i := range benchNumChunks {
		base := i * benchVectorDim
		var sumSq float64
		for d := range benchVectorDim {
			v := float32(rng.NormFloat64())
			allVecs[base+d] = v
			sumSq += float64(v) * float64(v)
		}
		invNorm := float32(1.0 / math.Sqrt(sumSq))
		for d := range benchVectorDim {
			allVecs[base+d] *= invNorm
		}
	}

	chunksPerDoc := benchNumChunks / benchNumDocs
	chunkIdx := 0
	for d := range benchNumDocs {
		docID := int64(d + 1)
		docs[d] = retrieval.DocInput{
			DocID: docID,
			Path:  fmt.Sprintf("kb/dir-%02d/doc-%04d.md", d%50, d),
			Title: fmt.Sprintf("Document %d %s", d, cjkVocab[d%len(cjkVocab)]),
		}
		for c := range chunksPerDoc {
			vec := allVecs[chunkIdx*benchVectorDim : (chunkIdx+1)*benchVectorDim]
			text := fmt.Sprintf(
				"%s %s %s %s %s %s section_%d doc_%d",
				asciiVocab[(d+c)%len(asciiVocab)],
				asciiVocab[(d*3+c*7)%len(asciiVocab)],
				asciiVocab[(d*5+c*11)%len(asciiVocab)],
				cjkVocab[(d+c)%len(cjkVocab)],
				cjkVocab[(d*2+c*5)%len(cjkVocab)],
				asciiVocab[(chunkIdx*13)%len(asciiVocab)],
				c, d,
			)
			if c == 0 {
				chunks = append(chunks, retrieval.ChunkInput{
					DocID:     docID,
					IsSummary: true,
					StartLine: 0,
					EndLine:   0,
					Text:      text,
					Vector:    vec,
				})
			} else {
				ord := c - 1
				chunks = append(chunks, retrieval.ChunkInput{
					DocID:       docID,
					IsSummary:   false,
					Ordinal:     ord,
					HeadingPath: fmt.Sprintf("Section %d", ord),
					StartLine:   ord*20 + 1,
					EndLine:     ord*20 + 18,
					Text:        text,
					Vector:      vec,
				})
			}
			chunkIdx++
		}
	}

	return retrieval.BuildInput{
		VectorDim: benchVectorDim,
		Docs:      docs,
		Chunks:    chunks,
	}
}

func makeBenchUnitQueryVec() []float32 {
	rng := rand.New(rand.NewPCG(99, 77))
	v := make([]float32, benchVectorDim)
	var sumSq float64
	for i := range v {
		x := float32(rng.NormFloat64())
		v[i] = x
		sumSq += float64(x) * float64(x)
	}
	invNorm := float32(1.0 / math.Sqrt(sumSq))
	for i := range v {
		v[i] *= invNorm
	}
	return v
}

type instantBenchEmbedder struct {
	vec []float32
}

func (e *instantBenchEmbedder) Enabled() bool       { return true }
func (e *instantBenchEmbedder) Fingerprint() string { return "bench:embedder:1024" }
func (e *instantBenchEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	return e.vec, nil
}
func (e *instantBenchEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = e.vec
	}
	return out, nil
}
func (e *instantBenchEmbedder) Health(_ context.Context) infer.HealthStatus {
	return infer.HealthStatus{Enabled: true, Healthy: true}
}

type instantBenchReranker struct{}

func (*instantBenchReranker) Enabled() bool { return true }
func (*instantBenchReranker) Rerank(_ context.Context, _ string, docs []string) ([]infer.RerankScore, error) {
	scores := make([]infer.RerankScore, len(docs))
	for i := range docs {
		scores[i] = infer.RerankScore{Index: i, RawScore: 2.0 - float64(i)*0.05}
	}
	return scores, nil
}
func (*instantBenchReranker) Health(_ context.Context) infer.HealthStatus {
	return infer.HealthStatus{Enabled: true, Healthy: true}
}

func BenchmarkBuildSearchData_10k(b *testing.B) {
	input := makeBenchBuildInput()
	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		data, err := retrieval.BuildSearchData(input)
		if err != nil {
			b.Fatalf("BuildSearchData error: %v", err)
		}
		if data.ChunkCount() != benchNumChunks {
			b.Fatalf("ChunkCount = %d, want %d", data.ChunkCount(), benchNumChunks)
		}
	}
}

func BenchmarkSearch_BM25_10k(b *testing.B) {
	input := makeBenchBuildInput()
	data, err := retrieval.BuildSearchData(input)
	if err != nil {
		b.Fatalf("BuildSearchData error: %v", err)
	}
	ctx := context.Background()
	req := retrieval.SearchRequest{
		Question: "raft consensus 分布式 向量检索",
		Keywords: []string{"bm25", "snapshot"},
		Limit:    intPtr(10),
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		res, err := retrieval.Search(ctx, data, req, nil, nil)
		if err != nil {
			b.Fatalf("Search error: %v", err)
		}
		if len(res.Hits) == 0 {
			b.Fatalf("expected non-empty hits")
		}
	}
}

func BenchmarkSearch_Hybrid_10k(b *testing.B) {
	input := makeBenchBuildInput()
	data, err := retrieval.BuildSearchData(input)
	if err != nil {
		b.Fatalf("BuildSearchData error: %v", err)
	}
	ctx := context.Background()
	req := retrieval.SearchRequest{
		Question: "raft consensus 分布式 向量检索",
		Keywords: []string{"bm25", "snapshot"},
		Limit:    intPtr(10),
	}
	emb := &instantBenchEmbedder{vec: makeBenchUnitQueryVec()}
	rr := &instantBenchReranker{}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		res, err := retrieval.Search(ctx, data, req, emb, rr)
		if err != nil {
			b.Fatalf("Search error: %v", err)
		}
		if len(res.Hits) == 0 {
			b.Fatalf("expected non-empty hits")
		}
	}
}
