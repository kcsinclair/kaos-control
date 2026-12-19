// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mcp implements the pure-Go Model Context Protocol (MCP) JSON-RPC 2.0
// server, typed read/write/progress tools, sandboxed artifact resources,
// FR-23 caller policy enforcement, FR-24 secret-safe audit logging, and
// Streamable HTTP / SSE transports.
package mcp

import (
	"encoding/json"
	"fmt"
)

const (
	// JSONRPCVersion is the required JSON-RPC envelope version.
	JSONRPCVersion = "2.0"

	// ProtocolVersion is the default MCP specification version advertised by kaos-control.
	ProtocolVersion = "2025-03-26"

	// LegacyProtocolVersion is accepted during initialize for backwards compatibility.
	LegacyProtocolVersion = "2024-11-05"

	// ServerName is reported in initialize serverInfo.name (FR-4).
	ServerName = "kaos-control"
)

// Standard JSON-RPC 2.0 error codes.
const (
	ErrCodeParse          = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternal       = -32603
)

// Request represents a JSON-RPC 2.0 request or notification envelope.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification reports whether the request omits an id (no response expected).
func (r Request) IsNotification() bool {
	return len(r.ID) == 0
}

// Response represents a JSON-RPC 2.0 response envelope.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC 2.0 error object. It implements error so internal
// handlers can surface protocol-level errors (such as -32602 invalid params).
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// NewResponse builds a JSON-RPC 2.0 success response.
func NewResponse(id json.RawMessage, result any) *Response {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  result,
	}
}

// NewErrorResponse builds a JSON-RPC 2.0 error response.
func NewErrorResponse(id json.RawMessage, code int, message string) *Response {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	}
}

// InitializeParams holds client parameters for the MCP `initialize` request.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion,omitempty"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
	ClientInfo      *ClientInfo    `json:"clientInfo,omitempty"`
}

// ClientInfo identifies the connecting MCP client.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// ServerInfo identifies this MCP server (FR-4).
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ToolsCapability advertises MCP tool support.
type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// ResourcesCapability advertises MCP resource support.
type ResourcesCapability struct {
	Subscribe   bool `json:"subscribe,omitempty"`
	ListChanged bool `json:"listChanged,omitempty"`
}

// ServerCapabilities describes supported MCP feature sets.
type ServerCapabilities struct {
	Tools     *ToolsCapability     `json:"tools,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
}

// InitializeResult is returned by the MCP `initialize` method.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      ServerInfo         `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// ToolDefinition describes one MCP tool for `tools/list`.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// ToolCallParams holds parameters for `tools/call`.
type ToolCallParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// ContentBlock is a single content item returned inside ToolCallResult.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// ToolCallResult is the MCP result object returned by `tools/call`.
type ToolCallResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

// TextResult returns a non-error ToolCallResult containing a single text block.
func TextResult(text string) ToolCallResult {
	return ToolCallResult{
		Content: []ContentBlock{{Type: "text", Text: text}},
	}
}

// JSONResult marshals v as formatted JSON into a single text content block.
func JSONResult(v any) (ToolCallResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return ToolCallResult{}, fmt.Errorf("marshaling tool result: %w", err)
	}
	return TextResult(string(b)), nil
}

// ErrorToolResult returns a ToolCallResult with isError: true per the MCP spec.
func ErrorToolResult(msg string) ToolCallResult {
	return ToolCallResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

// Resource describes a concrete MCP resource returned by `resources/list`.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceTemplate describes a URI template returned by `resources/templates/list`.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// ResourceContents holds the payload returned by `resources/read`.
type ResourceContents struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text"`
}

// negotiateProtocolVersion returns the protocol version to advertise based on
// the client's requested version.
func negotiateProtocolVersion(requested string) string {
	switch requested {
	case LegacyProtocolVersion:
		return LegacyProtocolVersion
	case ProtocolVersion, "":
		return ProtocolVersion
	default:
		return ProtocolVersion
	}
}
