// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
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

type capturedLog struct {
	Time    time.Time
	Level   slog.Level
	Message string
}

// logCaptureHandler is a concurrency-safe slog.Handler that records every log
// entry emitted during a test so assertions can inspect level, message, and
// timestamp without racing against background goroutines.
type logCaptureHandler struct {
	mu      sync.Mutex
	records []capturedLog
}

func (h *logCaptureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *logCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, capturedLog{
		Time:    r.Time,
		Level:   r.Level,
		Message: r.Message,
	})
	h.mu.Unlock()
	return nil
}

func (h *logCaptureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *logCaptureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *logCaptureHandler) warnings() []capturedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []capturedLog
	for _, r := range h.records {
		if r.Level >= slog.LevelWarn {
			out = append(out, r)
		}
	}
	return out
}

// TestReapAfterDrain_LongRunningProcessNoSpuriousWarning verifies that a
// healthy process running longer than readerDrainGrace produces NO WARN logs
// across every CLI driver using reapAfterDrain, and still delivers its final
// output without truncation.
func TestReapAfterDrain_LongRunningProcessNoSpuriousWarning(t *testing.T) {
	oldGrace := readerDrainGrace
	readerDrainGrace = 80 * time.Millisecond
	t.Cleanup(func() { readerDrainGrace = oldGrace })

	t.Run("startCommandProcess", func(t *testing.T) {
		capture := &logCaptureHandler{}
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(capture))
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
		if warns := capture.warnings(); len(warns) > 0 {
			t.Errorf("expected no WARN logs for healthy long-running process, got %+v", warns)
		}
	})

	t.Run("gemini-cli", func(t *testing.T) {
		capture := &logCaptureHandler{}
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(capture))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		tmpDir := t.TempDir()
		shimPath := filepath.Join(tmpDir, "fake-agy")
		shim := "#!/bin/sh\nsleep 0.25\nprintf '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\"}}\\n'\n"
		if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
			t.Fatalf("writing shim: %v", err)
		}

		drv := &GeminiCliDriver{BinaryPath: shimPath}
		proc, err := drv.Start(context.Background(), Run{
			RunID:       "long-running-gemini-cli",
			ProjectRoot: tmpDir,
			PromptText:  "test",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		var sawResult bool
		for ev := range proc.Progress() {
			if typ, _ := ev.Event["event"].(string); typ == "result" {
				sawResult = true
			}
		}
		if err := proc.Wait(); err != nil {
			t.Fatalf("proc.Wait() = %v, want nil", err)
		}
		if !sawResult {
			t.Error("expected terminal result event from gemini-cli shim, got none")
		}
		if warns := capture.warnings(); len(warns) > 0 {
			t.Errorf("expected no WARN logs for healthy long-running gemini-cli run, got %+v", warns)
		}
	})

	t.Run("codex-cli", func(t *testing.T) {
		capture := &logCaptureHandler{}
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(capture))
		t.Cleanup(func() { slog.SetDefault(oldLogger) })

		tmpDir := t.TempDir()
		shimPath := filepath.Join(tmpDir, "fake-codex")
		shim := "#!/bin/sh\nsleep 0.25\nprintf '{\"type\":\"turn.completed\"}\\n'\n"
		if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
			t.Fatalf("writing shim: %v", err)
		}

		drv := &CodexCLIDriver{BinaryPath: shimPath}
		proc, err := drv.Start(context.Background(), Run{
			RunID:       "long-running-codex-cli",
			ProjectRoot: tmpDir,
			PromptText:  "test",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		var sawCompleted bool
		for ev := range proc.Progress() {
			if typ, _ := ev.Event["type"].(string); typ == "turn.completed" {
				sawCompleted = true
			}
		}
		if err := proc.Wait(); err != nil {
			t.Fatalf("proc.Wait() = %v, want nil", err)
		}
		if !sawCompleted {
			t.Error("expected turn.completed event from codex-cli shim, got none")
		}
		if warns := capture.warnings(); len(warns) > 0 {
			t.Errorf("expected no WARN logs for healthy long-running codex-cli run, got %+v", warns)
		}
	})
}

