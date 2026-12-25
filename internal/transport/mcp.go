package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hx652/vela/internal/harbor"
)

const (
	mcpProtocolVersionLatest = "2025-03-26"
	mcpProtocolVersionLegacy = "2024-11-05"

	rpcCodeParseError     = -32700
	rpcCodeInvalidRequest = -32600
	rpcCodeMethodNotFound = -32601
	rpcCodeInvalidParams  = -32602
)

var jsonNull = json.RawMessage("null")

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

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

var mcpTools = []mcpToolDef{
	{
		Name:        "list_kbs",
		Description: "List all available knowledge bases with their summaries, document counts, and declared meta_files. Call get_meta before working with a KB to read its conventions and rules instead of browsing KB content.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	},
	{
		Name:        "get_meta",
		Description: "Read a knowledge base's declared metadata and convention files (such as rules, structure, or usage guides). Call this before working with a KB to read its conventions and rules instead of browsing KB content; returns an empty files list if none are declared.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kb": map[string]any{
					"type":        "string",
					"description": "Name of the knowledge base.",
				},
			},
			"required":             []string{"kb"},
			"additionalProperties": false,
		},
	},
	{
		Name:        "list",
		Description: "List content documents from the last synced snapshot of a knowledge base (changes to declared meta_files take effect after the next sync), optionally filtered by a path prefix, sorted, and limited. Call get_meta before working with a KB to read its conventions and rules.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kb": map[string]any{
					"type":        "string",
					"description": "Name of the knowledge base.",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "Optional path prefix filter.",
				},
				"sort": map[string]any{
					"type":        "string",
					"enum":        []string{"path", "updated", "created"},
					"description": "Optional sort order: path (default), updated, or created.",
				},
				"limit": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Optional maximum number of documents to return (>= 1).",
				},
			},
			"required":             []string{"kb"},
			"additionalProperties": false,
		},
	},
	{
		Name:        "search",
		Description: "Search content documents from the last synced snapshot of a knowledge base (changes to declared meta_files take effect after the next sync) by natural-language question (with optional keywords). Returns document-level probe clues (ranked candidate documents and anchor pointers), not exhaustive excerpts; call get to read full document content. Call get_meta before working with a KB to read its conventions and rules.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kb": map[string]any{
					"type":        "string",
					"description": "Name of the knowledge base.",
				},
				"question": map[string]any{
					"type":        "string",
					"description": "Required natural-language search question.",
				},
				"keywords": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional keyword terms to match.",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Optional maximum number of hits to return.",
				},
			},
			"required":             []string{"kb", "question"},
			"additionalProperties": false,
		},
	},
	{
		Name:        "get",
		Description: "Read a content document (or a line range of it) from a knowledge base, along with its links and attachments. Declared metadata files are rejected here; call get_meta before working with a KB to read its conventions and rules.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kb": map[string]any{
					"type":        "string",
					"description": "Name of the knowledge base.",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "Document path within the knowledge base.",
				},
				"start_line": map[string]any{
					"type":        "integer",
					"description": "Optional 1-based inclusive start line.",
				},
				"end_line": map[string]any{
					"type":        "integer",
					"description": "Optional 1-based inclusive end line.",
				},
			},
			"required":             []string{"kb", "path"},
			"additionalProperties": false,
		},
	},
	{
		Name:        "status",
		Description: "Get indexing status, pending changes, and inference health for a knowledge base.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kb": map[string]any{
					"type":        "string",
					"description": "Name of the knowledge base.",
				},
			},
			"required":             []string{"kb"},
			"additionalProperties": false,
		},
	},
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	raw, err := s.readRequestBody(w, r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeRPCError(w, http.StatusRequestEntityTooLarge, jsonNull, rpcCodeParseError, "request body exceeds maximum allowed size")
			return
		}
		if isReadTimeoutError(err) {
			writeRPCError(w, http.StatusRequestTimeout, jsonNull, rpcCodeParseError, "timed out reading request body")
			return
		}
		writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeParseError, fmt.Sprintf("failed to read request body: %v", err))
		return
	}

	// Input validation: distinguish JSON syntax / parse errors (-32700) from
	// JSON-RPC structural errors (-32600).
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeParseError, "empty JSON-RPC request body")
		return
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var single json.RawMessage
	if err := dec.Decode(&single); err != nil {
		writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeParseError, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeParseError, "unexpected trailing data in JSON-RPC body")
		return
	}

	single = bytes.TrimSpace(single)
	if len(single) == 0 || single[0] != '{' {
		writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeInvalidRequest, "JSON-RPC request must be a JSON object")
		return
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(single, &fields); err != nil {
		writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeInvalidRequest, fmt.Sprintf("invalid JSON-RPC object: %v", err))
		return
	}

	// Validate id if present (must be a string or finite number).
	rawID, hasID := fields["id"]
	var validID json.RawMessage
	if hasID {
		validated, ok := validateRPCID(rawID)
		if !ok {
			writeRPCError(w, http.StatusBadRequest, jsonNull, rpcCodeInvalidRequest, "invalid JSON-RPC id: must be a string or finite number")
			return
		}
		validID = validated
	}

	errID := jsonNull
	if hasID {
		errID = validID
	}

	// Validate jsonrpc == "2.0".
	rawVersion, hasVersion := fields["jsonrpc"]
	var version string
	if !hasVersion || json.Unmarshal(rawVersion, &version) != nil || version != "2.0" {
		writeRPCError(w, http.StatusBadRequest, errID, rpcCodeInvalidRequest, `invalid or missing "jsonrpc" field: must be "2.0"`)
		return
	}

	// Validate method is a non-empty string.
	rawMethod, hasMethod := fields["method"]
	var method string
	if !hasMethod || json.Unmarshal(rawMethod, &method) != nil || method == "" {
		writeRPCError(w, http.StatusBadRequest, errID, rpcCodeInvalidRequest, `invalid or missing "method" field`)
		return
	}

	// Notifications (no id field) receive 202 Accepted with an empty body.
	if !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	rawParams := fields["params"]

	switch method {
	case "initialize":
		s.handleMCPInitialize(w, validID, rawParams)
	case "ping":
		writeRPCResult(w, validID, map[string]any{})
	case "tools/list":
		writeRPCResult(w, validID, map[string]any{"tools": mcpTools})
	case "tools/call":
		s.handleMCPToolsCall(w, r.Context(), validID, rawParams)
	default:
		writeRPCError(w, http.StatusOK, validID, rpcCodeMethodNotFound, fmt.Sprintf("method not found: %s", method))
	}
}

