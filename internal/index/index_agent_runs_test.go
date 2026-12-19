// SPDX-License-Identifier: AGPL-3.0-or-later

package index

import (
	"testing"
	"time"
)

// TestAgentRunsTable_HasDriverProviderColumns verifies that a fresh index
// exposes the driver and provider columns added by the
// agent-logging-provider-driver migration (Milestone 1).
func TestAgentRunsTable_HasDriverProviderColumns(t *testing.T) {
	idx := openTestIndex(t)

	rows, err := idx.db.Query(`PRAGMA table_info(agent_runs)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	defer rows.Close()

	found := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scanning table_info row: %v", err)
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterating table_info rows: %v", err)
	}

	if !found["driver"] {
		t.Error("agent_runs missing 'driver' column")
	}
	if !found["provider"] {
		t.Error("agent_runs missing 'provider' column")
	}
}

// TestAgentRunsTable_ReopenIsIdempotent verifies that reopening an existing
// index (simulating a pre-existing DB predating this migration) does not
// error and does not rebuild/lose existing agent_runs rows.
func TestAgentRunsTable_ReopenIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	dbPath := dir + "/reopen.db"

	idx, err := Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("Open (first): %v", err)
	}
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID: "reopen-run-1", AgentName: "test-agent", Role: "developer",
		TargetPath: "lifecycle/ideas/reopen.md", StartedAt: time.Now(), Status: "done",
		Driver: "openai-compatible", Provider: "prov-a",
	}); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen the same DB — this re-runs ensureAgentRunsTable's idempotent
	// ALTER TABLE migrations against a DB that already has the columns.
	idx2, err := Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("Open (reopen): %v", err)
	}
	t.Cleanup(func() { idx2.Close() })

	row, err := idx2.GetAgentRun("reopen-run-1")
	if err != nil {
		t.Fatalf("GetAgentRun after reopen: %v", err)
	}
	if row == nil {
		t.Fatal("run row did not survive reopen")
	}
	if row.Driver != "openai-compatible" || row.Provider != "prov-a" {
		t.Errorf("driver/provider after reopen: got %q/%q, want openai-compatible/prov-a", row.Driver, row.Provider)
	}
}

// TestInsertAgentRun_DriverProviderRoundTrip verifies that Driver/Provider
// set at insert are returned unchanged by GetAgentRun, and that an empty
// provider round-trips as "" rather than panicking on a NULL scan.
func TestInsertAgentRun_DriverProviderRoundTrip(t *testing.T) {
	idx := openTestIndex(t)
	now := time.Now()

	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID: "rt-api-driver", AgentName: "test-agent", Role: "developer",
		TargetPath: "lifecycle/ideas/rt-api.md", StartedAt: now, Status: "running",
		Driver: "openai-compatible", Provider: "gemini-cloud",
	}); err != nil {
		t.Fatalf("InsertAgentRun (api driver): %v", err)
	}
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID: "rt-cli-driver", AgentName: "test-agent", Role: "developer",
		TargetPath: "lifecycle/ideas/rt-cli.md", StartedAt: now, Status: "running",
		Driver: "gemini-cli", Provider: "",
	}); err != nil {
		t.Fatalf("InsertAgentRun (cli driver): %v", err)
	}

	apiRow, err := idx.GetAgentRun("rt-api-driver")
	if err != nil {
		t.Fatalf("GetAgentRun (api driver): %v", err)
	}
	if apiRow == nil {
		t.Fatal("GetAgentRun (api driver) returned nil")
	}
	if apiRow.Driver != "openai-compatible" || apiRow.Provider != "gemini-cloud" {
		t.Errorf("api driver row: got driver=%q provider=%q, want openai-compatible/gemini-cloud", apiRow.Driver, apiRow.Provider)
	}

	cliRow, err := idx.GetAgentRun("rt-cli-driver")
	if err != nil {
		t.Fatalf("GetAgentRun (cli driver): %v", err)
	}
	if cliRow == nil {
		t.Fatal("GetAgentRun (cli driver) returned nil")
	}
	if cliRow.Driver != "gemini-cli" {
		t.Errorf("cli driver row: got driver=%q, want gemini-cli", cliRow.Driver)
	}
	if cliRow.Provider != "" {
		t.Errorf("cli driver row: got provider=%q, want empty string (not NULL panic)", cliRow.Provider)
	}

	// ListAgentRuns must expose the same fields as GetAgentRun.
	listed, err := idx.ListAgentRuns("", 0)
	if err != nil {
		t.Fatalf("ListAgentRuns: %v", err)
	}
	byID := map[string]*AgentRunRow{}
	for _, r := range listed {
		byID[r.RunID] = r
	}
	if r := byID["rt-api-driver"]; r == nil || r.Driver != "openai-compatible" || r.Provider != "gemini-cloud" {
		t.Errorf("ListAgentRuns api driver row: got %+v", r)
	}
	if r := byID["rt-cli-driver"]; r == nil || r.Driver != "gemini-cli" || r.Provider != "" {
		t.Errorf("ListAgentRuns cli driver row: got %+v", r)
	}
}

// TestAgentRun_DriverProviderImmutable verifies that no update path
// (SetAgentRunModel, UpdateAgentRunMetrics, UpdateAgentRun) mutates the
// driver/provider recorded at insert (FR-3), while model — the contrast
// case — is allowed to change.
func TestAgentRun_DriverProviderImmutable(t *testing.T) {
	idx := openTestIndex(t)
	now := time.Now()

	const runID = "immutable-run-1"
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID: runID, AgentName: "test-agent", Role: "developer",
		TargetPath: "lifecycle/ideas/immutable.md", StartedAt: now, Status: "running",
		Driver: "openai-compatible", Provider: "prov-a",
	}); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}

	if err := idx.SetAgentRunModel(runID, "model-x"); err != nil {
		t.Fatalf("SetAgentRunModel: %v", err)
	}
	if err := idx.UpdateAgentRunMetrics(runID, AgentRunMetrics{
		Model: "model-y", TotalCostUSD: 0.5, DurationApiMs: 100, NumTurns: 1,
		InputTokens: 10, OutputTokens: 20,
	}); err != nil {
		t.Fatalf("UpdateAgentRunMetrics: %v", err)
	}
	finishedAt := time.Now()
	if err := idx.UpdateAgentRun(&AgentRunRow{
		RunID: runID, Status: "done", FinishedAt: &finishedAt,
	}); err != nil {
		t.Fatalf("UpdateAgentRun: %v", err)
	}

	row, err := idx.GetAgentRun(runID)
	if err != nil {
		t.Fatalf("GetAgentRun: %v", err)
	}
	if row == nil {
		t.Fatal("GetAgentRun returned nil")
	}
	if row.Driver != "openai-compatible" {
		t.Errorf("driver mutated by update paths: got %q, want openai-compatible", row.Driver)
	}
	if row.Provider != "prov-a" {
		t.Errorf("provider mutated by update paths: got %q, want prov-a", row.Provider)
	}
	// Contrast: model IS allowed to change, proving the test actually
	// exercises the update paths rather than trivially passing.
	if row.Model == nil || *row.Model != "model-y" {
		t.Errorf("model: got %v, want model-y (UpdateAgentRunMetrics should have applied)", row.Model)
	}
	if row.Status != "done" {
		t.Errorf("status: got %q, want done", row.Status)
	}
}

// TestAgentRunsTable_HasMilestoneColumns verifies that all 5 BE-1 milestone
// columns exist on agent_runs and default to NULL on legacy rows.
func TestAgentRunsTable_HasMilestoneColumns(t *testing.T) {
	idx := openTestIndex(t)

	rows, err := idx.db.Query(`PRAGMA table_info(agent_runs)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	defer rows.Close()

	found := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scanning table_info row: %v", err)
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterating table_info rows: %v", err)
	}

	for _, col := range []string{
		"completion_status",
		"milestones_total",
		"milestones_completed",
		"milestones_remaining",
		"milestone_reports_json",
	} {
		if !found[col] {
			t.Errorf("agent_runs missing %q column", col)
		}
	}

	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID: "legacy-null-run", AgentName: "backend-developer", Role: "backend-developer",
		TargetPath: "lifecycle/backend-plans/plan.md", StartedAt: time.Now(), Status: "running",
	}); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}
	got, err := idx.GetAgentRun("legacy-null-run")
	if err != nil {
		t.Fatalf("GetAgentRun: %v", err)
	}
	if got.CompletionStatus != nil || got.MilestonesTotal != nil || len(got.MilestonesCompleted) != 0 || len(got.MilestonesRemaining) != 0 || len(got.MilestoneReports) != 0 {
		t.Errorf("expected nil/empty milestone fields on new row, got %+v", got)
	}
}

