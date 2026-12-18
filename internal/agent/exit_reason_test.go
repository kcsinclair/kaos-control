// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
)

// TestSupervise_ExternalSIGKILLRecordsProcessKilledReason verifies that a
// subprocess killed by a signal with empty stderr records exit_code=-1,
// failure_reason="process_killed", signal="killed", and non-empty remediation
// instead of leaving failure_reason and stderr_tail both empty.
func TestSupervise_ExternalSIGKILLRecordsProcessKilledReason(t *testing.T) {
	// Self-SIGKILL with empty stderr simulates an external kill / OOM killer.
	ag := stubAgent("stub", `kill -9 $$`)
	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{ag}, 1)
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "target/killed.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("run did not finish within 5s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "failed" {
		t.Errorf("status = %q, want failed", row.Status)
	}
	if row.ExitCode == nil || *row.ExitCode != -1 {
		t.Errorf("exit_code = %v, want -1", row.ExitCode)
	}
	if row.FailureReason == nil || *row.FailureReason != FailureReasonProcessKilled {
		t.Fatalf("failure_reason = %v, want %q", row.FailureReason, FailureReasonProcessKilled)
	}
	if len(row.Remediation) == 0 {
		t.Error("expected non-empty remediation for process_killed")
	}
	if sig, _ := row.ErrorDetails["signal"].(string); sig != "killed" {
		t.Errorf("error_details.signal = %q, want %q (details=%+v)", sig, "killed", row.ErrorDetails)
	}
}

// TestSupervise_ErrorResultWithEmptyStderrClassifiesDisconnect verifies that a
// failed run with empty stderr_tail still classifies the terminal result
// event's error text (the exact payload observed on run e698997b315e5ca8).
func TestSupervise_ErrorResultWithEmptyStderrClassifiesDisconnect(t *testing.T) {
	ag := stubAgent("stub", `printf '{"type":"result","subtype":"success","is_error":true,"result":"API Error: Connection closed mid-response. The response above may be incomplete."}\n'; exit 1`)
	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{ag}, 1)
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "target/disc.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("run did not finish within 5s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "failed" {
		t.Errorf("status = %q, want failed", row.Status)
	}
	if row.ExitCode == nil || *row.ExitCode != 1 {
		t.Errorf("exit_code = %v, want 1 (real exit status preserved)", row.ExitCode)
	}
	if row.FailureReason == nil || *row.FailureReason != FailureReasonProviderDisconnected {
		t.Fatalf("failure_reason = %v, want %q", row.FailureReason, FailureReasonProviderDisconnected)
	}
	if resErr, _ := row.ErrorDetails["result_error"].(string); !strings.Contains(resErr, "Connection closed mid-response") {
		t.Errorf("error_details.result_error = %q, want API error message", resErr)
	}
}

// TestSupervise_UnclassifiedErrorResultRecordsAgentError verifies that a
// failed run emitting is_error:true with a generic error message and empty
// stderr records failure_reason="agent_error" with the result message preserved.
func TestSupervise_UnclassifiedErrorResultRecordsAgentError(t *testing.T) {
	ag := stubAgent("stub", `printf '{"type":"result","subtype":"error","is_error":true,"result":"unexpected tool failure"}\n'; exit 2`)
	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{ag}, 1)
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "target/agent-err.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("run did not finish within 5s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "failed" {
		t.Errorf("status = %q, want failed", row.Status)
	}
	if row.ExitCode == nil || *row.ExitCode != 2 {
		t.Errorf("exit_code = %v, want 2", row.ExitCode)
	}
	if row.FailureReason == nil || *row.FailureReason != FailureReasonAgentError {
		t.Fatalf("failure_reason = %v, want %q", row.FailureReason, FailureReasonAgentError)
	}
	if resErr, _ := row.ErrorDetails["result_error"].(string); resErr != "unexpected tool failure" {
		t.Errorf("error_details.result_error = %q, want %q", resErr, "unexpected tool failure")
	}
}

// TestSupervise_UserKillLeavesFailureReasonEmpty verifies that an intentional
// user Kill still records status="killed" with nil FailureReason.
func TestSupervise_UserKillLeavesFailureReasonEmpty(t *testing.T) {
	ag := stubAgent("stub", `exec sleep 30`)
	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{ag}, 1)
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "target/user-kill.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if err := mgr.Kill(runID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("killed run did not finish within 5s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "killed" {
		t.Errorf("status = %q, want killed", row.Status)
	}
	if row.FailureReason != nil {
		t.Errorf("failure_reason = %q, want nil for intentional user kill", *row.FailureReason)
	}
}
