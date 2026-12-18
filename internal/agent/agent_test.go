// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestBuildArgs_DualFlagOrder verifies that --permission-mode bypassPermissions
// appears before --dangerously-skip-permissions in the argument list.
func TestBuildArgs_DualFlagOrder(t *testing.T) {
	d := &ClaudeCodeDriver{}
	args := d.buildArgs(Run{PromptText: "hello"})

	pmIdx := slices.Index(args, "--permission-mode")
	if pmIdx < 0 {
		t.Fatal("--permission-mode not found in args")
	}
	if pmIdx+1 >= len(args) || args[pmIdx+1] != "bypassPermissions" {
		t.Fatalf("expected --permission-mode bypassPermissions, got args[%d+1]=%q", pmIdx, args[pmIdx+1])
	}

	dspIdx := slices.Index(args, "--dangerously-skip-permissions")
	if dspIdx < 0 {
		t.Fatal("--dangerously-skip-permissions not found in args")
	}

	if pmIdx >= dspIdx {
		t.Errorf("--permission-mode (%d) must appear before --dangerously-skip-permissions (%d)", pmIdx, dspIdx)
	}
}

// TestBuildArgs_DeniesScheduleWakeup verifies that ClaudeCodeDriver denies the
// ScheduleWakeup tool on every invocation, so a one-shot run can't silently
// drop deferred work on a wakeup nothing will ever honour.
func TestBuildArgs_DeniesScheduleWakeup(t *testing.T) {
	d := &ClaudeCodeDriver{}
	args := d.buildArgs(Run{PromptText: "hello"})

	dtIdx := slices.Index(args, "--disallowedTools")
	if dtIdx < 0 {
		t.Fatal("--disallowedTools not found in args")
	}
	if dtIdx+1 >= len(args) || args[dtIdx+1] != "ScheduleWakeup" {
		t.Fatalf("expected --disallowedTools ScheduleWakeup, got args[%d+1]=%q", dtIdx, args[dtIdx+1])
	}
}

// TestClaudeHooksDriver_BuildArgs_DeniesScheduleWakeup verifies that the
// claude-mediated driver also denies ScheduleWakeup, so mediated one-shot
// runs can't silently drop deferred work either.
func TestClaudeHooksDriver_BuildArgs_DeniesScheduleWakeup(t *testing.T) {
	d := &ClaudeHooksDriver{}
	args := d.buildArgs(Run{PromptText: "hello"}, "/tmp/settings.json")

	dtIdx := slices.Index(args, "--disallowedTools")
	if dtIdx < 0 {
		t.Fatal("--disallowedTools not found in args")
	}
	if dtIdx+1 >= len(args) || args[dtIdx+1] != "ScheduleWakeup" {
		t.Fatalf("expected --disallowedTools ScheduleWakeup, got args[%d+1]=%q", dtIdx, args[dtIdx+1])
	}
}

