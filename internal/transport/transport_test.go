package transport_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/infer"
	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/markdown"
	"github.com/hx652/vela/internal/retrieval"
	"github.com/hx652/vela/internal/scope"
	"github.com/hx652/vela/internal/transport"
)

// fakeService is a concurrency-safe fake implementation of transport.Service
// used to test MCP, plain HTTP, and Client behavior in isolation.
type fakeService struct {
	mu sync.Mutex

	listKBsFn func(ctx context.Context) (harbor.ListKBsResult, error)
	getMetaFn func(ctx context.Context, kbName string) (kb.MetaResult, error)
	listFn    func(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error)
	searchFn  func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error)
	getFn     func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error)
	statusFn  func(ctx context.Context, kbName string) (kb.StatusResult, error)
	syncFn    func(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error)
	reloadFn  func(ctx context.Context) (harbor.ReloadResult, error)

	syncCalls   int
	reloadCalls int
}

var _ transport.Service = (*fakeService)(nil)

func (f *fakeService) ListKBs(ctx context.Context) (harbor.ListKBsResult, error) {
	if f.listKBsFn != nil {
		return f.listKBsFn(ctx)
	}
	return harbor.ListKBsResult{KBs: []harbor.KBSummary{}}, nil
}

func (f *fakeService) GetMeta(ctx context.Context, kbName string) (kb.MetaResult, error) {
	if f.getMetaFn != nil {
		return f.getMetaFn(ctx, kbName)
	}
	return kb.MetaResult{KB: kbName, Files: []kb.MetaFile{}}, nil
}

func (f *fakeService) List(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
	if f.listFn != nil {
		return f.listFn(ctx, kbName, req)
	}
	return kb.ListResult{KB: kbName, Docs: []kb.DocSummary{}}, nil
}

func (f *fakeService) Search(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
	if f.searchFn != nil {
		return f.searchFn(ctx, kbName, req)
	}
	return retrieval.SearchResult{Hits: []retrieval.SearchHit{}, Mode: "bm25"}, nil
}

func (f *fakeService) Get(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
	if f.getFn != nil {
		return f.getFn(ctx, kbName, req)
	}
	return kb.GetResult{
		KB:          kbName,
		Path:        req.Path,
		Links:       []markdown.Link{},
		Backlinks:   []kb.Backlink{},
		Attachments: []kb.AttachmentInfo{},
	}, nil
}

func (f *fakeService) Status(ctx context.Context, kbName string) (kb.StatusResult, error) {
	if f.statusFn != nil {
		return f.statusFn(ctx, kbName)
	}
	return kb.StatusResult{
		KB: kbName,
		Pending: kb.PendingChanges{
			Added:    []string{},
			Modified: []string{},
			Deleted:  []string{},
		},
	}, nil
}

func (f *fakeService) Sync(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
	f.mu.Lock()
	f.syncCalls++
	f.mu.Unlock()
	if f.syncFn != nil {
		return f.syncFn(ctx, kbName, opts)
	}
	return kb.SyncResult{KB: kbName, FullReembed: opts.Full}, nil
}

func (f *fakeService) Reload(ctx context.Context) (harbor.ReloadResult, error) {
	f.mu.Lock()
	f.reloadCalls++
	f.mu.Unlock()
	if f.reloadFn != nil {
		return f.reloadFn(ctx)
	}
	return harbor.ReloadResult{
		Added:               []string{},
		Removed:             []string{},
		Updated:             []string{},
		ContentScopeChanged: []string{},
	}, nil
}

func intPtr(v int) *int { return &v }

// ---------------------------------------------------------------------------
// JSON-RPC / MCP wire helpers
// ---------------------------------------------------------------------------

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type mcpToolCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// postMCP sends a raw body to POST /mcp with optional Origin and session ID,
// returning the HTTP response status, session ID (if any), and decoded JSON-RPC
// payload (supporting both application/json and text/event-stream responses).
func postMCP(t *testing.T, serverURL, rawBody, origin, sessionID string) (int, string, jsonRPCResponse) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, serverURL+"/mcp", strings.NewReader(rawBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /mcp body: %v", err)
	}
	gotSession := resp.Header.Get("Mcp-Session-Id")
	if resp.StatusCode == http.StatusForbidden || len(bytes.TrimSpace(body)) == 0 {
		return resp.StatusCode, gotSession, jsonRPCResponse{}
	}

	ct := resp.Header.Get("Content-Type")
	var payload []byte
	if strings.HasPrefix(ct, "text/event-stream") {
		payload = extractSSEData(t, body)
	} else {
		payload = body
	}

	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(payload, &rpcResp); err != nil {
		t.Fatalf("unmarshal JSON-RPC response (status=%d, ct=%q, body=%q): %v", resp.StatusCode, ct, string(body), err)
	}
	return resp.StatusCode, gotSession, rpcResp
}

func extractSSEData(t *testing.T, body []byte) []byte {
	t.Helper()
	scanner := bufio.NewScanner(bytes.NewReader(body))
	var dataLines []string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if len(dataLines) == 0 {
		t.Fatalf("no data line found in SSE response: %q", string(body))
	}
	return []byte(strings.Join(dataLines, "\n"))
}

func mcpRequest(t *testing.T, serverURL string, id int, method string, params any, sessionID string) (int, string, jsonRPCResponse) {
	t.Helper()
	envelope := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		envelope["params"] = params
	}
	b, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal rpc request: %v", err)
	}
	return postMCP(t, serverURL, string(b), "", sessionID)
}

func initializeMCP(t *testing.T, serverURL string) string {
	t.Helper()
	status, sessionID, resp := mcpRequest(t, serverURL, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "vela-test", "version": "1.0.0"},
	}, "")
	if status != http.StatusOK {
		t.Fatalf("initialize HTTP status = %d, want 200", status)
	}
	if resp.Error != nil {
		t.Fatalf("initialize JSON-RPC error = %+v, want nil", resp.Error)
	}
	return sessionID
}

func decodeToolResult(t *testing.T, resp jsonRPCResponse) mcpToolCallResult {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %+v", resp.Error)
	}
	var out mcpToolCallResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("unmarshal tool call result (%s): %v", string(resp.Result), err)
	}
	return out
}

func toolResultText(t *testing.T, res mcpToolCallResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("tool call result has empty content: %+v", res)
	}
	for _, c := range res.Content {
		if c.Type == "text" {
			return c.Text
		}
	}
	t.Fatalf("tool call result has no text content item: %+v", res.Content)
	return ""
}

// ---------------------------------------------------------------------------
// Constructor tests
// ---------------------------------------------------------------------------

func TestNewHandler_NilServicePanics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("NewHandler(nil, ...) did not panic")
		}
	}()
	_ = transport.NewHandler(nil, transport.ServerOptions{})
}

func TestNewClient_ValidatesBaseURL(t *testing.T) {
	invalidURLs := []string{
		"",
		"://missing-scheme",
		"ftp://127.0.0.1:8180",
		"127.0.0.1:8180",
		"http://",
		"https://",
	}
	for _, u := range invalidURLs {
		if _, err := transport.NewClient(u, transport.ClientOptions{}); err == nil {
			t.Errorf("NewClient(%q) succeeded, want error", u)
		}
	}

	validURLs := []string{
		"http://127.0.0.1:8180",
		"http://127.0.0.1:8180/",
		"https://vela.example.com",
	}
	for _, u := range validURLs {
		c, err := transport.NewClient(u, transport.ClientOptions{})
		if err != nil {
			t.Errorf("NewClient(%q) unexpected error: %v", u, err)
		}
		if c == nil {
			t.Errorf("NewClient(%q) returned nil client", u)
		}
	}
}

