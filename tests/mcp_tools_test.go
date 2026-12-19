// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

// Integration tests for all 17 MCP tools, workflow & role gates, in-run
// report_progress + WebSocket broadcasts, FR-23 agent scoping, FR-24 audit
// redaction, NFR-5 concurrency, and NFR-3 2,000-artifact latency benchmark
// (TEST-4 and TEST-5 of lifecycle/test-plans/mcp-interface-5-test.md).
package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/mcp"
)

// pauseQueue pauses the global work queue via HTTP API so queue_status and
// queue_work assertions remain deterministic without background dispatch races.
func (e *mcpTestEnv) pauseQueue(t *testing.T, bearerToken, reason string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"reason": reason})
	req, err := http.NewRequest(http.MethodPost, e.baseURL+"/api/queue/pause", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest pauseQueue: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/queue/pause: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /api/queue/pause status = %d, want 200 or 204; body=%s", resp.StatusCode, string(body))
	}
}

// ─── TEST-4.1: All 9 Read Tools (FR-5 through FR-13) ─────────────────────────

func TestMCPTools_ReadTools(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)
	client := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", poToken)
	client.initialize(t)

	t.Run("ListProjects", func(t *testing.T) {
		var projects []mcp.ProjectInfo
		client.callTool(t, "list_projects", map[string]any{}, &projects)
		found := false
		for _, p := range projects {
			if p.Name == env.projectName {
				found = true
				if p.HealthStatus != "ready" {
					t.Errorf("project %s health_status = %q, want ready", p.Name, p.HealthStatus)
				}
			}
		}
		if !found {
			t.Fatalf("list_projects did not include %q: %+v", env.projectName, projects)
		}
	})

	t.Run("ListArtifactsFilters", func(t *testing.T) {
		// Filter by type=requirement
		var reqs []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{"type": "requirement"}, &reqs)
		if len(reqs) != 1 || reqs[0].Path != "lifecycle/requirements/mcp-demo-2.md" {
			t.Errorf("filter type=requirement: got %+v", reqs)
		}

		// Filter by status=blocked
		var blocked []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{"status": "blocked"}, &blocked)
		if len(blocked) != 1 || blocked[0].Path != "lifecycle/ideas/blocked-q.md" {
			t.Errorf("filter status=blocked: got %+v", blocked)
		}

		// Filter by release=KC-Release6
		var relItems []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{"release": "KC-Release6"}, &relItems)
		if len(relItems) != 4 {
			t.Errorf("filter release=KC-Release6: got %d items (%+v), want 4", len(relItems), relItems)
		}

		// Filter by lineage=mcp-demo
		var linItems []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{"lineage": "mcp-demo"}, &linItems)
		if len(linItems) != 4 {
			t.Errorf("filter lineage=mcp-demo: got %d items (%+v), want 4", len(linItems), linItems)
		}

		// Combined filter: lineage=mcp-demo & status=approved
		var combined []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{"lineage": "mcp-demo", "status": "approved"}, &combined)
		if len(combined) != 1 || combined[0].Path != "lifecycle/backend-plans/mcp-demo-3-be.md" {
			t.Errorf("combined filter lineage+status: got %+v", combined)
		}
	})

	t.Run("GetArtifactAndSandboxSecurity", func(t *testing.T) {
		var det mcp.ArtifactDetail
		client.callTool(t, "get_artifact", map[string]any{"path": "lifecycle/ideas/mcp-demo.md"}, &det)
		if det.Frontmatter.Title != "MCP Demo Idea" || det.Frontmatter.Type != "idea" || det.Frontmatter.Status != "done" {
			t.Errorf("unexpected frontmatter: %+v", det.Frontmatter)
		}
		if !strings.Contains(det.RawFrontmatter, "lineage: mcp-demo") {
			t.Errorf("raw_frontmatter missing lineage: %q", det.RawFrontmatter)
		}
		if !strings.Contains(det.Body, "Exact body for MCP resource") {
			t.Errorf("body missing expected text: %q", det.Body)
		}
		if det.FileSHA == "" {
			t.Error("expected non-empty file_sha")
		}

		// Reject ../../etc/passwd traversal
		_, travTC := client.callToolRaw(t, "get_artifact", map[string]any{"path": "../../etc/passwd"})
		if !travTC.IsError {
			t.Fatalf("expected isError=true for traversal path, got: %s", toolResultText(travTC))
		}
		if !strings.Contains(strings.ToLower(toolResultText(travTC)), "path") && !strings.Contains(strings.ToLower(toolResultText(travTC)), "traversal") {
			t.Errorf("expected path security error for traversal, got: %s", toolResultText(travTC))
		}

		// Reject symlink pointing outside project root
		_, symTC := client.callToolRaw(t, "get_artifact", map[string]any{"path": "lifecycle/ideas/escape-link.md"})
		if !symTC.IsError {
			t.Fatalf("expected isError=true for symlink escape, got: %s", toolResultText(symTC))
		}
		symMsg := toolResultText(symTC)
		if strings.Contains(symMsg, "TOP-SECRET-OUTSIDE-PROJECT") {
			t.Fatal("outside file contents leaked in get_artifact error")
		}
		if !strings.Contains(strings.ToLower(symMsg), "path") && !strings.Contains(strings.ToLower(symMsg), "escape") && !strings.Contains(strings.ToLower(symMsg), "outside") {
			t.Errorf("expected path security error for symlink escape, got: %s", symMsg)
		}
	})

	t.Run("GetLineageChronologicalOrder", func(t *testing.T) {
		var lin mcp.LineageResult
		client.callTool(t, "get_lineage", map[string]any{"slug": "mcp-demo"}, &lin)
		wantPaths := []string{
			"lifecycle/ideas/mcp-demo.md",
			"lifecycle/requirements/mcp-demo-2.md",
			"lifecycle/backend-plans/mcp-demo-3-be.md",
			"lifecycle/frontend-plans/mcp-demo-4-fe.md",
		}
		if len(lin.Artifacts) != len(wantPaths) {
			t.Fatalf("get_lineage returned %d items (%+v), want %d", len(lin.Artifacts), lin.Artifacts, len(wantPaths))
		}
		for i, want := range wantPaths {
			if lin.Artifacts[i].Path != want {
				t.Errorf("lineage[%d].Path = %q, want %q (index=%d)", i, lin.Artifacts[i].Path, want, lin.Artifacts[i].Index)
			}
			if i > 0 && lin.Artifacts[i].Index < lin.Artifacts[i-1].Index {
				t.Errorf("lineage indices out of order: %d < %d", lin.Artifacts[i].Index, lin.Artifacts[i-1].Index)
			}
		}
	})

	t.Run("ListQuestions", func(t *testing.T) {
		var qs []mcp.ArtifactQuestions
		client.callTool(t, "list_questions", map[string]any{}, &qs)
		if len(qs) != 1 {
			t.Fatalf("list_questions returned %d artifacts (%+v), want 1", len(qs), qs)
		}
		q := qs[0]
		if q.Path != "lifecycle/ideas/blocked-q.md" {
			t.Errorf("question artifact path = %q, want lifecycle/ideas/blocked-q.md", q.Path)
		}
		if len(q.Assignees) != 1 || q.Assignees[0].Role != "product-owner" {
			t.Errorf("unexpected assignees: %+v", q.Assignees)
		}
		if len(q.Questions) != 2 {
			t.Fatalf("expected 2 open questions, got %d: %+v", len(q.Questions), q.Questions)
		}
		if q.Questions[0].Number != 1 || !strings.Contains(q.Questions[0].Text, "Bearer tokens") {
			t.Errorf("unexpected question 1: %+v", q.Questions[0])
		}
		if q.Questions[1].Number != 2 || !strings.Contains(q.Questions[1].Text, "redact secret keys") {
			t.Errorf("unexpected question 2: %+v", q.Questions[1])
		}
	})

	t.Run("ReleaseStatus", func(t *testing.T) {
		var rel mcp.ReleaseStatusResult
		client.callTool(t, "release_status", map[string]any{"release": "KC-Release6"}, &rel)
		if rel.Release.Title != "KC-Release6" || rel.Release.Status != "active" {
			t.Errorf("unexpected release metadata: %+v", rel.Release)
		}
		if rel.Counts.Total != 4 || rel.Counts.Done != 1 || rel.Counts.InProgress != 1 || rel.Counts.Blocked != 1 {
			t.Errorf("unexpected release counts: %+v (want total=4, done=1, in_progress=1, blocked=1)", rel.Counts)
		}
		if rel.Counts.CompletionPercent != 25 {
			t.Errorf("completion_percent = %v, want 25", rel.Counts.CompletionPercent)
		}
	})

	t.Run("QueueStatus", func(t *testing.T) {
		env.pauseQueue(t, poToken, "integration-check")
		var qs mcp.QueueStatusResult
		client.callTool(t, "queue_status", map[string]any{}, &qs)
		if !qs.Paused || qs.PauseReason != "integration-check" {
			t.Errorf("expected paused=true pause_reason=integration-check, got %+v", qs)
		}
		if qs.Running != nil || qs.PendingCount != 0 || qs.NextJob != nil {
			t.Errorf("expected empty queue before enqueue, got %+v", qs)
		}
	})

	t.Run("ListRunsAndGetRun", func(t *testing.T) {
		// limit=1
		var oneRun []mcp.RunSummary
		client.callTool(t, "list_runs", map[string]any{"limit": 1}, &oneRun)
		if len(oneRun) != 1 {
			t.Fatalf("list_runs(limit=1) returned %d runs, want 1", len(oneRun))
		}

		// agent filter
		var beRuns []mcp.RunSummary
		client.callTool(t, "list_runs", map[string]any{"agent": "backend-developer"}, &beRuns)
		if len(beRuns) != 1 || beRuns[0].RunID != env.seededRunID {
			t.Fatalf("list_runs(agent=backend-developer) got %+v", beRuns)
		}
		r := beRuns[0]
		if r.TargetArtifact != "lifecycle/backend-plans/mcp-demo-3-be.md" || r.Status != "complete" || r.DurationSeconds <= 0 || r.CostUSD == nil || *r.CostUSD != 0.42 {
			t.Errorf("unexpected RunSummary fields: %+v", r)
		}

		// get_run detailed verification
		var det mcp.RunDetail
		client.callTool(t, "get_run", map[string]any{"run_id": env.seededRunID}, &det)
		if det.ResultText != "All backend milestones completed successfully" {
			t.Errorf("get_run result_text = %q", det.ResultText)
		}
		if len(det.MilestonesCompleted) != 2 || det.MilestonesCompleted[0] != "BE-1" || det.MilestonesCompleted[1] != "BE-2" {
			t.Errorf("get_run milestones_completed = %v", det.MilestonesCompleted)
		}
		if len(det.MilestonesRemaining) != 0 {
			t.Errorf("get_run milestones_remaining = %v, want []", det.MilestonesRemaining)
		}
		if len(det.ArtifactsProduced) != 1 || det.ArtifactsProduced[0] != "lifecycle/docs/backend-note.md" {
			t.Errorf("get_run artifacts_produced = %v", det.ArtifactsProduced)
		}
		if len(det.Commits) == 0 || !strings.Contains(det.Commits[0].Message, "implement backend milestone") {
			t.Errorf("get_run commits = %+v, expected Backend Bot commit", det.Commits)
		}
		if len(det.DeniedToolCalls) != 1 || det.DeniedToolCalls[0]["tool"] != "Bash" {
			t.Errorf("get_run denied_tool_calls = %+v", det.DeniedToolCalls)
		}
	})
}

