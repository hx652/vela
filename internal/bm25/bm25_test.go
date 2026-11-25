package bm25_test

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/hx652/vela/internal/bm25"
	"github.com/hx652/vela/internal/model"
)

func TestTokenize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "empty",
			in:   "",
			want: nil,
		},
		{
			name: "punctuation only",
			in:   "--- !!! () []",
			want: nil,
		},
		{
			name: "single han rune",
			in:   "库",
			want: []string{"库"},
		},
		{
			name: "han bigrams",
			in:   "数据库索引",
			want: []string{"数据", "据库", "库索", "索引"},
		},
		{
			name: "ascii split on separators and lowercased",
			in:   "sqlite-vec Go_1.24 HTTP/2",
			want: []string{"sqlite", "vec", "go", "1", "24", "http", "2"},
		},
		{
			name: "mixed cjk and ascii",
			in:   "使用SQLite-vec实现BM25检索",
			want: []string{"使用", "sqlite", "vec", "实现", "bm25", "检索"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := bm25.Tokenize(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Tokenize(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func sampleCorpus() ([]model.Chunk, map[string]string) {
	titles := map[string]string{
		"arch/storage.md":   "SQLite 存储设计",
		"arch/retrieval.md": "BM25 检索与分片",
		"guides/docker.md":  "Docker 开发环境",
		"notes/cooking.md":  "番茄炒蛋做法",
		"notes/travel.md":   "京都旅行记录",
	}
	chunks := []model.Chunk{
		{
			DocPath:     "arch/storage.md",
			ChunkIndex:  0,
			HeadingPath: "summary",
			StartLine:   1,
			EndLine:     4,
			Content:     "使用 SQLite 存储文档元数据与链接关系。",
		},
		{
			DocPath:     "arch/storage.md",
			ChunkIndex:  1,
			HeadingPath: "SQLite 存储设计 > WAL 模式",
			StartLine:   10,
			EndLine:     15,
			Content:     "启用 SQLite WAL 模式和 sqlite-vec 扩展以支持并发读写与向量检索。",
		},
		{
			DocPath:     "arch/retrieval.md",
			ChunkIndex:  0,
			HeadingPath: "BM25 检索与分片 > 分词策略",
			StartLine:   5,
			EndLine:     12,
			Content:     "中文使用二元切分 bigram，英文按非字母数字分隔，BM25 参数为 k1=1.2, b=0.75。",
		},
		{
			DocPath:     "guides/docker.md",
			ChunkIndex:  0,
			HeadingPath: "Docker 开发环境 > 测试命令",
			StartLine:   3,
			EndLine:     8,
			Content:     "通过 docker compose 运行 go test 进行单元测试。",
		},
		{
			DocPath:     "notes/cooking.md",
			ChunkIndex:  0,
			HeadingPath: "番茄炒蛋做法 > 步骤",
			StartLine:   2,
			EndLine:     6,
			Content:     "先炒鸡蛋盛出，再炒番茄出汁后混合调味。",
		},
		{
			DocPath:     "notes/travel.md",
			ChunkIndex:  0,
			HeadingPath: "京都旅行记录 > 交通",
			StartLine:   4,
			EndLine:     9,
			Content:     "乘坐新干线前往京都，使用 ICOCA 卡乘坐地铁。",
		},
	}
	return chunks, titles
}

func TestSearch_RankingAndDocDeduplication(t *testing.T) {
	chunks, titles := sampleCorpus()
	idx := bm25.Build(chunks, titles)

	// Query matches both chunks in arch/storage.md; only the highest-scoring chunk
	// (chunk 1 which also mentions sqlite-vec and WAL) should be returned for that doc.
	res := idx.Search("SQLite WAL 模式", []string{"sqlite-vec"}, 10)
	if res.LowConfidence {
		t.Fatalf("expected confident match, got LowConfidence=true (%q)", res.LowConfidenceHint)
	}
	if len(res.Hits) == 0 {
		t.Fatal("expected at least 1 hit")
	}

	top := res.Hits[0]
	if top.Chunk.DocPath != "arch/storage.md" || top.Chunk.ChunkIndex != 1 {
		t.Errorf("top hit = %s#%d, want arch/storage.md#1", top.Chunk.DocPath, top.Chunk.ChunkIndex)
	}
	if top.Title != "SQLite 存储设计" {
		t.Errorf("top.Title = %q, want %q", top.Title, "SQLite 存储设计")
	}

	// Verify doc deduplication: arch/storage.md must appear at most once.
	seen := make(map[string]int)
	for _, h := range res.Hits {
		seen[h.Chunk.DocPath]++
		if seen[h.Chunk.DocPath] > 1 {
			t.Errorf("duplicate DocPath in results: %s", h.Chunk.DocPath)
		}
	}
}

func TestSearch_NeverParsesQuerySyntax(t *testing.T) {
	chunks, titles := sampleCorpus()
	idx := bm25.Build(chunks, titles)

	// Special operators / punctuation must be treated as plain text via Tokenize.
	res := idx.Search(`"sqlite-vec" AND (WAL OR NOT *) field:SQLite`, []string{"k1=1.2"}, 5)
	if len(res.Hits) == 0 {
		t.Fatal("expected hits for query containing syntax-like characters")
	}
	if res.Hits[0].Chunk.DocPath != "arch/storage.md" {
		t.Errorf("top hit = %s, want arch/storage.md", res.Hits[0].Chunk.DocPath)
	}
}

func TestSearch_LowConfidenceSignals(t *testing.T) {
	chunks, titles := sampleCorpus()
	idx := bm25.Build(chunks, titles)

	t.Run("zero hits", func(t *testing.T) {
		res := idx.Search("量子纠缠超导芯片", nil, 10)
		if !res.LowConfidence || res.LowConfidenceHint == "" {
			t.Errorf("expected LowConfidence=true with hint, got %+v", res)
		}
		if len(res.Hits) != 0 {
			t.Errorf("expected 0 hits, got %d", len(res.Hits))
		}
	})

	t.Run("weak partial match caps hits and warns", func(t *testing.T) {
		// Many query terms, only "使用" matches loosely across unrelated docs.
		res := idx.Search("如何使用火星殖民地核聚变反应堆冷却液", nil, 10)
		if !res.LowConfidence || res.LowConfidenceHint == "" {
			t.Errorf("expected LowConfidence=true with hint, got %+v", res)
		}
		if len(res.Hits) == 0 || len(res.Hits) > 3 {
			t.Errorf("expected 1..3 closest hits on weak match, got %d", len(res.Hits))
		}
	})

	t.Run("empty index", func(t *testing.T) {
		empty := bm25.Build(nil, nil)
		res := empty.Search("SQLite", nil, 0)
		if !res.LowConfidence || res.LowConfidenceHint == "" {
			t.Errorf("expected LowConfidence=true on empty index, got %+v", res)
		}
	})
}

func TestSearch_DefaultLimitAndConcurrency(t *testing.T) {
	var chunks []model.Chunk
	titles := make(map[string]string)
	for i := 0; i < 15; i++ {
		p := fmt.Sprintf("doc-%02d.md", i)
		titles[p] = fmt.Sprintf("Document %d", i)
		chunks = append(chunks, model.Chunk{
			DocPath:    p,
			ChunkIndex: 0,
			Content:    fmt.Sprintf("Common golang concurrency guide part %d", i),
		})
	}
	idx := bm25.Build(chunks, titles)

	// Default limit should be 10 when limit <= 0.
	res := idx.Search("golang concurrency", nil, 0)
	if len(res.Hits) != 10 {
		t.Fatalf("len(Hits) with limit=0 = %d, want 10", len(res.Hits))
	}

	// Concurrent reads must be race-free.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				r := idx.Search("golang concurrency", []string{fmt.Sprintf("%d", id)}, 5)
				if len(r.Hits) == 0 {
					t.Errorf("goroutine %d got 0 hits", id)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestBuildSnippet(t *testing.T) {
	longText := strings.Repeat("这是一段前置背景描述文字，用于测试摘要定位效果。", 5) +
		"核心结论是 SQLite WAL 模式支持高并发读操作。" +
		strings.Repeat("后面还有一些补充说明和参考链接。", 5)

	snip := bm25.BuildSnippet(longText, []string{"sqlite", "wal"}, 50)
	if utf8.RuneCountInString(snip) > 50 {
		t.Errorf("snippet rune length = %d, want <= 50: %q", utf8.RuneCountInString(snip), snip)
	}
	if !strings.Contains(snip, "SQLite") {
		t.Errorf("expected snippet to contain matched term 'SQLite', got %q", snip)
	}
	if !strings.HasPrefix(snip, "...") || !strings.HasSuffix(snip, "...") {
		t.Errorf("expected leading and trailing ellipsis, got %q", snip)
	}

	// Fallback to start when no term matches.
	fallback := bm25.BuildSnippet(longText, []string{"不存在的词"}, 30)
	if !strings.HasPrefix(fallback, "这是一段") || !strings.HasSuffix(fallback, "...") {
		t.Errorf("unexpected fallback snippet: %q", fallback)
	}

	// Short text returned intact with normalized whitespace.
	short := bm25.BuildSnippet("  hello\n\tworld  ", []string{"world"}, 50)
	if short != "hello world" {
		t.Errorf("short snippet = %q, want %q", short, "hello world")
	}
}
