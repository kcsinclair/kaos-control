// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"fmt"
	"strings"
)

// readOnlyTools is the set of 9 read tools always permitted for active in-run
// agents under FR-23.
var readOnlyTools = map[string]bool{
	"list_projects":  true,
	"list_artifacts": true,
	"get_artifact":   true,
	"get_lineage":    true,
	"list_questions": true,
	"release_status": true,
	"queue_status":   true,
	"list_runs":      true,
	"get_run":        true,
}

// AuthorizeTool enforces FR-23 caller policy at the MCP tool-call boundary.
//
// When caller.IsAgent is true (active orchestrated agent run):
//   - All 9 read tools, report_progress, and raise_defect are always allowed.
//   - set_status is allowed ONLY when target status is neither "approved" nor
//     "done", unless explicitly authorized via caller.MCPAllowedTools
//     ("set_status", "set_status:approved", "set_status:done", or "*").
//   - queue_work for another agent (or an unspecified/inferred agent) is
//     denied unless "queue_work" or "queue_work:<agent>" is in MCPAllowedTools.
//   - kill_run, start_run, answer_question, and create_idea are denied unless
//     explicitly listed in caller.MCPAllowedTools.
//
// When caller.IsAgent is false (human / external MCP client):
//   - report_progress is denied (requires an active in-run agent session).
//   - Per-tool project role validation is deferred to the authoritative
//     Backend implementation using p.Config().RolesFor(caller.Email) and
//     caller.IsAdmin.
func AuthorizeTool(caller CallerContext, toolName string, args map[string]any) error {
	if !caller.IsAgent {
		if toolName == "report_progress" {
			return fmt.Errorf("%w: report_progress may only be called by an active in-run agent session", ErrForbidden)
		}
		return nil
	}

	// Active in-run agent policy (FR-23).
	if readOnlyTools[toolName] || toolName == "report_progress" || toolName == "raise_defect" {
		return nil
	}

	switch toolName {
	case "set_status":
		target := ""
		if args != nil {
			if s, ok := args["status"].(string); ok {
				target = strings.ToLower(strings.TrimSpace(s))
			}
		}
		if target == "approved" || target == "done" {
			if hasAllowedTool(caller.MCPAllowedTools, "set_status", "set_status:"+target) {
				return nil
			}
			return fmt.Errorf("%w: in-run agent %q cannot set_status to %q without explicit mcp_allowed_tools authorization", ErrForbidden, caller.AgentName, target)
		}
		return nil

	case "queue_work":
		targetAgent := ""
		if args != nil {
			if a, ok := args["agent"].(string); ok {
				targetAgent = strings.TrimSpace(a)
			}
		}
		// Queueing for self is permitted only if explicitly targeting self;
		// queueing for another agent (or inferred agent) requires explicit override.
		if targetAgent != "" && caller.AgentName != "" && targetAgent == caller.AgentName {
			return nil
		}
		if hasAllowedTool(caller.MCPAllowedTools, "queue_work", "queue_work:"+targetAgent) {
			return nil
		}
		return fmt.Errorf("%w: in-run agent %q cannot queue_work for another agent without explicit mcp_allowed_tools authorization", ErrForbidden, caller.AgentName)

	case "kill_run", "start_run", "answer_question", "create_idea":
		if hasAllowedTool(caller.MCPAllowedTools, toolName) {
			return nil
		}
		return fmt.Errorf("%w: in-run agent %q is not permitted to invoke %s without explicit mcp_allowed_tools authorization", ErrForbidden, caller.AgentName, toolName)

	default:
		if hasAllowedTool(caller.MCPAllowedTools, toolName) {
			return nil
		}
		return fmt.Errorf("%w: in-run agent %q is not permitted to invoke %s", ErrForbidden, caller.AgentName, toolName)
	}
}

func hasAllowedTool(allowed []string, candidates ...string) bool {
	for _, entry := range allowed {
		e := strings.TrimSpace(entry)
		if e == "" {
			continue
		}
		if e == "*" {
			return true
		}
		for _, c := range candidates {
			if c != "" && e == c {
				return true
			}
		}
	}
	return false
}
