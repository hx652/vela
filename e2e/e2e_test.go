package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hx652/vela/internal/config"
	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/transport"
)

// ---------------------------------------------------------------------------
// Deterministic mock HTTP inference server (embeddings + rerank + health)
// ---------------------------------------------------------------------------

type mockInferServer struct {
	dim int
	srv *httptest.Server
}

func newMockInferServer(t *testing.T, dim int) *mockInferServer {
	t.Helper()
	m := &mockInferServer{dim: dim}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/embeddings", m.handleEmbeddings)
	mux.HandleFunc("/v1/rerank", m.handleRerank)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mock-embed"},{"id":"mock-rerank"}]}`))
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockInferServer) URL() string { return m.srv.URL }

func (m *mockInferServer) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var inputs []string
	if err := json.Unmarshal(req.Input, &inputs); err != nil {
		var single string
		if err2 := json.Unmarshal(req.Input, &single); err2 != nil {
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		inputs = []string{single}
	}

	type embedItem struct {
		Object    string    `json:"object"`
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}
	data := make([]embedItem, len(inputs))
	for i, text := range inputs {
		data[i] = embedItem{
			Object:    "embedding",
			Index:     i,
			Embedding: deterministicUnitVector(text, m.dim),
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"model":  req.Model,
		"data":   data,
	})
}

func (m *mockInferServer) handleRerank(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Model     string   `json:"model"`
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	queryTokens := tokenSet(req.Query)
	type rerankItem struct {
		Index          int     `json:"index"`
		RelevanceScore float64 `json:"relevance_score"`
	}
	results := make([]rerankItem, len(req.Documents))
	for i, doc := range req.Documents {
		docTokens := tokenSet(doc)
		overlap := 0
		for tok := range queryTokens {
			if _, ok := docTokens[tok]; ok {
				overlap++
			}
		}
		// Produce calibrated logits: matching docs score strongly positive (> 2.0),
		// non-matching docs score negative (-3.0).
		score := -3.0
		if overlap > 0 {
			score = 1.5 + float64(overlap)*1.25
		}
		results[i] = rerankItem{
			Index:          i,
			RelevanceScore: score,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":   req.Model,
		"results": results,
	})
}

func deterministicUnitVector(text string, dim int) []float32 {
	vec := make([]float32, dim)
	tokens := strings.Fields(strings.ToLower(text))
	if len(tokens) == 0 {
		vec[0] = 1
		return vec
	}
	for _, tok := range tokens {
		tok = strings.Trim(tok, ".,:;!?\"'()[]{}#*`")
		if tok == "" {
			continue
		}
		h := fnv.New64a()
		_, _ = h.Write([]byte(tok))
		sum := h.Sum64()
		idx := int(sum % uint64(dim))
		sign := float32(1.0)
		if (sum>>8)&1 == 1 {
			sign = -1.0
		}
		vec[idx] += sign
	}
	var normSq float64
	for _, v := range vec {
		normSq += float64(v) * float64(v)
	}
	if normSq == 0 {
		vec[0] = 1
		return vec
	}
	invNorm := float32(1.0 / math.Sqrt(normSq))
	for i := range vec {
		vec[i] *= invNorm
	}
	return vec
}

func tokenSet(s string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, f := range strings.Fields(strings.ToLower(s)) {
		f = strings.Trim(f, ".,:;!?\"'()[]{}#*`")
		if len(f) >= 2 {
			out[f] = struct{}{}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Raw JSON-RPC /mcp helper
// ---------------------------------------------------------------------------

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

func callMCP(t *testing.T, baseURL string, method string, params any) mcpResponse {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal mcp request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new mcp request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp %s failed: %v", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /mcp response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp %s returned HTTP %d: %s", method, resp.StatusCode, string(raw))
	}
	var out mcpResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal /mcp response %q: %v", string(raw), err)
	}
	return out
}

func callMCPTool(t *testing.T, baseURL, toolName string, args map[string]any) mcpToolCallResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	resp := callMCP(t, baseURL, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if resp.Error != nil {
		t.Fatalf("MCP tools/call %s returned JSON-RPC error %d: %s", toolName, resp.Error.Code, resp.Error.Message)
	}
	var res mcpToolCallResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal tools/call %s result %q: %v", toolName, string(resp.Result), err)
	}
	return res
}

