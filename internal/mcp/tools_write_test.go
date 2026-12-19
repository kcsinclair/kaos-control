// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestWriteTools_All17ToolsExposed(t *testing.T) {
	srv := NewServer("1.0.0", newMockBackend())
	resp, ok := srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if !ok || resp.Error != nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	raw, _ := json.Marshal(resp.Result)
	var out struct {
		Tools []ToolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(out.Tools) != 17 {
		t.Fatalf("expected 17 tools, got %d", len(out.Tools))
	}
	seen := map[string]bool{}
	for _, td := range out.Tools {
		seen[td.Name] = true
	}
	expected := []string{
		"list_projects", "list_artifacts", "get_artifact", "get_lineage",
		"list_questions", "release_status", "queue_status", "list_runs", "get_run",
		"create_idea", "answer_question", "set_status", "queue_work",
		"start_run", "kill_run", "raise_defect", "report_progress",
	}
	for _, name := range expected {
		if !seen[name] {
			t.Errorf("tool %q missing from tools/list", name)
		}
	}
}

func TestWriteTools_SuccessRejectedAndErrorOutcomesAudited(t *testing.T) {
	mb := newMockBackend()
	mb.createIdeaFn = func(_ context.Context, caller CallerContext, project string, req CreateIdeaRequest) (*CreateIdeaResult, error) {
		if caller.Email == "viewer@example.com" {
			return nil, fmt.Errorf("%w: role required: product-owner,analyst", ErrForbidden)
		}
		return &CreateIdeaResult{
			Path:   "lifecycle/ideas/dark-mode.md",
			Slug:   "dark-mode",
			Status: req.Status,
		}, nil
	}
	mb.answerQuestionFn = func(_ context.Context, _ CallerContext, _ string, req AnswerQuestionRequest) (*AnswerQuestionResult, error) {
		return &AnswerQuestionResult{
			Path:           req.Path,
			QuestionNumber: req.QuestionNumber,
			Resolved:       true,
			Status:         "draft",
		}, nil
	}
	mb.setStatusFn = func(_ context.Context, _ CallerContext, _ string, req SetStatusRequest) (*SetStatusResult, error) {
		if req.Status == "in-development" && strings.Contains(req.Path, "missing-plans") {
			return nil, fmt.Errorf("%w: required plans not approved: plan-frontend, plan-test", ErrConflict)
		}
		return &SetStatusResult{Path: req.Path, From: "draft", To: req.Status}, nil
	}
	mb.queueWorkFn = func(_ context.Context, _ CallerContext, project string, req QueueWorkRequest) (*QueueWorkResult, error) {
		ag := req.Agent
		if ag == "" {
			ag = "backend-developer"
		}
		return &QueueWorkResult{ID: "job-9", Position: 1, Project: project, Path: req.Path, Agent: ag}, nil
	}
	mb.startRunFn = func(_ context.Context, caller CallerContext, project string, req StartRunRequest) (*StartRunResult, error) {
		if !caller.IsAdmin && caller.Email != "po@example.com" {
			return nil, fmt.Errorf("%w: start_run requires approver, product-owner, or admin", ErrForbidden)
		}
		return &StartRunResult{RunID: "run-99", Project: project, Agent: req.Agent, Path: req.Path}, nil
	}
	mb.killRunFn = func(_ context.Context, _ CallerContext, _ string, req KillRunRequest) (*KillRunResult, error) {
		if req.RunID == "boom" {
			return nil, errors.New("unexpected io failure")
		}
		return &KillRunResult{OK: true, RunID: req.RunID, Status: "killed", Reason: req.Reason}, nil
	}
	mb.raiseDefectFn = func(_ context.Context, _ CallerContext, _ string, req RaiseDefectRequest) (*RaiseDefectResult, error) {
		return &RaiseDefectResult{Path: "lifecycle/defects/crash-1.md"}, nil
	}
	mb.reportProgressFn = func(_ context.Context, caller CallerContext, req ReportProgressRequest) (*ReportProgressResult, error) {
		return &ReportProgressResult{
			RunID:               caller.RunID,
			Milestone:           req.Milestone,
			Next:                req.Next,
			MilestonesCompleted: []string{req.Milestone},
			MilestonesRemaining: []string{"BE-4"},
		}, nil
	}

	srv := NewServer("1.0.0", mb)
	po := CallerContext{Email: "po@example.com", BoundProject: "demo", Transport: "http"}
	viewer := CallerContext{Email: "viewer@example.com", BoundProject: "demo", Transport: "http"}
	agent := CallerContext{IsAgent: true, AgentName: "backend-developer", RunID: "run-42", BoundProject: "demo", Transport: "stdio"}

	// 1. create_idea success (default status=draft)
	resp, tc := callToolJSON(t, srv, po, "create_idea", map[string]any{"title": "Dark Mode", "body": "Support dark theme"})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("create_idea failed: %+v / %+v", resp.Error, tc)
	}
	var ideaRes CreateIdeaResult
	_ = json.Unmarshal([]byte(tc.Content[0].Text), &ideaRes)
	if ideaRes.Status != "draft" || ideaRes.Slug != "dark-mode" {
		t.Errorf("create_idea result = %+v", ideaRes)
	}

	// create_idea rejected for unprivileged viewer -> audit outcome "rejected"
	_, tc = callToolJSON(t, srv, viewer, "create_idea", map[string]any{"title": "Nope", "body": "Body"})
	if !tc.IsError {
		t.Fatal("expected create_idea error for viewer")
	}

	// create_idea invalid status validation error
	_, tc = callToolJSON(t, srv, po, "create_idea", map[string]any{"title": "Bad", "body": "Body", "status": "done"})
	if !tc.IsError {
		t.Fatal("expected create_idea validation error for status=done")
	}

	// 2. answer_question auto-unblock
	_, tc = callToolJSON(t, srv, po, "answer_question", map[string]any{"path": "lifecycle/requirements/x-2.md", "question_number": 1, "answer": "Yes"})
	if tc.IsError {
		t.Fatalf("answer_question failed: %+v", tc)
	}
	var ansRes AnswerQuestionResult
	_ = json.Unmarshal([]byte(tc.Content[0].Text), &ansRes)
	if !ansRes.Resolved || ansRes.Status != "draft" {
		t.Errorf("answer_question result = %+v", ansRes)
	}

	// 3. set_status gate violation returns descriptive MCP tool error
	_, tc = callToolJSON(t, srv, po, "set_status", map[string]any{"path": "lifecycle/requirements/missing-plans-2.md", "status": "in-development"})
	if !tc.IsError || !strings.Contains(tc.Content[0].Text, "plan-frontend") {
		t.Errorf("expected gate error naming missing plans, got %+v", tc)
	}

	// set_status to done rejected for in-run agent by FR-23 policy
	_, tc = callToolJSON(t, srv, agent, "set_status", map[string]any{"path": "lifecycle/backend-plans/x-3-be.md", "status": "done"})
	if !tc.IsError || !strings.Contains(tc.Content[0].Text, "cannot set_status") {
		t.Errorf("expected FR-23 denial for agent set_status done, got %+v", tc)
	}

	// 4. queue_work
	_, tc = callToolJSON(t, srv, po, "queue_work", map[string]any{"path": "lifecycle/backend-plans/x-3-be.md"})
	if tc.IsError {
		t.Fatalf("queue_work failed: %+v", tc)
	}

	// 5. start_run allowed for PO, denied for viewer
	_, tc = callToolJSON(t, srv, po, "start_run", map[string]any{"agent": "backend-developer", "path": "lifecycle/backend-plans/x-3-be.md"})
	if tc.IsError {
		t.Fatalf("start_run for PO failed: %+v", tc)
	}
	_, tc = callToolJSON(t, srv, viewer, "start_run", map[string]any{"agent": "backend-developer", "path": "lifecycle/backend-plans/x-3-be.md"})
	if !tc.IsError {
		t.Fatal("expected start_run error for viewer")
	}

	// 6. kill_run denied for in-run agent, success for PO, internal error triggers "error" audit outcome
	_, tc = callToolJSON(t, srv, agent, "kill_run", map[string]any{"run_id": "run-1"})
	if !tc.IsError {
		t.Fatal("expected kill_run denial for in-run agent")
	}
	_, tc = callToolJSON(t, srv, po, "kill_run", map[string]any{"run_id": "run-1", "reason": "stuck"})
	if tc.IsError {
		t.Fatalf("kill_run for PO failed: %+v", tc)
	}
	_, tc = callToolJSON(t, srv, po, "kill_run", map[string]any{"run_id": "boom"})
	if !tc.IsError {
		t.Fatal("expected error for kill_run boom")
	}

	// 7. raise_defect allowed for in-run agent
	_, tc = callToolJSON(t, srv, agent, "raise_defect", map[string]any{"title": "Nil panic", "description": "Stack trace", "from_run_id": "run-42"})
	if tc.IsError {
		t.Fatalf("raise_defect for agent failed: %+v", tc)
	}

	// 8. report_progress succeeds for active agent, rejected for human
	_, tc = callToolJSON(t, srv, agent, "report_progress", map[string]any{"milestone": "BE-3", "next": "BE-4", "note": "read tools done"})
	if tc.IsError {
		t.Fatalf("report_progress for agent failed: %+v", tc)
	}
	var progRes ReportProgressResult
	_ = json.Unmarshal([]byte(tc.Content[0].Text), &progRes)
	if progRes.RunID != "run-42" || progRes.Milestone != "BE-3" {
		t.Errorf("report_progress result = %+v", progRes)
	}
	_, tc = callToolJSON(t, srv, po, "report_progress", map[string]any{"milestone": "BE-3"})
	if !tc.IsError {
		t.Fatal("expected report_progress denial for human caller")
	}

	// Verify audit trail recorded success, rejected, and error outcomes.
	outcomes := map[string]int{}
	for _, ev := range mb.auditEvents {
		outcomes[ev.Outcome]++
	}
	if outcomes["success"] == 0 || outcomes["rejected"] == 0 || outcomes["error"] == 0 {
		t.Errorf("expected all three audit outcomes (success/rejected/error), got %+v", outcomes)
	}
}
