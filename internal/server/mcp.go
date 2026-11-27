package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/model"
)

const (
	mcpDefaultProtocolVersion = "2025-03-26"
	mcpServerName             = "vela"
	mcpServerVersion          = "2.0.0"

	rpcErrParseError     = -32700
	rpcErrInvalidRequest = -32600
	rpcErrMethodNotFound = -32601
	rpcErrInvalidParams  = -32602
)

var supportedMCPProtocolVersions = map[string]bool{
	"2025-03-26": true,
	"2024-11-05": true,
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpInitializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type mcpInitializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    mcpCapabilities `json:"capabilities"`
	ServerInfo      mcpServerInfo   `json:"serverInfo"`
}

type mcpCapabilities struct {
	Tools map[string]any `json:"tools"`
}

type mcpServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpToolsListResult struct {
	Tools []mcpTool `json:"tools"`
}

type mcpToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError"`
}

// mcpReadOnlyTools defines the exact set of read-only tools exposed over MCP.
// Sync is intentionally excluded so MCP sessions remain strictly read-only.
var mcpReadOnlyTools = []mcpTool{
	{
		Name:        "list",
		Description: "List indexed Markdown documents in the knowledge base, optionally filtered by a relative directory prefix or exact file path.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Optional relative directory prefix or exact Markdown file path to filter by.",
				},
			},
			"additionalProperties": false,
		},
	},
	{
		Name:        "search",
		Description: "Search the knowledge base and return ranked document-level probe hits. Each hit provides total_lines, a representative snippet with its line range, and (when available) summary, heading_chain, and other_locations (additional matching section/line ranges) — NOT exhaustive excerpts. When a document's title, summary, or matching section headings look relevant, call get to read the full note (for short files) or relevant line ranges (for long files) rather than dismissing the document solely from a single snippet. Provide a natural-language question and optional plain keywords for BM25 matching. Note: confidence_calibrated is true only when the reranker is enabled.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{
					"type":        "string",
					"description": "Natural-language question describing what you are looking for.",
				},
				"keywords": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional plain terms for BM25 keyword matching (no query syntax).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Maximum number of document hits to return.",
				},
			},
			"required":             []string{"question"},
			"additionalProperties": false,
		},
	},
	{
		Name:        "get",
		Description: "Read a Markdown document by relative path, optionally restricted to a 1-based inclusive line range. Also returns document inlinks, outlinks, and staleness status if modified since the last sync.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Relative path to the Markdown file within the knowledge base.",
				},
				"start_line": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Optional 1-based inclusive starting line number.",
				},
				"end_line": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Optional 1-based inclusive ending line number.",
				},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
	},
	{
		Name:        "status",
		Description: "Inspect knowledge base index status, including document/chunk/link counts, last sync time, pending file changes, enabled retrieval capabilities, and external inference service health.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	},
}

type mcpListArgs struct {
	Path string `json:"path"`
}

type mcpSearchArgs struct {
	Question string   `json:"question"`
	Keywords []string `json:"keywords"`
	Limit    *int     `json:"limit"`
}

type mcpGetArgs struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	EndLine   *int   `json:"end_line"`
}

type mcpStatusArgs struct{}