func writeFileMust(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ---------------------------------------------------------------------------
// 1. End-to-End Integration Test
// ---------------------------------------------------------------------------

func TestE2E_MultiKB_MCP_HTTP_Reload(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Canonicalize tmpDir to avoid symlink mismatches on platforms where /tmp is symlinked.
	tmpDir, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", tmpDir, err)
	}

	mockInfer := newMockInferServer(t, 16)

	kbsRoot := filepath.Join(tmpDir, "kbs")
	alphaDir := filepath.Join(kbsRoot, "alpha")
	betaDir := filepath.Join(kbsRoot, "beta")
	indexDir := filepath.Join(tmpDir, "index")
	hostKBsRoot := "/host/kbs"

	// Populate alpha KB fixtures.
	writeFileMust(t, filepath.Join(alphaDir, "AGENTS.md"), "# Alpha Rules\n\nAlways cite line numbers.\n")
	writeFileMust(t, filepath.Join(alphaDir, "assets", "arch.png"), "PNG_FAKE_BINARY_CONTENT")
	writeFileMust(t, filepath.Join(alphaDir, "notes", "guide.md"), strings.Join([]string{
		"---",
		"title: Aurora Guide",
		"summary: SUMMARY_ONLY_SENTINEL_XYZ high-level executive abstract",
		"tags: [aurora, consensus]",
		"created: 2026-01-01",
		"updated: 2026-01-10",
		"---",
		"# Aurora Distributed Guide",
		"",
		"## Architecture",
		"Aurora uses deterministic quorum consensus and persistent write-ahead logs for multi-region durability.",
		"See the detailed protocol in [Aurora Design](design.md) for state machine transitions.",
		"Reference architecture diagram: ![Architecture Diagram](../assets/arch.png)",
		"",
		"## Operations",
		"Operators verify cluster health before rotating snapshots and validating quorum leases.",
		"",
	}, "\n"))
	writeFileMust(t, filepath.Join(alphaDir, "notes", "design.md"), strings.Join([]string{
		"---",
		"title: Aurora Design",
		"tags: [aurora, protocol]",
		"---",
		"# Aurora Protocol Design",
		"",
		"This specification complements [Aurora Guide](guide.md) with wire-level framing details.",
		"Each replica validates log epochs before applying state transitions.",
		"",
	}, "\n"))
	writeFileMust(t, filepath.Join(alphaDir, "notes", "conventions.md"), strings.Join([]string{
		"---",
		"title: Team Conventions",
		"---",
		"# Team Conventions",
		"",
		"CONVENTION_UNIQUE_TOKEN_777: Use strict semantic commit messages and explicit error wrapping.",
		"",
	}, "\n"))

	// Populate beta KB fixtures.
	writeFileMust(t, filepath.Join(betaDir, "intro.md"), "# Beta Intro\n\nBeta knowledge base overview.\n")

	// Write server.yaml and load through real config.LoadServerConfig.
	serverYAMLPath := filepath.Join(tmpDir, "server.yaml")
	writeFileMust(t, serverYAMLPath, fmt.Sprintf(`listen: ":8180"
index_dir: ./index
inference:
  embedder:
    enabled: true
    base_url: %q
    model: "mock-embed"
    timeout: 10s
    max_batch_size: 32
    max_sync_concurrency: 2
  reranker:
    enabled: true
    base_url: %q
    model: "mock-rerank"
    timeout: 10s
host_path_map:
  - container_prefix: %q
    host_prefix: %q
`, mockInfer.URL(), mockInfer.URL(), kbsRoot, hostKBsRoot))

	kbsYAMLPath := filepath.Join(tmpDir, "kbs.yaml")
	writeFileMust(t, kbsYAMLPath, `kbs:
  - name: alpha
    path: ./kbs/alpha
    summary: "Alpha engineering KB"
    meta_files:
      - AGENTS.md
  - name: beta
    path: ./kbs/beta
    summary: "Beta secondary KB"
    meta_files: []
`)

	serverCfg, err := config.LoadServerConfig(serverYAMLPath)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	if serverCfg.IndexDir != indexDir {
		t.Fatalf("expected resolved IndexDir %q, got %q", indexDir, serverCfg.IndexDir)
	}

	// Wire real infer.NewHTTPEmbedder and infer.NewHTTPReranker.
	embedder, err := infer.NewHTTPEmbedder(infer.EmbedderOptions{
		Enabled:            serverCfg.Inference.Embedder.Enabled,
		BaseURL:            serverCfg.Inference.Embedder.BaseURL,
		Model:              serverCfg.Inference.Embedder.Model,
		APIKey:             serverCfg.Inference.Embedder.APIKey,
		Timeout:            serverCfg.Inference.Embedder.Timeout,
		MaxBatchSize:       serverCfg.Inference.Embedder.MaxBatchSize,
		MaxSyncConcurrency: serverCfg.Inference.Embedder.MaxSyncConcurrency,
	})
	if err != nil {
		t.Fatalf("NewHTTPEmbedder: %v", err)
	}
	reranker, err := infer.NewHTTPReranker(infer.RerankerOptions{
		Enabled: serverCfg.Inference.Reranker.Enabled,
		BaseURL: serverCfg.Inference.Reranker.BaseURL,
		Model:   serverCfg.Inference.Reranker.Model,
		APIKey:  serverCfg.Inference.Reranker.APIKey,
		Timeout: serverCfg.Inference.Reranker.Timeout,
	})
	if err != nil {
		t.Fatalf("NewHTTPReranker: %v", err)
	}

	// Open real Harbor, wire real transport.NewHandler + httptest.NewServer + transport.NewClient.
	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  serverCfg,
		KBsConfigPath: kbsYAMLPath,
		Embedder:      embedder,
		Reranker:      reranker,
	})
	if err != nil {
		t.Fatalf("harbor.Open: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = h.Close()
		}
	}()

	handler := transport.NewHandler(h, transport.ServerOptions{ServerVersion: "v3-e2e"})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	client, err := transport.NewClient(srv.URL, transport.ClientOptions{Timeout: 15 * time.Second})
	if err != nil {
		t.Fatalf("transport.NewClient: %v", err)
	}

	// Verify MCP tools/list exposes strictly the 6 read-only tools.
	toolsResp := callMCP(t, srv.URL, "tools/list", nil)
	if toolsResp.Error != nil {
		t.Fatalf("tools/list error: %+v", toolsResp.Error)
	}
	var toolsList struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(toolsResp.Result, &toolsList); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	var toolNames []string
	for _, tool := range toolsList.Tools {
		toolNames = append(toolNames, tool.Name)
	}
	slices.Sort(toolNames)
	wantTools := []string{"get", "get_meta", "list", "list_kbs", "search", "status"}
	if !slices.Equal(toolNames, wantTools) {
		t.Fatalf("MCP tools = %v, want %v", toolNames, wantTools)
	}

	// -----------------------------------------------------------------------
	// Phase 1: Cold start (no auto-sync)
	// -----------------------------------------------------------------------
	if err := client.Health(ctx); err != nil {
		t.Fatalf("client.Health: %v", err)
	}

	kbsRes, err := client.ListKBs(ctx)
	if err != nil {
		t.Fatalf("client.ListKBs: %v", err)
	}
	if len(kbsRes.KBs) != 2 || kbsRes.KBs[0].Name != "alpha" || kbsRes.KBs[1].Name != "beta" {
		t.Fatalf("unexpected ListKBs: %+v", kbsRes.KBs)
	}
	if kbsRes.KBs[0].DocCount != 0 || kbsRes.KBs[1].DocCount != 0 {
		t.Fatalf("expected 0 indexed docs on cold start, got %+v", kbsRes.KBs)
	}

	// Verify MCP list_kbs matches.
	mcpListKBs := callMCPTool(t, srv.URL, "list_kbs", nil)
	if mcpListKBs.IsError || len(mcpListKBs.Content) == 0 {
		t.Fatalf("MCP list_kbs failed: %+v", mcpListKBs)
	}
	var mcpKBsRes harbor.ListKBsResult
	if err := json.Unmarshal([]byte(mcpListKBs.Content[0].Text), &mcpKBsRes); err != nil {
		t.Fatalf("unmarshal MCP list_kbs: %v", err)
	}
	if len(mcpKBsRes.KBs) != 2 {
		t.Fatalf("MCP list_kbs count = %d, want 2", len(mcpKBsRes.KBs))
	}

	// get_meta reads live from disk even before any sync.
	metaRes, err := client.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("client.GetMeta: %v", err)
	}
	if len(metaRes.Files) != 1 || metaRes.Files[0].Path != "AGENTS.md" || !strings.Contains(metaRes.Files[0].Content, "Always cite line numbers.") {
		t.Fatalf("unexpected GetMeta: %+v", metaRes)
	}
	if metaRes.Files[0].HostPath != filepath.Join(hostKBsRoot, "alpha", "AGENTS.md") {
		t.Fatalf("unexpected meta HostPath: %q", metaRes.Files[0].HostPath)
	}

	// Search on unsynced KB must fail (HTTP error via client, isError: true via MCP).
	_, err = client.Search(ctx, "alpha", retrieval.SearchRequest{Question: "aurora consensus"})
	var apiErr *transport.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *transport.APIError for unsynced Search, got %v", err)
	}
	mcpUnsyncedSearch := callMCPTool(t, srv.URL, "search", map[string]any{
		"kb":       "alpha",
		"question": "aurora consensus",
	})
	if !mcpUnsyncedSearch.IsError {
		t.Fatalf("expected MCP search on unsynced KB to return isError=true, got %+v", mcpUnsyncedSearch)
	}

	// -----------------------------------------------------------------------
	// Phase 2: Sync -> list, search (hybrid+rerank), get (live + snapshot)
	// -----------------------------------------------------------------------
	syncAlpha, err := client.Sync(ctx, "alpha", kb.SyncOptions{})
	if err != nil {
		t.Fatalf("client.Sync(alpha): %v", err)
	}
	if syncAlpha.Added != 3 || syncAlpha.EmbeddedVectors == 0 {
		t.Fatalf("unexpected syncAlpha: %+v", syncAlpha)
	}

	syncBeta, err := client.Sync(ctx, "beta", kb.SyncOptions{})
	if err != nil {
		t.Fatalf("client.Sync(beta): %v", err)
	}
	if syncBeta.Added != 1 {
		t.Fatalf("unexpected syncBeta: %+v", syncBeta)
	}

	listRes, err := client.List(ctx, "alpha", kb.ListRequest{})
	if err != nil {
		t.Fatalf("client.List(alpha): %v", err)
	}
	if listRes.Total != 3 || len(listRes.Docs) != 3 {
		t.Fatalf("unexpected List(alpha): %+v", listRes)
	}
	for _, d := range listRes.Docs {
		if d.Path == "AGENTS.md" {
			t.Fatalf("meta file AGENTS.md must not appear in List")
		}
	}

	// Search querying both summary-only token and body topic: verify calibrated confidence
	// and that Anchor + Snippet strictly come from a body chunk (never the summary pseudo-chunk).
	searchRes, err := client.Search(ctx, "alpha", retrieval.SearchRequest{
		Question: "SUMMARY_ONLY_SENTINEL_XYZ aurora quorum consensus",
		Keywords: []string{"aurora", "quorum"},
	})
	if err != nil {
		t.Fatalf("client.Search(alpha): %v", err)
	}
	if searchRes.Mode != "hybrid+rerank" {
		t.Fatalf("search Mode = %q, want hybrid+rerank", searchRes.Mode)
	}
	if !searchRes.ConfidenceCalibrated {
		t.Fatalf("expected ConfidenceCalibrated=true, got false")
	}
	if searchRes.LowConfidence {
		t.Fatalf("expected LowConfidence=false for strong match, got true (hits=%+v)", searchRes.Hits)
	}
	if len(searchRes.Hits) == 0 || searchRes.Hits[0].Path != "notes/guide.md" {
		t.Fatalf("expected top hit notes/guide.md, got %+v", searchRes.Hits)
	}
	topHit := searchRes.Hits[0]
	if topHit.Anchor.StartLine < 1 || topHit.Anchor.EndLine < topHit.Anchor.StartLine {
		t.Fatalf("invalid body anchor: %+v", topHit.Anchor)
	}
	if topHit.Snippet == "" || strings.Contains(topHit.Snippet, "SUMMARY_ONLY_SENTINEL_XYZ") {
		t.Fatalf("snippet must be non-empty body-only text (no summary leak), got %q", topHit.Snippet)
	}

	// Also verify MCP search returns calibrated result cleanly.
	mcpSearch := callMCPTool(t, srv.URL, "search", map[string]any{
		"kb":       "alpha",
		"question": "aurora quorum consensus",
	})
	if mcpSearch.IsError || len(mcpSearch.Content) == 0 {
		t.Fatalf("MCP search failed: %+v", mcpSearch)
	}
	var mcpSearchRes retrieval.SearchResult
	if err := json.Unmarshal([]byte(mcpSearch.Content[0].Text), &mcpSearchRes); err != nil {
		t.Fatalf("unmarshal MCP search: %v", err)
	}
	if !mcpSearchRes.ConfidenceCalibrated || len(mcpSearchRes.Hits) == 0 {
		t.Fatalf("unexpected MCP search result: %+v", mcpSearchRes)
	}

	// Get: live content, stale=false, snapshot links + backlinks with ContextLine, live attachments with Exists=true.
	getRes, err := client.Get(ctx, "alpha", kb.GetRequest{Path: "notes/guide.md"})
	if err != nil {
		t.Fatalf("client.Get(notes/guide.md): %v", err)
	}
	if getRes.Stale {
		t.Fatalf("expected stale=false right after sync")
	}
	if getRes.HostPath != filepath.Join(hostKBsRoot, "alpha", "notes", "guide.md") {
		t.Fatalf("unexpected Get HostPath: %q", getRes.HostPath)
	}
	if !strings.Contains(getRes.Content, "deterministic quorum consensus") {
		t.Fatalf("unexpected Get content: %q", getRes.Content)
	}
	if len(getRes.Links) != 1 || getRes.Links[0].TargetPath != "notes/design.md" || getRes.Links[0].ContextLine == "" {
		t.Fatalf("expected 1 snapshot link to notes/design.md with ContextLine, got %+v", getRes.Links)
	}
	if len(getRes.Backlinks) != 1 || getRes.Backlinks[0].SourcePath != "notes/design.md" || getRes.Backlinks[0].ContextLine == "" {
		t.Fatalf("expected 1 snapshot backlink from notes/design.md with ContextLine, got %+v", getRes.Backlinks)
	}
	if len(getRes.Attachments) != 1 || getRes.Attachments[0].TargetPath != "assets/arch.png" || !getRes.Attachments[0].Exists || !getRes.Attachments[0].IsImage {
		t.Fatalf("expected 1 existing image attachment assets/arch.png, got %+v", getRes.Attachments)
	}
	if getRes.Attachments[0].HostPath != filepath.Join(hostKBsRoot, "alpha", "assets", "arch.png") {
		t.Fatalf("unexpected attachment HostPath: %q", getRes.Attachments[0].HostPath)
	}

	// -----------------------------------------------------------------------
	// Phase 3: Edit disk + delete attachment -> live content, stale=true,
	// Exists=false, links stay at synced snapshot
	// -----------------------------------------------------------------------
	writeFileMust(t, filepath.Join(alphaDir, "notes", "guide.md"), strings.Join([]string{
		"---",
		"title: Aurora Guide",
		"summary: SUMMARY_ONLY_SENTINEL_XYZ high-level executive abstract",
		"---",
		"# Aurora Distributed Guide (Edited Live)",
		"",
		"LIVE_EDIT_MARKER_999: Updated disk content before sync.",
		"Unsynced link: [Conventions](conventions.md)",
		"Reference architecture diagram: ![Architecture Diagram](../assets/arch.png)",
		"",
	}, "\n"))
	if err := os.Remove(filepath.Join(alphaDir, "assets", "arch.png")); err != nil {
		t.Fatalf("remove attachment: %v", err)
	}

	getEdited, err := client.Get(ctx, "alpha", kb.GetRequest{Path: "notes/guide.md"})
	if err != nil {
		t.Fatalf("client.Get after edit: %v", err)
	}
	if !strings.Contains(getEdited.Content, "LIVE_EDIT_MARKER_999") {
		t.Fatalf("expected live edited content, got %q", getEdited.Content)
	}
	if !getEdited.Stale {
		t.Fatalf("expected stale=true after disk edit")
	}
	if len(getEdited.Attachments) != 1 || getEdited.Attachments[0].Exists {
		t.Fatalf("expected attachment Exists=false after deletion, got %+v", getEdited.Attachments)
	}
	// Links must remain at synced snapshot (notes/design.md, not notes/conventions.md).
	if len(getEdited.Links) != 1 || getEdited.Links[0].TargetPath != "notes/design.md" {
		t.Fatalf("expected snapshot links to remain unchanged until sync, got %+v", getEdited.Links)
	}

	// -----------------------------------------------------------------------
	// Phase 4: Move synced note into meta_files in kbs.yaml + client.Reload
	// -----------------------------------------------------------------------
	writeFileMust(t, kbsYAMLPath, `kbs:
  - name: alpha
    path: ./kbs/alpha
    summary: "Alpha engineering KB"
    meta_files:
      - AGENTS.md
      - notes/conventions.md
  - name: beta
    path: ./kbs/beta
    summary: "Beta secondary KB"
    meta_files: []
`)

	reloadRes1, err := client.Reload(ctx)
	if err != nil {
		t.Fatalf("client.Reload (meta_files change): %v", err)
	}
	if !slices.Contains(reloadRes1.Updated, "alpha") {
		t.Fatalf("expected Updated to contain alpha, got %+v", reloadRes1)
	}
	if !slices.Contains(reloadRes1.ContentScopeChanged, "alpha") {
		t.Fatalf("expected ContentScopeChanged to contain alpha, got %+v", reloadRes1)
	}

	// get_meta reads the newly declared meta file immediately.
	metaAfterReload, err := client.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("client.GetMeta after reload: %v", err)
	}
	if len(metaAfterReload.Files) != 2 || metaAfterReload.Files[1].Path != "notes/conventions.md" ||
		!strings.Contains(metaAfterReload.Files[1].Content, "CONVENTION_UNIQUE_TOKEN_777") {
		t.Fatalf("expected get_meta to read notes/conventions.md immediately, got %+v", metaAfterReload)
	}

	// get rejects notes/conventions.md immediately (HTTP & MCP).
	_, err = client.Get(ctx, "alpha", kb.GetRequest{Path: "notes/conventions.md"})
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *transport.APIError when calling Get on meta file, got %v", err)
	}
	mcpGetMetaErr := callMCPTool(t, srv.URL, "get", map[string]any{
		"kb":   "alpha",
		"path": "notes/conventions.md",
	})
	if !mcpGetMetaErr.IsError {
		t.Fatalf("expected MCP get on meta file to return isError=true, got %+v", mcpGetMetaErr)
	}

	// list and search keep old synced snapshot until client.Sync.
	listBeforeSync, err := client.List(ctx, "alpha", kb.ListRequest{})
	if err != nil {
		t.Fatalf("client.List before sync: %v", err)
	}
	if listBeforeSync.Total != 3 {
		t.Fatalf("expected old snapshot total=3 before sync, got %d", listBeforeSync.Total)
	}
	searchBeforeSync, err := client.Search(ctx, "alpha", retrieval.SearchRequest{
		Question: "CONVENTION_UNIQUE_TOKEN_777 semantic commit",
	})
	if err != nil {
		t.Fatalf("client.Search before sync: %v", err)
	}
	foundConvBefore := false
	for _, hit := range searchBeforeSync.Hits {
		if hit.Path == "notes/conventions.md" {
			foundConvBefore = true
		}
	}
	if !foundConvBefore {
		t.Fatalf("expected notes/conventions.md to remain in old search snapshot before sync, hits=%+v", searchBeforeSync.Hits)
	}

	// Now Sync reconciles the content scope.
	syncAfterMeta, err := client.Sync(ctx, "alpha", kb.SyncOptions{})
	if err != nil {
		t.Fatalf("client.Sync after meta_files change: %v", err)
	}
	if syncAfterMeta.Deleted != 1 || syncAfterMeta.Updated != 1 {
		t.Fatalf("expected Deleted=1, Updated=1 after scope sync, got %+v", syncAfterMeta)
	}

	listAfterSync, err := client.List(ctx, "alpha", kb.ListRequest{})
	if err != nil {
		t.Fatalf("client.List after sync: %v", err)
	}
	if listAfterSync.Total != 2 {
		t.Fatalf("expected total=2 after sync, got %d", listAfterSync.Total)
	}
	for _, d := range listAfterSync.Docs {
		if d.Path == "notes/conventions.md" {
			t.Fatalf("notes/conventions.md should be removed from List after sync")
		}
	}

	searchAfterSync, err := client.Search(ctx, "alpha", retrieval.SearchRequest{
		Question: "CONVENTION_UNIQUE_TOKEN_777 semantic commit",
	})
	if err != nil {
		t.Fatalf("client.Search after sync: %v", err)
	}
	for _, hit := range searchAfterSync.Hits {
		if hit.Path == "notes/conventions.md" {
			t.Fatalf("notes/conventions.md should be removed from Search after sync")
		}
	}

	// -----------------------------------------------------------------------
	// Phase 5: Remove beta KB via Reload -> .db deleted synchronously
	// -----------------------------------------------------------------------
	betaDBPath := filepath.Join(indexDir, "beta.db")
	if _, err := os.Stat(betaDBPath); err != nil {
		t.Fatalf("expected %s to exist before removal: %v", betaDBPath, err)
	}

	writeFileMust(t, kbsYAMLPath, `kbs:
  - name: alpha
    path: ./kbs/alpha
    summary: "Alpha engineering KB"
    meta_files:
      - AGENTS.md
      - notes/conventions.md
`)

	reloadRes2, err := client.Reload(ctx)
	if err != nil {
		t.Fatalf("client.Reload (remove beta): %v", err)
	}
	if !slices.Equal(reloadRes2.Removed, []string{"beta"}) {
		t.Fatalf("expected Removed=[beta], got %+v", reloadRes2)
	}
	// Synchronous deletion guarantee: beta.db must already be gone before Reload returns.
	if _, err := os.Stat(betaDBPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be deleted synchronously before Reload returned, stat err=%v", betaDBPath, err)
	}

	mcpRemovedStatus := callMCPTool(t, srv.URL, "status", map[string]any{"kb": "beta"})
	if !mcpRemovedStatus.IsError {
		t.Fatalf("expected MCP status on removed KB beta to return isError=true")
	}

	// -----------------------------------------------------------------------
	// Phase 6: harbor.Close() preserves remaining .db files on disk
	// -----------------------------------------------------------------------
	srv.Close()
	if err := h.Close(); err != nil {
		t.Fatalf("harbor.Close: %v", err)
	}
	closed = true

	alphaDBPath := filepath.Join(indexDir, "alpha.db")
	if _, err := os.Stat(alphaDBPath); err != nil {
		t.Fatalf("expected %s to be preserved after harbor.Close: %v", alphaDBPath, err)
	}
}