// TestReapAfterDrain_WarnsOnlyAfterExitWhenPipesHeldOpen verifies the abnormal
// path: when a child runs longer than readerDrainGrace and exits while a
// descendant still holds stdout/stderr open, the drain-grace WARN fires only
// AFTER the child exits + readerDrainGrace, force-closes the pipes to unblock
// Progress()/Wait(), and does not assert an unestablished cause in its message.
func TestReapAfterDrain_WarnsOnlyAfterExitWhenPipesHeldOpen(t *testing.T) {
	oldGrace := readerDrainGrace
	readerDrainGrace = 80 * time.Millisecond
	t.Cleanup(func() { readerDrainGrace = oldGrace })

	capture := &logCaptureHandler{}
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	const parentRunDuration = 200 * time.Millisecond
	launchTime := time.Now()
	cmd := exec.CommandContext(context.Background(), "sh", "-c",
		`sleep 10 & echo $!; sleep 0.2`)
	proc, err := startCommandProcess(context.Background(), cmd, Run{RunID: "held-pipe-test"}, nil, "sh")
	if err != nil {
		t.Fatalf("startCommandProcess: %v", err)
	}

	var childPID int
	for ev := range proc.Progress() {
		if pid, err := strconv.Atoi(strings.TrimSpace(ev.Raw)); err == nil && pid > 0 {
			childPID = pid
			t.Cleanup(func() {
				if p, err := os.FindProcess(childPID); err == nil {
					_ = p.Kill()
				}
			})
		}
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("proc.Wait() = %v, want nil", err)
	}
	if childPID == 0 {
		t.Fatal("failed to capture background descendant PID from stdout")
	}

	warns := capture.warnings()
	if len(warns) != 1 {
		t.Fatalf("expected exactly 1 WARN log after pipes failed to drain post-exit, got %d: %+v", len(warns), warns)
	}
	w := warns[0]
	if !strings.Contains(w.Message, "did not drain within grace after process exit") {
		t.Errorf("unexpected WARN message %q; want mention of post-exit drain grace", w.Message)
	}
	if strings.Contains(strings.ToLower(w.Message), "grandchild") {
		t.Errorf("WARN message %q should not assert an unestablished cause", w.Message)
	}
	// The warning must fire only after the parent actually exited plus the grace
	// window, proving the grace timer started at exit rather than at launch.
	minExpected := parentRunDuration + readerDrainGrace/2
	if elapsed := w.Time.Sub(launchTime); elapsed < minExpected {
		t.Errorf("WARN fired too early (%v after launch, want >= %v) — grace timer must start at process exit",
			elapsed, minExpected)
	}
}