// ---------------------------------------------------------------------------
// 1. MCP /mcp protocol tests
// ---------------------------------------------------------------------------

func TestMCP_InitializePingAndToolsList(t *testing.T) {
	svc := &fakeService{}
	srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{
		ServerVersion: "v3-test",
	}))
	defer srv.Close()

	// initialize
	status, sessionID, initResp := mcpRequest(t, srv.URL, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
	}, "")
	if status != http.StatusOK {
		t.Fatalf("initialize status = %d, want 200", status)
	}
	if initResp.Error != nil {
		t.Fatalf("initialize error = %+v, want nil", initResp.Error)
	}
	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools map[string]any `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(initResp.Result, &initResult); err != nil {
		t.Fatalf("unmarshal initialize result: %v", err)
	}
	if initResult.ProtocolVersion == "" {
		t.Error("initialize protocolVersion is empty")
	}
	if initResult.Capabilities.Tools == nil {
		t.Error("initialize capabilities.tools is nil")
	}
	if initResult.ServerInfo.Name == "" {
		t.Error("initialize serverInfo.name is empty")
	}
	if initResult.ServerInfo.Version != "v3-test" {
		t.Errorf("initialize serverInfo.version = %q, want %q", initResult.ServerInfo.Version, "v3-test")
	}

	// ping
	status, _, pingResp := mcpRequest(t, srv.URL, 2, "ping", nil, sessionID)
	if status != http.StatusOK {
		t.Fatalf("ping status = %d, want 200", status)
	}
	if pingResp.Error != nil {
		t.Fatalf("ping error = %+v, want nil", pingResp.Error)
	}

	// tools/list
	status, _, listResp := mcpRequest(t, srv.URL, 3, "tools/list", nil, sessionID)
	if status != http.StatusOK {
		t.Fatalf("tools/list status = %d, want 200", status)
	}
	if listResp.Error != nil {
		t.Fatalf("tools/list error = %+v, want nil", listResp.Error)
	}

	type toolSchema struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			Type                 string                    `json:"type"`
			AdditionalProperties *bool                     `json:"additionalProperties"`
			Required             []string                  `json:"required"`
			Properties           map[string]map[string]any `json:"properties"`
		} `json:"inputSchema"`
	}
	var listResult struct {
		Tools []toolSchema `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &listResult); err != nil {
		t.Fatalf("unmarshal tools/list result: %v", err)
	}

	byName := make(map[string]toolSchema, len(listResult.Tools))
	for _, tool := range listResult.Tools {
		byName[tool.Name] = tool
	}

	wantTools := []string{"list_kbs", "get_meta", "list", "search", "get", "status"}
	if len(byName) != len(wantTools) {
		gotNames := make([]string, 0, len(byName))
		for k := range byName {
			gotNames = append(gotNames, k)
		}
		sort.Strings(gotNames)
		t.Fatalf("tools/list count = %d (%v), want exact 6 tools %v", len(byName), gotNames, wantTools)
	}
	for _, forbidden := range []string{"sync", "reload"} {
		if _, exists := byName[forbidden]; exists {
			t.Errorf("forbidden write/control tool %q exposed in MCP tools/list", forbidden)
		}
	}

	type propExpect struct {
		typ  string
		enum []string
	}
	expectedSchemas := map[string]struct {
		required []string
		props    map[string]propExpect
	}{
		"list_kbs": {
			required: nil,
			props:    map[string]propExpect{},
		},
		"get_meta": {
			required: []string{"kb"},
			props:    map[string]propExpect{"kb": {typ: "string"}},
		},
		"list": {
			required: []string{"kb"},
			props: map[string]propExpect{
				"kb":    {typ: "string"},
				"path":  {typ: "string"},
				"sort":  {typ: "string", enum: []string{"path", "updated", "created"}},
				"limit": {typ: "integer"},
			},
		},
		"search": {
			required: []string{"kb", "question"},
			props: map[string]propExpect{
				"kb":       {typ: "string"},
				"question": {typ: "string"},
				"keywords": {typ: "array"},
				"limit":    {typ: "integer"},
			},
		},
		"get": {
			required: []string{"kb", "path"},
			props: map[string]propExpect{
				"kb":         {typ: "string"},
				"path":       {typ: "string"},
				"start_line": {typ: "integer"},
				"end_line":   {typ: "integer"},
			},
		},
		"status": {
			required: []string{"kb"},
			props:    map[string]propExpect{"kb": {typ: "string"}},
		},
	}

	for name, want := range expectedSchemas {
		tool, ok := byName[name]
		if !ok {
			t.Errorf("missing tool %q in tools/list", name)
			continue
		}
		if tool.Description == "" {
			t.Errorf("tool %q has empty description", name)
		}
		if tool.InputSchema.Type != "object" {
			t.Errorf("tool %q inputSchema.type = %q, want %q", name, tool.InputSchema.Type, "object")
		}
		if tool.InputSchema.AdditionalProperties == nil || *tool.InputSchema.AdditionalProperties {
			t.Errorf("tool %q inputSchema.additionalProperties = %v, want false", name, tool.InputSchema.AdditionalProperties)
		}

		gotReq := append([]string(nil), tool.InputSchema.Required...)
		wantReq := append([]string(nil), want.required...)
		sort.Strings(gotReq)
		sort.Strings(wantReq)
		if !reflect.DeepEqual(gotReq, wantReq) && !(len(gotReq) == 0 && len(wantReq) == 0) {
			t.Errorf("tool %q required = %v, want %v", name, gotReq, wantReq)
		}

		if len(tool.InputSchema.Properties) != len(want.props) {
			t.Errorf("tool %q properties count = %d, want %d (%v)", name, len(tool.InputSchema.Properties), len(want.props), tool.InputSchema.Properties)
		}
		for propName, propWant := range want.props {
			propSchema, exists := tool.InputSchema.Properties[propName]
			if !exists {
				t.Errorf("tool %q missing property %q", name, propName)
				continue
			}
			if gotType, _ := propSchema["type"].(string); gotType != propWant.typ {
				t.Errorf("tool %q property %q type = %q, want %q", name, propName, gotType, propWant.typ)
			}
			if len(propWant.enum) > 0 {
				rawEnum, _ := propSchema["enum"].([]any)
				var gotEnum []string
				for _, v := range rawEnum {
					if s, ok := v.(string); ok {
						gotEnum = append(gotEnum, s)
					}
				}
				if !reflect.DeepEqual(gotEnum, propWant.enum) {
					t.Errorf("tool %q property %q enum = %v, want %v", name, propName, gotEnum, propWant.enum)
				}
			}
			if propWant.typ == "array" {
				items, _ := propSchema["items"].(map[string]any)
				if itemType, _ := items["type"].(string); itemType != "string" {
					t.Errorf("tool %q property %q items.type = %q, want string", name, propName, itemType)
				}
			}
		}
	}
}