// TestRecordRunMilestone_IdempotentAndSurvivesReopen verifies milestone
// persistence, deduplication of completed milestones, preservation across
// UpdateAgentRun, and survival across DB reopen.
func TestRecordRunMilestone_IdempotentAndSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	dbPath := dir + "/milestones.db"

	idx, err := Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := idx.InsertAgentRun(&AgentRunRow{
		RunID: "ms-run-1", AgentName: "backend-developer", Role: "backend-developer",
		TargetPath: "lifecycle/backend-plans/mcp-interface-3-be.md", StartedAt: time.Now(), Status: "running",
	}); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}

	row, err := idx.RecordRunMilestone("ms-run-1", "BE-1", "BE-2", "schema ready", 3, []string{"BE-2", "BE-3"})
	if err != nil {
		t.Fatalf("RecordRunMilestone(BE-1): %v", err)
	}
	if row.MilestonesTotal == nil || *row.MilestonesTotal != 3 {
		t.Fatalf("MilestonesTotal = %v, want 3", row.MilestonesTotal)
	}
	if len(row.MilestonesCompleted) != 1 || row.MilestonesCompleted[0] != "BE-1" {
		t.Fatalf("MilestonesCompleted = %v, want [BE-1]", row.MilestonesCompleted)
	}
	if len(row.MilestonesRemaining) != 2 || row.MilestonesRemaining[0] != "BE-2" || row.MilestonesRemaining[1] != "BE-3" {
		t.Fatalf("MilestonesRemaining = %v, want [BE-2 BE-3]", row.MilestonesRemaining)
	}
	if len(row.MilestoneReports) != 1 || row.MilestoneReports[0].Milestone != "BE-1" || row.MilestoneReports[0].Next != "BE-2" {
		t.Fatalf("MilestoneReports = %+v", row.MilestoneReports)
	}

	// Duplicate BE-1 report must not duplicate milestones_completed.
	row, err = idx.RecordRunMilestone("ms-run-1", "BE-1", "BE-2", "re-verified", 3, []string{"BE-2", "BE-3"})
	if err != nil {
		t.Fatalf("RecordRunMilestone(BE-1 dup): %v", err)
	}
	if len(row.MilestonesCompleted) != 1 || row.MilestonesCompleted[0] != "BE-1" {
		t.Fatalf("MilestonesCompleted after dup = %v, want [BE-1]", row.MilestonesCompleted)
	}
	if len(row.MilestoneReports) != 2 {
		t.Fatalf("MilestoneReports len = %d, want 2", len(row.MilestoneReports))
	}

	// Second milestone BE-2.
	row, err = idx.RecordRunMilestone("ms-run-1", "BE-2", "BE-3", "core mcp", 3, []string{"BE-3"})
	if err != nil {
		t.Fatalf("RecordRunMilestone(BE-2): %v", err)
	}
	if len(row.MilestonesCompleted) != 2 || row.MilestonesCompleted[0] != "BE-1" || row.MilestonesCompleted[1] != "BE-2" {
		t.Fatalf("MilestonesCompleted = %v, want [BE-1 BE-2]", row.MilestonesCompleted)
	}
	if len(row.MilestonesRemaining) != 1 || row.MilestonesRemaining[0] != "BE-3" {
		t.Fatalf("MilestonesRemaining = %v, want [BE-3]", row.MilestonesRemaining)
	}

	// UpdateAgentRun with nil milestone fields must NOT clobber persisted milestones.
	fin := time.Now()
	if err := idx.UpdateAgentRun(&AgentRunRow{
		RunID: "ms-run-1", Status: "done", FinishedAt: &fin,
	}); err != nil {
		t.Fatalf("UpdateAgentRun: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	idx2, err := Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("Open (reopen): %v", err)
	}
	t.Cleanup(func() { idx2.Close() })

	reopened, err := idx2.GetAgentRun("ms-run-1")
	if err != nil || reopened == nil {
		t.Fatalf("GetAgentRun after reopen: row=%v err=%v", reopened, err)
	}
	if reopened.MilestonesTotal == nil || *reopened.MilestonesTotal != 3 {
		t.Errorf("reopened MilestonesTotal = %v, want 3", reopened.MilestonesTotal)
	}
	if len(reopened.MilestonesCompleted) != 2 || reopened.MilestonesCompleted[0] != "BE-1" || reopened.MilestonesCompleted[1] != "BE-2" {
		t.Errorf("reopened MilestonesCompleted = %v, want [BE-1 BE-2]", reopened.MilestonesCompleted)
	}
	if len(reopened.MilestonesRemaining) != 1 || reopened.MilestonesRemaining[0] != "BE-3" {
		t.Errorf("reopened MilestonesRemaining = %v, want [BE-3]", reopened.MilestonesRemaining)
	}
	if len(reopened.MilestoneReports) != 3 {
		t.Errorf("reopened MilestoneReports len = %d, want 3", len(reopened.MilestoneReports))
	}
}