// TestExtractRateLimitText covers all stream-json rate-limit / overload formats.
func TestExtractRateLimitText(t *testing.T) {
	type tc struct {
		name     string
		rawJSON  string
		wantOK   bool
		wantTxt  string
		wantKind RateLimitKind
	}

	// Helper: wrap event JSON in an agent.progress payload map.
	wrap := func(evJSON string) map[string]any {
		var ev map[string]any
		_ = json.Unmarshal([]byte(evJSON), &ev)
		return map[string]any{"event": ev}
	}

	cases := []tc{
		{
			name:    "format1 top-level error string",
			rawJSON: `{"error":"rate_limit","message":{"content":[{"type":"text","text":"rate limit hit; resets 8pm (Australia/Brisbane)"}]}}`,
			wantOK:  true,
			wantTxt: "rate limit hit; resets 8pm (Australia/Brisbane)",
		},
		{
			name:    "format2 nested error object",
			rawJSON: `{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests; retry after 120 seconds"}}`,
			wantOK:  true,
			// No message.content — falls back to error.message string.
			wantTxt: "Too many requests; retry after 120 seconds",
		},
		{
			name:    "format2 nested with message.content",
			rawJSON: `{"type":"error","error":{"type":"rate_limit_error"},"message":{"content":[{"type":"text","text":"resets 8:00pm (Australia/Brisbane)"}]}}`,
			wantOK:  true,
			wantTxt: "resets 8:00pm (Australia/Brisbane)",
		},
		{
			name:    "non-rate-limit error",
			rawJSON: `{"error":"invalid_request","message":"bad input"}`,
			wantOK:  false,
		},
		{
			name:    "normal result event",
			rawJSON: `{"type":"result","subtype":"success","result":"done"}`,
			wantOK:  false,
		},
		{
			name:    "format3 result is_error out-of-usage with timezone",
			rawJSON: `{"type":"result","subtype":"success","is_error":true,"result":"You're out of extra usage · resets 11:10pm (Australia/Brisbane)"}`,
			wantOK:  true,
			wantTxt: "You're out of extra usage · resets 11:10pm (Australia/Brisbane)",
		},
		{
			name:    "format3 result is_error rate-limit phrasing",
			rawJSON: `{"type":"result","is_error":true,"result":"Rate limit exceeded — try again in 5 minutes"}`,
			wantOK:  true,
			wantTxt: "Rate limit exceeded — try again in 5 minutes",
		},
		{
			name:    "format3 result is_error but non-quota message — not classified as rate limit",
			rawJSON: `{"type":"result","is_error":true,"result":"Internal server error"}`,
			wantOK:  false,
		},
		{
			// Anthropic 529 "Overloaded" — transient server overload, retry-able.
			// Real-world payload reported 2026-06-02: subtype:"success" but
			// is_error:true, with the structured Anthropic error embedded in
			// the result text. Treat the same as a rate-limit: pause + retry.
			name:     "format3 result is_error Anthropic 529 overloaded_error",
			rawJSON:  `{"type":"result","subtype":"success","is_error":true,"result":"API Error: 529 {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"},\"request_id\":\"req_011Cbe94zrVN4DmnKKNBhV6b\"}"}`,
			wantOK:   true,
			wantTxt:  `API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"},"request_id":"req_011Cbe94zrVN4DmnKKNBhV6b"}`,
			wantKind: RateLimitKindOverloaded,
		},
		{
			name:     "format3 result is_error HTTP 429 too many requests",
			rawJSON:  `{"type":"result","is_error":true,"result":"API Error: 429 Too Many Requests"}`,
			wantOK:   true,
			wantTxt:  "API Error: 429 Too Many Requests",
			wantKind: RateLimitKindRateLimit,
		},
		{
			// Don't false-positive on incidental digits in unrelated messages.
			name:    "format3 result is_error 500 server error — NOT classified as rate limit",
			rawJSON: `{"type":"result","is_error":true,"result":"API Error: 500 Internal Server Error"}`,
			wantOK:  false,
		},
		{
			name:    "empty event",
			rawJSON: `{}`,
			wantOK:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := wrap(tc.rawJSON)
			text, kind, ok := extractRateLimitText(payload)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v, want %v", ok, tc.wantOK)
			}
			if tc.wantOK {
				if text != tc.wantTxt {
					t.Errorf("text=%q, want %q", text, tc.wantTxt)
				}
				if tc.wantKind != "" && kind != tc.wantKind {
					t.Errorf("kind=%q, want %q", kind, tc.wantKind)
				}
			}
		})
	}
}

// TestDriverEmitsResultEvent locks the driver allow-list for truncated-stream
// detection. claude-code-cli and claude-mediated guarantee a terminal result
// event per the stream-json contract, and gemini-cli guarantees one per agy's
// stream-json contract (gemini-cli-stream-json FR-4), so a missing result on
// a clean exit can be classified as a truncated stream. Other drivers
// (codex-cli, shell-stub) don't carry the same contract and must not be
// flagged.
func TestDriverEmitsResultEvent(t *testing.T) {
	cases := []struct {
		driver string
		want   bool
	}{
		{"claude-code-cli", true},
		{"claude-mediated", true},
		{"claude-env", true},
		{"gemini-cli", true},
		{"codex-cli", false},
		{"gemini", false},
		{"shell-stub", false},
		{"", false},
		{"unknown", false},
	}
	for _, tc := range cases {
		t.Run(tc.driver, func(t *testing.T) {
			if got := driverEmitsResultEvent(tc.driver); got != tc.want {
				t.Errorf("driverEmitsResultEvent(%q) = %v, want %v", tc.driver, got, tc.want)
			}
		})
	}
}

