// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

// RedactedPlaceholder replaces sensitive values in FR-24 audit records.
const RedactedPlaceholder = "[REDACTED]"

// AuditEntry is the structured FR-24 audit record emitted on every write tool
// (and report_progress) invocation.
type AuditEntry struct {
	Timestamp string         `json:"timestamp"`
	Transport string         `json:"transport"`
	Caller    string         `json:"caller"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
	Outcome   string         `json:"outcome"` // "success" | "rejected" | "error"
	Error     string         `json:"error,omitempty"`
}

var sensitiveKeyFragments = []string{
	"token",
	"secret",
	"password",
	"api_key",
	"apikey",
	"auth_token",
	"authorization",
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	for _, frag := range sensitiveKeyFragments {
		if strings.Contains(lower, frag) {
			return true
		}
	}
	return false
}

// RedactArgs returns a deep copy of args with every sensitive key recursively
// masked as "[REDACTED]" (FR-24, secrets-handling standard).
func RedactArgs(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if isSensitiveKey(k) {
			out[k] = RedactedPlaceholder
			continue
		}
		out[k] = redactValue(v)
	}
	return out
}

func redactValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return RedactArgs(val)
	case []any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = redactValue(elem)
		}
		return cp
	case []map[string]any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = RedactArgs(elem)
		}
		return cp
	default:
		return v
	}
}

// LogAudit records a secret-redacted FR-24 audit entry to both the structured
// server log (`slog.Info("mcp.audit", ...)`) and, when project and backend are
// available, the project's SQLite events table / feed stream.
func LogAudit(ctx context.Context, backend Backend, project string, caller CallerContext, toolName string, args map[string]any, outcome string, errMsg string) AuditEntry {
	entry := AuditEntry{
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Transport: caller.EffectiveTransport(),
		Caller:    caller.CallerLabel(),
		Tool:      toolName,
		Arguments: RedactArgs(args),
		Outcome:   outcome,
		Error:     errMsg,
	}

	slog.Info("mcp.audit",
		"timestamp", entry.Timestamp,
		"transport", entry.Transport,
		"caller", entry.Caller,
		"project", project,
		"tool", entry.Tool,
		"arguments", entry.Arguments,
		"outcome", entry.Outcome,
	)

	if backend != nil && project != "" {
		if err := backend.RecordAuditEvent(ctx, project, entry); err != nil {
			slog.Warn("mcp: failed to persist audit event", "project", project, "tool", toolName, "err", err)
		}
	}
	return entry
}