// TestListAgentRunsFiltered verifies optional agent_name, status, target_path,
// and limit filters, descending started_at order, and non-nil empty slice.
func TestListAgentRunsFiltered(t *testing.T) {
	idx := openTestIndex(t)
	base := time.Now().Add(-10 * time.Minute)

	seed := []*AgentRunRow{
		{RunID: "r1", AgentName: "backend-developer", Role: "backend-developer", TargetPath: "lifecycle/backend-plans/a.md", StartedAt: base, Status: "done"},
		{RunID: "r2", AgentName: "frontend-developer", Role: "frontend-developer", TargetPath: "lifecycle/frontend-plans/a.md", StartedAt: base.Add(1 * time.Minute), Status: "failed"},
		{RunID: "r3", AgentName: "backend-developer", Role: "backend-developer", TargetPath: "lifecycle/backend-plans/b.md", StartedAt: base.Add(2 * time.Minute), Status: "running"},
	}
	for _, r := range seed {
		if err := idx.InsertAgentRun(r); err != nil {
			t.Fatalf("InsertAgentRun(%s): %v", r.RunID, err)
		}
	}

	byAgent, err := idx.ListAgentRunsFiltered("backend-developer", "", "", 0)
	if err != nil {
		t.Fatalf("ListAgentRunsFiltered(agent): %v", err)
	}
	if len(byAgent) != 2 || byAgent[0].RunID != "r3" || byAgent[1].RunID != "r1" {
		t.Errorf("byAgent = %+v, want [r3 r1]", byAgent)
	}

	byAgentAndStatus, err := idx.ListAgentRunsFiltered("backend-developer", "done", "", 0)
	if err != nil {
		t.Fatalf("ListAgentRunsFiltered(agent+status): %v", err)
	}
	if len(byAgentAndStatus) != 1 || byAgentAndStatus[0].RunID != "r1" {
		t.Errorf("byAgentAndStatus = %+v, want [r1]", byAgentAndStatus)
	}

	limited, err := idx.ListAgentRunsFiltered("", "", "", 2)
	if err != nil {
		t.Fatalf("ListAgentRunsFiltered(limit): %v", err)
	}
	if len(limited) != 2 || limited[0].RunID != "r3" || limited[1].RunID != "r2" {
		t.Errorf("limited = %+v, want [r3 r2]", limited)
	}

	empty, err := idx.ListAgentRunsFiltered("no-such-agent", "", "", 10)
	if err != nil {
		t.Fatalf("ListAgentRunsFiltered(empty): %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("empty = %#v, want non-nil empty slice", empty)
	}
}