// ---------------------------------------------------------------------------
// 2. Performance Checkpoint 2: Lazy-on-Search Memory Model Verification
// ---------------------------------------------------------------------------

// fastFakeEmbedder is a zero-HTTP-overhead deterministic 128-dim Embedder
// used in the Performance Checkpoint 2 memory benchmark so 5 KBs (~1500 chunks)
// sync rapidly even under -race while storing real 128-dim unit vectors in SQLite.
type fastFakeEmbedder struct {
	dim int
}

func (f *fastFakeEmbedder) Enabled() bool { return true }
func (f *fastFakeEmbedder) Fingerprint() string {
	return infer.CoordinateFingerprint("fake-perf", "mem", fmt.Sprintf("dim-%d", f.dim))
}
func (f *fastFakeEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	return deterministicUnitVector(text, f.dim), nil
}
func (f *fastFakeEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i] = deterministicUnitVector(text, f.dim)
	}
	return out, nil
}
func (f *fastFakeEmbedder) Health(_ context.Context) infer.HealthStatus {
	return infer.HealthStatus{Enabled: true, Healthy: true, Model: "fake-perf-128"}
}

type disabledReranker struct{}

func (d *disabledReranker) Enabled() bool { return false }
func (d *disabledReranker) Rerank(_ context.Context, _ string, _ []string) ([]infer.RerankScore, error) {
	return nil, infer.ErrDisabled
}
func (d *disabledReranker) Health(_ context.Context) infer.HealthStatus {
	return infer.HealthStatus{Enabled: false, Healthy: false}
}