// TestManager_ValidateActiveRunSecretAndReportProgress verifies BE-1:
// - Every active run gets a per-run secret + KAOS_CONTROL_* env vars
// - ValidateActiveRunSecret succeeds only while active with the exact secret
// - ReportProgress persists milestones on agent_runs and broadcasts agent.milestone_update
// - Secret is cleaned up once the run finishes and never appears in run logs
func TestManager_ValidateActiveRunSecretAndReportProgress(t *testing.T) {
	gateFile := filepath.Join(t.TempDir(), "release.gate")
	envDump := filepath.Join(t.TempDir(), "env.txt")

	agents := []config.AgentConfig{
		{
			Name:            "be-dev",
			Roles:           []string{"backend-developer"},
			Driver:          "shell-stub",
			ShellCommand:    `env > ` + envDump + `; while [ ! -f ` + gateFile + ` ]; do sleep 0.02; done; printf '{"type":"result","subtype":"success","is_error":false}\n'`,
			PromptTemplates: map[string]string{"backend-developer": "implement {target_path}"},
			MCPAllowedTools: []string{"create_idea"},
		},
	}

	mgr, cleanup := newMinimalManager(t, agents, 4)
	defer cleanup()
	mgr.SetProjectName("demo-proj")
	mgr.ConfigureHookDriver("127.0.0.1:9600", "")
	mgr.logsDir = t.TempDir()

	// Create a backend plan artifact in mgr.root so ReportProgress computes total/remaining.
	planRel := "lifecycle/backend-plans/demo-3-be.md"
	planAbs := filepath.Join(mgr.root, planRel)
	if err := os.MkdirAll(filepath.Dir(planAbs), 0o755); err != nil {
		t.Fatalf("mkdir plan dir: %v", err)
	}
	planBody := "---\ntitle: Demo Plan\ntype: plan-backend\nstatus: in-development\nlineage: demo\n---\n\n## BE-1. First milestone\n\n## BE-2. Second milestone\n\n### BE-3. Third milestone\n"
	if err := os.WriteFile(planAbs, []byte(planBody), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}

	// Subscribe to Hub events to verify agent.milestone_update broadcast.
	wsCh := make(chan []byte, 32)
	mgr.hub.Register(wsCh)
	defer mgr.hub.Unregister(wsCh)

	runID, err := mgr.StartRun(context.Background(), "be-dev", planRel, "backend-developer", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// Wait briefly for the subprocess to dump its environment.
	deadline := time.Now().Add(3 * time.Second)
	var envContent string
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(envDump); err == nil && len(b) > 0 {
			envContent = string(b)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if envContent == "" {
		t.Fatal("subprocess did not dump environment in time")
	}

	envMap := map[string]string{}
	for _, line := range strings.Split(envContent, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["KAOS_CONTROL_RUN_ID"] != runID {
		t.Errorf("KAOS_CONTROL_RUN_ID = %q, want %q", envMap["KAOS_CONTROL_RUN_ID"], runID)
	}
	if envMap["KAOS_CONTROL_PROJECT"] != "demo-proj" {
		t.Errorf("KAOS_CONTROL_PROJECT = %q, want demo-proj", envMap["KAOS_CONTROL_PROJECT"])
	}
	if envMap["KAOS_CONTROL_SERVER"] != "http://127.0.0.1:9600" {
		t.Errorf("KAOS_CONTROL_SERVER = %q, want http://127.0.0.1:9600", envMap["KAOS_CONTROL_SERVER"])
	}
	secret := envMap["KAOS_CONTROL_RUN_SECRET"]
	if len(secret) != 64 {
		t.Fatalf("KAOS_CONTROL_RUN_SECRET len = %d, want 64 hex chars", len(secret))
	}

	// ValidateActiveRunSecret: wrong secret fails, right secret succeeds.
	if _, _, ok := mgr.ValidateActiveRunSecret(runID, "wrong-secret"); ok {
		t.Error("ValidateActiveRunSecret accepted wrong secret")
	}
	row, agCfg, ok := mgr.ValidateActiveRunSecret(runID, secret)
	if !ok || row == nil || agCfg == nil {
		t.Fatalf("ValidateActiveRunSecret failed for valid active run: row=%v agCfg=%v ok=%v", row, agCfg, ok)
	}
	if row.RunID != runID || agCfg.Name != "be-dev" {
		t.Errorf("unexpected run/agent returned: %+v / %+v", row, agCfg)
	}

	// ReportProgress persists milestone and broadcasts agent.milestone_update.
	upd, err := mgr.ReportProgress(runID, "BE-1", "BE-2", "implemented schema")
	if err != nil {
		t.Fatalf("ReportProgress: %v", err)
	}
	if upd.MilestonesTotal != 3 {
		t.Errorf("MilestonesTotal = %d, want 3", upd.MilestonesTotal)
	}
	if !slices.Equal(upd.MilestonesCompleted, []string{"BE-1"}) {
		t.Errorf("MilestonesCompleted = %v, want [BE-1]", upd.MilestonesCompleted)
	}
	if !slices.Equal(upd.MilestonesRemaining, []string{"BE-2", "BE-3"}) {
		t.Errorf("MilestonesRemaining = %v, want [BE-2 BE-3]", upd.MilestonesRemaining)
	}

	// Verify WebSocket broadcast received.
	sawMilestoneEvent := false
	wsDeadline := time.After(2 * time.Second)
	for !sawMilestoneEvent {
		select {
		case raw := <-wsCh:
			var evt hub.Event
			if err := json.Unmarshal(raw, &evt); err == nil && evt.Type == "agent.milestone_update" {
				sawMilestoneEvent = true
			}
		case <-wsDeadline:
			t.Fatal("timed out waiting for agent.milestone_update WebSocket broadcast")
		}
	}

	// Release subprocess and wait for supervisor cleanup.
	if err := os.WriteFile(gateFile, []byte("go"), 0o644); err != nil {
		t.Fatalf("write gate file: %v", err)
	}
	finishDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(finishDeadline) {
		r, err := mgr.GetRun(runID)
		if err == nil && r != nil && r.Status != "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// After finish: ValidateActiveRunSecret must return false.
	if _, _, ok := mgr.ValidateActiveRunSecret(runID, secret); ok {
		t.Error("ValidateActiveRunSecret returned true after run finished")
	}
	if _, err := mgr.ReportProgress(runID, "BE-2", "BE-3", "after finish"); err == nil {
		t.Error("ReportProgress succeeded for finished run, expected error")
	}

	// Secret must never appear in the per-run log file.
	if logData, err := os.ReadFile(mgr.LogPath(runID)); err == nil {
		if strings.Contains(string(logData), secret) {
			t.Error("KAOS_CONTROL_RUN_SECRET leaked into run log file")
		}
	}
}
