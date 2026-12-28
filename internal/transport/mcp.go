package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hx652/vela/internal/kb"
	"github.com/hx652/vela/internal/retrieval"
)

const defaultMCPProtocolVersion = "2025-03-26"

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type mcpToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// mcpTools defines the strictly read-only set of 6 MCP tools exposed on /mcp.
// Names, descriptions, and schemas match the canonical vela MCP tool schemas.
var mcpTools = []mcpToolDef{
	{
		Name:        "list_kbs",
		Description: "List all available knowledge bases with their summaries, document counts, and declared meta_files. Call get_meta before working with a KB to read its conventions and rules instead of browsing KB content.",
		InputSchema: json.RawMessage(`{"additionalProperties":false,"properties":{},"type":"object"}`),
	},
	{
		Name:        "get_meta",
		Description: "Read a knowledge base's declared metadata and convention files (such as rules, structure, or usage guides). Call this before working with a KB to read its conventions and rules instead of browsing KB content; returns an empty files list if none are declared.",
		InputSchema: json.RawMessage(`{"additionalProperties":false,"properties":{"kb":{"description":"Name of the knowledge base.","type":"string"}},"required":["kb"],"type":"object"}`),
	},
	{
		Name:        "list",
		Description: "List content documents from the last synced snapshot of a knowledge base (changes to declared meta_files take effect after the next sync), optionally filtered by a path prefix, sorted, and limited. Call get_meta before working with a KB to read its conventions and rules.",
		InputSchema: json.RawMessage(`{"additionalProperties":false,"properties":{"kb":{"description":"Name of the knowledge base.","type":"string"},"limit":{"description":"Optional maximum number of documents to return (>= 1).","minimum":1,"type":"integer"},"path":{"description":"Optional path prefix filter.","type":"string"},"sort":{"description":"Optional sort order: path (default), updated, or created.","enum":["path","updated","created"],"type":"string"}},"required":["kb"],"type":"object"}`),
	},
	{
		Name:        "search",
		Description: "Search content documents from the last synced snapshot of a knowledge base (changes to declared meta_files take effect after the next sync) by natural-language question (with optional keywords). Returns document-level probe clues (ranked candidate documents and anchor pointers), not exhaustive excerpts; call get to read full document content. Call get_meta before working with a KB to read its conventions and rules.",
		InputSchema: json.RawMessage(`{"additionalProperties":false,"properties":{"kb":{"description":"Name of the knowledge base.","type":"string"},"keywords":{"description":"Optional keyword terms to match.","items":{"type":"string"},"type":"array"},"limit":{"description":"Optional maximum number of hits to return.","type":"integer"},"question":{"description":"Required natural-language search question.","type":"string"}},"required":["kb","question"],"type":"object"}`),
	},
	{
		Name:        "get",
		Description: "Read a content document (or a line range of it) from a knowledge base, along with its links and attachments. Declared metadata files are rejected here; call get_meta before working with a KB to read its conventions and rules.",
		InputSchema: json.RawMessage(`{"additionalProperties":false,"properties":{"end_line":{"description":"Optional 1-based inclusive end line.","type":"integer"},"kb":{"description":"Name of the knowledge base.","type":"string"},"path":{"description":"Document path within the knowledge base.","type":"string"},"start_line":{"description":"Optional 1-based inclusive start line.","type":"integer"}},"required":["kb","path"],"type":"object"}`),
	},
	{
		Name:        "status",
		Description: "Get indexing status, pending changes, and inference health for a knowledge base.",
		InputSchema: json.RawMessage(`{"additionalProperties":false,"properties":{"kb":{"description":"Name of the knowledge base.","type":"string"}},"required":["kb"],"type":"object"}`),
	},
}

func (s *server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.isOriginAllowed(r) {
		s.writeAPIError(w, http.StatusForbidden, "forbidden_origin", "origin not allowed")
		return
	}

	switch r.Method {
	case http.MethodPost:
		s.handleMCPPost(w, r)
	case http.MethodGet, http.MethodDelete:
		// Stateless Streamable HTTP server exposes no SSE stream or sessions.
		w.Header().Set("Allow", http.MethodPost)
		s.writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only POST is supported on /mcp")
	default:
		w.Header().Set("Allow", http.MethodPost)
		s.writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed on /mcp")
	}
}

