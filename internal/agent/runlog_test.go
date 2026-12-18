// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestStartCommandProcess_RunLogPerEventTimestampsAndResultMarker verifies
// that startCommandProcess emits `# ts=<RFC3339>` immediately before each
// stdout event line and `# result_received=<RFC3339>` when the terminal result
// event arrives, while keeping raw JSON lines parseable by ParseResultLine and
// filesFromRunLog.
func TestStartCommandProcess_RunLogPerEventTimestampsAndResultMarker(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "run.log")

	script := `printf '{"type":"system","subtype":"init","permissionMode":"bypassPermissions"}\n'
printf '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":"` + filepath.Join(tmpDir, "out.txt") + `"}}]}}\n'
sleep 0.05
printf '{"type":"result","subtype":"success","is_error":false,"duration_ms":50,"duration_api_ms":40,"num_turns":1}\n'
`
	cmd := exec.CommandContext(context.Background(), "sh", "-c", script)
	proc, err := startCommandProcess(context.Background(), cmd, Run{
		RunID:       "ts-test-1",
		AgentName:   "backend-developer",
		Role:        "backend-developer",
		Driver:      "claude-code-cli",
		LogPath:     logPath,
		ProjectRoot: tmpDir,
	}, nil, "sh")
	if err != nil {
		t.Fatalf("startCommandProcess: %v", err)
	}
	for range proc.Progress() {
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(raw)
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")

	var tsLines []time.Time
	var resultReceivedAt time.Time
	var sawResultReceived bool
	for i, l := range lines {
		if strings.HasPrefix(l, "# ts=") {
			tsStr := strings.TrimPrefix(l, "# ts=")
			parsed, err := time.Parse(time.RFC3339Nano, tsStr)
			if err != nil {
				t.Errorf("line %d: invalid # ts= timestamp %q: %v", i, tsStr, err)
				continue
			}
			tsLines = append(tsLines, parsed)
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "{") {
				t.Errorf("line %d: expected JSON event line immediately after # ts=, got %q", i+1, lines[i+1])
			}
		}
		if strings.HasPrefix(l, "# result_received=") {
			tsStr := strings.TrimPrefix(l, "# result_received=")
			parsed, err := time.Parse(time.RFC3339Nano, tsStr)
			if err != nil {
				t.Errorf("line %d: invalid # result_received= timestamp %q: %v", i, tsStr, err)
			} else {
				resultReceivedAt = parsed
				sawResultReceived = true
			}
		}
	}

	if len(tsLines) != 3 {
		t.Fatalf("expected 3 # ts= lines (init, assistant, result), got %d\nlog:\n%s", len(tsLines), content)
	}
	if !sawResultReceived {
		t.Fatalf("expected # result_received= marker in log:\n%s", content)
	}
	// Timestamps must be monotonic and the result timestamp must match result_received.
	if tsLines[2].Before(tsLines[0]) {
		t.Errorf("timestamps went backwards: first=%v last=%v", tsLines[0], tsLines[2])
	}
	if !resultReceivedAt.Equal(tsLines[2]) {
		t.Errorf("# result_received=%v != result event # ts=%v", resultReceivedAt, tsLines[2])
	}

	// Existing log parsers must still work unchanged on the timestamped log.
	res, err := ParseResultLine(content)
	if err != nil {
		t.Fatalf("ParseResultLine failed on timestamped log: %v", err)
	}
	if res.DurationMs != 50 || res.NumTurns != 1 || res.IsError {
		t.Errorf("unexpected parsed result: %+v", res)
	}

	produced := filesFromRunLog(logPath, tmpDir)
	if len(produced) != 1 || produced[0] != "out.txt" {
		t.Errorf("filesFromRunLog = %v, want [out.txt]", produced)
	}
}

// TestRunLogWriter_AgyResultAndConcurrency verifies that agy-shaped terminal
// result lines trigger # result_received= and concurrent stdout/stderr writes
// never interleave between # ts= and the event payload.
func TestRunLogWriter_AgyResultAndConcurrency(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "agy.log")

	w := openRunLog(logPath, Run{
		RunID:     "agy-ts-1",
		AgentName: "backend-developer",
		Role:      "backend-developer",
		Driver:    "gemini-cli",
	}, nil)
	if w == nil {
		t.Fatal("openRunLog returned nil")
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			w.WriteEventLine(time.Now(), `{"event":"step_update","step_update":{"text_delta":"hi"}}`)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			w.WriteStderr([]byte("stderr warning line\n"))
		}
	}()
	wg.Wait()

	now := time.Now()
	agyResult := `{"event":"result","result":{"status":"SUCCESS","response":"done","num_turns":2,"duration_seconds":1.5,"usage":{"input_tokens":10,"output_tokens":5}}}`
	w.WriteEventLine(now, agyResult)
	w.WriteResultReceived(now)
	w.WriteResultReceived(now.Add(time.Second)) // duplicate call must be ignored
	w.WriteFinishedAndClose(now.Add(10 * time.Millisecond))

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	content := string(raw)

	// Every # ts= line must be immediately followed by its JSON line (never split by stderr).
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "# ts=") {
			if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "{") {
				t.Errorf("stderr interleaved after # ts= at line %d: next line is %q", i, lines[i+1])
			}
		}
	}

	if count := strings.Count(content, "# result_received="); count != 1 {
		t.Errorf("expected exactly 1 # result_received= marker, got %d", count)
	}

	parsed, err := ParseAgyResultLine(content)
	if err != nil {
		t.Fatalf("ParseAgyResultLine failed on timestamped log: %v", err)
	}
	if parsed.NumTurns != 2 || parsed.DurationMs != 1500 || parsed.IsError {
		t.Errorf("unexpected parsed agy result: %+v", parsed)
	}
}
