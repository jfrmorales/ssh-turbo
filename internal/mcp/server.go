package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type request struct {
	Method string          `json:"method"`
	ID     json.RawMessage `json:"id"`
	Params json.RawMessage `json:"params"`
}

func paramsMap(raw json.RawMessage) map[string]any {
	var m map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type initResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      serverInfo     `json:"serverInfo"`
	Instructions    string         `json:"instructions"`
}

// HandleMessage processes one JSON-RPC request or notification. A nil
// response means nothing must be written back.
func (h *Handler) HandleMessage(raw []byte) *Response {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}
	// Notifications have no id and expect no response.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil
	}
	params := paramsMap(req.Params)

	switch req.Method {
	case "initialize":
		proto := "2024-11-05"
		if v, ok := params["protocolVersion"].(string); ok && slices.Contains(supportedProtocols, v) {
			proto = v
		}
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: initResult{
			ProtocolVersion: proto,
			Capabilities:    map[string]any{"tools": map[string]any{}},
			ServerInfo:      serverInfo{Name: "ssh-turbo", Version: h.Version},
			Instructions:    serverInstructions,
		}}
	case "ping":
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": ToolsSchema()}}
	case "tools/call":
		name := ""
		if params["name"] != nil {
			name = toStr(params["name"])
		}
		toolArgs, _ := params["arguments"].(map[string]any)
		return &Response{JSONRPC: "2.0", ID: req.ID, Result: h.CallTool(name, toolArgs)}
	}
	return &Response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", req.Method)}}
}

func writeJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// Serve runs the newline-delimited JSON-RPC loop until in is exhausted.
func (h *Handler) Serve(in io.Reader, out io.Writer) error {
	r := bufio.NewReaderSize(in, 1<<20)
	for {
		line, readErr := r.ReadString('\n')
		line = pycompat.Strip(line)
		if line != "" {
			if err := h.handleLine(line, out); err != nil {
				return err
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return nil
			}
			return readErr
		}
	}
}

func (h *Handler) handleLine(line string, out io.Writer) error {
	var probe any
	if err := json.Unmarshal([]byte(line), &probe); err != nil {
		return writeJSON(out, Response{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "Parse error: " + strings.TrimPrefix(err.Error(), "json: ")},
		})
	}
	if _, isObj := probe.(map[string]any); !isObj {
		return nil
	}
	if resp := h.HandleMessage([]byte(line)); resp != nil {
		return writeJSON(out, resp)
	}
	return nil
}
