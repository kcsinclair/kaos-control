// SPDX-License-Identifier: AGPL-3.0-or-later

package index

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestAgentRunDoDPersistenceAndProgressSummary(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	idx, err := Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	now := time.Now().Truncate(time.Second)
	target := "lifecycle/backend-plans/demo-3-be.md"

	// Legacy run with no milestone fields.
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID:      "legacy-run",
		AgentName:  "backend-dev",
		Role:       "backend-developer",
		TargetPath: "lifecycle/ideas/old.md",
		StartedAt:  now.Add(-2 * time.Hour),
		Status:     "done",
	}); err != nil {
		t.Fatalf("InsertAgentRun legacy: %v", err)
	}

	// Older partial run.
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID:             "run-1",
		AgentName:         "backend-dev",
		Role:              "backend-developer",
		TargetPath:        target,
		StartedAt:         now.Add(-1 * time.Hour),
		Status:            "running",
		AutoContinueCount: 0,
	}); err != nil {
		t.Fatalf("InsertAgentRun run-1: %v", err)
	}
	partial := "partial"
	total := 5
	fin1 := now.Add(-50 * time.Minute)
	if err := idx.UpdateAgentRun(&AgentRunRow{
		RunID:               "run-1",
		Status:              "done",
		FinishedAt:          &fin1,
		CompletionStatus:    &partial,
		MilestonesTotal:     &total,
		MilestonesCompleted: []string{"BE-1", "BE-2"},
		MilestonesRemaining: []string{"BE-3", "BE-4", "BE-5"},
		MilestonesManual:    []string{"BE-6"},
		AutoContinueCount:   0,
	}); err != nil {
		t.Fatalf("UpdateAgentRun run-1: %v", err)
	}

	// Newer auto-continued partial run.
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID:             "run-2",
		AgentName:         "backend-dev",
		Role:              "backend-developer",
		TargetPath:        target,
		StartedAt:         now.Add(-30 * time.Minute),
		Status:            "running",
		AutoContinueCount: 1,
	}); err != nil {
		t.Fatalf("InsertAgentRun run-2: %v", err)
	}
	fin2 := now.Add(-20 * time.Minute)
	if err := idx.UpdateAgentRun(&AgentRunRow{
		RunID:               "run-2",
		Status:              "done",
		FinishedAt:          &fin2,
		CompletionStatus:    &partial,
		MilestonesTotal:     &total,
		MilestonesCompleted: []string{"BE-1", "BE-2", "BE-3", "BE-4"},
		MilestonesRemaining: []string{"BE-5"},
		MilestonesManual:    []string{"BE-6"},
		AutoContinueCount:   1,
	}); err != nil {
		t.Fatalf("UpdateAgentRun run-2: %v", err)
	}

	// Active running run should NOT shadow latest terminal run in progress overlay.
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID:             "run-3-running",
		AgentName:         "backend-dev",
		Role:              "backend-developer",
		TargetPath:        target,
		StartedAt:         now.Add(-5 * time.Minute),
		Status:            "running",
		AutoContinueCount: 2,
	}); err != nil {
		t.Fatalf("InsertAgentRun run-3: %v", err)
	}

	// Reopen DB to verify persistence across restarts and idempotent migration.
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	idx, err = Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer idx.Close()

	// Legacy row scans cleanly.
	legacy, err := idx.GetAgentRun("legacy-run")
	if err != nil || legacy == nil {
		t.Fatalf("GetAgentRun legacy: %v, %v", legacy, err)
	}
	if legacy.CompletionStatus != nil || legacy.AutoContinueCount != 0 {
		t.Fatalf("unexpected legacy fields: %+v", legacy)
	}

	// Updated row round-trips all DoD fields.
	got, err := idx.GetAgentRun("run-2")
	if err != nil || got == nil {
		t.Fatalf("GetAgentRun run-2: %v, %v", got, err)
	}
	if got.CompletionStatus == nil || *got.CompletionStatus != "partial" {
		t.Fatalf("CompletionStatus = %v, want partial", got.CompletionStatus)
	}
	if got.MilestonesTotal == nil || *got.MilestonesTotal != 5 {
		t.Fatalf("MilestonesTotal = %v, want 5", got.MilestonesTotal)
	}
	if !reflect.DeepEqual(got.MilestonesCompleted, []string{"BE-1", "BE-2", "BE-3", "BE-4"}) {
		t.Fatalf("MilestonesCompleted = %v", got.MilestonesCompleted)
	}
	if !reflect.DeepEqual(got.MilestonesRemaining, []string{"BE-5"}) {
		t.Fatalf("MilestonesRemaining = %v", got.MilestonesRemaining)
	}
	if !reflect.DeepEqual(got.MilestonesManual, []string{"BE-6"}) {
		t.Fatalf("MilestonesManual = %v", got.MilestonesManual)
	}
	if got.AutoContinueCount != 1 {
		t.Fatalf("AutoContinueCount = %d, want 1", got.AutoContinueCount)
	}

	// LatestMilestoneProgressByTargetPath picks run-2 (ignores running run-3 and legacy-run).
	progMap, err := idx.LatestMilestoneProgressByTargetPath()
	if err != nil {
		t.Fatalf("LatestMilestoneProgressByTargetPath: %v", err)
	}
	if len(progMap) != 1 {
		t.Fatalf("expected 1 progress entry, got %d: %+v", len(progMap), progMap)
	}
	mp := progMap[target]
	if mp == nil || mp.LastRunID != "run-2" || mp.MilestonesTotal != 5 || mp.AutoContinueCount != 1 {
		t.Fatalf("unexpected progress summary: %+v", mp)
	}

	single, err := idx.LatestMilestoneProgressForTargetPath(target)
	if err != nil || single == nil || single.LastRunID != "run-2" {
		t.Fatalf("LatestMilestoneProgressForTargetPath = %+v, err=%v", single, err)
	}
}
