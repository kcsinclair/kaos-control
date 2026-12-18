// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
)

func newPostResultTestManager(t *testing.T, agents []config.AgentConfig, grace time.Duration) (*Manager, string, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	logsDir := filepath.Join(tmpDir, "runs")
	h := hub.New()
	idx, err := index.Open(filepath.Join(tmpDir, "pr-test.db"), tmpDir, nil, index.WithHub(h))
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	locks := lock.New(idx, h)
	mgr := New(agents, 1, idx, nil, h, locks, nil, tmpDir, logsDir, nil, config.AppAgentConfig{})
	mgr.postResultGrace = grace
	return mgr, logsDir, func() {
		mgr.Close()
		idx.Close()
	}
}

// TestSupervise_PostResultHangErrorResultTerminated verifies that when a
// process emits a terminal error result (`is_error:true`) and then hangs
// instead of exiting, the supervisor terminates it after postResultGrace,
// records failure_reason="post_result_hang" with diagnostic details, annotates
// the run log, and releases the concurrency slot and lineage lock.
func TestSupervise_PostResultHangErrorResultTerminated(t *testing.T) {
	// `exec sleep 30` replaces the shell process so Kill terminates it directly
	// without leaving an orphaned sleep grandchild holding stdout open.
	ag := stubAgent("stub", `printf '{"type":"result","subtype":"success","is_error":true,"duration_ms":100,"result":"API Error: Connection closed mid-response"}\n'; exec sleep 30`)

	mgr, logsDir, cleanup := newPostResultTestManager(t, []config.AgentConfig{ag}, 150*time.Millisecond)
	defer cleanup()

	start := time.Now()
	runID, err := mgr.StartRun(context.Background(), "stub", "target/hang.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("hanging post-result run was not terminated within 5s")
	}
	elapsed := time.Since(start)
	if elapsed > 4*time.Second {
		t.Errorf("post-result termination took too long: %v", elapsed)
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "failed" {
		t.Errorf("status = %q, want failed", row.Status)
	}
	if row.FailureReason == nil || *row.FailureReason != FailureReasonPostResultHang {
		t.Fatalf("failure_reason = %v, want %q", row.FailureReason, FailureReasonPostResultHang)
	}
	if len(row.Remediation) == 0 {
		t.Error("expected non-empty remediation for post_result_hang")
	}
	if row.ErrorDetails == nil {
		t.Fatal("expected non-nil error_details")
	}
	if got, _ := row.ErrorDetails["post_result_terminated"].(bool); !got {
		t.Errorf("error_details.post_result_terminated = %v, want true", row.ErrorDetails["post_result_terminated"])
	}
	if got, _ := row.ErrorDetails["result_received_at"].(string); got == "" {
		t.Errorf("error_details.result_received_at empty: %+v", row.ErrorDetails)
	}
	if got, _ := row.ErrorDetails["result_error"].(string); !strings.Contains(got, "Connection closed mid-response") {
		t.Errorf("error_details.result_error = %q, want API error text", got)
	}

	// Verify run log contains both markers.
	logBytes, err := os.ReadFile(filepath.Join(logsDir, runID+".log"))
	if err != nil {
		t.Fatalf("reading run log: %v", err)
	}
	logContent := string(logBytes)
	if !strings.Contains(logContent, "# result_received=") {
		t.Errorf("run log missing # result_received=:\n%s", logContent)
	}
	if !strings.Contains(logContent, "# post_result_terminated=") {
		t.Errorf("run log missing # post_result_terminated=:\n%s", logContent)
	}

	// Semaphore (maxConcurrent=1) and lineage lock must both be released.
	runID2, err := mgr.StartRun(context.Background(), "stub", "target/hang.md", "analyst", nil)
	if err != nil {
		t.Fatalf("second StartRun on same lineage failed (lock/sem leak?): %v", err)
	}
	_ = mgr.Kill(runID2)
	waitForRunStatus(mgr, runID2, 3*time.Second)
}

// TestSupervise_PostResultHangSuccessResultPreservesDone verifies that if the
// agent emitted a clean success result (`is_error:false`) and then hung on
// shutdown, we still terminate the lingering process promptly so it doesn't
// hold slots forever, keep status="done" (GitHub #14), and record the linger in
// the run log and error_details.
func TestSupervise_PostResultHangSuccessResultPreservesDone(t *testing.T) {
	ag := stubAgent("stub", `printf '{"type":"result","subtype":"success","is_error":false,"duration_ms":100}\n'; exec sleep 30`)

	mgr, logsDir, cleanup := newPostResultTestManager(t, []config.AgentConfig{ag}, 150*time.Millisecond)
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "target/hang-ok.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("hanging post-result run was not terminated within 5s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "done" {
		t.Errorf("status = %q, want done (clean result must not be downgraded)", row.Status)
	}
	if row.FailureReason != nil {
		t.Errorf("failure_reason = %q, want nil for done run", *row.FailureReason)
	}
	if got, _ := row.ErrorDetails["post_result_terminated"].(bool); !got {
		t.Errorf("error_details.post_result_terminated = %v, want true", row.ErrorDetails["post_result_terminated"])
	}

	logBytes, err := os.ReadFile(filepath.Join(logsDir, runID+".log"))
	if err != nil {
		t.Fatalf("reading run log: %v", err)
	}
	if !strings.Contains(string(logBytes), "# post_result_terminated=") {
		t.Errorf("run log missing # post_result_terminated=:\n%s", string(logBytes))
	}
}

// TestSupervise_CleanExitBeforePostResultGrace verifies that a process exiting
// normally before postResultGrace is NOT terminated or flagged as a hang.
func TestSupervise_CleanExitBeforePostResultGrace(t *testing.T) {
	ag := stubAgent("stub", `printf '{"type":"result","subtype":"success","is_error":false}\n'`)

	mgr, logsDir, cleanup := newPostResultTestManager(t, []config.AgentConfig{ag}, 500*time.Millisecond)
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "target/clean.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("clean run did not complete within 5s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "done" {
		t.Errorf("status = %q, want done", row.Status)
	}
	if row.FailureReason != nil {
		t.Errorf("failure_reason = %q, want nil", *row.FailureReason)
	}
	if len(row.ErrorDetails) != 0 {
		t.Errorf("expected empty error_details for clean run, got %+v", row.ErrorDetails)
	}

	logBytes, err := os.ReadFile(filepath.Join(logsDir, runID+".log"))
	if err != nil {
		t.Fatalf("reading run log: %v", err)
	}
	if strings.Contains(string(logBytes), "# post_result_terminated=") {
		t.Errorf("clean run log should not contain # post_result_terminated=:\n%s", string(logBytes))
	}
}