func (h *handler) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	// Security check (MCP 2025-03-26 Streamable HTTP): restrict browser Origin to loopback.
	if !isAllowedMCPOrigin(r.Header.Values("Origin")) {
		writeError(w, http.StatusForbidden, "forbidden origin")
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, rpcErrParseError, "failed to read request body")
		return
	}
	if len(raw) > maxRequestBodyBytes {
		writeRPCError(w, http.StatusRequestEntityTooLarge, nil, rpcErrInvalidRequest, "request body too large")
		return
	}

	// Input validation: distinguish JSON syntax errors (-32700) from invalid request structure (-32600).
	if !json.Valid(raw) {
		writeRPCError(w, http.StatusBadRequest, nil, rpcErrParseError, "parse error")
		return
	}
	trimmedRaw := bytes.TrimSpace(raw)
	if len(trimmedRaw) == 0 || trimmedRaw[0] != '{' {
		writeRPCError(w, http.StatusBadRequest, nil, rpcErrInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(trimmedRaw, &req); err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, rpcErrInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	trimmedID := bytes.TrimSpace(req.ID)
	hasID := len(trimmedID) > 0
	if hasID && !isValidRPCID(trimmedID) {
		writeRPCError(w, http.StatusBadRequest, nil, rpcErrInvalidRequest, "invalid JSON-RPC 2.0 request id")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		var errID json.RawMessage
		if hasID {
			errID = trimmedID
		}
		writeRPCError(w, http.StatusBadRequest, errID, rpcErrInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	// JSON-RPC notifications omit the id field and expect 202 Accepted with an empty body.
	if !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	req.ID = trimmedID

	switch req.Method {
	case "initialize":
		h.handleMCPInitialize(w, req)
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		writeRPCResult(w, req.ID, mcpToolsListResult{Tools: mcpReadOnlyTools})
	case "tools/call":
		h.handleMCPToolCall(r.Context(), w, req)
	default:
		writeRPCError(w, http.StatusOK, req.ID, rpcErrMethodNotFound, "method not found: "+req.Method)
	}
}

func (h *handler) handleMCPInitialize(w http.ResponseWriter, req rpcRequest) {
	// Input validation: initialize requires an object params with non-empty protocolVersion.
	trimmedParams := bytes.TrimSpace(req.Params)
	if len(trimmedParams) == 0 || trimmedParams[0] != '{' {
		writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid initialize params")
		return
	}
	var params mcpInitializeParams
	if err := json.Unmarshal(trimmedParams, &params); err != nil {
		writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid initialize params")
		return
	}
	if strings.TrimSpace(params.ProtocolVersion) == "" {
		writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "initialize params require protocolVersion")
		return
	}

	version := mcpDefaultProtocolVersion
	if supportedMCPProtocolVersions[params.ProtocolVersion] {
		version = params.ProtocolVersion
	}

	writeRPCResult(w, req.ID, mcpInitializeResult{
		ProtocolVersion: version,
		Capabilities: mcpCapabilities{
			Tools: map[string]any{},
		},
		ServerInfo: mcpServerInfo{
			Name:    mcpServerName,
			Version: mcpServerVersion,
		},
	})
}

func (h *handler) handleMCPToolCall(ctx context.Context, w http.ResponseWriter, req rpcRequest) {
	trimmedParams := bytes.TrimSpace(req.Params)
	var params mcpToolCallParams
	if len(trimmedParams) == 0 || trimmedParams[0] != '{' || json.Unmarshal(trimmedParams, &params) != nil || params.Name == "" {
		writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid tools/call params")
		return
	}

	var (
		payload any
		svcErr  error
	)

	switch params.Name {
	case "list":
		var rawArg mcpListArgs
		if err := decodeOptionalStrictJSON(params.Arguments, &rawArg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid list arguments: "+err.Error())
			return
		}
		payload, svcErr = h.svc.List(ctx, model.ListRequest{Path: rawArg.Path})

	case "search":
		var rawArg mcpSearchArgs
		if err := decodeOptionalStrictJSON(params.Arguments, &rawArg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid search arguments: "+err.Error())
			return
		}
		if rawArg.Limit != nil && *rawArg.Limit < 1 {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "limit must be at least 1")
			return
		}
		arg := model.SearchRequest{
			Question: rawArg.Question,
			Keywords: rawArg.Keywords,
		}
		if rawArg.Limit != nil {
			arg.Limit = *rawArg.Limit
		}
		if err := validateSearchRequest(arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, err.Error())
			return
		}
		payload, svcErr = h.svc.Search(ctx, arg)

	case "get":
		var rawArg mcpGetArgs
		if err := decodeOptionalStrictJSON(params.Arguments, &rawArg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid get arguments: "+err.Error())
			return
		}
		if rawArg.StartLine != nil && *rawArg.StartLine < 1 {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "start_line must be at least 1")
			return
		}
		if rawArg.EndLine != nil && *rawArg.EndLine < 1 {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "end_line must be at least 1")
			return
		}
		arg := model.GetRequest{
			Path: rawArg.Path,
		}
		if rawArg.StartLine != nil {
			arg.StartLine = *rawArg.StartLine
		}
		if rawArg.EndLine != nil {
			arg.EndLine = *rawArg.EndLine
		}
		if err := validateGetRequest(arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, err.Error())
			return
		}
		payload, svcErr = h.svc.Get(ctx, arg)

	case "status":
		var rawArg mcpStatusArgs
		if err := decodeOptionalStrictJSON(params.Arguments, &rawArg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid status arguments: "+err.Error())
			return
		}
		payload, svcErr = h.svc.Status(ctx)

	default:
		writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "unknown tool: "+params.Name)
		return
	}

	if svcErr != nil {
		writeRPCResult(w, req.ID, mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: svcErr.Error()}},
			IsError: true,
		})
		return
	}

	compact, err := json.Marshal(payload)
	if err != nil {
		writeRPCResult(w, req.ID, mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: "failed to encode tool result: " + err.Error()}},
			IsError: true,
		})
		return
	}

	writeRPCResult(w, req.ID, mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: string(compact)}},
		IsError: false,
	})
}

func isAllowedMCPOrigin(origins []string) bool {
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin := strings.TrimSpace(origins[0])
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func isValidRPCID(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case '"':
		var s string
		return json.Unmarshal(raw, &s) == nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return false
		}
		return !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return false
	}
}

func decodeOptionalStrictJSON(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] != '{' {
		return errors.New("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("arguments must contain a single JSON object")
	}
	return nil
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, httpStatus int, id json.RawMessage, code int, msg string) {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, httpStatus, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: msg,
		},
	})
}
