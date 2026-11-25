package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hx652/vela/internal/httpapi"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/service"
	"github.com/hx652/vela/internal/store"
)

type testEnv struct {
	rootDir string
	server  *httptest.Server
	client  *http.Client
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	rootDir := t.TempDir()
	populateFixtureKB(t, rootDir)

	dbPath := filepath.Join(t.TempDir(), "vela.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", dbPath, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close(): %v", err)
		}
	})

	svc, err := service.New(rootDir, st, markdown.DefaultOptions())
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	srv := httptest.NewServer(httpapi.NewHandler(svc))
	t.Cleanup(srv.Close)

	return &testEnv{
		rootDir: rootDir,
		server:  srv,
		client:  srv.Client(),
	}
}

func writeFile(t *testing.T, rootDir, relPath, content string) {
	t.Helper()
	fullPath := filepath.Join(rootDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(fullPath), err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", fullPath, err)
	}
}

func populateFixtureKB(t *testing.T, rootDir string) {
	t.Helper()

	indexDoc := strings.Join([]string{
		"---",
		"summary: Knowledge base home covering architecture overview",
		"created: 2026-01-01",
		"updated: 2026-01-10",
		"---",
		"# Knowledge Base Home",
		"",
		"Welcome to the Vela test knowledge base.",
		"Read [Getting Started](./guides/getting-started.md) for setup.",
		"See also [One Way Target](notes/one-way-target.md) and [Missing Doc](./guides/does-not-exist.md).",
		"",
		"```markdown",
		"# fake heading",
		"[fake](./nope.md)",
		"```",
		"",
	}, "\n")
	writeFile(t, rootDir, "index.md", indexDoc)

	gettingStartedDoc := strings.Join([]string{
		"---",
		"summary: 蓝鲸星图架构总览与 zephyr-frontmatter-token 专属摘要",
		"created: 2026-01-02",
		"updated: 2026-01-12",
		"---",
		"# Getting Started",
		"",
		"## Installation",
		"Install Vela using Go toolchain and configure your Markdown directory.",
		"",
		"### Configuration",
		"Return to [Home](../index.md) for more navigation links.",
		"",
	}, "\n")
	writeFile(t, rootDir, "guides/getting-started.md", gettingStartedDoc)

	oneWayDoc := strings.Join([]string{
		"---",
		"summary: SQLite FTS5 and BM25 retrieval notes",
		"created: 2026-01-03",
		"updated: 2026-01-13",
		"---",
		"# One Way Target",
		"",
		"这是一篇关于 BM25 检索、中文分词与 SQLite 索引的独立笔记。",
		"This note intentionally has no outgoing links.",
		"独一无二被删文档标记 deletion-sentinel-token.",
		"",
	}, "\n")
	writeFile(t, rootDir, "notes/one-way-target.md", oneWayDoc)

	// Build a long section > 900 runes so the document splits into multiple chunks,
	// with matching terms spread across multiple parts to verify per-doc deduplication.
	var longSection strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&longSection,
			"第%d段：量子缓存一致性协议（quantum-cache-coherence）在分布式多副本存储中负责保证节点之间的读一致性与低延迟同步，避免脏读与陈旧视图问题，同时支持高并发写入与故障恢复。\n\n",
			i,
		)
	}
	longArticleDoc := strings.Join([]string{
		"---",
		"summary: Deep dive into distributed caching and consistency",
		"created: 2026-01-04",
		"updated: 2026-01-14",
		"---",
		"# 分布式系统长文档",
		"",
		"## 量子缓存一致性协议详解",
		"",
		longSection.String(),
		"## 容错与恢复设计",
		"",
		"在节点宕机后，量子缓存一致性协议（quantum-cache-coherence）会重新选举主节点并重放日志，确保状态机一致。",
		"",
	}, "\n")
	writeFile(t, rootDir, "notes/long-article.md", longArticleDoc)

	// Hidden directory file that must be ignored by sync, status, list, and search.
	hiddenDoc := strings.Join([]string{
		"---",
		"summary: Hidden git secret file",
		"---",
		"# Secret Hidden Note",
		"hidden-git-secret-token should never be indexed.",
		"",
	}, "\n")
	writeFile(t, rootDir, ".git/secret.md", hiddenDoc)
}

