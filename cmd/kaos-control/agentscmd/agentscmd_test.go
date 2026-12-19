// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kaos-control/kaos-control/internal/cliclient"
)

func setupTestEnv(t *testing.T, serverURL string) {
	t.Helper()
	tmp := t.TempDir()
	xdg := filepath.Join(tmp, "xdg")
	cfgDir := filepath.Join(xdg, "kaos-control")
	projRegDir := filepath.Join(cfgDir, "projects")
	projDir := filepath.Join(tmp, "demo-repo")

	if err := os.MkdirAll(projRegDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "lifecycle"), 0o755); err != nil {
		t.Fatal(err)
	}
	appYAML := "server:\n  listen: 127.0.0.1:8080\nprojects_dir: " + projRegDir + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(appYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	regYAML := "name: demo\npath: " + projDir + "\n"
	if err := os.WriteFile(filepath.Join(projRegDir, "demo.yaml"), []byte(regYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	projYAML := "project: demo\nusers:\n  - email: po@test\n    roles: [product-owner]\n"
	if err := os.WriteFile(filepath.Join(projDir, "lifecycle", "config.yaml"), []byte(projYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("KAOS_CONTROL_SERVER", serverURL)
	t.Setenv("KAOS_CONTROL_TOKEN", "test-tok")
}

func captureOutput(t *testing.T, fn func() int) (int, string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wOut, wErr

	code := fn()

	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origOut, origErr

	var outBuf, errBuf bytes.Buffer
	_, _ = io.Copy(&outBuf, rOut)
	_, _ = io.Copy(&errBuf, rErr)
	rOut.Close()
	rErr.Close()
	return code, outBuf.String(), errBuf.String()
}

func TestAgentsHelpAndUnknownSubcommand(t *testing.T) {
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"--help"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "list") || !strings.Contains(stdout, "kill") {
		t.Fatalf("agents --help got (%d, %q)", code, stdout)
	}

	for _, sub := range []string{"list", "run", "runs", "show", "log", "kill"} {
		code, _, stderr := captureOutput(t, func() int {
			return Run([]string{sub, "--help"})
		})
		if code != cliclient.ExitOK || !strings.Contains(stderr, "Usage:") {
			t.Errorf("agents %s --help got (%d, %q)", sub, code, stderr)
		}
	}

	code, _, stderr := captureOutput(t, func() int {
		return Run([]string{"bogus"})
	})
	if code != cliclient.ExitUsage || !strings.Contains(stderr, "unknown agents subcommand") {
		t.Fatalf("unknown subcommand got (%d, %q)", code, stderr)
	}

	code, _, _ = captureOutput(t, func() int { return Run(nil) })
	if code != cliclient.ExitUsage {
		t.Fatalf("empty args got %d, want %d", code, cliclient.ExitUsage)
	}
}

func TestAgentsList_FailoverBadgeAndJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/p/demo/agents" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"agents": []map[string]any{
				{
					"name":          "backend-developer",
					"roles":         []string{"backend-developer"},
					"driver":        "claude-mediated",
					"provider":      "openrouter",
					"model":         "claude-sonnet-4-6",
					"ready_count":   3,
					"active_status": "in-development",
					"is_failover":   true,
				},
				{
					"name":          "qa",
					"roles":         []string{"qa"},
					"driver":        "claude-code-cli",
					"provider":      "",
					"model":         "claude-opus-4-6",
					"ready_count":   1,
					"active_status": "in-qa",
					"is_failover":   false,
				},
			},
		})
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list exit = %d", code)
	}
	for _, want := range []string{"Name", "Roles", "Driver", "Provider", "Model", "Ready Count", "Active Status", "backend-developer", "claude-sonnet-4-6 (failover)", "qa"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("agents list missing %q:\n%s", want, stdout)
		}
	}

	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list --json exit = %d", code)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(stdout), &items); err != nil || len(items) != 2 {
		t.Fatalf("invalid JSON: %q (err=%v)", stdout, err)
	}
}

