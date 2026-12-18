// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
)

func TestResolveRunTimeout(t *testing.T) {
	ceiling := 240 * time.Minute
	cases := []struct {
		name         string
		agentMinutes int
		ceiling      time.Duration
		wantDur      time.Duration
		wantSource   string
	}{
		{"zero agent timeout uses hard ceiling", 0, ceiling, ceiling, "hard_ceiling"},
		{"agent timeout below ceiling wins", 30, ceiling, 30 * time.Minute, "agent_timeout"},
		{"agent timeout equal to ceiling uses agent_timeout", 240, ceiling, 240 * time.Minute, "agent_timeout"},
		{"agent timeout above ceiling is capped", 600, ceiling, ceiling, "hard_ceiling"},
		{"zero agent timeout and zero ceiling unbounded", 0, 0, 0, ""},
		{"agent timeout with zero ceiling uses agent_timeout", 45, 0, 45 * time.Minute, "agent_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDur, gotSource := resolveRunTimeout(tc.agentMinutes, tc.ceiling)
			if gotDur != tc.wantDur || gotSource != tc.wantSource {
				t.Errorf("resolveRunTimeout(%d, %v) = (%v, %q), want (%v, %q)",
					tc.agentMinutes, tc.ceiling, gotDur, gotSource, tc.wantDur, tc.wantSource)
			}
		})
	}
}

// TestManager_HardCeilingBoundsZeroTimeoutAgent verifies that an agent
// configured with timeout_minutes: 0 is still bounded by Manager.maxRunDuration,
// records status="killed-timeout" with failure_reason="timeout" and
// timeout_source="hard_ceiling", and releases both the semaphore slot and the
// lineage lock so subsequent runs can proceed.
func TestManager_HardCeilingBoundsZeroTimeoutAgent(t *testing.T) {
	ag := stubAgent("stub", `exec sleep 30`)
	ag.TimeoutMinutes = 0

	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{ag}, 1)
	defer cleanup()
	mgr.maxRunDuration = 200 * time.Millisecond

	runID, err := mgr.StartRun(context.Background(), "stub", "target/ceiling.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 5*time.Second) {
		t.Fatal("hung run with timeout_minutes=0 was not terminated by hard ceiling")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "killed-timeout" {
		t.Errorf("status = %q, want killed-timeout", row.Status)
	}
	if row.FailureReason == nil || *row.FailureReason != FailureReasonTimeout {
		t.Fatalf("failure_reason = %v, want %q", row.FailureReason, FailureReasonTimeout)
	}
	if got, _ := row.ErrorDetails["timeout_source"].(string); got != "hard_ceiling" {
		t.Errorf("error_details.timeout_source = %q, want hard_ceiling (details=%+v)", got, row.ErrorDetails)
	}
	if len(row.Remediation) == 0 || !strings.Contains(strings.Join(row.Remediation, " "), "max_run_duration_minutes") {
		t.Errorf("expected hard-ceiling remediation mentioning max_run_duration_minutes, got %v", row.Remediation)
	}

	// Verify both the concurrency slot (maxConcurrent=1) and lineage lock were released.
	runID2, err := mgr.StartRun(context.Background(), "stub", "target/ceiling.md", "analyst", nil)
	if err != nil {
		t.Fatalf("second StartRun after ceiling kill failed (slot/lock leak?): %v", err)
	}
	_ = mgr.Kill(runID2)
	waitForRunStatus(mgr, runID2, 3*time.Second)
}
