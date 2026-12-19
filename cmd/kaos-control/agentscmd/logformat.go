// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"encoding/json"
	"fmt"
	"strings"
)

// formatLogText converts a multi-line driver log into human-readable output,
// stripping NDJSON wrapper envelopes and run-log timestamp/header metadata.
func formatLogText(raw string) string {
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if formatted := formatLogLine(line); formatted != "" {
			out = append(out, formatted)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// formatLogLine parses one log line across Claude stream-json, Gemini CLI
// (agy) stream-json, Codex / OpenAI-compatible logs, and plain text. Returns
// "" when the line is noisy envelope/metadata that should be suppressed.
func formatLogLine(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return ""
	}

	// Suppress runLogWriter metadata comments while keeping Codex/OpenAI
	// turn and tool execution lines.
	if strings.HasPrefix(trimmed, "#") {
		if isBoilerplateHeaderComment(trimmed) {
			return ""
		}
		return trimmed
	}

	// Non-JSON plain text passes through directly.
	if !strings.HasPrefix(trimmed, "{") {
		return trimmed
	}

	var ev map[string]any
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil {
		return trimmed
	}

	// 1. Claude Code stream-json (discriminator: "type").
	if evType, ok := ev["type"].(string); ok {
		return formatClaudeEvent(evType, ev)
	}

	// 2. Gemini CLI (agy) stream-json (discriminator: "event").
	if evName, ok := ev["event"].(string); ok {
		return formatAgyEvent(evName, ev)
	}

	// 3. OpenAI-compatible / Codex JSON chunk (choices array).
	if choices, ok := ev["choices"].([]any); ok {
		return formatOpenAIChoices(choices)
	}

	// Unknown JSON envelope: suppress raw NDJSON noise.
	return ""
}

func isBoilerplateHeaderComment(s string) bool {
	prefixes := []string{
		"# ts=",
		"# kaos-control agent run ",
		"# agent=",
		"# args=",
		"# started=",
		"# finished=",
		"# result_received=",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func formatClaudeEvent(evType string, ev map[string]any) string {
	switch evType {
	case "system", "rate_limit_event", "stream_event":
		return ""

	case "assistant":
		msg, _ := ev["message"].(map[string]any)
		if msg == nil {
			return ""
		}
		content, _ := msg["content"].([]any)
		var parts []string
		for _, item := range content {
			block, _ := item.(map[string]any)
			if block == nil {
				continue
			}
			btype, _ := block["type"].(string)
			switch btype {
			case "text":
				if txt, _ := block["text"].(string); strings.TrimSpace(txt) != "" {
					parts = append(parts, strings.TrimRight(txt, "\n"))
				}
			case "tool_use":
				name, _ := block["name"].(string)
				input, _ := block["input"].(map[string]any)
				parts = append(parts, formatToolUse(name, input))
			}
		}
		return strings.Join(parts, "\n")

	case "user":
		msg, _ := ev["message"].(map[string]any)
		if msg == nil {
			return ""
		}
		content, _ := msg["content"].([]any)
		var parts []string
		for _, item := range content {
			block, _ := item.(map[string]any)
			if block == nil {
				continue
			}
			if btype, _ := block["type"].(string); btype != "tool_result" {
				continue
			}
			isErr, _ := block["is_error"].(bool)
			if !isErr {
				continue
			}
			snippet := extractToolResultText(block["content"])
			if snippet != "" {
				parts = append(parts, "[tool error] "+truncateText(snippet, 200))
			}
		}
		return strings.Join(parts, "\n")

	case "result":
		txt, _ := ev["result"].(string)
		txt = strings.TrimSpace(txt)
		if txt == "" {
			return ""
		}
		if isErr, _ := ev["is_error"].(bool); isErr {
			return "[error] " + txt
		}
		return txt

	case "error":
		if errObj, ok := ev["error"].(map[string]any); ok {
			if msg, _ := errObj["message"].(string); msg != "" {
				return "[error] " + msg
			}
		}
		if msg, _ := ev["message"].(string); msg != "" {
			return "[error] " + msg
		}
		return ""

	case "precheck_failure":
		reason, _ := ev["reason"].(string)
		if reason != "" {
			return "[precheck failure] " + reason
		}
		return "[precheck failure]"

	default:
		return ""
	}
}

func formatAgyEvent(evName string, ev map[string]any) string {
	switch evName {
	case "init", "heartbeat", "ping", "start":
		return ""

	case "step_update":
		su, _ := ev["step_update"].(map[string]any)
		if su == nil {
			su = ev
		}
		var parts []string
		if delta, _ := su["text_delta"].(string); strings.TrimSpace(delta) != "" {
			parts = append(parts, strings.TrimRight(delta, "\n"))
		}
		if tc, ok := su["tool_call"].(map[string]any); ok {
			name, _ := tc["name"].(string)
			args, _ := tc["args"].(map[string]any)
			if args == nil {
				args, _ = tc["input"].(map[string]any)
			}
			if name != "" {
				parts = append(parts, formatToolUse(name, args))
			}
		} else if name, _ := su["tool_name"].(string); name != "" {
			args, _ := su["tool_args"].(map[string]any)
			parts = append(parts, formatToolUse(name, args))
		}
		if len(parts) == 0 {
			if txt, _ := su["text"].(string); strings.TrimSpace(txt) != "" {
				parts = append(parts, strings.TrimRight(txt, "\n"))
			}
		}
		return strings.Join(parts, "\n")

	case "tool_call", "tool_use":
		name, _ := ev["name"].(string)
		args, _ := ev["args"].(map[string]any)
		if args == nil {
			args, _ = ev["input"].(map[string]any)
		}
		if name != "" {
			return formatToolUse(name, args)
		}
		return ""

	case "result":
		res, _ := ev["result"].(map[string]any)
		if res == nil {
			return ""
		}
		status, _ := res["status"].(string)
		resp, _ := res["response"].(string)
		resp = strings.TrimSpace(resp)
		if status != "" && status != "SUCCESS" {
			if resp != "" {
				return fmt.Sprintf("[error] %s: %s", status, resp)
			}
			return "[error] " + status
		}
		return resp

	default:
		return ""
	}
}

func formatOpenAIChoices(choices []any) string {
	var parts []string
	for _, item := range choices {
		c, _ := item.(map[string]any)
		if c == nil {
			continue
		}
		for _, key := range []string{"delta", "message"} {
			obj, _ := c[key].(map[string]any)
			if obj == nil {
				continue
			}
			if content, _ := obj["content"].(string); strings.TrimSpace(content) != "" {
				parts = append(parts, strings.TrimRight(content, "\n"))
			}
			if tcs, _ := obj["tool_calls"].([]any); len(tcs) > 0 {
				for _, tcItem := range tcs {
					tc, _ := tcItem.(map[string]any)
					fn, _ := tc["function"].(map[string]any)
					if fn == nil {
						continue
					}
					name, _ := fn["name"].(string)
					if name == "" {
						continue
					}
					rawArgs, _ := fn["arguments"].(string)
					var argMap map[string]any
					if rawArgs != "" && json.Unmarshal([]byte(rawArgs), &argMap) == nil {
						parts = append(parts, formatToolUse(name, argMap))
					} else if rawArgs != "" {
						parts = append(parts, fmt.Sprintf("[tool: %s] %s", name, truncateText(rawArgs, 120)))
					} else {
						parts = append(parts, fmt.Sprintf("[tool: %s]", name))
					}
				}
			}
		}
	}
	return strings.Join(parts, "\n")
}

func formatToolUse(name string, input map[string]any) string {
	if name == "" {
		name = "unknown"
	}
	keyArg := extractKeyToolArg(input)
	if keyArg != "" {
		return fmt.Sprintf("[tool: %s] %s", name, truncateText(keyArg, 120))
	}
	return fmt.Sprintf("[tool: %s]", name)
}

func extractKeyToolArg(input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	for _, k := range []string{"command", "file_path", "path", "pattern", "query", "url", "description"} {
		if v, ok := input[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractToolResultText(content any) string {
	switch v := content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, item := range v {
			m, _ := item.(map[string]any)
			if txt, _ := m["text"].(string); strings.TrimSpace(txt) != "" {
				parts = append(parts, strings.TrimSpace(txt))
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

func truncateText(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