func (s *server) handleMCPPost(w http.ResponseWriter, r *http.Request) {
	body, err := readBoundedBody(r, maxRequestBodyBytes)
	if err != nil {
		writeRPCError(w, json.RawMessage("null"), JSONRPCInvalidRequest, err.Error())
		return
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeRPCError(w, json.RawMessage("null"), JSONRPCParseError, "empty request body")
		return
	}

	// Input validation: parse strictly as a single JSON value and distinguish
	// JSON syntax errors (-32700) from non-object / malformed envelopes (-32600).
	var rawTop json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&rawTop); err != nil {
		writeRPCError(w, json.RawMessage("null"), JSONRPCParseError, "parse error: "+err.Error())
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeRPCError(w, json.RawMessage("null"), JSONRPCParseError, "parse error: unexpected trailing data")
		return
	}

	rawTop = bytes.TrimSpace(rawTop)
	if len(rawTop) == 0 || rawTop[0] != '{' {
		writeRPCError(w, json.RawMessage("null"), JSONRPCInvalidRequest, "invalid request: expected JSON object")
		return
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(rawTop, &envelope); err != nil {
		writeRPCError(w, json.RawMessage("null"), JSONRPCParseError, "parse error: "+err.Error())
		return
	}

	idRaw, hasID := envelope["id"]
	if hasID {
		idRaw = bytes.TrimSpace(idRaw)
		if !isValidRPCID(idRaw) {
			writeRPCError(w, json.RawMessage("null"), JSONRPCInvalidRequest, "invalid request: id must be string, number, or null")
			return
		}
	}
	respID := json.RawMessage("null")
	if hasID {
		respID = idRaw
	}

	verRaw, hasVer := envelope["jsonrpc"]
	var ver string
	if !hasVer || decodeStrictString(verRaw, &ver) != nil || ver != "2.0" {
		writeRPCError(w, respID, JSONRPCInvalidRequest, `invalid request: jsonrpc must be "2.0"`)
		return
	}

	methodRaw, hasMethod := envelope["method"]
	var method string
	if !hasMethod || decodeStrictString(methodRaw, &method) != nil || method == "" {
		writeRPCError(w, respID, JSONRPCInvalidRequest, "invalid request: method must be a non-empty string")
		return
	}

	// JSON-RPC notifications omit "id" and receive no JSON-RPC response body.
	if !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	paramsRaw := bytes.TrimSpace(envelope["params"])

	switch method {
	case "initialize":
		s.handleMCPInitialize(w, idRaw, paramsRaw)
	case "ping":
		writeRPCResult(w, idRaw, map[string]any{})
	case "tools/list":
		writeRPCResult(w, idRaw, map[string]any{"tools": mcpTools})
	case "tools/call":
		s.handleMCPToolCall(w, r.Context(), idRaw, paramsRaw)
	default:
		writeRPCError(w, idRaw, JSONRPCMethodNotFound, fmt.Sprintf("method not found: %s", method))
	}
}

func (s *server) handleMCPInitialize(w http.ResponseWriter, id json.RawMessage, paramsRaw json.RawMessage) {
	protocolVersion := defaultMCPProtocolVersion
	if len(paramsRaw) > 0 && !bytes.Equal(paramsRaw, []byte("null")) {
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(paramsRaw, &p); err != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, "invalid initialize params: "+err.Error())
			return
		}
		switch p.ProtocolVersion {
		case "2025-06-18", "2025-03-26", "2024-11-05":
			protocolVersion = p.ProtocolVersion
		}
	}

	writeRPCResult(w, id, map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    "vela",
			"version": s.serverVersion,
		},
	})
}