// ─── TEST-4.2: Write Tools & Workflow/Role Gates (FR-14 through FR-20) ───────

func TestMCPTools_WriteToolsAndGates(t *testing.T) {
	env := startMCPEnv(t)
	poClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", env.tokenFor(t, env.poEmail))
	approverClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", env.tokenFor(t, env.approverEmail))
	analystClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", env.tokenFor(t, env.analystEmail))
	qaClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", env.tokenFor(t, env.qaEmail))
	viewerClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", env.tokenFor(t, env.viewerEmail))

	poToken := env.tokenFor(t, env.poEmail)

	t.Run("CreateIdeaCollisionAndRoleGate", func(t *testing.T) {
		// Unprivileged viewer is rejected without creating a file.
		_, viewTC := viewerClient.callToolRaw(t, "create_idea", map[string]any{
			"title": "Viewer Forbidden Idea",
			"body":  "Should never be written.",
		})
		if !viewTC.IsError {
			t.Fatal("expected viewer create_idea to return isError=true")
		}
		if _, err := os.Stat(filepath.Join(env.projectRoot, "lifecycle", "ideas", "viewer-forbidden-idea.md")); !os.IsNotExist(err) {
			t.Fatal("viewer create_idea wrote a file to disk despite rejection")
		}

		// Authorised caller creates first idea.
		var created1 mcp.CreateIdeaResult
		poClient.callTool(t, "create_idea", map[string]any{
			"title":    "Realtime Telemetry",
			"body":     "Stream live metrics over WebSockets.",
			"labels":   []string{"telemetry", "mcp"},
			"priority": "high",
			"status":   "draft",
		}, &created1)
		if created1.Path != "lifecycle/ideas/realtime-telemetry.md" || created1.Slug != "realtime-telemetry" {
			t.Fatalf("unexpected first create_idea result: %+v", created1)
		}

		// Verify file on disk AND indexed via get_artifact (index-is-a-cache).
		diskRaw, err := os.ReadFile(filepath.Join(env.projectRoot, filepath.FromSlash(created1.Path)))
		if err != nil {
			t.Fatalf("created idea missing on disk: %v", err)
		}
		if !strings.Contains(string(diskRaw), "Stream live metrics over WebSockets.") {
			t.Errorf("created idea disk content missing body:\n%s", string(diskRaw))
		}
		var fetched mcp.ArtifactDetail
		poClient.callTool(t, "get_artifact", map[string]any{"path": created1.Path}, &fetched)
		if fetched.Frontmatter.Title != "Realtime Telemetry" || fetched.Frontmatter.Priority != "high" {
			t.Errorf("indexed artifact mismatch: %+v", fetched.Frontmatter)
		}

		// Duplicate title avoids slug collision (-2.md).
		var created2 mcp.CreateIdeaResult
		poClient.callTool(t, "create_idea", map[string]any{
			"title": "Realtime Telemetry",
			"body":  "Second distinct idea with same title.",
		}, &created2)
		if created2.Path != "lifecycle/ideas/realtime-telemetry-2.md" || created2.Slug != "realtime-telemetry-2" {
			t.Fatalf("expected collision avoidance path realtime-telemetry-2.md, got: %+v", created2)
		}
		if _, err := os.Stat(filepath.Join(env.projectRoot, filepath.FromSlash(created2.Path))); err != nil {
			t.Fatalf("second idea missing on disk: %v", err)
		}
	})

	t.Run("AnswerQuestionPartialAndAutoUnblock", func(t *testing.T) {
		qPath := "lifecycle/ideas/blocked-q.md"
		qDiskPath := filepath.Join(env.projectRoot, filepath.FromSlash(qPath))
		beforeDisk, err := os.ReadFile(qDiskPath)
		if err != nil {
			t.Fatalf("ReadFile blocked-q.md: %v", err)
		}

		// Non-product-owner caller (analyst) is rejected without mutating disk.
		_, denyTC := analystClient.callToolRaw(t, "answer_question", map[string]any{
			"path":            qPath,
			"question_number": 1,
			"answer":          "Unauthorized answer",
		})
		if !denyTC.IsError {
			t.Fatal("expected non-PO answer_question to be rejected")
		}
		afterDeny, _ := os.ReadFile(qDiskPath)
		if !bytes.Equal(beforeDisk, afterDeny) {
			t.Fatal("rejected answer_question mutated disk file")
		}

		// Answer question 1: stays blocked, keeps ## Open Questions, writes blockquote.
		var ans1 mcp.AnswerQuestionResult
		poClient.callTool(t, "answer_question", map[string]any{
			"path":            qPath,
			"question_number": 1,
			"answer":          "Yes, strictly Bearer tokens for HTTP MCP.",
		}, &ans1)
		if ans1.Resolved || ans1.Status != "blocked" {
			t.Errorf("after Q1 expected resolved=false status=blocked, got %+v", ans1)
		}
		disk1, _ := os.ReadFile(qDiskPath)
		if !strings.Contains(string(disk1), "> Yes, strictly Bearer tokens for HTTP MCP.") {
			t.Errorf("Q1 blockquote missing on disk:\n%s", string(disk1))
		}
		if !strings.Contains(string(disk1), "## Open Questions") {
			t.Errorf("Q1 should keep ## Open Questions heading:\n%s", string(disk1))
		}

		// Verify list_questions shows partial answer on Q1.
		var partialQs []mcp.ArtifactQuestions
		poClient.callTool(t, "list_questions", map[string]any{}, &partialQs)
		if len(partialQs) != 1 || !strings.Contains(partialQs[0].Questions[0].Answer, "Bearer tokens") {
			t.Errorf("expected partial answer in list_questions, got %+v", partialQs)
		}

		// Answer question 2: renames heading to ## Resolved Questions & auto-unblocks to draft.
		var ans2 mcp.AnswerQuestionResult
		poClient.callTool(t, "answer_question", map[string]any{
			"path":            qPath,
			"question_number": 2,
			"answer":          "Yes, all secret keys must be replaced with [REDACTED].",
		}, &ans2)
		if !ans2.Resolved || ans2.Status != "draft" {
			t.Errorf("after Q2 expected resolved=true status=draft, got %+v", ans2)
		}
		disk2, _ := os.ReadFile(qDiskPath)
		disk2Str := string(disk2)
		if !strings.Contains(disk2Str, "> Yes, all secret keys must be replaced with [REDACTED].") {
			t.Errorf("Q2 blockquote missing on disk:\n%s", disk2Str)
		}
		if !strings.Contains(disk2Str, "## Resolved Questions") || strings.Contains(disk2Str, "## Open Questions") {
			t.Errorf("expected ## Resolved Questions heading after final answer:\n%s", disk2Str)
		}
		if !strings.Contains(disk2Str, "status: draft") {
			t.Errorf("expected status: draft on disk after auto-unblock:\n%s", disk2Str)
		}

		// Verify SQLite index reflects status=draft too.
		var indexed []mcp.ArtifactSummary
		poClient.callTool(t, "list_artifacts", map[string]any{"lineage": "blocked-q"}, &indexed)
		if len(indexed) != 1 || indexed[0].Status != "draft" {
			t.Errorf("expected indexed status=draft after auto-unblock, got %+v", indexed)
		}
	})

	t.Run("SetStatusWorkflowAndRequiredPlanGates", func(t *testing.T) {
		// 1. Valid role transition: analyst moves status-target.md draft -> clarifying.
		targetPath := "lifecycle/ideas/status-target.md"
		var setRes mcp.SetStatusResult
		analystClient.callTool(t, "set_status", map[string]any{
			"path":   targetPath,
			"status": "clarifying",
			"note":   "analyst starting clarification",
		}, &setRes)
		if setRes.From != "draft" || setRes.To != "clarifying" {
			t.Errorf("unexpected set_status result: %+v", setRes)
		}
		// Check disk, index, and git commit.
		diskRaw, _ := os.ReadFile(filepath.Join(env.projectRoot, filepath.FromSlash(targetPath)))
		if !strings.Contains(string(diskRaw), "status: clarifying") {
			t.Errorf("disk frontmatter not updated to clarifying:\n%s", string(diskRaw))
		}
		var idxCheck []mcp.ArtifactSummary
		poClient.callTool(t, "list_artifacts", map[string]any{"lineage": "status-target"}, &idxCheck)
		if len(idxCheck) != 1 || idxCheck[0].Status != "clarifying" {
			t.Errorf("SQLite index not updated to clarifying: %+v", idxCheck)
		}
		gitLogCmd := exec.Command("git", "log", "-1", "--pretty=%B")
		gitLogCmd.Dir = env.projectRoot
		gitOut, err := gitLogCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git log: %v", err)
		}
		if !strings.Contains(string(gitOut), "clarifying") {
			t.Errorf("latest git commit does not reference transition to clarifying: %q", string(gitOut))
		}

		// 2. Required-plans gate violation: planning -> in-development on mcp-demo-2.md
		//    (plan-backend is approved, plan-frontend is draft, plan-test is missing).
		reqPath := "lifecycle/requirements/mcp-demo-2.md"
		reqDiskPath := filepath.Join(env.projectRoot, filepath.FromSlash(reqPath))
		beforeReqDisk, _ := os.ReadFile(reqDiskPath)

		// Non-PO approver (roles: [analyst, approver]) hits required_plans gate.
		_, gateTC := approverClient.callToolRaw(t, "set_status", map[string]any{
			"path":   reqPath,
			"status": "in-development",
		})
		if !gateTC.IsError {
			t.Fatalf("expected required-plans gate violation, got success: %s", toolResultText(gateTC))
		}
		gateMsg := toolResultText(gateTC)
		if !strings.Contains(gateMsg, "plan-frontend") || !strings.Contains(gateMsg, "plan-test") {
			t.Errorf("gate error should name missing plan types (plan-frontend, plan-test), got: %s", gateMsg)
		}
		afterGateDisk, _ := os.ReadFile(reqDiskPath)
		if !bytes.Equal(beforeReqDisk, afterGateDisk) {
			t.Fatal("gate-rejected set_status mutated disk")
		}

		// 3. Disallowed role transition: qa cannot transition draft/clarifying -> done.
		_, roleTC := qaClient.callToolRaw(t, "set_status", map[string]any{
			"path":   targetPath,
			"status": "done",
		})
		if !roleTC.IsError {
			t.Fatal("expected disallowed role transition by qa to return isError=true")
		}
		// Analyst without approver role cannot transition planning -> in-development either.
		_, analystRoleTC := analystClient.callToolRaw(t, "set_status", map[string]any{
			"path":   reqPath,
			"status": "in-development",
		})
		if !analystRoleTC.IsError {
			t.Fatal("expected analyst without approver role to be rejected for planning -> in-development")
		}
	})

	t.Run("QueueWorkInferDuplicateAndRoleGate", func(t *testing.T) {
		env.pauseQueue(t, poToken, "queue-work-test")

		// Role check: qa cannot queue an idea (requires analyst or product-owner).
		_, qaQueueTC := qaClient.callToolRaw(t, "queue_work", map[string]any{
			"path": "lifecycle/ideas/queue-target.md",
		})
		if !qaQueueTC.IsError {
			t.Fatal("expected qa queue_work on idea to be rejected")
		}

		// Authorised analyst omits agent -> inferred as requirements-analyst.
		var qRes mcp.QueueWorkResult
		analystClient.callTool(t, "queue_work", map[string]any{
			"path": "lifecycle/ideas/queue-target.md",
		}, &qRes)
		if qRes.ID == "" || qRes.Agent != "requirements-analyst" || qRes.Path != "lifecycle/ideas/queue-target.md" {
			t.Fatalf("unexpected queue_work result: %+v", qRes)
		}

		// Visible in queue_status.
		var qs mcp.QueueStatusResult
		poClient.callTool(t, "queue_status", map[string]any{}, &qs)
		if qs.PendingCount != 1 || qs.NextJob == nil || qs.NextJob.Agent != "requirements-analyst" {
			t.Errorf("queue_status did not reflect enqueued job: %+v", qs)
		}

		// Duplicate active enqueue is rejected.
		_, dupTC := analystClient.callToolRaw(t, "queue_work", map[string]any{
			"path": "lifecycle/ideas/queue-target.md",
		})
		if !dupTC.IsError {
			t.Fatalf("expected duplicate queue_work to return isError=true, got: %s", toolResultText(dupTC))
		}
	})

	t.Run("StartRunAndKillRunRoleGates", func(t *testing.T) {
		// FR-18: analyst and qa are denied start_run.
		_, anTC := analystClient.callToolRaw(t, "start_run", map[string]any{
			"agent": "requirements-analyst",
			"path":  "lifecycle/ideas/status-target.md",
		})
		if !anTC.IsError {
			t.Fatal("expected analyst start_run to be rejected (FR-18)")
		}
		_, qaTC := qaClient.callToolRaw(t, "start_run", map[string]any{
			"agent": "requirements-analyst",
			"path":  "lifecycle/ideas/status-target.md",
		})
		if !qaTC.IsError {
			t.Fatal("expected qa start_run to be rejected (FR-18)")
		}

		// Authorised approver/PO succeeds with fast shell-stub agent.
		var fastRun mcp.StartRunResult
		approverClient.callTool(t, "start_run", map[string]any{
			"agent": "requirements-analyst",
			"path":  "lifecycle/ideas/status-target.md",
		}, &fastRun)
		if fastRun.RunID == "" || fastRun.Agent != "requirements-analyst" {
			t.Fatalf("unexpected start_run result: %+v", fastRun)
		}

		// Start long-running frontend-developer (sleep 30) to test kill_run.
		var longRun mcp.StartRunResult
		poClient.callTool(t, "start_run", map[string]any{
			"agent": "frontend-developer",
			"path":  "lifecycle/frontend-plans/kill-target-4-fe.md",
		}, &longRun)
		if longRun.RunID == "" {
			t.Fatal("expected non-empty run_id for long-running frontend-developer")
		}

		// Unprivileged viewer & qa are rejected on kill_run.
		_, viewKillTC := viewerClient.callToolRaw(t, "kill_run", map[string]any{"run_id": longRun.RunID})
		if !viewKillTC.IsError {
			t.Fatal("expected viewer kill_run to be rejected")
		}
		_, qaKillTC := qaClient.callToolRaw(t, "kill_run", map[string]any{"run_id": longRun.RunID})
		if !qaKillTC.IsError {
			t.Fatal("expected qa kill_run on frontend-developer run to be rejected")
		}

		// Authorised PO kills the active run.
		var killRes mcp.KillRunResult
		poClient.callTool(t, "kill_run", map[string]any{
			"run_id": longRun.RunID,
			"reason": "integration test cancellation",
		}, &killRes)
		if !killRes.OK || killRes.Status != "killed" {
			t.Fatalf("unexpected kill_run result: %+v", killRes)
		}

		// Poll get_run to verify status becomes killed.
		deadline := time.Now().Add(5 * time.Second)
		killedObserved := false
		for time.Now().Before(deadline) {
			var det mcp.RunDetail
			poClient.callTool(t, "get_run", map[string]any{"run_id": longRun.RunID}, &det)
			if det.Status == "killed" {
				killedObserved = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !killedObserved {
			t.Fatalf("run %s did not reach status=killed within timeout", longRun.RunID)
		}
	})

	t.Run("RaiseDefectDiskAndIndex", func(t *testing.T) {
		var defRes mcp.RaiseDefectResult
		qaClient.callTool(t, "raise_defect", map[string]any{
			"title":            "SSE Stream Drops Keepalive",
			"description":      "Reproduce by holding SSE open past proxy timeout.",
			"from_run_id":      env.seededRunID,
			"related_artifact": "lifecycle/backend-plans/mcp-demo-3-be.md",
			"severity":         "high",
		}, &defRes)
		if !strings.HasPrefix(defRes.Path, "lifecycle/defects/") {
			t.Fatalf("expected defect under lifecycle/defects/, got %q", defRes.Path)
		}

		// Verify on disk.
		diskRaw, err := os.ReadFile(filepath.Join(env.projectRoot, filepath.FromSlash(defRes.Path)))
		if err != nil {
			t.Fatalf("raised defect missing on disk: %v", err)
		}
		diskStr := string(diskRaw)
		if !strings.Contains(diskStr, env.seededRunID) ||
			!strings.Contains(diskStr, "lifecycle/backend-plans/mcp-demo-3-be.md") ||
			!strings.Contains(diskStr, "priority: high") {
			t.Errorf("defect disk content missing expected links/severity:\n%s", diskStr)
		}

		// Verify visible in list_artifacts(type=defect).
		var defects []mcp.ArtifactSummary
		poClient.callTool(t, "list_artifacts", map[string]any{"type": "defect"}, &defects)
		found := false
		for _, d := range defects {
			if d.Path == defRes.Path && d.Priority == "high" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("raised defect %q not found in list_artifacts(type=defect): %+v", defRes.Path, defects)
		}
	})
}

// ─── TEST-4.3: In-Run report_progress, WS Broadcast & FR-23 Agent Scoping ────

func TestMCPTools_ReportProgressAndAgentScoping(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)
	poClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", poToken)

	// 1. Human caller calling report_progress outside an active run must fail.
	_, humanProgTC := poClient.callToolRaw(t, "report_progress", map[string]any{
		"milestone": "BE-1",
	})
	if !humanProgTC.IsError {
		t.Fatalf("expected human caller report_progress to fail with isError=true, got: %s", toolResultText(humanProgTC))
	}

	// 2. Subscribe a real WebSocket client to /api/p/{project}/ws.
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer wsCancel()
	wsURL := "ws" + strings.TrimPrefix(env.baseURL, "http") + "/api/p/" + env.projectName + "/ws"
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + poToken},
		},
	})
	if err != nil {
		t.Fatalf("websocket.Dial %s: %v", wsURL, err)
	}
	defer wsConn.CloseNow()

	wsEvents := make(chan hub.Event, 64)
	go func() {
		for {
			_, data, err := wsConn.Read(wsCtx)
			if err != nil {
				return
			}
			var ev hub.Event
			if json.Unmarshal(data, &ev) == nil {
				wsEvents <- ev
			}
		}
	}()

	// 3. Start gated backend-developer run so it stays active while we test in-run MCP.
	var startRes mcp.StartRunResult
	poClient.callTool(t, "start_run", map[string]any{
		"agent": "backend-developer",
		"path":  "lifecycle/backend-plans/run-target-3-be.md",
	}, &startRes)
	if startRes.RunID == "" {
		t.Fatal("expected non-empty run_id for gated backend-developer run")
	}
	t.Cleanup(func() {
		_ = os.WriteFile(env.gateFile, []byte("go"), 0o644)
	})

	// Capture per-run KAOS_CONTROL_RUN_SECRET written by the running shell-stub.
	var runSecret string
	envDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(envDeadline) {
		if b, err := os.ReadFile(env.envDumpFile); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if k, v, ok := strings.Cut(line, "="); ok && k == "KAOS_CONTROL_RUN_SECRET" && v != "" {
					runSecret = v
					break
				}
			}
			if runSecret != "" {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if runSecret == "" {
		t.Fatal("failed to capture KAOS_CONTROL_RUN_SECRET from running shell-stub agent")
	}

	// 4. Open a real stdio MCP session authenticated with the active run's env vars.
	agentSess := startMCPStdioSession(t, "", env.mcpEnv(map[string]string{
		"KAOS_CONTROL_RUN_ID":     startRes.RunID,
		"KAOS_CONTROL_RUN_SECRET": runSecret,
		"KAOS_CONTROL_PROJECT":    env.projectName,
	}))

	// Active agent CAN call read tools.
	var arts []mcp.ArtifactSummary
	agentSess.callTool("list_artifacts", map[string]any{"type": "plan-backend"}, &arts)
	if len(arts) == 0 {
		t.Fatal("active agent expected to read artifacts via list_artifacts")
	}

	// Active agent CAN call report_progress.
	var progOut mcp.ReportProgressResult
	agentSess.callTool("report_progress", map[string]any{
		"milestone": "BE-1",
		"next":      "BE-2",
		"note":      "schema done",
	}, &progOut)
	if progOut.RunID != startRes.RunID || progOut.Milestone != "BE-1" || progOut.Next != "BE-2" {
		t.Fatalf("unexpected report_progress result: %+v", progOut)
	}
	if len(progOut.MilestonesCompleted) != 1 || progOut.MilestonesCompleted[0] != "BE-1" {
		t.Errorf("expected milestones_completed=[BE-1], got %v", progOut.MilestonesCompleted)
	}
	if len(progOut.MilestonesRemaining) != 1 || progOut.MilestonesRemaining[0] != "BE-2" {
		t.Errorf("expected milestones_remaining=[BE-2], got %v", progOut.MilestonesRemaining)
	}

	// Verify agent.milestone_update WebSocket broadcast arrives within 1s.
	sawMilestoneWS := false
	wsTimer := time.NewTimer(1 * time.Second)
	defer wsTimer.Stop()
	for !sawMilestoneWS {
		select {
		case ev := <-wsEvents:
			if ev.Type == "agent.milestone_update" {
				b, _ := json.Marshal(ev.Payload)
				if strings.Contains(string(b), startRes.RunID) && strings.Contains(string(b), "BE-1") {
					sawMilestoneWS = true
				}
			}
		case <-wsTimer.C:
			t.Fatal("timed out (1s) waiting for agent.milestone_update WebSocket event")
		}
	}

	// Verify agent_runs row updated via get_run.
	var runDet mcp.RunDetail
	poClient.callTool(t, "get_run", map[string]any{"run_id": startRes.RunID}, &runDet)
	if len(runDet.MilestonesCompleted) != 1 || runDet.MilestonesCompleted[0] != "BE-1" {
		t.Errorf("get_run milestones_completed = %v, want [BE-1]", runDet.MilestonesCompleted)
	}
	if len(runDet.MilestonesRemaining) != 1 || runDet.MilestonesRemaining[0] != "BE-2" {
		t.Errorf("get_run milestones_remaining = %v, want [BE-2]", runDet.MilestonesRemaining)
	}
	if len(runDet.MilestoneReports) == 0 || runDet.MilestoneReports[0].Note != "schema done" {
		t.Errorf("get_run milestone_reports missing note 'schema done': %+v", runDet.MilestoneReports)
	}

	// Active agent CAN call raise_defect.
	var agentDef mcp.RaiseDefectResult
	agentSess.callTool("raise_defect", map[string]any{
		"title":            "Agent Discovered Migration Edge Case",
		"description":      "Found during BE-1 verification.",
		"from_run_id":      startRes.RunID,
		"related_artifact": "lifecycle/backend-plans/run-target-3-be.md",
		"severity":         "medium",
	}, &agentDef)
	if !strings.HasPrefix(agentDef.Path, "lifecycle/defects/") {
		t.Errorf("agent raise_defect unexpected path: %q", agentDef.Path)
	}

	// FR-23: Active agent MUST BE DENIED set_status(done), set_status(approved),
	// kill_run, start_run, and queue_work for a third-party agent.
	deniedCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"SetStatusDone", "set_status", map[string]any{"path": "lifecycle/backend-plans/run-target-3-be.md", "status": "done"}},
		{"SetStatusApproved", "set_status", map[string]any{"path": "lifecycle/backend-plans/run-target-3-be.md", "status": "approved"}},
		{"KillRun", "kill_run", map[string]any{"run_id": startRes.RunID}},
		{"StartRun", "start_run", map[string]any{"agent": "requirements-analyst", "path": "lifecycle/ideas/status-target.md"}},
		{"QueueWorkOtherAgent", "queue_work", map[string]any{"path": "lifecycle/frontend-plans/kill-target-4-fe.md", "agent": "frontend-developer"}},
	}
	for _, dc := range deniedCases {
		_, tc := agentSess.callToolRaw(dc.tool, dc.args)
		if !tc.IsError {
			t.Errorf("FR-23: active agent should be DENIED %s (%s), got success: %s", dc.name, dc.tool, toolResultText(tc))
		}
	}

	code, stdout, stderr := agentSess.closeAndWait()
	if code != 0 {
		t.Fatalf("agent stdio session exit code = %d, want 0; stderr=%s", code, stderr)
	}
	if strings.Contains(stdout, runSecret) || strings.Contains(stderr, runSecret) {
		t.Fatal("KAOS_CONTROL_RUN_SECRET leaked into stdio stdout/stderr")
	}

	// Release gated agent run and confirm per-run secret returns HTTP 401 once run ends.
	if err := os.WriteFile(env.gateFile, []byte("go"), 0o644); err != nil {
		t.Fatalf("write gateFile: %v", err)
	}
	finishDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(finishDeadline) {
		var d mcp.RunDetail
		poClient.callTool(t, "get_run", map[string]any{"run_id": startRes.RunID}, &d)
		if d.RunStatus != "running" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	postFinishClient := newMCPHTTPClient(env.baseURL+"/mcp", runSecret)
	postFinishClient.headers["X-Kaos-Run-Id"] = startRes.RunID
	status, _, _ := postFinishClient.rawPost(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "report_progress", "arguments": map[string]any{"milestone": "BE-2"}},
	})
	if status != http.StatusUnauthorized {
		t.Errorf("expected HTTP 401 for per-run secret after run completion, got %d", status)
	}
}