func TestMCP_InitializeDefaultServerVersion(t *testing.T) {
	srv := httptest.NewServer(transport.NewHandler(&fakeService{}, transport.ServerOptions{}))
	defer srv.Close()

	_, _, initResp := mcpRequest(t, srv.URL, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
	}, "")
	if initResp.Error != nil {
		t.Fatalf("initialize error = %+v", initResp.Error)
	}
	var initResult struct {
		ServerInfo struct {
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(initResp.Result, &initResult); err != nil {
		t.Fatalf("unmarshal initialize result: %v", err)
	}
	if initResult.ServerInfo.Version != "v3" {
		t.Errorf("default serverInfo.version = %q, want %q", initResult.ServerInfo.Version, "v3")
	}
}

func TestMCP_ToolsCall_AllSixTools(t *testing.T) {
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)

	var (
		gotMetaKB   string
		gotListKB   string
		gotListReq  kb.ListRequest
		gotSearchKB string
		gotSearch   retrieval.SearchRequest
		gotGetKB    string
		gotGetReq   kb.GetRequest
		gotStatusKB string
	)

	wantListKBs := harbor.ListKBsResult{
		KBs: []harbor.KBSummary{
			{Name: "docs", Summary: "Engineering docs", DocCount: 12, MetaFiles: []string{"AGENTS.md"}},
		},
	}
	wantMeta := kb.MetaResult{
		KB: "docs",
		Files: []kb.MetaFile{
			{Path: "AGENTS.md", HostPath: "/host/docs/AGENTS.md", Content: "# Rules"},
		},
	}
	wantList := kb.ListResult{
		KB:    "docs",
		Total: 1,
		Docs: []kb.DocSummary{
			{Path: "guides/intro.md", Title: "Intro", Tags: []string{"guide"}},
		},
	}
	wantSearch := retrieval.SearchResult{
		Hits: []retrieval.SearchHit{
			{
				Path:    "guides/intro.md",
				Title:   "Intro",
				Score:   0.88,
				Anchor:  retrieval.Location{HeadingPath: "Overview", StartLine: 1, EndLine: 20},
				Snippet: "Welcome to vela.",
			},
		},
		Mode:                 "hybrid+rerank",
		ConfidenceCalibrated: true,
		LowConfidence:        false,
	}
	wantGet := kb.GetResult{
		KB:          "docs",
		Path:        "guides/intro.md",
		HostPath:    "/host/docs/guides/intro.md",
		Title:       "Intro",
		Content:     "line 2\nline 3",
		StartLine:   2,
		EndLine:     3,
		TotalLines:  10,
		Stale:       false,
		Links:       []markdown.Link{},
		Backlinks:   []kb.Backlink{{SourcePath: "index.md", Text: "intro", Line: 5, ContextLine: "see [intro](guides/intro.md)"}},
		Attachments: []kb.AttachmentInfo{{TargetPath: "img/arch.png", RawTarget: "img/arch.png", IsImage: true, Exists: true}},
	}
	wantStatus := kb.StatusResult{
		KB:            "docs",
		RootPath:      "/data/docs",
		IndexedDocs:   12,
		IndexedChunks: 40,
		LastSyncedAt:  &now,
		Pending:       kb.PendingChanges{Added: []string{}, Modified: []string{"a.md"}, Deleted: []string{}, Total: 1},
		Embedder:      infer.HealthStatus{Enabled: true, Healthy: true, Model: "bge-m3"},
		Reranker:      infer.HealthStatus{Enabled: false, Healthy: false},
	}

	svc := &fakeService{
		listKBsFn: func(ctx context.Context) (harbor.ListKBsResult, error) {
			return wantListKBs, nil
		},
		getMetaFn: func(ctx context.Context, kbName string) (kb.MetaResult, error) {
			gotMetaKB = kbName
			return wantMeta, nil
		},
		listFn: func(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
			gotListKB = kbName
			gotListReq = req
			return wantList, nil
		},
		searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
			gotSearchKB = kbName
			gotSearch = req
			return wantSearch, nil
		},
		getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
			gotGetKB = kbName
			gotGetReq = req
			return wantGet, nil
		},
		statusFn: func(ctx context.Context, kbName string) (kb.StatusResult, error) {
			gotStatusKB = kbName
			return wantStatus, nil
		},
	}

	srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
	defer srv.Close()
	sessionID := initializeMCP(t, srv.URL)

	// 1. list_kbs
	_, _, resp := mcpRequest(t, srv.URL, 10, "tools/call", map[string]any{
		"name":      "list_kbs",
		"arguments": map[string]any{},
	}, sessionID)
	res := decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("list_kbs isError=true: %+v", res)
	}
	var gotListKBs harbor.ListKBsResult
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &gotListKBs); err != nil {
		t.Fatalf("unmarshal list_kbs output: %v", err)
	}
	if !reflect.DeepEqual(gotListKBs, wantListKBs) {
		t.Errorf("list_kbs result = %+v, want %+v", gotListKBs, wantListKBs)
	}

	// 2. get_meta
	_, _, resp = mcpRequest(t, srv.URL, 11, "tools/call", map[string]any{
		"name":      "get_meta",
		"arguments": map[string]any{"kb": "docs"},
	}, sessionID)
	res = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("get_meta isError=true: %+v", res)
	}
	if gotMetaKB != "docs" {
		t.Errorf("get_meta kb = %q, want %q", gotMetaKB, "docs")
	}
	var gotMeta kb.MetaResult
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &gotMeta); err != nil {
		t.Fatalf("unmarshal get_meta output: %v", err)
	}
	if !reflect.DeepEqual(gotMeta, wantMeta) {
		t.Errorf("get_meta result = %+v, want %+v", gotMeta, wantMeta)
	}

	// 3. list
	_, _, resp = mcpRequest(t, srv.URL, 12, "tools/call", map[string]any{
		"name": "list",
		"arguments": map[string]any{
			"kb":    "docs",
			"path":  "guides/",
			"sort":  "updated",
			"limit": 5,
		},
	}, sessionID)
	res = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("list isError=true: %+v", res)
	}
	if gotListKB != "docs" || gotListReq.PathPrefix != "guides/" || gotListReq.Sort != kb.SortByUpdated || gotListReq.Limit == nil || *gotListReq.Limit != 5 {
		t.Errorf("list args = (kb=%q, req=%+v), want (docs, guides/, updated, *5)", gotListKB, gotListReq)
	}
	var gotList kb.ListResult
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &gotList); err != nil {
		t.Fatalf("unmarshal list output: %v", err)
	}
	if !reflect.DeepEqual(gotList, wantList) {
		t.Errorf("list result = %+v, want %+v", gotList, wantList)
	}

	// 4. search
	_, _, resp = mcpRequest(t, srv.URL, 13, "tools/call", map[string]any{
		"name": "search",
		"arguments": map[string]any{
			"kb":       "docs",
			"question": "how does sync work?",
			"keywords": []string{"sqlite", "wal"},
			"limit":    3,
		},
	}, sessionID)
	res = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("search isError=true: %+v", res)
	}
	if gotSearchKB != "docs" || gotSearch.Question != "how does sync work?" || !reflect.DeepEqual(gotSearch.Keywords, []string{"sqlite", "wal"}) || gotSearch.Limit == nil || *gotSearch.Limit != 3 {
		t.Errorf("search args = (kb=%q, req=%+v)", gotSearchKB, gotSearch)
	}
	var gotSearchRes retrieval.SearchResult
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &gotSearchRes); err != nil {
		t.Fatalf("unmarshal search output: %v", err)
	}
	if !reflect.DeepEqual(gotSearchRes, wantSearch) {
		t.Errorf("search result = %+v, want %+v", gotSearchRes, wantSearch)
	}

	// 5. get
	_, _, resp = mcpRequest(t, srv.URL, 14, "tools/call", map[string]any{
		"name": "get",
		"arguments": map[string]any{
			"kb":         "docs",
			"path":       "guides/intro.md",
			"start_line": 2,
			"end_line":   3,
		},
	}, sessionID)
	res = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("get isError=true: %+v", res)
	}
	if gotGetKB != "docs" || gotGetReq.Path != "guides/intro.md" || gotGetReq.StartLine == nil || *gotGetReq.StartLine != 2 || gotGetReq.EndLine == nil || *gotGetReq.EndLine != 3 {
		t.Errorf("get args = (kb=%q, req=%+v)", gotGetKB, gotGetReq)
	}
	var gotGetRes kb.GetResult
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &gotGetRes); err != nil {
		t.Fatalf("unmarshal get output: %v", err)
	}
	if !reflect.DeepEqual(gotGetRes, wantGet) {
		t.Errorf("get result = %+v, want %+v", gotGetRes, wantGet)
	}

	// 6. status
	_, _, resp = mcpRequest(t, srv.URL, 15, "tools/call", map[string]any{
		"name":      "status",
		"arguments": map[string]any{"kb": "docs"},
	}, sessionID)
	res = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("status isError=true: %+v", res)
	}
	if gotStatusKB != "docs" {
		t.Errorf("status kb = %q, want %q", gotStatusKB, "docs")
	}
	var gotStatusRes kb.StatusResult
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &gotStatusRes); err != nil {
		t.Fatalf("unmarshal status output: %v", err)
	}
	if gotStatusRes.KB != wantStatus.KB || gotStatusRes.IndexedDocs != wantStatus.IndexedDocs || gotStatusRes.Pending.Total != wantStatus.Pending.Total {
		t.Errorf("status result = %+v, want %+v", gotStatusRes, wantStatus)
	}

	// Verify write/control tools cannot be invoked via MCP
	for i, forbidden := range []string{"sync", "reload"} {
		_, _, resp := mcpRequest(t, srv.URL, 100+i, "tools/call", map[string]any{
			"name":      forbidden,
			"arguments": map[string]any{"kb": "docs"},
		}, sessionID)
		if resp.Error == nil {
			tr := decodeToolResult(t, resp)
			if !tr.IsError {
				t.Errorf("calling forbidden MCP tool %q succeeded, want error", forbidden)
			}
		}
	}
	if svc.syncCalls != 0 || svc.reloadCalls != 0 {
		t.Errorf("forbidden MCP calls reached Service: syncCalls=%d reloadCalls=%d", svc.syncCalls, svc.reloadCalls)
	}
}