func (s *server) handleMCPToolCall(w http.ResponseWriter, ctx context.Context, id json.RawMessage, paramsRaw json.RawMessage) {
	// Input validation: tools/call params must be an object with required string
	// "name" and optional object "arguments".
	if len(paramsRaw) == 0 || paramsRaw[0] != '{' {
		writeRPCError(w, id, JSONRPCInvalidParams, "invalid params: expected object")
		return
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(paramsRaw, &params); err != nil {
		writeRPCError(w, id, JSONRPCInvalidParams, "invalid params: "+err.Error())
		return
	}

	nameRaw, hasName := params["name"]
	var toolName string
	if !hasName || decodeStrictString(nameRaw, &toolName) != nil || toolName == "" {
		writeRPCError(w, id, JSONRPCInvalidParams, "invalid params: name must be a non-empty string")
		return
	}

	args := map[string]json.RawMessage{}
	if argsRaw, hasArgs := params["arguments"]; hasArgs {
		argsTrimmed := bytes.TrimSpace(argsRaw)
		if len(argsTrimmed) > 0 && !bytes.Equal(argsTrimmed, []byte("null")) {
			if argsTrimmed[0] != '{' {
				writeRPCError(w, id, JSONRPCInvalidParams, "invalid params: arguments must be an object")
				return
			}
			if err := json.Unmarshal(argsTrimmed, &args); err != nil {
				writeRPCError(w, id, JSONRPCInvalidParams, "invalid params: malformed arguments object")
				return
			}
		}
	}

	var (
		res any
		err error
	)

	switch toolName {
	case "list_kbs":
		if err = rejectUnknownArgs(args); err != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, err.Error())
			return
		}
		res, err = s.svc.ListKBs(ctx)

	case "get_meta":
		kbName, argErr := parseOnlyKBArg(args)
		if argErr != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, argErr.Error())
			return
		}
		res, err = s.svc.GetMeta(ctx, kbName)

	case "status":
		kbName, argErr := parseOnlyKBArg(args)
		if argErr != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, argErr.Error())
			return
		}
		res, err = s.svc.Status(ctx, kbName)

	case "list":
		kbName, req, argErr := parseListArgs(args)
		if argErr != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, argErr.Error())
			return
		}
		res, err = s.svc.List(ctx, kbName, req)

	case "search":
		kbName, req, argErr := parseSearchArgs(args)
		if argErr != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, argErr.Error())
			return
		}
		res, err = s.svc.Search(ctx, kbName, req)

	case "get":
		kbName, req, argErr := parseGetArgs(args)
		if argErr != nil {
			writeRPCError(w, id, JSONRPCInvalidParams, argErr.Error())
			return
		}
		res, err = s.svc.Get(ctx, kbName, req)

	default:
		writeRPCError(w, id, JSONRPCInvalidParams, fmt.Sprintf("unknown tool: %s", toolName))
		return
	}

	if err != nil {
		writeRPCResult(w, id, mcpToolResult{
			Content: []mcpTextContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		})
		return
	}

	payload, marshalErr := json.Marshal(res)
	if marshalErr != nil {
		s.logger.Error("mcp tool result marshal failed", "tool", toolName, "error", marshalErr)
		writeRPCError(w, id, JSONRPCInternalError, "failed to encode tool result")
		return
	}

	writeRPCResult(w, id, mcpToolResult{
		Content: []mcpTextContent{{Type: "text", Text: string(payload)}},
	})
}

func parseOnlyKBArg(args map[string]json.RawMessage) (string, error) {
	if err := rejectUnknownArgs(args, "kb"); err != nil {
		return "", err
	}
	return requireNonEmptyStringArg(args, "kb")
}

func parseListArgs(args map[string]json.RawMessage) (string, kb.ListRequest, error) {
	if err := rejectUnknownArgs(args, "kb", "path", "sort", "limit"); err != nil {
		return "", kb.ListRequest{}, err
	}
	kbName, err := requireNonEmptyStringArg(args, "kb")
	if err != nil {
		return "", kb.ListRequest{}, err
	}

	var req kb.ListRequest
	if pathVal, err := optionalStringArg(args, "path"); err != nil {
		return "", kb.ListRequest{}, err
	} else {
		req.PathPrefix = pathVal
	}

	if sortVal, err := optionalStringArg(args, "sort"); err != nil {
		return "", kb.ListRequest{}, err
	} else if sortVal != "" {
		switch kb.ListSort(sortVal) {
		case kb.SortByPath, kb.SortByUpdated, kb.SortByCreated:
			req.Sort = kb.ListSort(sortVal)
		default:
			return "", kb.ListRequest{}, fmt.Errorf("invalid sort value %q: must be path, updated, or created", sortVal)
		}
	}

	limit, err := optionalIntArg(args, "limit")
	if err != nil {
		return "", kb.ListRequest{}, err
	}
	// list schema specifies minimum: 1 for limit.
	if limit != nil && *limit < 1 {
		return "", kb.ListRequest{}, fmt.Errorf("invalid limit %d: must be >= 1", *limit)
	}
	req.Limit = limit

	return kbName, req, nil
}

