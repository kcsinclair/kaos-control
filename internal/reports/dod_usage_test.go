// SPDX-License-Identifier: AGPL-3.0-or-later

package reports

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/index"
)

func TestBuildAgentUsageReportPartialRunAggregation(t *testing.T) {
	root := t.TempDir()
	idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), root, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	// Empty range: PartialRate must be 0 (not NaN).
	emptyRep, err := BuildAgentUsageReport(idx, AgentUsageFilter{
		From:   base.Add(-24 * time.Hour),
		To:     base,
		Bucket: "day",
	})
	if err != nil {
		t.Fatalf("empty BuildAgentUsageReport: %v", err)
	}
	if math.IsNaN(emptyRep.Summary.Overall.PartialRate) || emptyRep.Summary.Overall.PartialRate != 0 {
		t.Fatalf("empty PartialRate = %v, want 0", emptyRep.Summary.Overall.PartialRate)
	}

	partial := "partial"
	complete := "complete"

	// 1. Legacy run (NULL completion_status) on sonnet.
	if err := idx.InsertAgentRun(&index.AgentRunRow{
		RunID:     "r1",
		AgentName: "backend-dev",
		Role:      "backend-developer",
		StartedAt: base,
		Status:    "done",
	}); err != nil {
		t.Fatal(err)
	}
	_ = idx.SetAgentRunModel("r1", "claude-sonnet")

	// 2. Partial run (auto_continue_count = 0) on sonnet.
	if err := idx.InsertAgentRun(&index.AgentRunRow{
		RunID:     "r2",
		AgentName: "backend-dev",
		Role:      "backend-developer",
		StartedAt: base.Add(10 * time.Minute),
		Status:    "running",
	}); err != nil {
		t.Fatal(err)
	}
	_ = idx.SetAgentRunModel("r2", "claude-sonnet")
	if err := idx.UpdateAgentRun(&index.AgentRunRow{
		RunID:            "r2",
		Status:           "done",
		CompletionStatus: &partial,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Auto-continued complete run (auto_continue_count = 1) on sonnet.
	if err := idx.InsertAgentRun(&index.AgentRunRow{
		RunID:             "r3",
		AgentName:         "backend-dev",
		Role:              "backend-developer",
		StartedAt:         base.Add(20 * time.Minute),
		Status:            "running",
		AutoContinueCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	_ = idx.SetAgentRunModel("r3", "claude-sonnet")
	if err := idx.UpdateAgentRun(&index.AgentRunRow{
		RunID:             "r3",
		Status:            "done",
		CompletionStatus:  &complete,
		AutoContinueCount: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Partial auto-continued run on opus for frontend-dev.
	if err := idx.InsertAgentRun(&index.AgentRunRow{
		RunID:             "r4",
		AgentName:         "frontend-dev",
		Role:              "frontend-developer",
		StartedAt:         base.Add(30 * time.Minute),
		Status:            "running",
		AutoContinueCount: 2,
	}); err != nil {
		t.Fatal(err)
	}
	_ = idx.SetAgentRunModel("r4", "claude-opus")
	if err := idx.UpdateAgentRun(&index.AgentRunRow{
		RunID:             "r4",
		Status:            "done",
		CompletionStatus:  &partial,
		AutoContinueCount: 2,
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := BuildAgentUsageReport(idx, AgentUsageFilter{
		From:   base.Add(-time.Hour),
		To:     base.Add(2 * time.Hour),
		Bucket: "day",
	})
	if err != nil {
		t.Fatalf("BuildAgentUsageReport: %v", err)
	}

	// Overall: 4 runs, 2 partial (50%), 2 auto-continued.
	ov := rep.Summary.Overall
	if ov.RunCount != 4 || ov.PartialCount != 2 || ov.AutoContinuedCount != 2 {
		t.Fatalf("overall counts = %+v, want runs=4 partial=2 autoContinued=2", ov)
	}
	if math.Abs(ov.PartialRate-0.5) > 1e-9 {
		t.Fatalf("overall PartialRate = %v, want 0.5", ov.PartialRate)
	}

	// Series bucket should record partial_count == 2.
	if len(rep.Series) != 1 || rep.Series[0].PartialCount != 2 {
		t.Fatalf("series = %+v, want 1 bucket with partial_count=2", rep.Series)
	}

	// Per-model checks.
	byModel := map[string]AgentUsageByModel{}
	for _, m := range rep.Summary.PerModel {
		byModel[m.Model] = m
	}
	if byModel["claude-opus"].PartialCount != 1 || byModel["claude-opus"].PartialRate != 1.0 || byModel["claude-opus"].AutoContinuedCount != 1 {
		t.Fatalf("unexpected opus stats: %+v", byModel["claude-opus"])
	}
	if byModel["claude-sonnet"].PartialCount != 1 || math.Abs(byModel["claude-sonnet"].PartialRate-(1.0/3.0)) > 1e-9 || byModel["claude-sonnet"].AutoContinuedCount != 1 {
		t.Fatalf("unexpected sonnet stats: %+v", byModel["claude-sonnet"])
	}

	// Per-agent checks.
	byAgent := map[string]AgentUsageByAgent{}
	for _, a := range rep.Summary.PerAgent {
		byAgent[a.AgentName] = a
	}
	if byAgent["backend-dev"].PartialCount != 1 || byAgent["backend-dev"].AutoContinuedCount != 1 {
		t.Fatalf("unexpected backend-dev stats: %+v", byAgent["backend-dev"])
	}
	if byAgent["frontend-dev"].PartialCount != 1 || byAgent["frontend-dev"].PartialRate != 1.0 {
		t.Fatalf("unexpected frontend-dev stats: %+v", byAgent["frontend-dev"])
	}
}
