// SPDX-License-Identifier: AGPL-3.0-or-later

package dod_test

import (
	"database/sql"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/reports"
	_ "modernc.org/sqlite"
)

func TestAgentRuns_DoDMigrationAndRestartPersistence(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "legacy-index.db")

	// Seed a legacy SQLite DB whose agent_runs table lacks the new DoD columns
	// (milestones_manual, auto_continue_count, etc.).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.Exec(`
		CREATE TABLE IF NOT EXISTS agent_runs (
			run_id                  TEXT PRIMARY KEY,
			agent_name              TEXT NOT NULL,
			role                    TEXT NOT NULL,
			target_path             TEXT NOT NULL DEFAULT '',
			started_at              INTEGER NOT NULL,
			finished_at             INTEGER,
			status                  TEXT NOT NULL DEFAULT 'running',
			exit_code               INTEGER,
			stderr_tail             TEXT NOT NULL DEFAULT '',
			artifacts_produced_json TEXT NOT NULL DEFAULT '[]'
		);
		INSERT INTO agent_runs (run_id, agent_name, role, target_path, started_at, status)
		VALUES ('pre-migration-run', 'backend-dev', 'backend-developer', 'lifecycle/backend-plans/old-3-be.md', 1700000000, 'done');
	`)
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Open with index.Open — must migrate cleanly with zero data loss.
	idx, err := index.Open(dbPath, root, nil)
	if err != nil {
		t.Fatalf("index.Open on legacy DB: %v", err)
	}

	legacy, err := idx.GetAgentRun("pre-migration-run")
	if err != nil || legacy == nil {
		t.Fatalf("expected pre-migration-run to survive migration: row=%v err=%v", legacy, err)
	}

	now := time.Now().Truncate(time.Second)
	target := "lifecycle/backend-plans/demo-3-be.md"
	if err := idx.InsertAgentRun(&index.AgentRunRow{
		RunID:             "partial-run-14",
		AgentName:         "backend-dev",
		Role:              "backend-developer",
		TargetPath:        target,
		StartedAt:         now,
		Status:            "running",
		AutoContinueCount: 1,
	}); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}

	partial := "partial"
	total := 14
	completed := []string{"BE-1", "BE-2", "BE-3", "BE-4", "BE-5", "BE-6"}
	remaining := []string{"BE-7", "BE-8", "BE-9", "BE-10", "BE-11", "BE-12", "BE-13", "BE-14"}
	manual := []string{"BE-14"}
	fin := now.Add(2 * time.Minute)
	if err := idx.UpdateAgentRun(&index.AgentRunRow{
		RunID:               "partial-run-14",
		Status:              "done",
		FinishedAt:          &fin,
		CompletionStatus:    &partial,
		MilestonesTotal:     &total,
		MilestonesCompleted: completed,
		MilestonesRemaining: remaining,
		MilestonesManual:    manual,
		AutoContinueCount:   1,
	}); err != nil {
		t.Fatalf("UpdateAgentRun: %v", err)
	}

	// Close and reopen DB to verify persistence across restarts.
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	idx, err = index.Open(dbPath, root, nil)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer idx.Close()

	got, err := idx.GetAgentRun("partial-run-14")
	if err != nil || got == nil {
		t.Fatalf("GetAgentRun after reopen: %v, err=%v", got, err)
	}
	if got.CompletionStatus == nil || *got.CompletionStatus != "partial" {
		t.Fatalf("CompletionStatus = %v, want partial", got.CompletionStatus)
	}
	if got.MilestonesTotal == nil || *got.MilestonesTotal != 14 {
		t.Fatalf("MilestonesTotal = %v, want 14", got.MilestonesTotal)
	}
	if !reflect.DeepEqual(got.MilestonesCompleted, completed) {
		t.Fatalf("MilestonesCompleted = %v, want %v", got.MilestonesCompleted, completed)
	}
	if !reflect.DeepEqual(got.MilestonesRemaining, remaining) {
		t.Fatalf("MilestonesRemaining = %v, want %v", got.MilestonesRemaining, remaining)
	}
	if !reflect.DeepEqual(got.MilestonesManual, manual) {
		t.Fatalf("MilestonesManual = %v, want %v", got.MilestonesManual, manual)
	}
	if got.AutoContinueCount != 1 {
		t.Fatalf("AutoContinueCount = %d, want 1", got.AutoContinueCount)
	}
}

func TestLatestMilestoneProgressByTargetPath(t *testing.T) {
	root := t.TempDir()
	idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), root, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	target := "lifecycle/backend-plans/multi-3-be.md"
	partial := "partial"
	total := 6

	for i, spec := range []struct {
		id        string
		offset    time.Duration
		status    string
		completed []string
		remaining []string
		ac        int
	}{
		{"r1", 0, "done", []string{"BE-1", "BE-2"}, []string{"BE-3", "BE-4", "BE-5", "BE-6"}, 0},
		{"r2", 10 * time.Minute, "done", []string{"BE-1", "BE-2", "BE-3", "BE-4"}, []string{"BE-5", "BE-6"}, 1},
		{"r3", 20 * time.Minute, "running", nil, nil, 2},
	} {
		_ = i
		if err := idx.InsertAgentRun(&index.AgentRunRow{
			RunID:             spec.id,
			AgentName:         "backend-dev",
			Role:              "backend-developer",
			TargetPath:        target,
			StartedAt:         base.Add(spec.offset),
			Status:            spec.status,
			AutoContinueCount: spec.ac,
		}); err != nil {
			t.Fatalf("insert %s: %v", spec.id, err)
		}
		if spec.status == "done" {
			fin := base.Add(spec.offset + time.Minute)
			if err := idx.UpdateAgentRun(&index.AgentRunRow{
				RunID:               spec.id,
				Status:              "done",
				FinishedAt:          &fin,
				CompletionStatus:    &partial,
				MilestonesTotal:     &total,
				MilestonesCompleted: spec.completed,
				MilestonesRemaining: spec.remaining,
				AutoContinueCount:   spec.ac,
			}); err != nil {
				t.Fatalf("update %s: %v", spec.id, err)
			}
		}
	}

	m, err := idx.LatestMilestoneProgressByTargetPath()
	if err != nil {
		t.Fatalf("LatestMilestoneProgressByTargetPath: %v", err)
	}
	got := m[target]
	if got == nil || got.LastRunID != "r2" || len(got.MilestonesCompleted) != 4 || got.AutoContinueCount != 1 {
		t.Fatalf("unexpected latest progress: %+v", got)
	}
}

func TestBuildAgentUsageReport_PartialRunRates(t *testing.T) {
	root := t.TempDir()
	idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), root, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	base := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	// Zero-run window must report 0 (never NaN).
	zeroRep, err := reports.BuildAgentUsageReport(idx, reports.AgentUsageFilter{
		From:   base.Add(-48 * time.Hour),
		To:     base.Add(-24 * time.Hour),
		Bucket: "day",
	})
	if err != nil {
		t.Fatalf("zero-window report: %v", err)
	}
	if math.IsNaN(zeroRep.Summary.Overall.PartialRate) || zeroRep.Summary.Overall.PartialRate != 0 {
		t.Fatalf("zero-window PartialRate = %v, want 0", zeroRep.Summary.Overall.PartialRate)
	}

	strPtr := func(s string) *string { return &s }
	seed := []struct {
		id     string
		agent  string
		role   string
		model  string
		offset time.Duration
		comp   *string
		ac     int
	}{
		{"u1", "backend-dev", "backend-developer", "model-a", 0, strPtr("complete"), 0},
		{"u2", "backend-dev", "backend-developer", "model-a", 5 * time.Minute, strPtr("partial"), 0},
		{"u3", "backend-dev", "backend-developer", "model-a", 10 * time.Minute, strPtr("exempt"), 0},
		{"u4", "backend-dev", "backend-developer", "model-a", 15 * time.Minute, nil, 0},
		{"u5", "frontend-dev", "frontend-developer", "model-b", 20 * time.Minute, strPtr("partial"), 1},
		{"u6", "frontend-dev", "frontend-developer", "model-b", 25 * time.Minute, strPtr("complete"), 2},
	}

	for _, s := range seed {
		if err := idx.InsertAgentRun(&index.AgentRunRow{
			RunID:             s.id,
			AgentName:         s.agent,
			Role:              s.role,
			StartedAt:         base.Add(s.offset),
			Status:            "running",
			AutoContinueCount: s.ac,
		}); err != nil {
			t.Fatal(err)
		}
		_ = idx.SetAgentRunModel(s.id, s.model)
		if err := idx.UpdateAgentRun(&index.AgentRunRow{
			RunID:             s.id,
			Status:            "done",
			CompletionStatus:  s.comp,
			AutoContinueCount: s.ac,
		}); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := reports.BuildAgentUsageReport(idx, reports.AgentUsageFilter{
		From:   base.Add(-time.Hour),
		To:     base.Add(2 * time.Hour),
		Bucket: "day",
	})
	if err != nil {
		t.Fatalf("BuildAgentUsageReport: %v", err)
	}

	// Overall: 6 runs, 2 partial (1/3), 2 auto-continued (u5, u6).
	ov := rep.Summary.Overall
	if ov.RunCount != 6 || ov.PartialCount != 2 || ov.AutoContinuedCount != 2 {
		t.Fatalf("Overall = %+v, want runs=6 partial=2 autoContinued=2", ov)
	}
	if math.Abs(ov.PartialRate-(2.0/6.0)) > 1e-9 {
		t.Fatalf("Overall PartialRate = %v, want %v", ov.PartialRate, 2.0/6.0)
	}
	if len(rep.Series) != 1 || rep.Series[0].PartialCount != 2 {
		t.Fatalf("Series = %+v, want 1 bucket with PartialCount=2", rep.Series)
	}

	byModel := map[string]reports.AgentUsageByModel{}
	for _, m := range rep.Summary.PerModel {
		byModel[m.Model] = m
	}
	if byModel["model-a"].PartialCount != 1 || math.Abs(byModel["model-a"].PartialRate-0.25) > 1e-9 || byModel["model-a"].AutoContinuedCount != 0 {
		t.Fatalf("model-a = %+v", byModel["model-a"])
	}
	if byModel["model-b"].PartialCount != 1 || math.Abs(byModel["model-b"].PartialRate-0.5) > 1e-9 || byModel["model-b"].AutoContinuedCount != 2 {
		t.Fatalf("model-b = %+v", byModel["model-b"])
	}

	byAgent := map[string]reports.AgentUsageByAgent{}
	for _, a := range rep.Summary.PerAgent {
		byAgent[a.AgentName] = a
	}
	if byAgent["backend-dev"].PartialCount != 1 || math.Abs(byAgent["backend-dev"].PartialRate-0.25) > 1e-9 || byAgent["backend-dev"].AutoContinuedCount != 0 {
		t.Fatalf("backend-dev = %+v", byAgent["backend-dev"])
	}
	if byAgent["frontend-dev"].PartialCount != 1 || math.Abs(byAgent["frontend-dev"].PartialRate-0.5) > 1e-9 || byAgent["frontend-dev"].AutoContinuedCount != 2 {
		t.Fatalf("frontend-dev = %+v", byAgent["frontend-dev"])
	}
}