// ─── TEST-4.4: Audit Trail Redaction (FR-24) & Concurrency (NFR-5) ───────────

func TestMCPTools_AuditTrailAndConcurrency(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)
	poClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", poToken)
	viewerClient := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", env.tokenFor(t, env.viewerEmail))

	t.Run("AuditTrailAndSecretRedaction", func(t *testing.T) {
		const secretSentinel1 = "top-secret-bearer-sentinel-987654"
		const secretSentinel2 = "super-secret-api-key-123456"

		// 1. HTTP write call carrying sensitive extra keys -> outcome: success, redacted.
		var created mcp.CreateIdeaResult
		poClient.callTool(t, "create_idea", map[string]any{
			"title":   "Audited HTTP Idea",
			"body":    "Verify audit entry over HTTP.",
			"token":   secretSentinel1,
			"api_key": secretSentinel2,
		}, &created)

		// 2. HTTP rejected write call -> outcome: rejected.
		_, rejTC := viewerClient.callToolRaw(t, "create_idea", map[string]any{
			"title":    "Rejected Audit Idea",
			"body":     "Viewer cannot create ideas.",
			"password": secretSentinel1,
		})
		if !rejTC.IsError {
			t.Fatal("expected viewer create_idea to fail")
		}

		// 3. stdio write call -> transport: stdio, outcome: success.
		stdioSess := startMCPStdioSession(t, "", env.mcpEnv(nil), "--project", env.projectName)
		var stdioCreated mcp.CreateIdeaResult
		stdioSess.callTool("create_idea", map[string]any{
			"title":  "Audited Stdio Idea",
			"body":   "Verify audit entry over stdio.",
			"secret": secretSentinel2,
		}, &stdioCreated)
		if code, _, stderr := stdioSess.closeAndWait(); code != 0 {
			t.Fatalf("stdio audit session exit=%d stderr=%s", code, stderr)
		}

		// Query GET /api/p/{project}/feed?types=mcp_tool_call
		req, _ := http.NewRequest(http.MethodGet, env.baseURL+"/api/p/"+env.projectName+"/feed?types=mcp_tool_call&limit=50", nil)
		req.Header.Set("Authorization", "Bearer "+poToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET feed: %v", err)
		}
		defer resp.Body.Close()
		bodyBytes, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET feed status = %d; body=%s", resp.StatusCode, string(bodyBytes))
		}

		if strings.Contains(string(bodyBytes), secretSentinel1) || strings.Contains(string(bodyBytes), secretSentinel2) {
			t.Fatalf("secret sentinel leaked in /feed audit response:\n%s", string(bodyBytes))
		}
		srvLogs := env.srvStderr.String()
		if strings.Contains(srvLogs, secretSentinel1) || strings.Contains(srvLogs, secretSentinel2) {
			t.Fatal("secret sentinel leaked in daemon stderr logs")
		}
		if !strings.Contains(srvLogs, "mcp.audit") {
			t.Error("expected structured mcp.audit records in daemon stderr logs")
		}

		var feed struct {
			Events []index.EventRow `json:"events"`
		}
		if err := json.Unmarshal(bodyBytes, &feed); err != nil {
			t.Fatalf("unmarshal feed: %v", err)
		}
		if len(feed.Events) < 3 {
			t.Fatalf("expected at least 3 mcp_tool_call audit events, got %d", len(feed.Events))
		}

		var sawHTTPSuccess, sawHTTPRejected, sawStdioSuccess bool
		for _, ev := range feed.Events {
			if ev.EventType != "mcp_tool_call" || ev.PayloadJSON == nil {
				continue
			}
			var entry mcp.AuditEntry
			if err := json.Unmarshal([]byte(*ev.PayloadJSON), &entry); err != nil {
				t.Errorf("unmarshal audit payload: %v", err)
				continue
			}
			if _, err := time.Parse(time.RFC3339, entry.Timestamp); err != nil {
				t.Errorf("audit timestamp %q is not valid RFC3339: %v", entry.Timestamp, err)
			}
			if entry.Caller == "" || entry.Tool == "" {
				t.Errorf("audit entry missing caller or tool: %+v", entry)
			}

			switch {
			case entry.Tool == "create_idea" && entry.Transport == "http" && entry.Outcome == "success" && entry.Arguments["title"] == "Audited HTTP Idea":
				if entry.Arguments["token"] != mcp.RedactedPlaceholder || entry.Arguments["api_key"] != mcp.RedactedPlaceholder {
					t.Errorf("expected token/api_key to be [REDACTED], got %+v", entry.Arguments)
				}
				sawHTTPSuccess = true
			case entry.Tool == "create_idea" && entry.Transport == "http" && entry.Outcome == "rejected" && entry.Arguments["title"] == "Rejected Audit Idea":
				if entry.Arguments["password"] != mcp.RedactedPlaceholder {
					t.Errorf("expected password to be [REDACTED], got %+v", entry.Arguments)
				}
				sawHTTPRejected = true
			case entry.Tool == "create_idea" && entry.Transport == "stdio" && entry.Outcome == "success" && entry.Arguments["title"] == "Audited Stdio Idea":
				if entry.Arguments["secret"] != mcp.RedactedPlaceholder {
					t.Errorf("expected secret to be [REDACTED], got %+v", entry.Arguments)
				}
				sawStdioSuccess = true
			}
		}

		if !sawHTTPSuccess || !sawHTTPRejected || !sawStdioSuccess {
			t.Errorf("missing expected audit entries: httpSuccess=%v httpRejected=%v stdioSuccess=%v (events=%d)",
				sawHTTPSuccess, sawHTTPRejected, sawStdioSuccess, len(feed.Events))
		}
	})

	t.Run("TwelveConcurrentGoroutinesNoCorruptionOrBusy", func(t *testing.T) {
		// Seed 4 dedicated artifacts for concurrent set_status updates.
		var statusTargets []string
		for i := 0; i < 4; i++ {
			var res mcp.CreateIdeaResult
			poClient.callTool(t, "create_idea", map[string]any{
				"title": fmt.Sprintf("Concurrent Status Target %d", i),
				"body":  fmt.Sprintf("Target %d for concurrent set_status.", i),
			}, &res)
			statusTargets = append(statusTargets, res.Path)
		}

		const workers = 12
		var wg sync.WaitGroup
		errCh := make(chan error, workers*4)
		createdPaths := make(chan string, 4)

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				c := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", poToken)

				switch idx % 3 {
				case 0: // 4 create_idea writers
					req := map[string]any{
						"jsonrpc": "2.0",
						"id":      1,
						"method":  "tools/call",
						"params": map[string]any{
							"name": "create_idea",
							"arguments": map[string]any{
								"title": fmt.Sprintf("Concurrent Idea Worker %d", idx),
								"body":  fmt.Sprintf("Created concurrently by worker %d.", idx),
							},
						},
					}
					code, _, body := c.rawPost(t, req)
					if code != http.StatusOK || strings.Contains(string(body), "SQLITE_BUSY") {
						errCh <- fmt.Errorf("worker %d create_idea failed: code=%d body=%s", idx, code, string(body))
						return
					}
					var envResp mcp.Response
					if err := json.Unmarshal(body, &envResp); err != nil || envResp.Error != nil {
						errCh <- fmt.Errorf("worker %d create_idea rpc err=%v resp=%+v", idx, err, envResp)
						return
					}
					b, _ := json.Marshal(envResp.Result)
					var tc mcp.ToolCallResult
					_ = json.Unmarshal(b, &tc)
					if tc.IsError {
						errCh <- fmt.Errorf("worker %d create_idea isError: %s", idx, toolResultText(tc))
						return
					}
					var cr mcp.CreateIdeaResult
					if err := json.Unmarshal([]byte(toolResultText(tc)), &cr); err != nil {
						errCh <- fmt.Errorf("worker %d unmarshal CreateIdeaResult: %v", idx, err)
						return
					}
					createdPaths <- cr.Path

				case 1: // 4 set_status writers
					target := statusTargets[idx/3]
					req := map[string]any{
						"jsonrpc": "2.0",
						"id":      1,
						"method":  "tools/call",
						"params": map[string]any{
							"name": "set_status",
							"arguments": map[string]any{
								"path":   target,
								"status": "clarifying",
								"note":   fmt.Sprintf("concurrent worker %d", idx),
							},
						},
					}
					code, _, body := c.rawPost(t, req)
					if code != http.StatusOK || strings.Contains(string(body), "SQLITE_BUSY") {
						errCh <- fmt.Errorf("worker %d set_status failed: code=%d body=%s", idx, code, string(body))
						return
					}
					var envResp mcp.Response
					if err := json.Unmarshal(body, &envResp); err != nil || envResp.Error != nil {
						errCh <- fmt.Errorf("worker %d set_status rpc err=%v resp=%+v", idx, err, envResp)
						return
					}
					b, _ := json.Marshal(envResp.Result)
					var tc mcp.ToolCallResult
					_ = json.Unmarshal(b, &tc)
					if tc.IsError {
						errCh <- fmt.Errorf("worker %d set_status isError: %s", idx, toolResultText(tc))
					}

				case 2: // 4 list_artifacts readers (repeated 3x each)
					for iter := 0; iter < 3; iter++ {
						req := map[string]any{
							"jsonrpc": "2.0",
							"id":      iter + 1,
							"method":  "tools/call",
							"params": map[string]any{
								"name":      "list_artifacts",
								"arguments": map[string]any{},
							},
						}
						code, _, body := c.rawPost(t, req)
						if code != http.StatusOK || strings.Contains(string(body), "SQLITE_BUSY") {
							errCh <- fmt.Errorf("worker %d list_artifacts iter %d failed: code=%d body=%s", idx, iter, code, string(body))
							return
						}
					}
				}
			}(i)
		}

		wg.Wait()
		close(errCh)
		close(createdPaths)

		for err := range errCh {
			t.Error(err)
		}

		// Verify all created & transitioned files parse cleanly on disk and match SQLite index.
		var allIndexed []mcp.ArtifactSummary
		poClient.callTool(t, "list_artifacts", map[string]any{}, &allIndexed)
		indexedByPath := make(map[string]mcp.ArtifactSummary, len(allIndexed))
		for _, a := range allIndexed {
			indexedByPath[a.Path] = a
		}

		checkPaths := append([]string{}, statusTargets...)
		for p := range createdPaths {
			checkPaths = append(checkPaths, p)
		}
		for _, rel := range checkPaths {
			abs := filepath.Join(env.projectRoot, filepath.FromSlash(rel))
			raw, err := os.ReadFile(abs)
			if err != nil {
				t.Errorf("concurrent file missing on disk %s: %v", rel, err)
				continue
			}
			parsed := artifact.Parse(raw, rel, time.Now())
			if parsed.FM.Title == "" || parsed.FM.Type == "" || parsed.FM.Status == "" {
				t.Errorf("corrupted frontmatter on disk for %s: %+v", rel, parsed.FM)
			}
			idxRow, ok := indexedByPath[rel]
			if !ok {
				t.Errorf("concurrent file %s missing from SQLite index", rel)
			} else if idxRow.Status != parsed.FM.Status {
				t.Errorf("index/disk status mismatch for %s: index=%q disk=%q", rel, idxRow.Status, parsed.FM.Status)
			}
		}
	})
}

