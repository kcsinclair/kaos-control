// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ToolHandler executes one registered MCP tool and returns a JSON-serializable
// payload (or a ToolCallResult directly) or an error.
type ToolHandler func(ctx context.Context, caller CallerContext, args map[string]any) (any, error)

type toolEntry struct {
	def     ToolDefinition
	handler ToolHandler
	isWrite bool
}

// Server is the core JSON-RPC 2.0 Model Context Protocol dispatcher.
type Server struct {
	version string
	backend Backend

	mu        sync.RWMutex
	tools     map[string]toolEntry
	toolOrder []string
}

// NewServer constructs an MCP Server reporting binary version and delegating
// domain operations to backend.
func NewServer(version string, backend Backend) *Server {
	if strings.TrimSpace(version) == "" {
		version = "dev"
	}
	s := &Server{
		version: version,
		backend: backend,
		tools:   make(map[string]toolEntry),
	}
	s.registerReadTools()
	s.registerWriteTools()
	return s
}

// RegisterTool adds or replaces a tool definition and its handler.
// isWrite controls whether FR-24 audit logging is emitted on every call.
func (s *Server) RegisterTool(def ToolDefinition, isWrite bool, handler ToolHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tools[def.Name]; !exists {
		s.toolOrder = append(s.toolOrder, def.Name)
	}
	s.tools[def.Name] = toolEntry{
		def:     def,
		handler: handler,
		isWrite: isWrite,
	}
}

// Tools returns all registered tool definitions in deterministic order.
func (s *Server) Tools() []ToolDefinition {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ToolDefinition, 0, len(s.toolOrder))
	for _, name := range s.toolOrder {
		out = append(out, s.tools[name].def)
	}
	return out
}

// HandleMessage processes a single JSON-RPC 2.0 message payload and returns
// the response plus a boolean indicating whether a response must be sent
// (false for JSON-RPC notifications such as notifications/initialized).
func (s *Server) HandleMessage(ctx context.Context, caller CallerContext, raw []byte) (*Response, bool) {
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return NewErrorResponse(nil, ErrCodeParse, "parse error: "+err.Error()), true
	}
	if req.JSONRPC != JSONRPCVersion {
		return NewErrorResponse(req.ID, ErrCodeInvalidRequest, "invalid jsonrpc version: expected \"2.0\""), true
	}
	if strings.TrimSpace(req.Method) == "" {
		return NewErrorResponse(req.ID, ErrCodeInvalidRequest, "missing method"), true
	}

	// Handle notifications (no response required).
	if req.IsNotification() {
		switch req.Method {
		case "notifications/initialized", "notifications/cancelled":
			return nil, false
		default:
			return nil, false
		}
	}

	switch req.Method {
	case "initialize":
		var params InitializeParams
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return NewErrorResponse(req.ID, ErrCodeInvalidParams, "invalid initialize params: "+err.Error()), true
			}
		}
		res := InitializeResult{
			ProtocolVersion: negotiateProtocolVersion(params.ProtocolVersion),
			Capabilities: ServerCapabilities{
				Tools:     &ToolsCapability{},
				Resources: &ResourcesCapability{},
			},
			ServerInfo: ServerInfo{
				Name:    ServerName,
				Version: s.version,
			},
			Instructions: ServerInstructions(),
		}
		return NewResponse(req.ID, res), true

	case "ping":
		return NewResponse(req.ID, map[string]any{}), true

	case "tools/list":
		return NewResponse(req.ID, map[string]any{"tools": s.Tools()}), true

	case "tools/call":
		return s.handleToolCall(ctx, caller, req), true

	case "resources/templates/list":
		return NewResponse(req.ID, s.handleResourcesTemplatesList()), true

	case "resources/list":
		res, rpcErr := s.handleResourcesList(ctx, caller)
		if rpcErr != nil {
			return NewErrorResponse(req.ID, rpcErr.Code, rpcErr.Message), true
		}
		return NewResponse(req.ID, res), true

	case "resources/read":
		res, rpcErr := s.handleResourcesRead(ctx, caller, req.Params)
		if rpcErr != nil {
			return NewErrorResponse(req.ID, rpcErr.Code, rpcErr.Message), true
		}
		return NewResponse(req.ID, res), true

	default:
		return NewErrorResponse(req.ID, ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method)), true
	}
}

func (s *Server) handleToolCall(ctx context.Context, caller CallerContext, req Request) *Response {
	var params ToolCallParams
	if len(req.Params) == 0 {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "tools/call requires params")
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "invalid tools/call params: "+err.Error())
	}
	if strings.TrimSpace(params.Name) == "" {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, "tool name is required")
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}

	s.mu.RLock()
	entry, ok := s.tools[params.Name]
	s.mu.RUnlock()
	if !ok {
		return NewErrorResponse(req.ID, ErrCodeInvalidParams, fmt.Sprintf("unknown tool: %s", params.Name))
	}

	auditProject := resolveAuditProject(caller, params.Arguments)

	// FR-23 policy enforcement before calling the handler.
	if err := AuthorizeTool(caller, params.Name, params.Arguments); err != nil {
		if entry.isWrite {
			LogAudit(ctx, s.backend, auditProject, caller, params.Name, params.Arguments, "rejected", err.Error())
		}
		return NewResponse(req.ID, ErrorToolResult(err.Error()))
	}

	res, err := entry.handler(ctx, caller, params.Arguments)
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			if entry.isWrite {
				LogAudit(ctx, s.backend, auditProject, caller, params.Name, params.Arguments, "rejected", rpcErr.Message)
			}
			return NewErrorResponse(req.ID, rpcErr.Code, rpcErr.Message)
		}
		outcome := classifyErrorOutcome(err)
		if entry.isWrite {
			LogAudit(ctx, s.backend, auditProject, caller, params.Name, params.Arguments, outcome, err.Error())
		}
		return NewResponse(req.ID, ErrorToolResult(err.Error()))
	}

	if entry.isWrite {
		LogAudit(ctx, s.backend, auditProject, caller, params.Name, params.Arguments, "success", "")
	}

	if tcRes, ok := res.(ToolCallResult); ok {
		return NewResponse(req.ID, tcRes)
	}
	if tcRes, ok := res.(*ToolCallResult); ok && tcRes != nil {
		return NewResponse(req.ID, *tcRes)
	}
	tcRes, err := JSONResult(res)
	if err != nil {
		return NewErrorResponse(req.ID, ErrCodeInternal, err.Error())
	}
	return NewResponse(req.ID, tcRes)
}

func resolveAuditProject(caller CallerContext, args map[string]any) string {
	if args != nil {
		if p, ok := args["project"].(string); ok && strings.TrimSpace(p) != "" {
			return strings.TrimSpace(p)
		}
	}
	return strings.TrimSpace(caller.BoundProject)
}

func classifyErrorOutcome(err error) string {
	if errors.Is(err, ErrForbidden) ||
		errors.Is(err, ErrValidation) ||
		errors.Is(err, ErrPathSecurity) ||
		errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrConflict) {
		return "rejected"
	}
	return "error"
}