func TestAgentsRun_SuccessAndErrorMappings(t *testing.T) {
	var gotBody map[string]string
	nextStatus := http.StatusAccepted
	nextResp := `{"run_id":"run-abc123"}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/p/demo/agents/backend-developer/run" {
			http.NotFound(w, r)
			return
		}
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(nextStatus)
		_, _ = w.Write([]byte(nextResp))
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// 202 human with --role
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "lifecycle/backend-plans/x-3-be.md", "--project", "demo", "--role", "backend-developer"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "run-abc123") {
		t.Fatalf("run 202 got (%d, %q)", code, stdout)
	}
	if gotBody["target_path"] != "lifecycle/backend-plans/x-3-be.md" || gotBody["role"] != "backend-developer" {
		t.Fatalf("unexpected request body: %+v", gotBody)
	}

	// 202 --json
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "lifecycle/backend-plans/x-3-be.md", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, `"run_id": "run-abc123"`) {
		t.Fatalf("run --json got (%d, %q)", code, stdout)
	}

	// 503 busy -> exit 1 suggesting queue add
	nextStatus = http.StatusServiceUnavailable
	nextResp = `{"error":{"code":"busy","message":"agent concurrency limit reached"}}`
	code, _, stderr := captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "lifecycle/backend-plans/x-3-be.md", "--project", "demo"})
	})
	if code != cliclient.ExitOpFailed || !strings.Contains(stderr, "kaos-control queue add") {
		t.Fatalf("run 503 got (%d, %q)", code, stderr)
	}

	// 409 lock conflict -> exit 1 with holder detail
	nextStatus = http.StatusConflict
	nextResp = `{"error":{"code":"run_error","message":"lineage \"x\" is locked by run-999 (agent)"}}`
	code, _, stderr = captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "lifecycle/backend-plans/x-3-be.md", "--project", "demo"})
	})
	if code != cliclient.ExitOpFailed || !strings.Contains(stderr, "locked by run-999") {
		t.Fatalf("run 409 got (%d, %q)", code, stderr)
	}

	// 403 forbidden -> exit 4
	nextStatus = http.StatusForbidden
	nextResp = `{"error":{"code":"forbidden","message":"role required: product-owner,backend-developer"}}`
	code, _, stderr = captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "lifecycle/backend-plans/x-3-be.md", "--project", "demo"})
	})
	if code != cliclient.ExitForbidden || !strings.Contains(stderr, "role required") {
		t.Fatalf("run 403 got (%d, %q)", code, stderr)
	}

	// 401 unauthorized -> exit 3
	nextStatus = http.StatusUnauthorized
	nextResp = `{"error":{"code":"unauthorized","message":"bad token"}}`
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "lifecycle/backend-plans/x-3-be.md", "--project", "demo"})
	})
	if code != cliclient.ExitIdentityUnresolved {
		t.Fatalf("run 401 got %d, want %d", code, cliclient.ExitIdentityUnresolved)
	}

	// Wrong arg count -> exit 2
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"run", "backend-developer", "--project", "demo"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("run missing arg got %d, want %d", code, cliclient.ExitUsage)
	}
}

func TestAgentsRuns_FiltersFormattingAndJSON(t *testing.T) {
	var gotQuery string
	started := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	finished := started.Add(84 * time.Second)
	cost := 0.042
	model := "claude-sonnet-4-6"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/p/demo/agents/runs" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"runs": []map[string]any{
				{
					"run_id":         "run-1",
					"agent_name":     "backend-developer",
					"target_path":    "lifecycle/backend-plans/a-3-be.md",
					"status":         "done",
					"started_at":     started.Format(time.RFC3339),
					"finished_at":    finished.Format(time.RFC3339),
					"total_cost_usd": cost,
					"model":          model,
				},
			},
		})
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"runs", "--project", "demo", "--status", "done", "--target", "lifecycle/backend-plans/a-3-be.md"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("runs exit = %d", code)
	}
	if !strings.Contains(gotQuery, "status=done") || !strings.Contains(gotQuery, "target_path=lifecycle%2Fbackend-plans%2Fa-3-be.md") || !strings.Contains(gotQuery, "limit=20") {
		t.Fatalf("unexpected query: %q", gotQuery)
	}
	for _, want := range []string{"Run ID", "run-1", "1m 24s", "$0.042", "claude-sonnet-4-6"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("runs table missing %q:\n%s", want, stdout)
		}
	}

	// JSON mode
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"runs", "--project", "demo", "--limit", "5", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("runs --json exit = %d", code)
	}
	var runs []map[string]any
	if err := json.Unmarshal([]byte(stdout), &runs); err != nil || len(runs) != 1 || runs[0]["run_id"] != "run-1" {
		t.Fatalf("unexpected JSON: %q (err=%v)", stdout, err)
	}

	// Invalid status -> exit 2
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"runs", "--project", "demo", "--status", "bogus"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("invalid status got %d, want %d", code, cliclient.ExitUsage)
	}
}

func TestAgentsShow_AllSixSectionsAndJSON(t *testing.T) {
	started := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	finished := started.Add(2 * time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/demo/agents/runs/run-show-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run": map[string]any{
					"run_id":                "run-show-1",
					"agent_name":            "backend-developer",
					"role":                  "backend-developer",
					"target_path":           "lifecycle/backend-plans/x-3-be.md",
					"status":                "done",
					"exit_code":             0,
					"started_at":            started.Format(time.RFC3339),
					"finished_at":           finished.Format(time.RFC3339),
					"model":                 "claude-sonnet-4-6",
					"total_cost_usd":        0.125,
					"input_tokens":          12500,
					"cache_read_tokens":     8000,
					"cache_creation_tokens": 1200,
					"output_tokens":         3400,
					"ttft_ms":               1450,
					"artifacts_produced":    []string{"internal/foo/bar.go"},
					"denied_tool_calls": []map[string]any{
						{"tool_name": "Bash", "command": "rm -rf /", "rule": "denylist:rm"},
					},
				},
				"commits": []map[string]any{
					{"sha": "abcdef1234567890", "message": "feat: add handler\n\nbody", "author": "Backend Dev"},
				},
			})
		case "/api/p/demo/agents/runs/run-show-1/result":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"subtype": "success",
					"result":  "All milestones implemented and verified.",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"show", "run-show-1", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("show exit = %d", code)
	}
	for _, want := range []string{
		"Run Metadata:",
		"run-show-1",
		"Model & Token Usage:",
		"$0.125",
		"12,500",
		"1,450",
		"Produced Artifacts:",
		"internal/foo/bar.go",
		"Associated Git Commits:",
		"abcdef1 feat: add handler",
		"Tool Denials:",
		"denylist:rm",
		"Result Summary:",
		"All milestones implemented and verified.",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("agents show missing %q:\n%s", want, stdout)
		}
	}

	// JSON output combines run, result, commits.
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"show", "run-show-1", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("show --json exit = %d", code)
	}
	var parsed struct {
		Run     map[string]any   `json:"run"`
		Result  map[string]any   `json:"result"`
		Commits []map[string]any `json:"commits"`
	}
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("show --json invalid JSON: %v\n%s", err, stdout)
	}
	if parsed.Run["run_id"] != "run-show-1" || parsed.Result["result"] != "All milestones implemented and verified." || len(parsed.Commits) != 1 {
		t.Fatalf("unexpected show JSON: %+v", parsed)
	}
}

func TestFormatLogLine_AcrossDrivers(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"boilerplate_ts", "# ts=2026-12-16T10:00:00.000Z", ""},
		{"boilerplate_header", "# kaos-control agent run abc123", ""},
		{"claude_system", `{"type":"system","subtype":"init","permissionMode":"bypassPermissions"}`, ""},
		{"claude_assistant_text", `{"type":"assistant","message":{"content":[{"type":"text","text":"Working on milestone 1."}]}}`, "Working on milestone 1."},
		{"claude_tool_use", `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`, "[tool: Bash] go test ./..."},
		{"claude_tool_result_ok", `{"type":"user","message":{"content":[{"type":"tool_result","is_error":false,"content":"ok"}]}}`, ""},
		{"claude_tool_result_err", `{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":"compile error"}]}}`, "[tool error] compile error"},
		{"claude_result", `{"type":"result","is_error":false,"result":"Done."}`, "Done."},
		{"claude_result_err", `{"type":"result","is_error":true,"result":"rate limited"}`, "[error] rate limited"},
		{"agy_init", `{"event":"init"}`, ""},
		{"agy_step_delta", `{"event":"step_update","step_update":{"text_delta":"Checking files..."}}`, "Checking files..."},
		{"agy_step_tool", `{"event":"step_update","step_update":{"tool_call":{"name":"read_file","args":{"path":"main.go"}}}}`, "[tool: read_file] main.go"},
		{"agy_result_ok", `{"event":"result","result":{"status":"SUCCESS","response":"Completed task"}}`, "Completed task"},
		{"agy_result_err", `{"event":"result","result":{"status":"FAILED","response":"timeout"}}`, "[error] FAILED: timeout"},
		{"codex_turn_header", "# turn 1", "# turn 1"},
		{"codex_tool_header", "# executing tool bash", "# executing tool bash"},
		{"openai_delta", `{"choices":[{"delta":{"content":"Hello world"}}]}`, "Hello world"},
		{"openai_tool_call", `{"choices":[{"delta":{"tool_calls":[{"function":{"name":"read","arguments":"{\"path\":\"foo.go\"}"}}]}}]}`, "[tool: read] foo.go"},
		{"plain_text", "Plain stderr output line", "Plain stderr output line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatLogLine(tc.in); got != tc.want {
				t.Errorf("formatLogLine(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestAgentsLog_SnapshotAndFollowWS(t *testing.T) {
	rawLog := strings.Join([]string{
		"# kaos-control agent run run-log-1",
		"# ts=2026-12-16T10:00:00.000Z",
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Starting build"}]}}`,
		`{"type":"result","is_error":false,"result":"Build green"}`,
	}, "\n") + "\n"

	// 1. Snapshot tests (formatted, --raw, --json).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/demo/agents/runs/run-log-1/log":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(rawLog))
		case "/api/p/demo/agents/runs/run-done":
			_ = json.NewEncoder(w).Encode(map[string]any{"run": map[string]any{"run_id": "run-done", "status": "done"}})
		case "/api/p/demo/agents/runs/run-done/log":
			_, _ = w.Write([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"Already finished"}]}}` + "\n"))
		case "/api/p/demo/agents/runs/run-live":
			_ = json.NewEncoder(w).Encode(map[string]any{"run": map[string]any{"run_id": "run-live", "status": "running"}})
		case "/api/p/demo/agents/runs/run-live/log":
			// Simulate freshly started run with no log file yet.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"no_log","message":"no log file for this run yet"}}`))
		case "/api/p/demo/ws":
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				OriginPatterns: []string{"localhost", "127.0.0.1"},
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			events := []map[string]any{
				// Unrelated run event must be filtered out.
				{"type": "agent.progress", "payload": map[string]any{"run_id": "other-run", "raw": `{"type":"assistant","message":{"content":[{"type":"text","text":"WRONG RUN"}]}}`}},
				// Live progress event for run-live.
				{"type": "agent.progress", "payload": map[string]any{"run_id": "run-live", "raw": `{"type":"assistant","message":{"content":[{"type":"text","text":"Live step 1"}]}}`}},
				// Terminal event for run-live.
				{"type": "agent.finished", "payload": map[string]any{"run_id": "run-live", "status": "done"}},
			}
			for _, ev := range events {
				b, _ := json.Marshal(ev)
				if err := conn.Write(r.Context(), websocket.MessageText, b); err != nil {
					return
				}
			}
			// Wait briefly for client close.
			_, _, _ = conn.Read(r.Context())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Default formatted snapshot strips NDJSON wrapper.
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"log", "run-log-1", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("log snapshot exit = %d", code)
	}
	if strings.Contains(stdout, `"type":"system"`) || !strings.Contains(stdout, "Starting build") || !strings.Contains(stdout, "Build green") {
		t.Fatalf("unexpected formatted log:\n%s", stdout)
	}

	// --raw emits verbatim log.
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"log", "run-log-1", "--project", "demo", "--raw"})
	})
	if code != cliclient.ExitOK || stdout != rawLog {
		t.Fatalf("log --raw mismatch:\ngot:  %q\nwant: %q", stdout, rawLog)
	}

	// --json emits structured JSON.
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"log", "run-log-1", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("log --json exit = %d", code)
	}
	var jsonOut struct {
		RunID string `json:"run_id"`
		Lines []any  `json:"lines"`
	}
	if err := json.Unmarshal([]byte(stdout), &jsonOut); err != nil || jsonOut.RunID != "run-log-1" || len(jsonOut.Lines) == 0 {
		t.Fatalf("unexpected log --json: %q (err=%v)", stdout, err)
	}

	// --follow on already-finished run prints snapshot and exits 0 without hanging.
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"log", "run-done", "-f", "--project", "demo"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "Already finished") {
		t.Fatalf("log -f on finished run got (%d, %q)", code, stdout)
	}

	// --follow on running run tolerates 404 no_log, filters other run_id, streams progress, exits 0 on agent.finished.
	code, stdout, stderr := captureOutput(t, func() int {
		return Run([]string{"log", "run-live", "--follow", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("log --follow live exit = %d, stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "WRONG RUN") || !strings.Contains(stdout, "Live step 1") {
		t.Fatalf("unexpected live follow stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "done") {
		t.Errorf("expected terminal status notice on stderr, got %q", stderr)
	}
}

func TestAgentsKill(t *testing.T) {
	nextStatus := http.StatusOK
	nextBody := `{"ok":true,"run_id":"run-k1"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/p/demo/agents/runs/run-k1/kill" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(nextStatus)
		_, _ = w.Write([]byte(nextBody))
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// 200 human
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"kill", "run-k1", "--project", "demo"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "Killed agent run run-k1") {
		t.Fatalf("kill 200 got (%d, %q)", code, stdout)
	}

	// 200 --json
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"kill", "run-k1", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("kill --json got (%d, %q)", code, stdout)
	}

	// 403 -> exit 4
	nextStatus = http.StatusForbidden
	nextBody = `{"error":{"code":"forbidden","message":"role required: product-owner,backend-developer"}}`
	code, _, stderr := captureOutput(t, func() int {
		return Run([]string{"kill", "run-k1", "--project", "demo"})
	})
	if code != cliclient.ExitForbidden || !strings.Contains(stderr, "role required") {
		t.Fatalf("kill 403 got (%d, %q)", code, stderr)
	}

	// 404 -> exit 1
	nextStatus = http.StatusNotFound
	nextBody = `{"error":{"code":"not_found","message":"run not found"}}`
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"kill", "run-k1", "--project", "demo"})
	})
	if code != cliclient.ExitOpFailed {
		t.Fatalf("kill 404 got %d, want %d", code, cliclient.ExitOpFailed)
	}

	// Missing arg -> exit 2
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"kill", "--project", "demo"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("kill missing arg got %d, want %d", code, cliclient.ExitUsage)
	}
}