func TestMCP_PointerDistinction_OptionalIntParams(t *testing.T) {
	var (
		mu              sync.Mutex
		listCalled      bool
		listLimit       *int
		searchCalled    bool
		searchLimit     *int
		getCalled       bool
		getStartLine    *int
		getEndLine      *int
	)
	reset := func() {
		mu.Lock()
		defer mu.Unlock()
		listCalled, listLimit = false, nil
		searchCalled, searchLimit = false, nil
		getCalled, getStartLine, getEndLine = false, nil, nil
	}

	svc := &fakeService{
		listFn: func(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
			mu.Lock()
			listCalled = true
			listLimit = req.Limit
			mu.Unlock()
			if req.Limit != nil && *req.Limit < 1 {
				return kb.ListResult{}, kb.ErrInvalidArgument
			}
			return kb.ListResult{KB: kbName, Docs: []kb.DocSummary{}}, nil
		},
		searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
			mu.Lock()
			searchCalled = true
			searchLimit = req.Limit
			mu.Unlock()
			if req.Limit != nil && *req.Limit <= 0 {
				return retrieval.SearchResult{}, retrieval.ErrInvalidRequest
			}
			return retrieval.SearchResult{Hits: []retrieval.SearchHit{}, Mode: "bm25"}, nil
		},
		getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
			mu.Lock()
			getCalled = true
			getStartLine = req.StartLine
			getEndLine = req.EndLine
			mu.Unlock()
			if (req.StartLine != nil && *req.StartLine <= 0) || (req.EndLine != nil && *req.EndLine <= 0) {
				return kb.GetResult{}, kb.ErrInvalidRange
			}
			return kb.GetResult{KB: kbName, Path: req.Path, Links: []markdown.Link{}, Backlinks: []kb.Backlink{}, Attachments: []kb.AttachmentInfo{}}, nil
		},
	}

	srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
	defer srv.Close()
	sessionID := initializeMCP(t, srv.URL)

	assertRejected := func(t *testing.T, label string, resp jsonRPCResponse) {
		t.Helper()
		if resp.Error != nil {
			if resp.Error.Code != transport.JSONRPCInvalidParams {
				t.Errorf("%s: JSON-RPC error code = %d, want %d", label, resp.Error.Code, transport.JSONRPCInvalidParams)
			}
			return
		}
		tr := decodeToolResult(t, resp)
		if !tr.IsError {
			t.Errorf("%s: succeeded with isError=false, want rejection (pointer must distinguish explicit 0/negative from omitted)", label)
		}
	}

	// --- list.limit ---
	t.Run("list.limit omitted vs null vs 0 vs negative", func(t *testing.T) {
		// omitted -> nil pointer, succeeds
		reset()
		_, _, resp := mcpRequest(t, srv.URL, 1, "tools/call", map[string]any{
			"name":      "list",
			"arguments": map[string]any{"kb": "docs"},
		}, sessionID)
		tr := decodeToolResult(t, resp)
		if tr.IsError {
			t.Fatalf("list omitted limit returned isError=true: %+v", tr)
		}
		if !listCalled || listLimit != nil {
			t.Errorf("list omitted limit: called=%v, limit=%v, want called=true, limit=nil", listCalled, listLimit)
		}

		// explicit null -> must NOT be decoded as *0 (either nil pointer or rejected)
		reset()
		_, _, resp = mcpRequest(t, srv.URL, 2, "tools/call", map[string]any{
			"name":      "list",
			"arguments": map[string]any{"kb": "docs", "limit": nil},
		}, sessionID)
		if resp.Error == nil {
			tr := decodeToolResult(t, resp)
			if !tr.IsError && (!listCalled || listLimit != nil) {
				t.Errorf("list limit=null: called=%v, limit=%v, want nil pointer", listCalled, listLimit)
			}
		}

		// explicit 0 -> must NOT be treated as omitted/nil
		reset()
		_, _, resp = mcpRequest(t, srv.URL, 3, "tools/call", map[string]any{
			"name":      "list",
			"arguments": map[string]any{"kb": "docs", "limit": 0},
		}, sessionID)
		if listCalled && (listLimit == nil || *listLimit != 0) {
			t.Errorf("list limit=0 passed limit=%v to Service, want non-nil *0", listLimit)
		}
		assertRejected(t, "list limit=0", resp)

		// explicit negative -> must NOT be treated as omitted/nil
		reset()
		_, _, resp = mcpRequest(t, srv.URL, 4, "tools/call", map[string]any{
			"name":      "list",
			"arguments": map[string]any{"kb": "docs", "limit": -3},
		}, sessionID)
		if listCalled && (listLimit == nil || *listLimit != -3) {
			t.Errorf("list limit=-3 passed limit=%v to Service, want non-nil *-3", listLimit)
		}
		assertRejected(t, "list limit=-3", resp)
	})

	// --- search.limit ---
	t.Run("search.limit omitted vs null vs 0 vs negative", func(t *testing.T) {
		reset()
		_, _, resp := mcpRequest(t, srv.URL, 5, "tools/call", map[string]any{
			"name":      "search",
			"arguments": map[string]any{"kb": "docs", "question": "hello"},
		}, sessionID)
		tr := decodeToolResult(t, resp)
		if tr.IsError {
			t.Fatalf("search omitted limit returned isError=true: %+v", tr)
		}
		if !searchCalled || searchLimit != nil {
			t.Errorf("search omitted limit: called=%v, limit=%v, want called=true, limit=nil", searchCalled, searchLimit)
		}

		reset()
		_, _, resp = mcpRequest(t, srv.URL, 6, "tools/call", map[string]any{
			"name":      "search",
			"arguments": map[string]any{"kb": "docs", "question": "hello", "limit": nil},
		}, sessionID)
		if resp.Error == nil {
			tr := decodeToolResult(t, resp)
			if !tr.IsError && (!searchCalled || searchLimit != nil) {
				t.Errorf("search limit=null: called=%v, limit=%v, want nil pointer", searchCalled, searchLimit)
			}
		}

		reset()
		_, _, resp = mcpRequest(t, srv.URL, 7, "tools/call", map[string]any{
			"name":      "search",
			"arguments": map[string]any{"kb": "docs", "question": "hello", "limit": 0},
		}, sessionID)
		if searchCalled && (searchLimit == nil || *searchLimit != 0) {
			t.Errorf("search limit=0 passed limit=%v to Service, want non-nil *0", searchLimit)
		}
		assertRejected(t, "search limit=0", resp)

		reset()
		_, _, resp = mcpRequest(t, srv.URL, 8, "tools/call", map[string]any{
			"name":      "search",
			"arguments": map[string]any{"kb": "docs", "question": "hello", "limit": -2},
		}, sessionID)
		if searchCalled && (searchLimit == nil || *searchLimit != -2) {
			t.Errorf("search limit=-2 passed limit=%v to Service, want non-nil *-2", searchLimit)
		}
		assertRejected(t, "search limit=-2", resp)
	})

	// --- get.start_line & get.end_line ---
	t.Run("get start_line/end_line omitted vs null vs 0 vs negative", func(t *testing.T) {
		reset()
		_, _, resp := mcpRequest(t, srv.URL, 9, "tools/call", map[string]any{
			"name":      "get",
			"arguments": map[string]any{"kb": "docs", "path": "a.md"},
		}, sessionID)
		tr := decodeToolResult(t, resp)
		if tr.IsError {
			t.Fatalf("get omitted lines returned isError=true: %+v", tr)
		}
		if !getCalled || getStartLine != nil || getEndLine != nil {
			t.Errorf("get omitted lines: called=%v, start=%v, end=%v, want nil pointers", getCalled, getStartLine, getEndLine)
		}

		reset()
		_, _, resp = mcpRequest(t, srv.URL, 10, "tools/call", map[string]any{
			"name":      "get",
			"arguments": map[string]any{"kb": "docs", "path": "a.md", "start_line": nil, "end_line": nil},
		}, sessionID)
		if resp.Error == nil {
			tr := decodeToolResult(t, resp)
			if !tr.IsError && (!getCalled || getStartLine != nil || getEndLine != nil) {
				t.Errorf("get null lines: called=%v, start=%v, end=%v, want nil pointers", getCalled, getStartLine, getEndLine)
			}
		}

		reset()
		_, _, resp = mcpRequest(t, srv.URL, 11, "tools/call", map[string]any{
			"name":      "get",
			"arguments": map[string]any{"kb": "docs", "path": "a.md", "start_line": 0},
		}, sessionID)
		if getCalled && (getStartLine == nil || *getStartLine != 0) {
			t.Errorf("get start_line=0 passed start=%v to Service, want non-nil *0", getStartLine)
		}
		assertRejected(t, "get start_line=0", resp)

		reset()
		_, _, resp = mcpRequest(t, srv.URL, 12, "tools/call", map[string]any{
			"name":      "get",
			"arguments": map[string]any{"kb": "docs", "path": "a.md", "end_line": -1},
		}, sessionID)
		if getCalled && (getEndLine == nil || *getEndLine != -1) {
			t.Errorf("get end_line=-1 passed end=%v to Service, want non-nil *-1", getEndLine)
		}
		assertRejected(t, "get end_line=-1", resp)
	})
}