func parseSearchArgs(args map[string]json.RawMessage) (string, retrieval.SearchRequest, error) {
	if err := rejectUnknownArgs(args, "kb", "question", "keywords", "limit"); err != nil {
		return "", retrieval.SearchRequest{}, err
	}
	kbName, err := requireNonEmptyStringArg(args, "kb")
	if err != nil {
		return "", retrieval.SearchRequest{}, err
	}
	question, err := requireNonEmptyStringArg(args, "question")
	if err != nil {
		return "", retrieval.SearchRequest{}, err
	}

	req := retrieval.SearchRequest{Question: question}
	if raw, ok := args["keywords"]; ok {
		trimmed := bytes.TrimSpace(raw)
		if !bytes.Equal(trimmed, []byte("null")) {
			if len(trimmed) == 0 || trimmed[0] != '[' {
				return "", retrieval.SearchRequest{}, errors.New("keywords must be an array of strings")
			}
			var items []json.RawMessage
			if err := json.Unmarshal(trimmed, &items); err != nil {
				return "", retrieval.SearchRequest{}, errors.New("keywords must be an array of strings")
			}
			keywords := make([]string, len(items))
			for i, item := range items {
				if err := decodeStrictString(item, &keywords[i]); err != nil {
					return "", retrieval.SearchRequest{}, fmt.Errorf("keywords[%d] must be a string", i)
				}
			}
			req.Keywords = keywords
		}
	}

	limit, err := optionalIntArg(args, "limit")
	if err != nil {
		return "", retrieval.SearchRequest{}, err
	}
	req.Limit = limit

	return kbName, req, nil
}

func parseGetArgs(args map[string]json.RawMessage) (string, kb.GetRequest, error) {
	if err := rejectUnknownArgs(args, "kb", "path", "start_line", "end_line"); err != nil {
		return "", kb.GetRequest{}, err
	}
	kbName, err := requireNonEmptyStringArg(args, "kb")
	if err != nil {
		return "", kb.GetRequest{}, err
	}
	docPath, err := requireNonEmptyStringArg(args, "path")
	if err != nil {
		return "", kb.GetRequest{}, err
	}

	startLine, err := optionalIntArg(args, "start_line")
	if err != nil {
		return "", kb.GetRequest{}, err
	}
	endLine, err := optionalIntArg(args, "end_line")
	if err != nil {
		return "", kb.GetRequest{}, err
	}

	return kbName, kb.GetRequest{
		Path:      docPath,
		StartLine: startLine,
		EndLine:   endLine,
	}, nil
}

func rejectUnknownArgs(args map[string]json.RawMessage, allowed ...string) error {
	for key := range args {
		found := false
		for _, a := range allowed {
			if key == a {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown argument %q", key)
		}
	}
	return nil
}

func requireNonEmptyStringArg(args map[string]json.RawMessage, name string) (string, error) {
	raw, ok := args[name]
	if !ok {
		return "", fmt.Errorf("missing required argument %q", name)
	}
	var val string
	if err := decodeStrictString(raw, &val); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	if strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("argument %q must not be empty", name)
	}
	return val, nil
}

func optionalStringArg(args map[string]json.RawMessage, name string) (string, error) {
	raw, ok := args[name]
	if !ok {
		return "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var val string
	if err := decodeStrictString(trimmed, &val); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	return val, nil
}

// optionalIntArg decodes an optional JSON integer field into *int, returning
// (nil, nil) when omitted or null and a non-nil pointer for explicit 0 or
// negative integers. Floats, strings, booleans, and out-of-range values fail.
func optionalIntArg(args map[string]json.RawMessage, name string) (*int, error) {
	raw, ok := args[name]
	if !ok {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	v, err := parseStrictInt(string(trimmed))
	if err != nil {
		return nil, fmt.Errorf("argument %q must be an integer", name)
	}
	return &v, nil
}

func decodeStrictString(raw json.RawMessage, dst *string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return errors.New("expected JSON string")
	}
	return json.Unmarshal(trimmed, dst)
}

func isValidRPCID(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	if bytes.Equal(raw, []byte("null")) {
		return true
	}
	if raw[0] == '"' {
		var s string
		return json.Unmarshal(raw, &s) == nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return false
	}
	// json.Unmarshal accepts quoted numbers into json.Number; already excluded above.
	return raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9')
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	writeJSON(w, http.StatusOK, jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &jsonRPCError{
			Code:    code,
			Message: msg,
		},
	})
}