func (s *Server) handleMCPInitialize(w http.ResponseWriter, id json.RawMessage, rawParams json.RawMessage) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}

	if len(bytes.TrimSpace(rawParams)) > 0 && !bytes.Equal(bytes.TrimSpace(rawParams), jsonNull) {
		trimmed := bytes.TrimSpace(rawParams)
		if trimmed[0] != '{' {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "initialize params must be a JSON object")
			return
		}
		if err := json.Unmarshal(trimmed, &params); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, fmt.Sprintf("invalid initialize params: %v", err))
			return
		}
	}

	negotiated := mcpProtocolVersionLatest
	if params.ProtocolVersion == mcpProtocolVersionLegacy {
		negotiated = mcpProtocolVersionLegacy
	}

	writeRPCResult(w, id, map[string]any{
		"protocolVersion": negotiated,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    "vela",
			"version": "2.0.0",
		},
	})
}

func (s *Server) handleMCPToolsCall(w http.ResponseWriter, ctx context.Context, id json.RawMessage, rawParams json.RawMessage) {
	trimmed := bytes.TrimSpace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "tools/call params must be a JSON object")
		return
	}

	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(trimmed, &params); err != nil {
		writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, fmt.Sprintf("invalid tools/call params: %v", err))
		return
	}
	if params.Name == "" {
		writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required tool name")
		return
	}

	// Treat missing or null arguments as {}.
	argBytes := bytes.TrimSpace(params.Arguments)
	if len(argBytes) == 0 || bytes.Equal(argBytes, jsonNull) {
		argBytes = []byte("{}")
	}
	if argBytes[0] != '{' {
		writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "tool arguments must be a JSON object")
		return
	}

	var (
		payload any
		execErr error
	)

	switch params.Name {
	case "list_kbs":
		var args struct{}
		if err := decodeStrictJSON(argBytes, &args); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, err.Error())
			return
		}
		kbs := s.svc.ListKBs()
		if kbs == nil {
			kbs = []harbor.KBSummary{}
		}
		payload = listKBsResponse{KBs: kbs}

	case "get_meta":
		var args struct {
			KB string `json:"kb"`
		}
		if err := decodeStrictJSON(argBytes, &args); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(args.KB) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: kb")
			return
		}
		res, err := s.svc.GetMeta(ctx, args.KB)
		if err != nil {
			execErr = err
		} else {
			if res.Files == nil {
				res.Files = []harbor.MetaFile{}
			}
			payload = res
		}

	case "list":
		var args struct {
			KB    string `json:"kb"`
			Path  string `json:"path,omitempty"`
			Sort  string `json:"sort,omitempty"`
			Limit *int   `json:"limit,omitempty"`
		}
		if err := decodeStrictJSON(argBytes, &args); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(args.KB) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: kb")
			return
		}
		payload, execErr = s.svc.List(ctx, args.KB, harbor.ListRequest{
			Path:  args.Path,
			Sort:  args.Sort,
			Limit: args.Limit,
		})

	case "search":
		var args struct {
			KB       string   `json:"kb"`
			Question string   `json:"question"`
			Keywords []string `json:"keywords,omitempty"`
			Limit    *int     `json:"limit,omitempty"`
		}
		if err := decodeStrictJSON(argBytes, &args); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(args.KB) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: kb")
			return
		}
		if strings.TrimSpace(args.Question) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: question")
			return
		}
		payload, execErr = s.svc.Search(ctx, args.KB, harbor.SearchRequest{
			Question: args.Question,
			Keywords: args.Keywords,
			Limit:    args.Limit,
		})

	case "get":
		var args struct {
			KB        string `json:"kb"`
			Path      string `json:"path"`
			StartLine *int   `json:"start_line,omitempty"`
			EndLine   *int   `json:"end_line,omitempty"`
		}
		if err := decodeStrictJSON(argBytes, &args); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(args.KB) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: kb")
			return
		}
		if strings.TrimSpace(args.Path) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: path")
			return
		}
		payload, execErr = s.svc.Get(ctx, args.KB, harbor.GetRequest{
			Path:      args.Path,
			StartLine: args.StartLine,
			EndLine:   args.EndLine,
		})

	case "status":
		var args struct {
			KB string `json:"kb"`
		}
		if err := decodeStrictJSON(argBytes, &args); err != nil {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, err.Error())
			return
		}
		if strings.TrimSpace(args.KB) == "" {
			writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, "missing required argument: kb")
			return
		}
		payload, execErr = s.svc.Status(ctx, args.KB)

	default:
		writeRPCError(w, http.StatusOK, id, rpcCodeInvalidParams, fmt.Sprintf("unknown tool: %s", params.Name))
		return
	}

	if execErr != nil {
		writeRPCResult(w, id, mcpCallToolResult{
			Content: []mcpTextContent{{Type: "text", Text: execErr.Error()}},
			IsError: true,
		})
		return
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		writeRPCResult(w, id, mcpCallToolResult{
			Content: []mcpTextContent{{Type: "text", Text: fmt.Sprintf("failed to encode tool result: %v", err)}},
			IsError: true,
		})
		return
	}

	writeRPCResult(w, id, mcpCallToolResult{
		Content: []mcpTextContent{{Type: "text", Text: string(encoded)}},
	})
}

// Input validation: decode JSON object while rejecting unknown fields and
// trailing tokens.
func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data in tool arguments")
	}
	return nil
}

// Input validation: allow empty Origin or http(s) localhost / loopback origins.
func isAllowedOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// Input validation: JSON-RPC id must be a JSON string or a finite JSON number.
func validateRPCID(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, false
		}
		return trimmed, true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		f, err := strconv.ParseFloat(string(trimmed), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return trimmed, true
	default:
		return nil, false
	}
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, httpStatus int, id json.RawMessage, code int, msg string) {
	writeJSON(w, httpStatus, rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: msg,
		},
	})
}