func TestMCP_OriginValidation(t *testing.T) {
	srv := httptest.NewServer(transport.NewHandler(&fakeService{}, transport.ServerOptions{
		AllowedOrigins: []string{"https://trusted.example.com"},
	}))
	defer srv.Close()

	pingBody := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	cases := []struct {
		name       string
		origin     string
		wantStatus int
	}{
		{name: "missing origin allowed", origin: "", wantStatus: http.StatusOK},
		{name: "127.0.0.1 allowed", origin: "http://127.0.0.1:8180", wantStatus: http.StatusOK},
		{name: "localhost allowed", origin: "http://localhost:3000", wantStatus: http.StatusOK},
		{name: "ipv6 loopback allowed", origin: "http://[::1]:8180", wantStatus: http.StatusOK},
		{name: "configured allowed origin", origin: "https://trusted.example.com", wantStatus: http.StatusOK},
		{name: "evil origin rejected", origin: "https://evil.example.com", wantStatus: http.StatusForbidden},
		{name: "localhost lookalike rejected", origin: "http://localhost.evil.com", wantStatus: http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, _, resp := postMCP(t, srv.URL, pingBody, tc.origin, "")
			if status != tc.wantStatus {
				t.Errorf("POST /mcp with Origin=%q: HTTP status = %d, want %d", tc.origin, status, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusOK && resp.Error != nil {
				t.Errorf("POST /mcp with Origin=%q: unexpected JSON-RPC error %+v", tc.origin, resp.Error)
			}
		})
	}
}

func TestMCP_JSONRPCErrorCodesAndToolIsError(t *testing.T) {
	svc := &fakeService{
		getMetaFn: func(ctx context.Context, kbName string) (kb.MetaResult, error) {
			return kb.MetaResult{}, fmt.Errorf("kb %q: %w", kbName, harbor.ErrUnknownKB)
		},
		getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
			switch req.Path {
			case "AGENTS.md":
				return kb.GetResult{}, kb.ErrMetaFile
			case "secret.md":
				return kb.GetResult{}, kb.ErrIgnored
			default:
				return kb.GetResult{}, kb.ErrNotFound
			}
		},
		searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
			if req.Question == "unsynced" {
				return retrieval.SearchResult{}, kb.ErrNotSynced
			}
			return retrieval.SearchResult{}, infer.ErrUnavailable
		},
	}

	srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
	defer srv.Close()
	sessionID := initializeMCP(t, srv.URL)

	// 1. Malformed JSON -> -32700
	t.Run("parse error -32700", func(t *testing.T) {
		_, _, resp := postMCP(t, srv.URL, `{"jsonrpc":"2.0", broken`, "", sessionID)
		if resp.Error == nil || resp.Error.Code != transport.JSONRPCParseError {
			t.Fatalf("error = %+v, want code %d", resp.Error, transport.JSONRPCParseError)
		}
	})

	// 2. Invalid request -> -32600
	t.Run("invalid request -32600", func(t *testing.T) {
		_, _, resp := postMCP(t, srv.URL, `{"jsonrpc":"1.0","id":1,"method":"ping"}`, "", sessionID)
		if resp.Error == nil || resp.Error.Code != transport.JSONRPCInvalidRequest {
			t.Fatalf("error = %+v, want code %d", resp.Error, transport.JSONRPCInvalidRequest)
		}
	})

	// 3. Unknown method -> -32601
	t.Run("method not found -32601", func(t *testing.T) {
		_, _, resp := mcpRequest(t, srv.URL, 2, "vela/unknown_method", map[string]any{}, sessionID)
		if resp.Error == nil || resp.Error.Code != transport.JSONRPCMethodNotFound {
			t.Fatalf("error = %+v, want code %d", resp.Error, transport.JSONRPCMethodNotFound)
		}
	})

	// 4. Invalid params -> -32602
	t.Run("invalid params -32602", func(t *testing.T) {
		badParamsCases := []struct {
			name string
			body string
		}{
			{
				name: "non-object params",
				body: `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":"not-an-object"}`,
			},
			{
				name: "missing required kb in get_meta",
				body: `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_meta","arguments":{}}}`,
			},
			{
				name: "wrong type for kb in status",
				body: `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"status","arguments":{"kb":42}}}`,
			},
			{
				name: "unexpected extra property when additionalProperties is false",
				body: `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"list_kbs","arguments":{"extra":true}}}`,
			},
		}
		for _, tc := range badParamsCases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, resp := postMCP(t, srv.URL, tc.body, "", sessionID)
				if resp.Error == nil || resp.Error.Code != transport.JSONRPCInvalidParams {
					t.Errorf("error = %+v, want code %d", resp.Error, transport.JSONRPCInvalidParams)
				}
			})
		}
	})

	// 5. Service / domain errors -> tool result with isError: true
	t.Run("service errors map to tool isError true", func(t *testing.T) {
		toolCases := []struct {
			name string
			tool string
			args map[string]any
		}{
			{name: "ErrUnknownKB", tool: "get_meta", args: map[string]any{"kb": "missing"}},
			{name: "ErrMetaFile", tool: "get", args: map[string]any{"kb": "docs", "path": "AGENTS.md"}},
			{name: "ErrIgnored", tool: "get", args: map[string]any{"kb": "docs", "path": "secret.md"}},
			{name: "ErrNotFound", tool: "get", args: map[string]any{"kb": "docs", "path": "nope.md"}},
			{name: "ErrNotSynced", tool: "search", args: map[string]any{"kb": "docs", "question": "unsynced"}},
			{name: "ErrUnavailable", tool: "search", args: map[string]any{"kb": "docs", "question": "down"}},
		}
		for i, tc := range toolCases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, resp := mcpRequest(t, srv.URL, 50+i, "tools/call", map[string]any{
					"name":      tc.tool,
					"arguments": tc.args,
				}, sessionID)
				tr := decodeToolResult(t, resp)
				if !tr.IsError {
					t.Errorf("tool %s (%s): isError = false, want true", tc.tool, tc.name)
				}
				if text := toolResultText(t, tr); strings.TrimSpace(text) == "" {
					t.Errorf("tool %s (%s): error text is empty", tc.tool, tc.name)
				}
			})
		}
	})
}

