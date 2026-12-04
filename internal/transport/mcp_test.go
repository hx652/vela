package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/hx652/vela/internal/harbor"
	"github.com/hx652/vela/internal/transport"
)

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func postMCP(t *testing.T, url, origin, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build MCP request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read MCP response: %v", err)
	}
	return resp, raw
}

func TestMCPMethodNotAllowed(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	resp, err := http.Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", resp.StatusCode)
	}
}

func TestMCPOriginEnforcement(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})
	pingBody := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	allowed := []string{
		"",
		"http://localhost",
		"http://localhost:3000",
		"https://LOCALHOST:8443",
		"http://127.0.0.1:8180",
		"http://[::1]:8180",
	}
	for _, origin := range allowed {
		resp, _ := postMCP(t, ts.URL, origin, pingBody)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("origin %q: status = %d, want 200", origin, resp.StatusCode)
		}
	}

	rejected := []string{
		"https://evil.example.com",
		"http://localhost.evil.com",
		"http://127.0.0.1.evil.com",
		"http://localhost/extra",
		"ftp://localhost",
		"null",
	}
	for _, origin := range rejected {
		resp, _ := postMCP(t, ts.URL, origin, pingBody)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("origin %q: status = %d, want 403", origin, resp.StatusCode)
		}
	}
}

func TestMCPInitializeVersionNegotiationAndPing(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	cases := []struct {
		name        string
		reqVersion  string
		wantVersion string
	}{
		{"latest", "2025-03-26", "2025-03-26"},
		{"legacy", "2024-11-05", "2024-11-05"},
		{"unknown_falls_back_to_latest", "2024-01-01", "2025-03-26"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":"init-1","method":"initialize","params":{"protocolVersion":"` + tc.reqVersion + `"}}`
			resp, raw := postMCP(t, ts.URL, "", body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, body = %s", resp.StatusCode, raw)
			}
			var r rpcResp
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if r.Error != nil {
				t.Fatalf("unexpected RPC error: %+v", r.Error)
			}
			if string(r.ID) != `"init-1"` {
				t.Fatalf("id = %s, want \"init-1\"", r.ID)
			}
			var initRes struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if err := json.Unmarshal(r.Result, &initRes); err != nil {
				t.Fatalf("unmarshal result: %v", err)
			}
			if initRes.ProtocolVersion != tc.wantVersion {
				t.Fatalf("protocolVersion = %q, want %q", initRes.ProtocolVersion, tc.wantVersion)
			}
		})
	}

	// Ping returns {}.
	resp, raw := postMCP(t, ts.URL, "", `{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ping status = %d", resp.StatusCode)
	}
	var r rpcResp
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("unmarshal ping: %v", err)
	}
	if string(r.ID) != "7" || string(r.Result) != "{}" || r.Error != nil {
		t.Fatalf("unexpected ping response: id=%s result=%s err=%+v", r.ID, r.Result, r.Error)
	}
}

func TestMCPNotificationsReturn202EmptyBody(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	resp, raw := postMCP(t, ts.URL, "", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", resp.StatusCode)
	}
	if len(raw) != 0 {
		t.Fatalf("expected empty body for 202 notification, got %q", raw)
	}
}

func TestMCPJSONRPCParseAndStructureErrors(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   int
	}{
		{"empty_body", "", http.StatusBadRequest, -32700},
		{"malformed_json", `{"jsonrpc":`, http.StatusBadRequest, -32700},
		{"trailing_json", `{"jsonrpc":"2.0","id":1,"method":"ping"}{"extra":1}`, http.StatusBadRequest, -32700},
		{"array_body", `[]`, http.StatusBadRequest, -32600},
		{"null_body", `null`, http.StatusBadRequest, -32600},
		{"wrong_jsonrpc", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, http.StatusBadRequest, -32600},
		{"missing_method", `{"jsonrpc":"2.0","id":1}`, http.StatusBadRequest, -32600},
		{"empty_method", `{"jsonrpc":"2.0","id":1,"method":""}`, http.StatusBadRequest, -32600},
		{"null_id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, http.StatusBadRequest, -32600},
		{"bool_id", `{"jsonrpc":"2.0","id":true,"method":"ping"}`, http.StatusBadRequest, -32600},
		{"object_id", `{"jsonrpc":"2.0","id":{},"method":"ping"}`, http.StatusBadRequest, -32600},
		{"array_id", `{"jsonrpc":"2.0","id":[],"method":"ping"}`, http.StatusBadRequest, -32600},
		{"infinite_number_id", `{"jsonrpc":"2.0","id":1e400,"method":"ping"}`, http.StatusBadRequest, -32600},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := postMCP(t, ts.URL, "", tc.body)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", resp.StatusCode, tc.wantStatus, raw)
			}
			var r rpcResp
			if err := json.Unmarshal(raw, &r); err != nil {
				t.Fatalf("unmarshal: %v; raw=%s", err, raw)
			}
			if r.Error == nil || r.Error.Code != tc.wantCode {
				t.Fatalf("rpc error = %+v, want code %d", r.Error, tc.wantCode)
			}
		})
	}

	// Body > 1 MiB -> HTTP 413 + RPC parse error.
	huge := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", transport.MaxRequestBodyBytes+100) + `"}}`
	resp, raw := postMCP(t, ts.URL, "", huge)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge body status = %d, want 413; body = %s", resp.StatusCode, raw)
	}
}