// TestIsResultEvent verifies the supervise-side observer that decides whether
// an inbound agent.progress payload carries the terminal result event.
func TestIsResultEvent(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		want    bool
	}{
		{
			name: "result event",
			payload: map[string]any{"event": map[string]any{
				"type":     "result",
				"subtype":  "success",
				"is_error": false,
			}},
			want: true,
		},
		{
			name: "result event with is_error true (the 529 case) is still a result",
			payload: map[string]any{"event": map[string]any{
				"type":     "result",
				"is_error": true,
				"result":   "API Error: 529 Overloaded",
			}},
			want: true,
		},
		{
			name:    "assistant tool_use is NOT a result",
			payload: map[string]any{"event": map[string]any{"type": "assistant"}},
			want:    false,
		},
		{
			name:    "system init is NOT a result",
			payload: map[string]any{"event": map[string]any{"type": "system", "subtype": "init"}},
			want:    false,
		},
		{
			name:    "missing event",
			payload: map[string]any{"raw": "some line"},
			want:    false,
		},
		{
			name:    "empty payload",
			payload: map[string]any{},
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isResultEvent(tc.payload); got != tc.want {
				t.Errorf("isResultEvent(%v) = %v, want %v", tc.payload, got, tc.want)
			}
		})
	}
}

// TestBuildArgs_ModelFlag verifies that --model is appended when run.Model is set.
func TestBuildArgs_ModelFlag(t *testing.T) {
	d := &ClaudeCodeDriver{}

	argsWithout := d.buildArgs(Run{PromptText: "x"})
	for i, a := range argsWithout {
		if a == "--model" {
			t.Errorf("unexpected --model flag at index %d when Model is empty", i)
		}
	}

	argsWithModel := d.buildArgs(Run{PromptText: "x", Model: "claude-opus-4-6"})
	mIdx := slices.Index(argsWithModel, "--model")
	if mIdx < 0 {
		t.Fatal("--model not found when Model is set")
	}
	if mIdx+1 >= len(argsWithModel) || argsWithModel[mIdx+1] != "claude-opus-4-6" {
		t.Errorf("expected --model claude-opus-4-6, got %v", argsWithModel[mIdx:])
	}
}

// TestReapAfterDrain_LongRunningProcessNoSpuriousWarning verifies that a
// healthy process running longer than readerDrainGrace does NOT trigger the
// "stdout readers did not drain within grace" warning while it is still
// executing, and still delivers its final result line without truncation.
func TestReapAfterDrain_LongRunningProcessNoSpuriousWarning(t *testing.T) {
	oldGrace := readerDrainGrace
	readerDrainGrace = 80 * time.Millisecond
	t.Cleanup(func() { readerDrainGrace = oldGrace })

	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	cmd := exec.CommandContext(context.Background(), "sh", "-c",
		`sleep 0.25; printf '{"type":"result","subtype":"success","is_error":false}\n'`)
	proc, err := startCommandProcess(context.Background(), cmd, Run{RunID: "long-running-test"}, nil, "sh")
	if err != nil {
		t.Fatalf("startCommandProcess: %v", err)
	}

	var sawResult bool
	for ev := range proc.Progress() {
		if typ, _ := ev.Event["type"].(string); typ == "result" {
			sawResult = true
		}
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("proc.Wait() = %v, want nil", err)
	}
	if !sawResult {
		t.Error("expected terminal result event after process exited, got none")
	}
	if strings.Contains(logBuf.String(), "did not drain within grace") {
		t.Errorf("unexpected drain-grace warning for healthy long-running process:\n%s", logBuf.String())
	}
}
