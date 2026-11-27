package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hx652/vela/internal/engine"
	"github.com/hx652/vela/internal/inference"
	"github.com/hx652/vela/internal/model"
	"github.com/hx652/vela/internal/server"
	"github.com/hx652/vela/internal/store"
)

var velaBin string

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "vela-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(1)
	}
	binPath := filepath.Join(tmpDir, "vela")

	cmd := exec.Command("go", "build", "-o", binPath, "../cmd/vela")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build vela binary: %v\n%s\n", err, string(out))
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}
	velaBin = binPath

	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(velaBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func mustRunCLI(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, err := runCLI(t, args...)
	if err != nil {
		t.Fatalf("vela %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout, stderr)
	}
	return stdout
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func createFixtureKB(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "kb")

	writeFile(t, filepath.Join(root, "docs", "architecture.md"), `---
title: Architecture Overview
summary: High-level design of vela retrieval and storage.
---
# Architecture Overview

Vela separates storage from compute.
See [Vector Caching](../notes/caching.md) for embedding cache invalidation details.
Also review [Coalescing Sync](../notes/sync.md) for concurrency guarantees.
`)

	writeFile(t, filepath.Join(root, "notes", "caching.md"), `---
title: Vector Caching
summary: Deterministic cache keys for chunk embeddings.
---
# Vector Caching

Each chunk embedding is keyed by SHA-256 of embedder fingerprint and canonical index text.
Changing the embedding model invalidates cached vectors automatically.
Back to [Architecture](../docs/architecture.md) for the overall layout.
`)

	writeFile(t, filepath.Join(root, "notes", "sync.md"), `---
title: Coalescing Sync
summary: Single-writer SQLite WAL sync with linearizable coalescing.
---
# Coalescing Sync

SQLite WAL mode keeps reads lock-free while sync runs.
Waiters arriving during an active sync pass wait for a fresh pass to complete.
Related to [Vector Caching](caching.md) for vector reuse across syncs.
`)

	return root
}

type mockInference struct {
	embedServer  *httptest.Server
	rerankServer *httptest.Server

	failEmbed       atomic.Bool
	unhealthyEmbed  atomic.Bool
	failRerank      atomic.Bool
	unhealthyRerank atomic.Bool
}

func newMockInference(t *testing.T) *mockInference {
	t.Helper()
	m := &mockInference{}

	m.embedServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if m.unhealthyEmbed.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"embedder down"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/embeddings":
			if m.failEmbed.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"embedding backend failure"}`))
				return
			}
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			type item struct {
				Index     int       `json:"index"`
				Embedding []float64 `json:"embedding"`
			}
			resp := struct {
				Data []item `json:"data"`
			}{
				Data: make([]item, len(req.Input)),
			}
			for i, text := range req.Input {
				resp.Data[i] = item{
					Index:     i,
					Embedding: deterministicVector(text),
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.embedServer.Close)

	m.rerankServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if m.unhealthyRerank.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"reranker down"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/rerank":
			if m.failRerank.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"reranker backend failure"}`))
				return
			}
			var req struct {
				Model     string   `json:"model"`
				Query     string   `json:"query"`
				Documents []string `json:"documents"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			type item struct {
				Index          int     `json:"index"`
				RelevanceScore float64 `json:"relevance_score"`
			}
			resp := struct {
				Results []item `json:"results"`
			}{
				Results: make([]item, len(req.Documents)),
			}
			qLower := strings.ToLower(req.Query)
			for i, doc := range req.Documents {
				dLower := strings.ToLower(doc)
				logit := -2.5
				if (strings.Contains(qLower, "cache") || strings.Contains(qLower, "vector")) &&
					(strings.Contains(dLower, "cache") || strings.Contains(dLower, "vector")) {
					logit = 4.0
				} else if (strings.Contains(qLower, "sync") || strings.Contains(qLower, "wal")) &&
					(strings.Contains(dLower, "sync") || strings.Contains(dLower, "wal")) {
					logit = 4.0
				} else if strings.Contains(qLower, "architecture") && strings.Contains(dLower, "architecture") {
					logit = 4.0
				}
				resp.Results[i] = item{Index: i, RelevanceScore: logit}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.rerankServer.Close)

	return m
}

func deterministicVector(text string) []float64 {
	lower := strings.ToLower(text)
	v := []float64{0.1, 0.1, 0.1, 0.1}
	if strings.Contains(lower, "vector") || strings.Contains(lower, "cache") || strings.Contains(lower, "embedding") {
		v[0] += 5.0
	}
	if strings.Contains(lower, "sync") || strings.Contains(lower, "sqlite") || strings.Contains(lower, "wal") {
		v[1] += 5.0
	}
	if strings.Contains(lower, "architecture") || strings.Contains(lower, "storage") {
		v[2] += 5.0
	}
	return v
}

func startTestServer(t *testing.T, kbRoot string, embedder engine.Embedder, reranker engine.Reranker) *httptest.Server {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "vela.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	eng, err := engine.New(context.Background(), engine.Config{
		RootDir:       kbRoot,
		Store:         st,
		Embedder:      embedder,
		Reranker:      reranker,
		StartAutoSync: false,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	ts := httptest.NewServer(server.NewHandler(eng))
	t.Cleanup(ts.Close)
	return ts
}

func TestE2E_BM25_CLIWorkflow(t *testing.T) {
	kbRoot := createFixtureKB(t)
	ts := startTestServer(t, kbRoot, nil, nil)

	// 1. Initial status before sync: 0 indexed docs, 3 pending added.
	var status model.StatusResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "status", "--addr", ts.URL, "--json")), &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if status.DocCount != 0 || status.PendingAdded != 3 || status.PendingModified != 0 || status.PendingDeleted != 0 {
		t.Fatalf("unexpected pre-sync status: %+v", status)
	}
	if !status.Capabilities.BM25 || status.Capabilities.Embedding || status.Capabilities.Rerank {
		t.Fatalf("unexpected capabilities: %+v", status.Capabilities)
	}
	if status.EmbedderHealth.Enabled || status.RerankerHealth.Enabled {
		t.Fatalf("expected inference health disabled: embed=%+v rerank=%+v", status.EmbedderHealth, status.RerankerHealth)
	}

	// 2. Trigger sync via thin CLI.
	var syncRes model.SyncResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "sync", "--addr", ts.URL, "--json")), &syncRes); err != nil {
		t.Fatalf("unmarshal sync: %v", err)
	}
	if syncRes.Added != 3 || syncRes.ChunksTotal == 0 {
		t.Fatalf("unexpected sync result: %+v", syncRes)
	}

	// 3. Post-sync status: 3 indexed docs, 0 pending.
	if err := json.Unmarshal([]byte(mustRunCLI(t, "status", "--addr", ts.URL, "--json")), &status); err != nil {
		t.Fatalf("unmarshal post-sync status: %v", err)
	}
	if status.DocCount != 3 || status.PendingAdded != 0 || status.LastSyncAt == nil {
		t.Fatalf("unexpected post-sync status: %+v", status)
	}

	// 4. List all and filtered by directory prefix.
	var listAll model.ListResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "list", "--addr", ts.URL, "--json")), &listAll); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if listAll.Count != 3 {
		t.Fatalf("list count = %d, want 3", listAll.Count)
	}
	var listNotes model.ListResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "list", "--addr", ts.URL, "--path", "notes", "--json")), &listNotes); err != nil {
		t.Fatalf("unmarshal filtered list: %v", err)
	}
	if listNotes.Count != 2 {
		t.Fatalf("filtered list count = %d, want 2", listNotes.Count)
	}

	// 5. BM25-only search (both JSON and human-readable).
	var searchRes model.SearchResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "search", "--addr", ts.URL, "--limit", "3", "--keyword", "wal", "--keyword", "sqlite", "--json", "how does sync work")), &searchRes); err != nil {
		t.Fatalf("unmarshal search: %v", err)
	}
	if len(searchRes.Hits) == 0 || searchRes.Hits[0].Path != "notes/sync.md" {
		t.Fatalf("expected notes/sync.md as top BM25 hit, got %+v", searchRes.Hits)
	}
	humanSearch := mustRunCLI(t, "search", "--addr", ts.URL, "--keyword", "wal", "how does sync work")
	if !strings.Contains(humanSearch, "notes/sync.md") {
		t.Fatalf("human search output missing notes/sync.md:\n%s", humanSearch)
	}

	// 6. Get full document with grouped inlinks & outlinks + context_lines.
	var getFull model.GetResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "get", "--addr", ts.URL, "--json", "docs/architecture.md")), &getFull); err != nil {
		t.Fatalf("unmarshal get full: %v", err)
	}
	if getFull.ModifiedSinceSync || getFull.NotIndexed || getFull.StartLine != 1 || getFull.EndLine != getFull.TotalLines {
		t.Fatalf("unexpected get full metadata: %+v", getFull)
	}
	if len(getFull.Inlinks) != 1 || getFull.Inlinks[0].Path != "notes/caching.md" || len(getFull.Inlinks[0].ContextLines) == 0 {
		t.Fatalf("unexpected inlinks: %+v", getFull.Inlinks)
	}
	if len(getFull.Outlinks) != 2 {
		t.Fatalf("expected 2 grouped outlinks, got %+v", getFull.Outlinks)
	}
	for _, out := range getFull.Outlinks {
		if len(out.ContextLines) == 0 {
			t.Fatalf("expected non-empty context_lines for outlink %+v", out)
		}
	}

	// 7. Get line slice.
	var getSlice model.GetResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "get", "--addr", ts.URL, "--start", "2", "--end", "4", "--json", "docs/architecture.md")), &getSlice); err != nil {
		t.Fatalf("unmarshal get slice: %v", err)
	}
	if getSlice.StartLine != 2 || getSlice.EndLine != 4 || len(strings.Split(getSlice.Content, "\n")) != 3 {
		t.Fatalf("unexpected slice: start=%d end=%d content=%q", getSlice.StartLine, getSlice.EndLine, getSlice.Content)
	}

	// 8. Mutate disk (add + modify + delete) without syncing -> verify status lag and get staleness.
	writeFile(t, filepath.Join(kbRoot, "notes", "sync.md"), "# Coalescing Sync\n\nModified live on disk.\n")
	writeFile(t, filepath.Join(kbRoot, "notes", "new.md"), "# New Note\n\nNot indexed yet.\n")
	if err := os.Remove(filepath.Join(kbRoot, "notes", "caching.md")); err != nil {
		t.Fatalf("remove caching.md: %v", err)
	}

	if err := json.Unmarshal([]byte(mustRunCLI(t, "status", "--addr", ts.URL, "--json")), &status); err != nil {
		t.Fatalf("unmarshal lag status: %v", err)
	}
	if status.PendingAdded != 1 || status.PendingModified != 1 || status.PendingDeleted != 1 {
		t.Fatalf("expected pending +1/~1/-1, got %+v", status)
	}

	var getStale model.GetResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "get", "--addr", ts.URL, "--json", "notes/sync.md")), &getStale); err != nil {
		t.Fatalf("unmarshal stale get: %v", err)
	}
	if !getStale.ModifiedSinceSync || getStale.StaleNotice == "" || !strings.Contains(getStale.Content, "Modified live on disk.") {
		t.Fatalf("expected live modified content and staleness notice, got %+v", getStale)
	}

	var getUnindexed model.GetResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "get", "--addr", ts.URL, "--json", "notes/new.md")), &getUnindexed); err != nil {
		t.Fatalf("unmarshal unindexed get: %v", err)
	}
	if !getUnindexed.NotIndexed || getUnindexed.StaleNotice == "" {
		t.Fatalf("expected NotIndexed and StaleNotice, got %+v", getUnindexed)
	}
}

func TestE2E_HybridAndRerank_CLIWorkflow(t *testing.T) {
	kbRoot := createFixtureKB(t)
	mock := newMockInference(t)

	embedder, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL: mock.embedServer.URL,
		Model:   "mock-embed-v1",
	})
	if err != nil {
		t.Fatalf("NewEmbedClient: %v", err)
	}
	reranker, err := inference.NewRerankClient(inference.RerankConfig{
		BaseURL:   mock.rerankServer.URL,
		Model:     "mock-rerank-v1",
		ScoreMode: inference.ScoreModeSigmoid,
	})
	if err != nil {
		t.Fatalf("NewRerankClient: %v", err)
	}

	ts := startTestServer(t, kbRoot, embedder, reranker)

	// Status reports both services enabled and healthy.
	var status model.StatusResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "status", "--addr", ts.URL, "--json")), &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !status.Capabilities.Embedding || !status.Capabilities.Rerank {
		t.Fatalf("expected embedding and rerank capabilities enabled: %+v", status.Capabilities)
	}
	if !status.EmbedderHealth.Enabled || !status.EmbedderHealth.Healthy {
		t.Fatalf("expected healthy embedder: %+v", status.EmbedderHealth)
	}
	if !status.RerankerHealth.Enabled || !status.RerankerHealth.Healthy {
		t.Fatalf("expected healthy reranker: %+v", status.RerankerHealth)
	}

	// Sync embeds chunks.
	var syncRes model.SyncResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "sync", "--addr", ts.URL, "--json")), &syncRes); err != nil {
		t.Fatalf("unmarshal sync: %v", err)
	}
	if syncRes.ChunksEmbedded == 0 {
		t.Fatalf("expected chunks to be embedded, got %+v", syncRes)
	}

	// Hybrid + rerank search returns caching.md at rank 1 with sigmoid score in (0, 1).
	var searchRes model.SearchResult
	if err := json.Unmarshal([]byte(mustRunCLI(t, "search", "--addr", ts.URL, "--json", "vector cache invalidation")), &searchRes); err != nil {
		t.Fatalf("unmarshal hybrid search: %v", err)
	}
	if len(searchRes.Hits) == 0 || searchRes.Hits[0].Path != "notes/caching.md" {
		t.Fatalf("expected notes/caching.md as top hybrid+rerank hit, got %+v", searchRes.Hits)
	}
	if searchRes.Hits[0].Score <= 0.5 || searchRes.Hits[0].Score >= 1.0 {
		t.Fatalf("expected sigmoid score in (0.5, 1.0) for high logit, got %f", searchRes.Hits[0].Score)
	}

	// Unhealthy embedder reflected in status.
	mock.unhealthyEmbed.Store(true)
	if err := json.Unmarshal([]byte(mustRunCLI(t, "status", "--addr", ts.URL, "--json")), &status); err != nil {
		t.Fatalf("unmarshal unhealthy status: %v", err)
	}
	if !status.EmbedderHealth.Enabled || status.EmbedderHealth.Healthy || status.EmbedderHealth.Error == "" {
		t.Fatalf("expected unhealthy embedder with error, got %+v", status.EmbedderHealth)
	}
	mock.unhealthyEmbed.Store(false)

	// Fail-fast on reranker error during search: CLI exits non-zero.
	mock.failRerank.Store(true)
	if _, _, err := runCLI(t, "search", "--addr", ts.URL, "--json", "vector cache invalidation"); err == nil {
		t.Fatal("expected fail-fast error when reranker fails, got nil")
	}
}

func postMCP(t *testing.T, baseURL string, body any) (int, []byte) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal MCP body: %v", err)
	}
	resp, err := http.Post(baseURL+"/mcp", "application/json", bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /mcp response: %v", err)
	}
	return resp.StatusCode, raw
}

func TestE2E_StreamableHTTP_MCP(t *testing.T) {
	kbRoot := createFixtureKB(t)
	mock := newMockInference(t)

	embedder, err := inference.NewEmbedClient(inference.EmbedConfig{
		BaseURL: mock.embedServer.URL,
		Model:   "mock-embed-v1",
	})
	if err != nil {
		t.Fatalf("NewEmbedClient: %v", err)
	}
	reranker, err := inference.NewRerankClient(inference.RerankConfig{
		BaseURL:   mock.rerankServer.URL,
		Model:     "mock-rerank-v1",
		ScoreMode: inference.ScoreModeSigmoid,
	})
	if err != nil {
		t.Fatalf("NewRerankClient: %v", err)
	}

	ts := startTestServer(t, kbRoot, embedder, reranker)

	// Sync via CLI first (since MCP is strictly read-only).
	_ = mustRunCLI(t, "sync", "--addr", ts.URL, "--json")

	// 1. initialize
	code, raw := postMCP(t, ts.URL, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if code != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200 (body=%s)", code, string(raw))
	}
	var initResp struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &initResp); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initResp.Result.ProtocolVersion != "2025-03-26" || initResp.Result.ServerInfo.Name != "vela" {
		t.Fatalf("unexpected initialize result: %+v", initResp.Result)
	}

	// 2. notifications/initialized -> 202 Accepted with empty body.
	code, raw = postMCP(t, ts.URL, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if code != http.StatusAccepted || len(bytes.TrimSpace(raw)) != 0 {
		t.Fatalf("notifications/initialized: status=%d body=%q, want 202 empty", code, string(raw))
	}

	// 3. tools/list -> exact 4 read-only tools, sync MUST NOT be exposed.
	code, raw = postMCP(t, ts.URL, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	if code != http.StatusOK {
		t.Fatalf("tools/list status = %d, want 200", code)
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	gotTools := make(map[string]bool, len(listResp.Result.Tools))
	for _, tool := range listResp.Result.Tools {
		gotTools[tool.Name] = true
	}
	if gotTools["sync"] {
		t.Fatal("MCP tools/list must NOT expose sync")
	}
	for _, want := range []string{"list", "search", "get", "status"} {
		if !gotTools[want] {
			t.Fatalf("MCP tools/list missing %q (got %+v)", want, gotTools)
		}
	}
	if len(gotTools) != 4 {
		t.Fatalf("expected exactly 4 MCP tools, got %d (%+v)", len(gotTools), gotTools)
	}

	// Helper to decode tools/call result.
	callTool := func(id int, name string, args map[string]any) (string, bool) {
		t.Helper()
		code, raw := postMCP(t, ts.URL, map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		if code != http.StatusOK {
			t.Fatalf("tools/call %s status = %d, want 200 (body=%s)", name, code, string(raw))
		}
		var resp struct {
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal tools/call %s: %v", name, err)
		}
		if resp.Error != nil {
			t.Fatalf("unexpected JSON-RPC error for %s: %+v", name, resp.Error)
		}
		if len(resp.Result.Content) == 0 {
			t.Fatalf("empty content for %s", name)
		}
		return resp.Result.Content[0].Text, resp.Result.IsError
	}

	// 4. tools/call for all 4 tools.
	text, isErr := callTool(3, "status", map[string]any{})
	if isErr {
		t.Fatalf("status returned isError=true: %s", text)
	}
	var stRes model.StatusResult
	if err := json.Unmarshal([]byte(text), &stRes); err != nil || stRes.DocCount != 3 {
		t.Fatalf("unexpected MCP status result: %q (err=%v)", text, err)
	}

	text, isErr = callTool(4, "list", map[string]any{"path": "notes"})
	if isErr {
		t.Fatalf("list returned isError=true: %s", text)
	}
	var lRes model.ListResult
	if err := json.Unmarshal([]byte(text), &lRes); err != nil || lRes.Count != 2 {
		t.Fatalf("unexpected MCP list result: %q (err=%v)", text, err)
	}

	text, isErr = callTool(5, "search", map[string]any{
		"question": "vector cache invalidation",
		"keywords": []string{"cache"},
		"limit":    3,
	})
	if isErr {
		t.Fatalf("search returned isError=true: %s", text)
	}
	var sRes model.SearchResult
	if err := json.Unmarshal([]byte(text), &sRes); err != nil || len(sRes.Hits) == 0 || sRes.Hits[0].Path != "notes/caching.md" {
		t.Fatalf("unexpected MCP search result: %q (err=%v)", text, err)
	}

	text, isErr = callTool(6, "get", map[string]any{
		"path":       "docs/architecture.md",
		"start_line": 1,
		"end_line":   6,
	})
	if isErr {
		t.Fatalf("get returned isError=true: %s", text)
	}
	var gRes model.GetResult
	if err := json.Unmarshal([]byte(text), &gRes); err != nil || gRes.Path != "docs/architecture.md" || gRes.EndLine != 6 {
		t.Fatalf("unexpected MCP get result: %q (err=%v)", text, err)
	}

	// 5. Fail-fast inference error -> isError: true on tools/call search.
	mock.failEmbed.Store(true)
	text, isErr = callTool(7, "search", map[string]any{
		"question": "vector cache invalidation",
	})
	if !isErr || strings.TrimSpace(text) == "" {
		t.Fatalf("expected isError=true with error text on embedder failure, got isErr=%v text=%q", isErr, text)
	}
}