func (e *testEnv) getJSON(t *testing.T, path string, out any) (int, []byte) {
	t.Helper()
	resp, err := e.client.Get(e.server.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body GET %s: %v", path, err)
	}
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("unmarshal GET %s (body=%q): %v", path, string(body), err)
		}
	}
	return resp.StatusCode, body
}

func (e *testEnv) postJSON(t *testing.T, path string, reqBody any, out any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatalf("marshal POST %s: %v", path, err)
		}
		reader = bytes.NewReader(b)
	}
	resp, err := e.client.Post(e.server.URL+path, "application/json", reader)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body POST %s: %v", path, err)
	}
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("unmarshal POST %s (body=%q): %v", path, string(body), err)
		}
	}
	return resp.StatusCode, body
}

func TestFreshKBStatusBeforeSync(t *testing.T) {
	env := newTestEnv(t)

	var status model.StatusResponse
	code, body := env.getJSON(t, "/status", &status)
	if code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200; body=%s", code, body)
	}

	if status.DocCount != 0 {
		t.Errorf("DocCount = %d, want 0", status.DocCount)
	}
	if !status.Capabilities.BM25 {
		t.Errorf("Capabilities.BM25 = false, want true")
	}
	if status.Capabilities.Embedding {
		t.Errorf("Capabilities.Embedding = true, want false")
	}
	if status.Capabilities.Rerank {
		t.Errorf("Capabilities.Rerank = true, want false")
	}
	if !status.Pending.Stale {
		t.Errorf("Pending.Stale = false, want true")
	}
	if status.Pending.Added != 4 {
		t.Errorf("Pending.Added = %d, want 4 (hidden .git/secret.md must be ignored)", status.Pending.Added)
	}
}

