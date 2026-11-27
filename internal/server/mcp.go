package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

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
		Description: "Search the knowledge base and return ranked document-level hits with line ranges, headings, and snippets. Provide a natural-language question and optional plain keywords for BM25 matching.",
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

func (h *handler) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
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

	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, rpcErrParseError, "parse error")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPCError(w, http.StatusBadRequest, req.ID, rpcErrInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	// JSON-RPC notifications omit the id field and expect 202 Accepted with an empty body.
	if len(bytes.TrimSpace(req.ID)) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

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
	version := mcpDefaultProtocolVersion
	if len(bytes.TrimSpace(req.Params)) > 0 {
		var params mcpInitializeParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid initialize params")
			return
		}
		if supportedMCPProtocolVersions[params.ProtocolVersion] {
			version = params.ProtocolVersion
		}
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
	var params mcpToolCallParams
	if len(bytes.TrimSpace(req.Params)) == 0 || json.Unmarshal(req.Params, &params) != nil || params.Name == "" {
		writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid tools/call params")
		return
	}

	var (
		payload any
		svcErr  error
	)

	switch params.Name {
	case "list":
		var arg model.ListRequest
		if err := decodeOptionalJSON(params.Arguments, &arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid list arguments: "+err.Error())
			return
		}
		payload, svcErr = h.svc.List(ctx, arg)

	case "search":
		var arg model.SearchRequest
		if err := decodeOptionalJSON(params.Arguments, &arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid search arguments: "+err.Error())
			return
		}
		if err := validateSearchRequest(arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, err.Error())
			return
		}
		payload, svcErr = h.svc.Search(ctx, arg)

	case "get":
		var arg model.GetRequest
		if err := decodeOptionalJSON(params.Arguments, &arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, "invalid get arguments: "+err.Error())
			return
		}
		if err := validateGetRequest(arg); err != nil {
			writeRPCError(w, http.StatusOK, req.ID, rpcErrInvalidParams, err.Error())
			return
		}
		payload, svcErr = h.svc.Get(ctx, arg)

	case "status":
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

func decodeOptionalJSON(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return json.Unmarshal(trimmed, dst)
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