// ─── TEST-5: Latency Benchmark on 2,000 Artifacts (NFR-3) ────────────────────

func TestMCP_Latency_2000Artifacts(t *testing.T) {
	cu, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}

	const (
		projName  = "mcp-perf-2000"
		poEmail   = "po@perf.local"
		numFiles  = 2000
		maxBudget = 200 * time.Millisecond
	)

	port := freePort(t)
	cfgHome := evalSymlinksOrClean(t.TempDir())
	dataDir := evalSymlinksOrClean(t.TempDir())
	projectsDir := filepath.Join(cfgHome, "projects")
	projRoot := evalSymlinksOrClean(t.TempDir())
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll projectsDir: %v", err)
	}
	ideasDir := filepath.Join(projRoot, "lifecycle", "ideas")
	if err := os.MkdirAll(ideasDir, 0o755); err != nil {
		t.Fatalf("MkdirAll ideasDir: %v", err)
	}

	projCfg := fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
stages:
  - {name: ideas, dir: ideas}
users:
  - email: %s
    roles: [product-owner]
    linux_user: %s
`, poEmail, cu.Username)
	writeTestFile(t, projRoot, "lifecycle/config.yaml", projCfg)

	// Seed 2,000 valid markdown artifacts directly on disk.
	for i := 1; i <= numFiles; i++ {
		slug := fmt.Sprintf("perf-idea-%04d", i)
		content := fmt.Sprintf(`---