func TestSyncListAndLinks(t *testing.T) {
	env := newTestEnv(t)

	var syncRes model.SyncResult
	code, body := env.postJSON(t, "/sync", nil, &syncRes)
	if code != http.StatusOK {
		t.Fatalf("POST /sync = %d, want 200; body=%s", code, body)
	}
	if syncRes.Added != 4 {
		t.Errorf("SyncResult.Added = %d, want 4", syncRes.Added)
	}
	if syncRes.Updated != 0 {
		t.Errorf("SyncResult.Updated = %d, want 0", syncRes.Updated)
	}
	if syncRes.Deleted != 0 {
		t.Errorf("SyncResult.Deleted = %d, want 0", syncRes.Deleted)
	}

	var status model.StatusResponse
	code, body = env.getJSON(t, "/status", &status)
	if code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200; body=%s", code, body)
	}
	if status.DocCount != 4 {
		t.Errorf("DocCount = %d, want 4", status.DocCount)
	}
	if status.ChunkCount <= 4 {
		t.Errorf("ChunkCount = %d, want > 4 (multi-heading and >900 rune docs should produce multiple chunks)", status.ChunkCount)
	}
	if status.Pending.Stale {
		t.Errorf("Pending.Stale = true after sync, want false (pending=%+v)", status.Pending)
	}

	var listRes model.ListResponse
	code, body = env.getJSON(t, "/list", &listRes)
	if code != http.StatusOK {
		t.Fatalf("GET /list = %d, want 200; body=%s", code, body)
	}
	if len(listRes.Items) != 4 {
		t.Fatalf("len(list.Items) = %d, want 4; items=%+v", len(listRes.Items), listRes.Items)
	}

	byPath := make(map[string]model.ListItem, len(listRes.Items))
	for _, item := range listRes.Items {
		if strings.HasPrefix(item.Path, ".git/") {
			t.Errorf("hidden file %q must not appear in GET /list", item.Path)
		}
		if !slices.IsSorted(item.OutLinks) {
			t.Errorf("OutLinks for %q not sorted: %v", item.Path, item.OutLinks)
		}
		if !slices.IsSorted(item.InLinks) {
			t.Errorf("InLinks for %q not sorted: %v", item.Path, item.InLinks)
		}
		byPath[item.Path] = item
	}

	idx, ok := byPath["index.md"]
	if !ok {
		t.Fatalf("index.md missing from GET /list")
	}
	if idx.Title != "Knowledge Base Home" {
		t.Errorf("index.md Title = %q, want %q", idx.Title, "Knowledge Base Home")
	}
	if idx.Summary != "Knowledge base home covering architecture overview" {
		t.Errorf("index.md Summary = %q", idx.Summary)
	}
	if idx.Created != "2026-01-01" || idx.Updated != "2026-01-10" {
		t.Errorf("index.md Created/Updated = %q/%q, want 2026-01-01/2026-01-10", idx.Created, idx.Updated)
	}
	wantIndexOut := []string{"guides/does-not-exist.md", "guides/getting-started.md", "notes/one-way-target.md"}
	if !slices.Equal(idx.OutLinks, wantIndexOut) {
		t.Errorf("index.md OutLinks = %v, want %v (must include dangling link and ignore fenced code block)", idx.OutLinks, wantIndexOut)
	}
	wantIndexIn := []string{"guides/getting-started.md"}
	if !slices.Equal(idx.InLinks, wantIndexIn) {
		t.Errorf("index.md InLinks = %v, want %v", idx.InLinks, wantIndexIn)
	}

	oneWay, ok := byPath["notes/one-way-target.md"]
	if !ok {
		t.Fatalf("notes/one-way-target.md missing from GET /list")
	}
	if len(oneWay.OutLinks) != 0 {
		t.Errorf("notes/one-way-target.md OutLinks = %v, want empty", oneWay.OutLinks)
	}
	wantOneWayIn := []string{"index.md"}
	if !slices.Equal(oneWay.InLinks, wantOneWayIn) {
		t.Errorf("notes/one-way-target.md InLinks = %v, want %v (reverse link to doc that did not link back)", oneWay.InLinks, wantOneWayIn)
	}

	// Subdirectory filter: GET /list?path=notes
	var subList model.ListResponse
	code, body = env.getJSON(t, "/list?path=notes", &subList)
	if code != http.StatusOK {
		t.Fatalf("GET /list?path=notes = %d, want 200; body=%s", code, body)
	}
	if len(subList.Items) != 2 {
		t.Fatalf("GET /list?path=notes returned %d items, want 2: %+v", len(subList.Items), subList.Items)
	}
	for _, item := range subList.Items {
		if !strings.HasPrefix(item.Path, "notes/") {
			t.Errorf("GET /list?path=notes returned unexpected path %q", item.Path)
		}
	}

	// Exact file filter: GET /list?path=guides/getting-started.md
	var exactList model.ListResponse
	code, body = env.getJSON(t, "/list?path="+url.QueryEscape("guides/getting-started.md"), &exactList)
	if code != http.StatusOK {
		t.Fatalf("GET /list?path=guides/getting-started.md = %d, want 200; body=%s", code, body)
	}
	if len(exactList.Items) != 1 || exactList.Items[0].Path != "guides/getting-started.md" {
		t.Fatalf("GET /list?path=guides/getting-started.md = %+v, want only guides/getting-started.md", exactList.Items)
	}
}