func TestMCPUnknownMethodReturns200WithRPCError(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	resp, raw := postMCP(t, ts.URL, "", `{"jsonrpc":"2.0","id":9,"method":"resources/list"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var r rpcResp
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if r.Error == nil || r.Error.Code != -32601 {
		t.Fatalf("expected -32601, got %+v", r.Error)
	}
}

func TestMCPToolsListExactFiveReadOnlyTools(t *testing.T) {
	ts, _ := newTestEnv(t, &fakeService{}, transport.ClientOptions{})

	resp, raw := postMCP(t, ts.URL, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	var r rpcResp
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var listRes struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			InputSchema struct {
				Properties map[string]map[string]any `json:"properties"`
				Required   []string                  `json:"required"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(r.Result, &listRes); err != nil {
		t.Fatalf("unmarshal tools/list result: %v", err)
	}

	wantNames := []string{"list_kbs", "list", "search", "get", "status"}
	if len(listRes.Tools) != len(wantNames) {
		t.Fatalf("got %d tools, want %d: %+v", len(listRes.Tools), len(wantNames), listRes.Tools)
	}

	var (
		listProps      map[string]map[string]any
		searchDesc     string
		searchRequired []string
	)
	for i, want := range wantNames {
		if listRes.Tools[i].Name != want {
			t.Errorf("tool[%d].Name = %q, want %q", i, listRes.Tools[i].Name, want)
		}
		if listRes.Tools[i].Name == "list" {
			listProps = listRes.Tools[i].InputSchema.Properties
		}
		if listRes.Tools[i].Name == "search" {
			searchDesc = listRes.Tools[i].Description
			searchRequired = listRes.Tools[i].InputSchema.Required
		}
	}

	sortProp, ok := listProps["sort"]
	if !ok {
		t.Fatalf("list tool missing 'sort' property: %+v", listProps)
	}
	if enumRaw, ok := sortProp["enum"].([]any); !ok || len(enumRaw) != 3 {
		t.Fatalf("list tool 'sort' enum unexpected: %+v", sortProp)
	}
	limitProp, ok := listProps["limit"]
	if !ok || limitProp["type"] != "integer" {
		t.Fatalf("list tool 'limit' property unexpected: %+v", limitProp)
	}

	lowerDesc := strings.ToLower(searchDesc)
	if !strings.Contains(lowerDesc, "probe clues") || !strings.Contains(lowerDesc, "not exhaustive excerpts") {
		t.Errorf("search tool description must state document-level probe clues, not exhaustive excerpts; got %q", searchDesc)
	}
	if strings.Contains(lowerDesc, "question and/or keywords") {
		t.Errorf("search tool description must not imply question is optional; got %q", searchDesc)
	}
	hasKB, hasQuestion := false, false
	for _, req := range searchRequired {
		if req == "kb" {
			hasKB = true
		}
		if req == "question" {
			hasQuestion = true
		}
	}
	if !hasKB || !hasQuestion {
		t.Errorf("search inputSchema.required = %v, want both kb and question", searchRequired)
	}
}

func TestMCPToolsCallAllFiveToolsAndInvariants(t *testing.T) {
	var (
		gotListReq   harbor.ListRequest
		gotSearchReq harbor.SearchRequest
		gotGetReq    harbor.GetRequest
	)

	svc := &fakeService{
		listKBsFn: func() []harbor.KBSummary {
			return []harbor.KBSummary{{Name: "notes", Summary: "My Notes", DocCount: 3}}
		},
		listFn: func(ctx context.Context, kbName string, req harbor.ListRequest) (harbor.ListResult, error) {
			gotListReq = req
			return harbor.ListResult{KB: kbName, Total: 1, Count: 1, Items: []harbor.ListItem{{Path: req.Path + "a.md"}}}, nil
		},
		searchFn: func(ctx context.Context, kbName string, req harbor.SearchRequest) (harbor.SearchResult, error) {
			gotSearchReq = req
			return harbor.SearchResult{KB: kbName, Hits: []harbor.Hit{{Path: "a.md"}}}, nil
		},
		getFn: func(ctx context.Context, kbName string, req harbor.GetRequest) (harbor.GetResult, error) {
			gotGetReq = req
			return harbor.GetResult{KB: kbName, Path: req.Path, Content: "line1"}, nil
		},
		statusFn: func(ctx context.Context, kbName string) (harbor.StatusResult, error) {
			if kbName == "missing" {
				return harbor.StatusResult{}, harbor.ErrKBNotFound
			}
			var res harbor.StatusResult
			res.KB = kbName
			res.DocCount = 3
			return res, nil
		},
	}

	ts, _ := newTestEnv(t, svc, transport.ClientOptions{})

	callTool := func(body string) (int, rpcResp) {
		t.Helper()
		resp, raw := postMCP(t, ts.URL, "", body)
		var r rpcResp
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("unmarshal tool response: %v; raw=%s", err, raw)
		}
		return resp.StatusCode, r
	}

	decodeToolResult := func(r rpcResp) (string, bool) {
		t.Helper()
		if r.Error != nil {
			t.Fatalf("unexpected RPC error: %+v", r.Error)
		}
		var tr struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		}
		if err := json.Unmarshal(r.Result, &tr); err != nil {
			t.Fatalf("unmarshal tool result: %v", err)
		}
		if len(tr.Content) != 1 || tr.Content[0].Type != "text" {
			t.Fatalf("unexpected tool content: %+v", tr.Content)
		}
		return tr.Content[0].Text, tr.IsError
	}

	// 1. list_kbs with missing arguments -> treated as {}.
	status, r := callTool(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_kbs"}}`)
	if status != http.StatusOK {
		t.Fatalf("list_kbs status = %d", status)
	}
	text, isErr := decodeToolResult(r)
	if isErr || !strings.Contains(text, `"notes"`) {
		t.Fatalf("list_kbs unexpected: isErr=%v text=%s", isErr, text)
	}

	// 2. list_kbs with null arguments -> treated as {}.
	status, r = callTool(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_kbs","arguments":null}}`)
	if status != http.StatusOK {
		t.Fatalf("list_kbs null args status = %d", status)
	}
	text, isErr = decodeToolResult(r)
	if isErr || !strings.Contains(text, `"notes"`) {
		t.Fatalf("list_kbs null args unexpected: isErr=%v text=%s", isErr, text)
	}

	// 3. list tool: omitted limit -> nil; explicit sort & limit: 0 -> non-nil 0.
	status, r = callTool(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list","arguments":{"kb":"notes","path":"sub/"}}}`)
	if status != http.StatusOK {
		t.Fatalf("list status = %d", status)
	}
	text, isErr = decodeToolResult(r)
	if isErr || !strings.Contains(text, `"sub/a.md"`) {
		t.Fatalf("list unexpected: isErr=%v text=%s", isErr, text)
	}
	if gotListReq.Path != "sub/" || gotListReq.Sort != "" || gotListReq.Limit != nil {
		t.Fatalf("list omitted args mismatch: %+v", gotListReq)
	}

	status, r = callTool(`{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"list","arguments":{"kb":"notes","sort":"updated","limit":0}}}`)
	if status != http.StatusOK {
		t.Fatalf("list with sort/limit status = %d", status)
	}
	if _, isErr := decodeToolResult(r); isErr {
		t.Fatal("expected list call with fakeService to succeed")
	}
	if gotListReq.Sort != "updated" || gotListReq.Limit == nil || *gotListReq.Limit != 0 {
		t.Fatalf("list sort/limit mismatch: %+v", gotListReq)
	}

	// 4. search tool: limit omitted -> nil; limit: 0 -> non-nil 0.
	status, r = callTool(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search","arguments":{"kb":"notes","question":"hello"}}}`)
	if status != http.StatusOK {
		t.Fatalf("search status = %d", status)
	}
	_, isErr = decodeToolResult(r)
	if isErr || gotSearchReq.Limit != nil {
		t.Fatalf("search omitted limit: isErr=%v limit=%v", isErr, gotSearchReq.Limit)
	}

	status, r = callTool(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"search","arguments":{"kb":"notes","question":"hello","limit":0}}}`)
	if status != http.StatusOK {
		t.Fatalf("search limit=0 status = %d", status)
	}
	_, isErr = decodeToolResult(r)
	if isErr || gotSearchReq.Limit == nil || *gotSearchReq.Limit != 0 {
		t.Fatalf("search limit=0: isErr=%v limit=%v", isErr, gotSearchReq.Limit)
	}

	// 5. get tool: start_line=0 vs end_line omitted.
	status, r = callTool(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"get","arguments":{"kb":"notes","path":"a.md","start_line":0}}}`)
	if status != http.StatusOK {
		t.Fatalf("get status = %d", status)
	}
	_, isErr = decodeToolResult(r)
	if isErr || gotGetReq.StartLine == nil || *gotGetReq.StartLine != 0 || gotGetReq.EndLine != nil {
		t.Fatalf("get start_line=0: isErr=%v start=%v end=%v", isErr, gotGetReq.StartLine, gotGetReq.EndLine)
	}

	// 6. status tool success.
	status, r = callTool(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"status","arguments":{"kb":"notes"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status tool status = %d", status)
	}
	text, isErr = decodeToolResult(r)
	if isErr || !strings.Contains(text, `"doc_count":3`) {
		t.Fatalf("status tool unexpected: isErr=%v text=%s", isErr, text)
	}

	// 7. Tool execution error -> HTTP 200 + result.isError: true (NOT RPC error).
	status, r = callTool(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"status","arguments":{"kb":"missing"}}}`)
	if status != http.StatusOK {
		t.Fatalf("tool exec error HTTP status = %d, want 200", status)
	}
	text, isErr = decodeToolResult(r)
	if !isErr || !strings.Contains(text, "knowledge base not found") {
		t.Fatalf("expected isError=true with kb not found message, got isErr=%v text=%q", isErr, text)
	}

	// 8. Unknown tool argument -> HTTP 200 + RPC -32602.
	status, r = callTool(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"status","arguments":{"kb":"notes","extra_field":123}}}`)
	if status != http.StatusOK || r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("expected HTTP 200 + -32602 for unknown arg, got status=%d err=%+v", status, r.Error)
	}

	// 9. Unknown tool name (e.g. write tool "sync") -> HTTP 200 + RPC -32602.
	status, r = callTool(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"sync","arguments":{"kb":"notes"}}}`)
	if status != http.StatusOK || r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("expected HTTP 200 + -32602 for unknown tool, got status=%d err=%+v", status, r.Error)
	}

	// 10. Missing required argument -> HTTP 200 + RPC -32602.
	status, r = callTool(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"get","arguments":{"kb":"notes"}}}`)
	if status != http.StatusOK || r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("expected HTTP 200 + -32602 for missing path arg, got status=%d err=%+v", status, r.Error)
	}
	status, r = callTool(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"search","arguments":{"kb":"notes","keywords":["only"]}}}`)
	if status != http.StatusOK || r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("expected HTTP 200 + -32602 for missing question arg, got status=%d err=%+v", status, r.Error)
	}

	// 11. Non-object arguments -> HTTP 200 + RPC -32602.
	status, r = callTool(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"list_kbs","arguments":[1,2]}}`)
	if status != http.StatusOK || r.Error == nil || r.Error.Code != -32602 {
		t.Fatalf("expected HTTP 200 + -32602 for array arguments, got status=%d err=%+v", status, r.Error)
	}

	// Verify response JSON is valid and uses jsonrpc 2.0.
	if !bytes.Equal(r.ID, []byte("12")) || r.JSONRPC != "2.0" {
		t.Fatalf("unexpected envelope: jsonrpc=%q id=%s", r.JSONRPC, r.ID)
	}
}