func measureHeapAllocMB() float64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.HeapAlloc) / (1024 * 1024)
}

func TestPerf_LazySearchDataMemoryModel(t *testing.T) {
	ctx := context.Background()
	tmpDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	const (
		numKBs     = 5
		docsPerKB  = 100
		vectorDim  = 128
		touchCount = 5
	)

	indexDir := filepath.Join(tmpDir, "index")
	kbsRoot := filepath.Join(tmpDir, "kbs")

	var kbNames []string
	var kbsYAML strings.Builder
	kbsYAML.WriteString("kbs:\n")

	// Generate 5 KBs, each with 100 docs and 3 distinct ~700-rune sections per doc
	// (~300 body chunks per KB, ~1500 chunks total).
	for k := 1; k <= numKBs; k++ {
		kbName := fmt.Sprintf("kb-%d", k)
		kbNames = append(kbNames, kbName)
		kbDir := filepath.Join(kbsRoot, kbName)
		fmt.Fprintf(&kbsYAML, "  - name: %s\n    path: ./kbs/%s\n    summary: \"Perf KB %d\"\n    meta_files: []\n", kbName, kbName, k)

		for d := 0; d < docsPerKB; d++ {
			docPath := filepath.Join(kbDir, fmt.Sprintf("doc-%03d.md", d))
			var body strings.Builder
			fmt.Fprintf(&body, "---\ntitle: %s Document %03d\ntags: [perf, %s]\n---\n", kbName, d, kbName)
			fmt.Fprintf(&body, "# %s Document %03d\n\n", kbName, d)
			for sec := 1; sec <= 3; sec++ {
				fmt.Fprintf(&body, "## Section %d of Doc %03d\n", sec, d)
				// ~750 chars per section so each section forms its own body chunk
				// without merging (MinChunkRunes=180, TargetChunkRunes=800).
				for p := 0; p < 6; p++ {
					fmt.Fprintf(&body,
						"Paragraph %d in %s doc-%03d section-%d describes distributed storage engine shard_%d_%d_%d "+
							"replication checkpoints, compaction pipelines, and deterministic query execution metrics.\n",
						p, kbName, d, sec, k, d, sec)
				}
				body.WriteString("\n")
			}
			writeFileMust(t, docPath, body.String())
		}
	}

	kbsYAMLPath := filepath.Join(tmpDir, "kbs.yaml")
	writeFileMust(t, kbsYAMLPath, kbsYAML.String())

	serverCfg, err := config.ValidateServerConfig(config.ServerConfig{
		Listen:   ":8180",
		IndexDir: indexDir,
	}, tmpDir)
	if err != nil {
		t.Fatalf("ValidateServerConfig: %v", err)
	}

	embedder := &fastFakeEmbedder{dim: vectorDim}
	reranker := &disabledReranker{}

	// Step 1: Open Harbor and initial-sync all 5 KBs.
	hInit, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  serverCfg,
		KBsConfigPath: kbsYAMLPath,
		Embedder:      embedder,
		Reranker:      reranker,
	})
	if err != nil {
		t.Fatalf("initial harbor.Open: %v", err)
	}

	tInitSyncStart := time.Now()
	totalChunks := 0
	for _, kbName := range kbNames {
		res, err := hInit.Sync(ctx, kbName, kb.SyncOptions{})
		if err != nil {
			t.Fatalf("initial Sync(%s): %v", kbName, err)
		}
		if res.Added != docsPerKB {
			t.Fatalf("Sync(%s) Added=%d, want %d", kbName, res.Added, docsPerKB)
		}
		st, err := hInit.Status(ctx, kbName)
		if err != nil {
			t.Fatalf("Status(%s): %v", kbName, err)
		}
		totalChunks += st.IndexedChunks
	}
	initSyncDur := time.Since(tInitSyncStart)
	if err := hInit.Close(); err != nil {
		t.Fatalf("hInit.Close: %v", err)
	}
	hInit = nil

	if totalChunks < numKBs*docsPerKB*2 {
		t.Fatalf("expected ~%d chunks total, got %d", numKBs*docsPerKB*3, totalChunks)
	}

	// Touch mtime on a subset of files in every KB (without changing content) so
	// the subsequent cold Sync exercises touch-only mtime writeback without loading SearchData.
	futureTime := time.Now().Add(2 * time.Second)
	for _, kbName := range kbNames {
		for d := 0; d < touchCount; d++ {
			p := filepath.Join(kbsRoot, kbName, fmt.Sprintf("doc-%03d.md", d))
			if err := os.Chtimes(p, futureTime, futureTime); err != nil {
				t.Fatalf("Chtimes(%s): %v", p, err)
			}
		}
	}

	// Step 2: Reopen Harbor fresh (all 5 KBs cold).
	heapBeforeOpen := measureHeapAllocMB()

	tOpenStart := time.Now()
	h, err := harbor.Open(ctx, harbor.Options{
		ServerConfig:  serverCfg,
		KBsConfigPath: kbsYAMLPath,
		Embedder:      embedder,
		Reranker:      reranker,
	})
	if err != nil {
		t.Fatalf("reopen harbor.Open: %v", err)
	}
	defer h.Close()
	openDur := time.Since(tOpenStart)

	heapAfterColdOpen := measureHeapAllocMB()

	// Step 3: Cold browsing (List, Get, Status) + touch-only Sync across all 5 KBs.
	tBrowseStart := time.Now()
	for _, kbName := range kbNames {
		listRes, err := h.List(ctx, kbName, kb.ListRequest{})
		if err != nil {
			t.Fatalf("cold List(%s): %v", kbName, err)
		}
		if listRes.Total != docsPerKB {
			t.Fatalf("cold List(%s) Total=%d, want %d", kbName, listRes.Total, docsPerKB)
		}
		getRes, err := h.Get(ctx, kbName, kb.GetRequest{Path: "doc-000.md"})
		if err != nil {
			t.Fatalf("cold Get(%s): %v", kbName, err)
		}
		if getRes.Stale {
			t.Fatalf("cold Get(%s) expected stale=false", kbName)
		}
		st, err := h.Status(ctx, kbName)
		if err != nil {
			t.Fatalf("cold Status(%s): %v", kbName, err)
		}
		if st.IndexedDocs != docsPerKB {
			t.Fatalf("cold Status(%s) IndexedDocs=%d, want %d", kbName, st.IndexedDocs, docsPerKB)
		}
	}
	coldBrowseDur := time.Since(tBrowseStart)

	tTouchSyncStart := time.Now()
	for _, kbName := range kbNames {
		syncRes, err := h.Sync(ctx, kbName, kb.SyncOptions{})
		if err != nil {
			t.Fatalf("cold touch-only Sync(%s): %v", kbName, err)
		}
		if syncRes.Touched != touchCount || syncRes.Added != 0 || syncRes.Updated != 0 || syncRes.Deleted != 0 || syncRes.EmbeddedVectors != 0 {
			t.Fatalf("cold touch-only Sync(%s) unexpected result: %+v", kbName, syncRes)
		}
	}
	coldTouchSyncDur := time.Since(tTouchSyncStart)

	heapAfterColdBrowseAndSync := measureHeapAllocMB()

	// Step 4: Search 1 KB (loads SearchData for kb-1 only).
	tSearch1ColdStart := time.Now()
	sr1, err := h.Search(ctx, kbNames[0], retrieval.SearchRequest{
		Question: "shard_1_0_1 replication checkpoints compaction",
	})
	if err != nil {
		t.Fatalf("Search(%s): %v", kbNames[0], err)
	}
	search1ColdDur := time.Since(tSearch1ColdStart)
	if len(sr1.Hits) == 0 {
		t.Fatalf("expected hits for %s", kbNames[0])
	}

	// Warm repeat search on kb-1 to measure steady-state search latency.
	tSearch1WarmStart := time.Now()
	if _, err := h.Search(ctx, kbNames[0], retrieval.SearchRequest{
		Question: "shard_1_0_1 replication checkpoints compaction",
	}); err != nil {
		t.Fatalf("warm Search(%s): %v", kbNames[0], err)
	}
	search1WarmDur := time.Since(tSearch1WarmStart)

	heapAfterSearch1KB := measureHeapAllocMB()

	// Step 5: Search remaining 4 KBs (all 5 KBs now warm).
	tSearchRemainingStart := time.Now()
	for i := 1; i < len(kbNames); i++ {
		sr, err := h.Search(ctx, kbNames[i], retrieval.SearchRequest{
			Question: fmt.Sprintf("shard_%d_0_1 replication checkpoints compaction", i+1),
		})
		if err != nil {
			t.Fatalf("Search(%s): %v", kbNames[i], err)
		}
		if len(sr.Hits) == 0 {
			t.Fatalf("expected hits for %s", kbNames[i])
		}
	}
	searchRemaining4Dur := time.Since(tSearchRemainingStart)

	heapAfterSearch5KBs := measureHeapAllocMB()

	t.Logf("=== Performance Checkpoint 2: Lazy-on-Search Memory Model ===")
	t.Logf("Corpus: %d KBs x %d docs = %d total chunks (dim=%d)", numKBs, docsPerKB, totalChunks, vectorDim)
	t.Logf("Latencies:")
	t.Logf("  Initial sync (5 KBs):            %v", initSyncDur)
	t.Logf("  Cold Harbor.Open (5 KBs):        %v", openDur)
	t.Logf("  Cold List+Get+Status (5 KBs):    %v", coldBrowseDur)
	t.Logf("  Cold touch-only Sync (5 KBs):    %v", coldTouchSyncDur)
	t.Logf("  1st Search (kb-1 cold load):     %v", search1ColdDur)
	t.Logf("  2nd Search (kb-1 warm):          %v", search1WarmDur)
	t.Logf("  Remaining 4 KBs cold searches:   %v", searchRemaining4Dur)
	t.Logf("HeapAlloc (post-GC):")
	t.Logf("  Before cold Open:                %.2f MB", heapBeforeOpen)
	t.Logf("  After cold Open (5 KBs cold):    %.2f MB (delta %+.2f MB)", heapAfterColdOpen, heapAfterColdOpen-heapBeforeOpen)
	t.Logf("  After cold Browse + Touch Sync:  %.2f MB (delta vs open %+.2f MB)", heapAfterColdBrowseAndSync, heapAfterColdBrowseAndSync-heapAfterColdOpen)
	t.Logf("  After Search 1 KB (1/5 warm):    %.2f MB (delta vs cold %+.2f MB)", heapAfterSearch1KB, heapAfterSearch1KB-heapAfterColdBrowseAndSync)
	t.Logf("  After Search 5 KBs (5/5 warm):   %.2f MB (delta vs cold %+.2f MB, vs 1 KB %+.2f MB)",
		heapAfterSearch5KBs, heapAfterSearch5KBs-heapAfterColdBrowseAndSync, heapAfterSearch5KBs-heapAfterSearch1KB)
}