func TestSearchBehavior(t *testing.T) {
	env := newTestEnv(t)

	code, body := env.postJSON(t, "/sync", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /sync = %d, want 200; body=%s", code, body)
	}

	t.Run("special characters do not leak as query syntax", func(t *testing.T) {
		req := model.SearchRequest{
			Question: `AND OR "quotes" * (foo) [bar] BM25 检索`,
			Keywords: []string{`AND`, `OR`, `"quotes"`, `*`, `(foo)`, `[bar]`, `BM25`},
		}
		var res model.SearchResponse
		code, body := env.postJSON(t, "/search", req, &res)
		if code != http.StatusOK {
			t.Fatalf("POST /search with special chars = %d, want 200; body=%s", code, body)
		}
		if res.SyncCoverage.Pending.Stale {
			t.Errorf("SyncCoverage.Pending.Stale = true right after sync, want false")
		}
		foundOneWay := false
		for _, h := range res.Hits {
			if h.Path == "notes/one-way-target.md" {
				foundOneWay = true
			}
		}
		if !foundOneWay {
			t.Errorf("expected notes/one-way-target.md in hits for BM25 检索 query, got %+v", res.Hits)
		}

		// Also verify unbalanced syntax characters alone do not error.
		pureSpecial := model.SearchRequest{
			Question: `AND OR "unclosed * (foo [bar`,
			Keywords: []string{`"unclosed`, `(foo`, `[bar`, `NOT`, `*`},
		}
		var res2 model.SearchResponse
		code, body = env.postJSON(t, "/search", pureSpecial, &res2)
		if code != http.StatusOK {
			t.Fatalf("POST /search with unbalanced syntax chars = %d, want 200; body=%s", code, body)
		}
	})

	t.Run("multi-chunk long document deduplicated per doc", func(t *testing.T) {
		req := model.SearchRequest{
			Question: "量子缓存一致性协议",
			Keywords: []string{"quantum-cache-coherence"},
			Limit:    10,
		}
		var res model.SearchResponse
		code, body := env.postJSON(t, "/search", req, &res)
		if code != http.StatusOK {
			t.Fatalf("POST /search = %d, want 200; body=%s", code, body)
		}

		seen := make(map[string]int)
		var longHit *model.SearchHit
		for i := range res.Hits {
			h := &res.Hits[i]
			seen[h.Path]++
			if h.Path == "notes/long-article.md" {
				longHit = h
			}
		}
		for p, count := range seen {
			if count > 1 {
				t.Errorf("doc %q appeared %d times in hits, want at most 1", p, count)
			}
		}
		if longHit == nil {
			t.Fatalf("notes/long-article.md not found in hits: %+v", res.Hits)
		}
		if longHit.StartLine < 1 || longHit.StartLine > longHit.EndLine {
			t.Errorf("invalid line bounds for %s: start=%d end=%d", longHit.Path, longHit.StartLine, longHit.EndLine)
		}
		if strings.TrimSpace(longHit.Snippet) == "" {
			t.Errorf("empty snippet for %s", longHit.Path)
		}
	})

	t.Run("fenced code block heading is not parsed as heading and hidden dir not indexed", func(t *testing.T) {
		var res model.SearchResponse
		code, body := env.postJSON(t, "/search", model.SearchRequest{
			Question: "fake heading",
		}, &res)
		if code != http.StatusOK {
			t.Fatalf("POST /search = %d, want 200; body=%s", code, body)
		}
		for _, h := range res.Hits {
			if strings.Contains(h.HeadingPath, "fake heading") {
				t.Errorf("fenced code block '# fake heading' leaked into HeadingPath: %+v", h)
			}
		}

		var hiddenRes model.SearchResponse
		code, body = env.postJSON(t, "/search", model.SearchRequest{
			Question: "hidden-git-secret-token",
		}, &hiddenRes)
		if code != http.StatusOK {
			t.Fatalf("POST /search hidden token = %d, want 200; body=%s", code, body)
		}
		for _, h := range hiddenRes.Hits {
			if strings.HasPrefix(h.Path, ".git/") {
				t.Errorf("hidden file %q leaked into search hits: %+v", h.Path, h)
			}
		}
	})

	t.Run("frontmatter summary-only terms find document", func(t *testing.T) {
		req := model.SearchRequest{
			Question: "蓝鲸星图架构总览",
			Keywords: []string{"zephyr-frontmatter-token"},
		}
		var res model.SearchResponse
		code, body := env.postJSON(t, "/search", req, &res)
		if code != http.StatusOK {
			t.Fatalf("POST /search = %d, want 200; body=%s", code, body)
		}
		found := false
		for _, h := range res.Hits {
			if h.Path == "guides/getting-started.md" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected guides/getting-started.md when searching frontmatter summary-only terms, got %+v", res.Hits)
		}
	})

	t.Run("unrelated topic returns low confidence", func(t *testing.T) {
		req := model.SearchRequest{
			Question: "火星移民太空电梯量子香蕉",
		}
		var res model.SearchResponse
		code, body := env.postJSON(t, "/search", req, &res)
		if code != http.StatusOK {
			t.Fatalf("POST /search = %d, want 200; body=%s", code, body)
		}
		if !res.LowConfidence {
			t.Errorf("LowConfidence = false for unrelated query, want true (hits=%+v)", res.Hits)
		}
		if strings.TrimSpace(res.LowConfidenceHint) == "" {
			t.Errorf("LowConfidenceHint is empty, want non-empty")
		}
	})

	t.Run("sync_coverage.pending.stale flips true immediately on disk edit", func(t *testing.T) {
		writeFile(t, env.rootDir, "notes/one-way-target.md", strings.Join([]string{
			"---",
			"summary: SQLite FTS5 and BM25 retrieval notes (edited)",
			"created: 2026-01-03",
			"updated: 2026-01-20",
			"---",
			"# One Way Target",
			"",
			"Edited content on disk without running sync.",
			"",
		}, "\n"))

		var res model.SearchResponse
		code, body := env.postJSON(t, "/search", model.SearchRequest{Question: "BM25"}, &res)
		if code != http.StatusOK {
			t.Fatalf("POST /search = %d, want 200; body=%s", code, body)
		}
		if !res.SyncCoverage.Pending.Stale {
			t.Errorf("SyncCoverage.Pending.Stale = false after disk edit, want true (pending=%+v)", res.SyncCoverage.Pending)
		}
		if res.SyncCoverage.Pending.Modified < 1 {
			t.Errorf("SyncCoverage.Pending.Modified = %d, want >= 1", res.SyncCoverage.Pending.Modified)
		}
	})
}