// ---------------------------------------------------------------------------
// 2. Plain HTTP API + transport.Client round-trip tests
// ---------------------------------------------------------------------------

func TestHTTPClient_RoundTripAllEndpoints(t *testing.T) {
	syncedAt := time.Date(2026, 12, 28, 8, 15, 0, 0, time.UTC)

	wantListKBs := harbor.ListKBsResult{
		KBs: []harbor.KBSummary{
			{Name: "alpha", Summary: "Alpha KB", DocCount: 3, MetaFiles: []string{"README.md"}},
			{Name: "beta", Summary: "Beta KB", DocCount: 0, MetaFiles: []string{}},
		},
	}
	wantMeta := kb.MetaResult{
		KB:    "alpha",
		Files: []kb.MetaFile{{Path: "README.md", HostPath: "/host/alpha/README.md", Content: "rules"}},
	}
	wantList := kb.ListResult{
		KB:    "alpha",
		Total: 2,
		Docs: []kb.DocSummary{
			{Path: "notes/a.md", Title: "Note A", Summary: "sum", Tags: []string{"t1"}, CreatedAt: "2026-01-01", UpdatedAt: "2026-01-02"},
		},
	}
	wantSearch := retrieval.SearchResult{
		Hits: []retrieval.SearchHit{
			{
				Path:           "notes/a.md",
				Title:          "Note A",
				Score:          0.77,
				Anchor:         retrieval.Location{HeadingPath: "H1 > H2", StartLine: 5, EndLine: 15},
				OtherLocations: []retrieval.Location{{HeadingPath: "H1 > H3", StartLine: 25, EndLine: 30}},
				Snippet:        "matching snippet",
			},
		},
		Mode:                 "hybrid+rerank",
		ConfidenceCalibrated: true,
		LowConfidence:        false,
	}
	wantGet := kb.GetResult{
		KB:          "alpha",
		Path:        "notes/a.md",
		HostPath:    "/host/alpha/notes/a.md",
		Title:       "Note A",
		Content:     "line 5\nline 6",
		StartLine:   5,
		EndLine:     6,
		TotalLines:  30,
		Stale:       true,
		Links:       []markdown.Link{},
		Backlinks:   []kb.Backlink{{SourcePath: "index.md", SourceTitle: "Index", Text: "a", Line: 2, ContextLine: "[a](notes/a.md)"}},
		Attachments: []kb.AttachmentInfo{{TargetPath: "pic.png", RawTarget: "pic.png", Text: "pic", Line: 8, ContextLine: "![pic](pic.png)", IsImage: true, Exists: true, HostPath: "/host/alpha/pic.png"}},
	}
	wantStatus := kb.StatusResult{
		KB:               "alpha",
		RootPath:         "/data/alpha",
		HostPath:         "/host/alpha",
		IndexedDocs:      3,
		IndexedChunks:    9,
		LastSyncedAt:     &syncedAt,
		NeedsFullReembed: true,
		Pending:          kb.PendingChanges{Added: []string{"new.md"}, Modified: []string{}, Deleted: []string{"old.md"}, Total: 2},
		Embedder:         infer.HealthStatus{Enabled: true, Healthy: true, Model: "bge", LatencyMs: 12},
		Reranker:         infer.HealthStatus{Enabled: true, Healthy: false, Model: "rerank", Error: "timeout"},
	}
	wantReload := harbor.ReloadResult{
		Added:               []string{"gamma"},
		Removed:             []string{"old"},
		Updated:             []string{"alpha"},
		ContentScopeChanged: []string{"alpha"},
	}

	var (
		gotListReq   kb.ListRequest
		gotSearchReq retrieval.SearchRequest
		gotGetReq    kb.GetRequest
		gotSyncOpts  []kb.SyncOptions
	)

	svc := &fakeService{
		listKBsFn: func(ctx context.Context) (harbor.ListKBsResult, error) {
			return wantListKBs, nil
		},
		getMetaFn: func(ctx context.Context, kbName string) (kb.MetaResult, error) {
			if kbName != "alpha" {
				return kb.MetaResult{}, harbor.ErrUnknownKB
			}
			return wantMeta, nil
		},
		listFn: func(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
			gotListReq = req
			return wantList, nil
		},
		searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
			gotSearchReq = req
			return wantSearch, nil
		},
		getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
			gotGetReq = req
			return wantGet, nil
		},
		statusFn: func(ctx context.Context, kbName string) (kb.StatusResult, error) {
			return wantStatus, nil
		},
		syncFn: func(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
			gotSyncOpts = append(gotSyncOpts, opts)
			return kb.SyncResult{
				KB:              kbName,
				Added:           1,
				Updated:         2,
				Deleted:         0,
				Touched:         1,
				Unchanged:       5,
				ReusedVectors:   4,
				EmbeddedVectors: 3,
				FullReembed:     opts.Full,
				DurationMs:      42,
			}, nil
		},
		reloadFn: func(ctx context.Context) (harbor.ReloadResult, error) {
			return wantReload, nil
		},
	}

	srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
	defer srv.Close()

	client, err := transport.NewClient(srv.URL, transport.ClientOptions{
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// Health
	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}

	// ListKBs
	gotKBs, err := client.ListKBs(ctx)
	if err != nil {
		t.Fatalf("ListKBs: %v", err)
	}
	if !reflect.DeepEqual(gotKBs, wantListKBs) {
		t.Errorf("ListKBs = %+v, want %+v", gotKBs, wantListKBs)
	}

	// GetMeta
	gotMeta, err := client.GetMeta(ctx, "alpha")
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if !reflect.DeepEqual(gotMeta, wantMeta) {
		t.Errorf("GetMeta = %+v, want %+v", gotMeta, wantMeta)
	}

	// List (with optional params set)
	gotList, err := client.List(ctx, "alpha", kb.ListRequest{
		PathPrefix: "notes/",
		Sort:       kb.SortByCreated,
		Limit:      intPtr(10),
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if !reflect.DeepEqual(gotList, wantList) {
		t.Errorf("List = %+v, want %+v", gotList, wantList)
	}
	if gotListReq.PathPrefix != "notes/" || gotListReq.Sort != kb.SortByCreated || gotListReq.Limit == nil || *gotListReq.Limit != 10 {
		t.Errorf("List server received req = %+v", gotListReq)
	}

	// List (with Limit == nil)
	if _, err := client.List(ctx, "alpha", kb.ListRequest{}); err != nil {
		t.Fatalf("List empty req: %v", err)
	}
	if gotListReq.Limit != nil {
		t.Errorf("List empty req: server received Limit = %v, want nil", gotListReq.Limit)
	}

	// Search
	gotSearch, err := client.Search(ctx, "alpha", retrieval.SearchRequest{
		Question: "vector fingerprint",
		Keywords: []string{"embedder", "sqlite"},
		Limit:    intPtr(7),
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !reflect.DeepEqual(gotSearch, wantSearch) {
		t.Errorf("Search = %+v, want %+v", gotSearch, wantSearch)
	}
	if gotSearchReq.Question != "vector fingerprint" || !reflect.DeepEqual(gotSearchReq.Keywords, []string{"embedder", "sqlite"}) || gotSearchReq.Limit == nil || *gotSearchReq.Limit != 7 {
		t.Errorf("Search server received req = %+v", gotSearchReq)
	}

	// Get
	gotGet, err := client.Get(ctx, "alpha", kb.GetRequest{
		Path:      "notes/a.md",
		StartLine: intPtr(5),
		EndLine:   intPtr(6),
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(gotGet, wantGet) {
		t.Errorf("Get = %+v, want %+v", gotGet, wantGet)
	}
	if gotGetReq.Path != "notes/a.md" || gotGetReq.StartLine == nil || *gotGetReq.StartLine != 5 || gotGetReq.EndLine == nil || *gotGetReq.EndLine != 6 {
		t.Errorf("Get server received req = %+v", gotGetReq)
	}

	// Get (with nil StartLine/EndLine)
	if _, err := client.Get(ctx, "alpha", kb.GetRequest{Path: "notes/a.md"}); err != nil {
		t.Fatalf("Get nil range: %v", err)
	}
	if gotGetReq.StartLine != nil || gotGetReq.EndLine != nil {
		t.Errorf("Get nil range: server received start=%v end=%v, want nil", gotGetReq.StartLine, gotGetReq.EndLine)
	}

	// Status
	gotStatus, err := client.Status(ctx, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if gotStatus.KB != wantStatus.KB || gotStatus.IndexedDocs != wantStatus.IndexedDocs || !gotStatus.NeedsFullReembed || gotStatus.Pending.Total != 2 {
		t.Errorf("Status = %+v, want %+v", gotStatus, wantStatus)
	}
	if gotStatus.LastSyncedAt == nil || !gotStatus.LastSyncedAt.Equal(syncedAt) {
		t.Errorf("Status.LastSyncedAt = %v, want %v", gotStatus.LastSyncedAt, syncedAt)
	}

	// Sync (normal)
	syncNormal, err := client.Sync(ctx, "alpha", kb.SyncOptions{Full: false})
	if err != nil {
		t.Fatalf("Sync(normal): %v", err)
	}
	if syncNormal.FullReembed || syncNormal.Added != 1 || syncNormal.Updated != 2 {
		t.Errorf("Sync(normal) = %+v", syncNormal)
	}

	// Sync (full re-embed)
	syncFull, err := client.Sync(ctx, "alpha", kb.SyncOptions{Full: true})
	if err != nil {
		t.Fatalf("Sync(full): %v", err)
	}
	if !syncFull.FullReembed {
		t.Errorf("Sync(full).FullReembed = false, want true")
	}
	if len(gotSyncOpts) != 2 || gotSyncOpts[0].Full != false || gotSyncOpts[1].Full != true {
		t.Errorf("Sync server received opts = %+v, want [Full:false, Full:true]", gotSyncOpts)
	}

	// Direct HTTP POST /kbs/{kb}/sync?full=true query parameter form
	httpResp, err := srv.Client().Post(srv.URL+"/kbs/alpha/sync?full=true", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /kbs/alpha/sync?full=true: %v", err)
	}
	httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Errorf("POST /kbs/alpha/sync?full=true status = %d, want 200", httpResp.StatusCode)
	}
	if len(gotSyncOpts) != 3 || !gotSyncOpts[2].Full {
		t.Errorf("POST /kbs/alpha/sync?full=true server received Full=%v, want true", gotSyncOpts)
	}

	// Reload
	gotReload, err := client.Reload(ctx)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !reflect.DeepEqual(gotReload, wantReload) {
		t.Errorf("Reload = %+v, want %+v", gotReload, wantReload)
	}
}

func TestHTTPClient_ErrorStatusMappingAndAPIErrorDecoding(t *testing.T) {
	cases := []struct {
		name      string
		call      func(c *transport.Client) error
		svc       *fakeService
		checkCode func(status int) bool
		wantDesc  string
	}{
		{
			name: "ErrUnknownKB -> 404",
			svc: &fakeService{
				getMetaFn: func(ctx context.Context, kbName string) (kb.MetaResult, error) {
					return kb.MetaResult{}, fmt.Errorf("unknown kb %q: %w", kbName, harbor.ErrUnknownKB)
				},
			},
			call:      func(c *transport.Client) error { _, err := c.GetMeta(context.Background(), "nope"); return err },
			checkCode: func(s int) bool { return s == http.StatusNotFound },
			wantDesc:  "404 Not Found",
		},
		{
			name: "ErrNotFound -> 404",
			svc: &fakeService{
				getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
					return kb.GetResult{}, kb.ErrNotFound
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Get(context.Background(), "docs", kb.GetRequest{Path: "missing.md"}); return err },
			checkCode: func(s int) bool { return s == http.StatusNotFound },
			wantDesc:  "404 Not Found",
		},
		{
			name: "ErrMetaFile -> 4xx",
			svc: &fakeService{
				getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
					return kb.GetResult{}, kb.ErrMetaFile
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Get(context.Background(), "docs", kb.GetRequest{Path: "AGENTS.md"}); return err },
			checkCode: func(s int) bool { return s >= 400 && s < 500 },
			wantDesc:  "4xx client error",
		},
		{
			name: "ErrIgnored -> 4xx",
			svc: &fakeService{
				getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
					return kb.GetResult{}, kb.ErrIgnored
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Get(context.Background(), "docs", kb.GetRequest{Path: ".secret.md"}); return err },
			checkCode: func(s int) bool { return s >= 400 && s < 500 },
			wantDesc:  "4xx client error",
		},
		{
			name: "ErrPathEscape -> 400",
			svc: &fakeService{
				getFn: func(ctx context.Context, kbName string, req kb.GetRequest) (kb.GetResult, error) {
					return kb.GetResult{}, scope.ErrPathEscape
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Get(context.Background(), "docs", kb.GetRequest{Path: "../etc/passwd"}); return err },
			checkCode: func(s int) bool { return s == http.StatusBadRequest || s == http.StatusForbidden },
			wantDesc:  "400 or 403",
		},
		{
			name: "ErrInvalidArgument -> 400",
			svc: &fakeService{
				listFn: func(ctx context.Context, kbName string, req kb.ListRequest) (kb.ListResult, error) {
					return kb.ListResult{}, kb.ErrInvalidArgument
				},
			},
			call:      func(c *transport.Client) error { _, err := c.List(context.Background(), "docs", kb.ListRequest{Sort: "bogus"}); return err },
			checkCode: func(s int) bool { return s == http.StatusBadRequest },
			wantDesc:  "400 Bad Request",
		},
		{
			name: "ErrInvalidRequest -> 400",
			svc: &fakeService{
				searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
					return retrieval.SearchResult{}, retrieval.ErrInvalidRequest
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Search(context.Background(), "docs", retrieval.SearchRequest{Question: ""}); return err },
			checkCode: func(s int) bool { return s == http.StatusBadRequest },
			wantDesc:  "400 Bad Request",
		},
		{
			name: "ErrNotSynced -> 409/4xx",
			svc: &fakeService{
				searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
					return retrieval.SearchResult{}, kb.ErrNotSynced
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Search(context.Background(), "docs", retrieval.SearchRequest{Question: "q"}); return err },
			checkCode: func(s int) bool { return s == http.StatusConflict || (s >= 400 && s < 500) },
			wantDesc:  "409 Conflict (or 4xx)",
		},
		{
			name: "ErrNeedsFullReembed -> 409/4xx",
			svc: &fakeService{
				searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
					return retrieval.SearchResult{}, kb.ErrNeedsFullReembed
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Search(context.Background(), "docs", retrieval.SearchRequest{Question: "q"}); return err },
			checkCode: func(s int) bool { return s == http.StatusConflict || (s >= 400 && s < 500) },
			wantDesc:  "409 Conflict (or 4xx)",
		},
		{
			name: "infer.ErrUnavailable -> 502/503",
			svc: &fakeService{
				searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
					return retrieval.SearchResult{}, infer.ErrUnavailable
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Search(context.Background(), "docs", retrieval.SearchRequest{Question: "q"}); return err },
			checkCode: func(s int) bool { return s == http.StatusServiceUnavailable || s == http.StatusBadGateway },
			wantDesc:  "503 Service Unavailable or 502 Bad Gateway",
		},
		{
			name: "unexpected error -> 500",
			svc: &fakeService{
				statusFn: func(ctx context.Context, kbName string) (kb.StatusResult, error) {
					return kb.StatusResult{}, errors.New("unexpected disk failure")
				},
			},
			call:      func(c *transport.Client) error { _, err := c.Status(context.Background(), "docs"); return err },
			checkCode: func(s int) bool { return s == http.StatusInternalServerError },
			wantDesc:  "500 Internal Server Error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(transport.NewHandler(tc.svc, transport.ServerOptions{}))
			defer srv.Close()

			client, err := transport.NewClient(srv.URL, transport.ClientOptions{HTTPClient: srv.Client()})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			err = tc.call(client)
			if err == nil {
				t.Fatalf("expected error (%s), got nil", tc.wantDesc)
			}
			var apiErr *transport.APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error %T (%v) does not unwrap to *transport.APIError", err, err)
			}
			if !tc.checkCode(apiErr.StatusCode) {
				t.Errorf("APIError.StatusCode = %d, want %s (err=%v)", apiErr.StatusCode, tc.wantDesc, apiErr)
			}
			if strings.TrimSpace(apiErr.Message) == "" {
				t.Errorf("APIError.Message is empty: %+v", apiErr)
			}
			if strings.TrimSpace(apiErr.Error()) == "" {
				t.Errorf("APIError.Error() is empty")
			}
		})
	}
}

func TestHTTPClient_ContextCancellationPropagation(t *testing.T) {
	t.Run("pre-cancelled context returns context.Canceled", func(t *testing.T) {
		srv := httptest.NewServer(transport.NewHandler(&fakeService{}, transport.ServerOptions{}))
		defer srv.Close()

		client, err := transport.NewClient(srv.URL, transport.ClientOptions{HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err = client.ListKBs(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ListKBs(cancelled ctx) err = %v, want context.Canceled", err)
		}
	})

	t.Run("in-flight client cancellation propagates to server Service ctx", func(t *testing.T) {
		entered := make(chan struct{})
		serverCtxErr := make(chan error, 1)

		svc := &fakeService{
			syncFn: func(ctx context.Context, kbName string, opts kb.SyncOptions) (kb.SyncResult, error) {
				close(entered)
				<-ctx.Done()
				serverCtxErr <- ctx.Err()
				return kb.SyncResult{}, ctx.Err()
			},
		}

		srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
		defer srv.Close()

		client, err := transport.NewClient(srv.URL, transport.ClientOptions{HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		clientErrCh := make(chan error, 1)
		go func() {
			_, err := client.Sync(ctx, "docs", kb.SyncOptions{})
			clientErrCh <- err
		}()

		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for server Sync handler to start")
		}

		cancel()

		select {
		case err := <-clientErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("client.Sync err = %v, want context.Canceled", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for client.Sync to return after cancel")
		}

		select {
		case err := <-serverCtxErr:
			if err == nil {
				t.Errorf("server ctx.Err() = nil after client cancel, want non-nil")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for server Service ctx to be cancelled")
		}
	})

	t.Run("context deadline exceeded propagates", func(t *testing.T) {
		svc := &fakeService{
			searchFn: func(ctx context.Context, kbName string, req retrieval.SearchRequest) (retrieval.SearchResult, error) {
				<-ctx.Done()
				return retrieval.SearchResult{}, ctx.Err()
			},
		}

		srv := httptest.NewServer(transport.NewHandler(svc, transport.ServerOptions{}))
		defer srv.Close()

		client, err := transport.NewClient(srv.URL, transport.ClientOptions{HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		_, err = client.Search(ctx, "docs", retrieval.SearchRequest{Question: "slow"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("client.Search(timeout) err = %v, want context.DeadlineExceeded", err)
		}
	})
}