title: Performance Idea %04d
type: idea
status: draft
lineage: %s
priority: normal
created: "2026-12-01T00:00:00Z"
---

# Performance Idea %04d

Benchmark fixture artifact %d.
`, i, slug, i, i)
		if err := os.WriteFile(filepath.Join(ideasDir, slug+".md"), []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", slug, err)
		}
	}

	writeTestFile(t, projectsDir, projName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", projName, projRoot))

	appCfgDir := filepath.Join(cfgHome, "kaos-control")
	if err := os.MkdirAll(appCfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll appCfgDir: %v", err)
	}
	appCfgPath := filepath.Join(appCfgDir, "config.yaml")
	appCfgContent := fmt.Sprintf(
		"data_dir: %q\nprojects_dir: %q\nserver:\n  listen: \"127.0.0.1:%d\"\n",
		dataDir, projectsDir, port,
	)
	if err := os.WriteFile(appCfgPath, []byte(appCfgContent), 0o644); err != nil {
		t.Fatalf("WriteFile appCfg: %v", err)
	}

	store, err := auth.Open(filepath.Join(dataDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateUser(poEmail, "Perf PO", "test-pass-123", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	poToken, err := store.CreateToken(poEmail, nil)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	cmd := newBinCmd(t, "serve", "--config", appCfgPath)
	srvStderr := &syncBuffer{}
	cmd.Stdout = io.Discard
	cmd.Stderr = srvStderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start perf daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHealthSync(t, baseURL, srvStderr)

	// Wait until startup scan has indexed all 2,000 ideas (warm index).
	httpClient := newMCPHTTPClient(baseURL+"/mcp", poToken)
	httpClient.initialize(t)

	warmDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(warmDeadline) {
		var items []mcp.ArtifactSummary
		httpClient.callTool(t, "list_artifacts", map[string]any{"project": projName, "type": "idea"}, &items)
		if len(items) >= numFiles {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	samplePath := "lifecycle/ideas/perf-idea-1000.md"

	// ── 1. HTTP latency measurements (POST /mcp) ─────────────────────────
	measureHTTP := func(tool string, args map[string]any) time.Duration {
		t.Helper()
		start := time.Now()
		httpClient.callTool(t, tool, args, nil)
		return time.Since(start)
	}

	httpListDur := measureHTTP("list_artifacts", map[string]any{"project": projName})
	httpGetDur := measureHTTP("get_artifact", map[string]any{"project": projName, "path": samplePath})
	httpQueueDur := measureHTTP("queue_status", map[string]any{})

	t.Logf("HTTP 2,000-artifact latency: list_artifacts=%v, get_artifact=%v, queue_status=%v",
		httpListDur, httpGetDur, httpQueueDur)

	for name, d := range map[string]time.Duration{
		"HTTP list_artifacts": httpListDur,
		"HTTP get_artifact":   httpGetDur,
		"HTTP queue_status":   httpQueueDur,
	} {
		if d >= maxBudget {
			t.Errorf("%s took %v, exceeds NFR-3 budget of %v", name, d, maxBudget)
		}
	}

	// ── 2. stdio latency measurements (kaos-control mcp) ─────────────────
	var stdioEnv []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KAOS_CONTROL_") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			continue
		}
		stdioEnv = append(stdioEnv, kv)
	}
	stdioEnv = append(stdioEnv,
		"XDG_CONFIG_HOME="+cfgHome,
		"KAOS_CONTROL_SERVER="+baseURL,
	)

	stdioSess := startMCPStdioSession(t, "", stdioEnv, "--project", projName)
	initResp := stdioSess.rpcCall("initialize", map[string]any{"protocolVersion": mcp.ProtocolVersion})
	if initResp.Error != nil {
		t.Fatalf("stdio perf initialize error: %+v", initResp.Error)
	}

	measureStdio := func(tool string, args map[string]any) time.Duration {
		t.Helper()
		start := time.Now()
		stdioSess.callTool(tool, args, nil)
		return time.Since(start)
	}

	stdioListDur := measureStdio("list_artifacts", map[string]any{})
	stdioGetDur := measureStdio("get_artifact", map[string]any{"path": samplePath})
	stdioQueueDur := measureStdio("queue_status", map[string]any{})

	t.Logf("stdio 2,000-artifact latency: list_artifacts=%v, get_artifact=%v, queue_status=%v",
		stdioListDur, stdioGetDur, stdioQueueDur)

	for name, d := range map[string]time.Duration{
		"stdio list_artifacts": stdioListDur,
		"stdio get_artifact":   stdioGetDur,
		"stdio queue_status":   stdioQueueDur,
	} {
		if d >= maxBudget {
			t.Errorf("%s took %v, exceeds NFR-3 budget of %v", name, d, maxBudget)
		}
	}

	if code, _, stderr := stdioSess.closeAndWait(); code != 0 {
		t.Fatalf("stdio perf session exit=%d stderr=%s", code, stderr)
	}
}