func TestGetLineSlicingStalenessAndSecurity(t *testing.T) {
	env := newTestEnv(t)

	code, body := env.postJSON(t, "/sync", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("POST /sync = %d, want 200; body=%s", code, body)
	}

	rawBytes, err := os.ReadFile(filepath.Join(env.rootDir, "guides", "getting-started.md"))
	if err != nil {
		t.Fatalf("read guides/getting-started.md: %v", err)
	}
	origLines := strings.Split(strings.TrimSuffix(string(rawBytes), "\n"), "\n")
	wantSlice := strings.Join(origLines[1:5], "\n") // 1-based lines 2..5

	var getRes model.GetResult
	code, body = env.getJSON(t, "/get?path=guides/getting-started.md&start_line=2&end_line=5", &getRes)
	if code != http.StatusOK {
		t.Fatalf("GET /get = %d, want 200; body=%s", code, body)
	}
	if getRes.Path != "guides/getting-started.md" {
		t.Errorf("GetResult.Path = %q, want %q", getRes.Path, "guides/getting-started.md")
	}
	if getRes.StartLine != 2 || getRes.EndLine != 5 {
		t.Errorf("GetResult lines = %d..%d, want 2..5", getRes.StartLine, getRes.EndLine)
	}
	if getRes.TotalLines != len(origLines) {
		t.Errorf("GetResult.TotalLines = %d, want %d", getRes.TotalLines, len(origLines))
	}
	if getRes.Content != wantSlice {
		t.Errorf("GetResult.Content = %q, want %q", getRes.Content, wantSlice)
	}
	if getRes.Stale {
		t.Errorf("GetResult.Stale = true right after sync, want false")
	}

	// Modify file on disk without syncing -> stale must become true and content must reflect disk.
	updatedDoc := strings.Join([]string{
		"---",
		"summary: modified line 2",
		"created: 2026-01-02",
		"updated: 2026-01-25",
		"---",
		"# Getting Started Modified",
		"",
	}, "\n")
	writeFile(t, env.rootDir, "guides/getting-started.md", updatedDoc)

	var getStale model.GetResult
	code, body = env.getJSON(t, "/get?path=guides/getting-started.md&start_line=2&end_line=5", &getStale)
	if code != http.StatusOK {
		t.Fatalf("GET /get after edit = %d, want 200; body=%s", code, body)
	}
	if !getStale.Stale {
		t.Errorf("GetResult.Stale = false after disk edit, want true")
	}
	wantUpdatedSlice := strings.Join([]string{
		"summary: modified line 2",
		"created: 2026-01-02",
		"updated: 2026-01-25",
		"---",
	}, "\n")
	if getStale.Content != wantUpdatedSlice {
		t.Errorf("GetResult.Content after edit = %q, want %q", getStale.Content, wantUpdatedSlice)
	}

	// Security: outside file + symlink escape + path traversal must return 400 and never leak content.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.md")
	const secretPayload = "TOP_SECRET_OUTSIDE_CONTENT_DO_NOT_LEAK"
	if err := os.WriteFile(outsideFile, []byte("# Secret\n"+secretPayload+"\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	// Also place a file one level above rootDir so ../outside.md would resolve if unchecked.
	parentOutside := filepath.Join(filepath.Dir(env.rootDir), "outside.md")
	_ = os.WriteFile(parentOutside, []byte("# Parent Secret\n"+secretPayload+"\n"), 0o644)
	t.Cleanup(func() { _ = os.Remove(parentOutside) })

	symlinkPath := filepath.Join(env.rootDir, "escape-link.md")
	if err := os.Symlink(outsideFile, symlinkPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	traversalPaths := []string{
		"../outside.md",
		"/etc/passwd",
		"sub/../../outside.md",
		"escape-link.md",
	}
	for _, badPath := range traversalPaths {
		code, body := env.getJSON(t, "/get?path="+url.QueryEscape(badPath), nil)
		if code != http.StatusBadRequest {
			t.Errorf("GET /get?path=%q = %d, want 400; body=%s", badPath, code, body)
		}
		if strings.Contains(string(body), secretPayload) || strings.Contains(string(body), "root:") {
			t.Errorf("GET /get?path=%q leaked forbidden file content: %s", badPath, body)
		}
	}

	// Non-existent file inside root must return 404.
	code, body = env.getJSON(t, "/get?path=guides/does-not-exist.md", nil)
	if code != http.StatusNotFound {
		t.Errorf("GET /get non-existent file = %d, want 404; body=%s", code, body)
	}
}

func TestIncrementalAndConcurrentSync(t *testing.T) {
	env := newTestEnv(t)

	code, body := env.postJSON(t, "/sync", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("initial POST /sync = %d, want 200; body=%s", code, body)
	}

	// Modify 1 file, add 1 file, delete 1 file.
	writeFile(t, env.rootDir, "guides/getting-started.md", strings.Join([]string{
		"---",
		"summary: Updated getting started guide",
		"created: 2026-01-02",
		"updated: 2026-02-01",
		"---",
		"# Getting Started",
		"",
		"Updated installation instructions with incremental-update-marker.",
		"",
	}, "\n"))

	writeFile(t, env.rootDir, "notes/brand-new.md", strings.Join([]string{
		"---",
		"summary: Brand new incremental note",
		"created: 2026-02-01",
		"updated: 2026-02-01",
		"---",
		"# 星际迷航增量同步测试",
		"",
		"This newly added note contains brand-new-sync-marker.",
		"",
	}, "\n"))

	if err := os.Remove(filepath.Join(env.rootDir, "notes", "one-way-target.md")); err != nil {
		t.Fatalf("remove notes/one-way-target.md: %v", err)
	}

	var incSync model.SyncResult
	code, body = env.postJSON(t, "/sync", nil, &incSync)
	if code != http.StatusOK {
		t.Fatalf("incremental POST /sync = %d, want 200; body=%s", code, body)
	}
	if incSync.Added != 1 || incSync.Updated != 1 || incSync.Deleted != 1 || incSync.Unchanged != 2 {
		t.Errorf("incremental SyncResult = %+v, want added=1 updated=1 deleted=1 unchanged=2", incSync)
	}

	// Verify deleted file disappeared from list and new file appeared.
	var listRes model.ListResponse
	code, body = env.getJSON(t, "/list", &listRes)
	if code != http.StatusOK {
		t.Fatalf("GET /list = %d, want 200; body=%s", code, body)
	}
	var foundNew bool
	for _, item := range listRes.Items {
		if item.Path == "notes/one-way-target.md" {
			t.Errorf("deleted doc notes/one-way-target.md still present in GET /list")
		}
		if item.Path == "notes/brand-new.md" {
			foundNew = true
		}
	}
	if !foundNew {
		t.Errorf("added doc notes/brand-new.md missing from GET /list")
	}

	// Verify deleted file disappeared from search.
	var delSearch model.SearchResponse
	code, body = env.postJSON(t, "/search", model.SearchRequest{
		Question: "独一无二被删文档标记 deletion-sentinel-token",
	}, &delSearch)
	if code != http.StatusOK {
		t.Fatalf("POST /search deleted token = %d, want 200; body=%s", code, body)
	}
	for _, h := range delSearch.Hits {
		if h.Path == "notes/one-way-target.md" {
			t.Errorf("deleted doc notes/one-way-target.md still returned by POST /search: %+v", h)
		}
	}

	// Verify newly added file is searchable.
	var newSearch model.SearchResponse
	code, body = env.postJSON(t, "/search", model.SearchRequest{
		Question: "星际迷航增量同步测试",
		Keywords: []string{"brand-new-sync-marker"},
	}, &newSearch)
	if code != http.StatusOK {
		t.Fatalf("POST /search new token = %d, want 200; body=%s", code, body)
	}
	foundNewHit := false
	for _, h := range newSearch.Hits {
		if h.Path == "notes/brand-new.md" {
			foundNewHit = true
		}
	}
	if !foundNewHit {
		t.Errorf("added doc notes/brand-new.md not found in POST /search: %+v", newSearch.Hits)
	}

	// Concurrent stress: 10 concurrent POST /sync + concurrent POST /search under -race.
	const syncWorkers = 10
	const searchWorkers = 10

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, syncWorkers+searchWorkers)

	for i := 0; i < syncWorkers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			resp, err := env.client.Post(env.server.URL+"/sync", "application/json", nil)
			if err != nil {
				errCh <- fmt.Errorf("sync worker %d: %w", id, err)
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("sync worker %d: status=%d body=%s", id, resp.StatusCode, string(b))
				return
			}
			var sr model.SyncResult
			if err := json.Unmarshal(b, &sr); err != nil {
				errCh <- fmt.Errorf("sync worker %d: unmarshal: %w", id, err)
			}
		}(i)
	}

	for i := 0; i < searchWorkers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			payload, _ := json.Marshal(model.SearchRequest{
				Question: "量子缓存一致性协议",
				Keywords: []string{"brand-new-sync-marker"},
			})
			resp, err := env.client.Post(env.server.URL+"/search", "application/json", bytes.NewReader(payload))
			if err != nil {
				errCh <- fmt.Errorf("search worker %d: %w", id, err)
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("search worker %d: status=%d body=%s", id, resp.StatusCode, string(b))
				return
			}
			var sr model.SearchResponse
			if err := json.Unmarshal(b, &sr); err != nil {
				errCh <- fmt.Errorf("search worker %d: unmarshal: %w", id, err)
			}
		}(i)
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}
}
