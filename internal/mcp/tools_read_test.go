// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/index"
)

func callToolJSON(t *testing.T, srv *Server, caller CallerContext, name string, args map[string]any) (*Response, ToolCallResult) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resp, ok := srv.HandleMessage(context.Background(), caller, payload)
	if !ok || resp == nil {
		t.Fatalf("expected response for %s", name)
	}
	var tc ToolCallResult
	if resp.Error == nil {
		b, _ := json.Marshal(resp.Result)
		if err := json.Unmarshal(b, &tc); err != nil {
			t.Fatalf("unmarshal ToolCallResult: %v", err)
		}
	}
	return resp, tc
}

func TestReadTools_RegisteredInToolsList(t *testing.T) {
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
	names := map[string]ToolDefinition{}
	for _, tool := range out.Tools {
		names[tool.Name] = tool
	}
	want := []string{
		"list_projects", "list_artifacts", "get_artifact", "get_lineage",
		"list_questions", "release_status", "queue_status", "list_runs", "get_run",
	}
	for _, w := range want {
		def, exists := names[w]
		if !exists {
			t.Errorf("read tool %q missing from tools/list", w)
			continue
		}
		if def.Description == "" || def.InputSchema == nil {
			t.Errorf("read tool %q missing description or inputSchema", w)
		}
	}
}

func TestReadTools_AllNineHandlers(t *testing.T) {
	mb := newMockBackend()
	mb.projects = []ProjectInfo{
		{Name: "kaos", Path: "/tmp/kaos", HealthStatus: "ready"},
		{Name: "newproj", Path: "/tmp/newproj", HealthStatus: "uninitialised"},
	}
	mb.artifacts["kaos"] = []ArtifactSummary{
		{Path: "lifecycle/ideas/mcp.md", Title: "MCP", Type: "idea", Status: "approved", Lineage: "mcp", Release: "KC-Release6"},
		{Path: "lifecycle/requirements/mcp-2.md", Title: "MCP Req", Type: "requirement", Status: "blocked", Lineage: "mcp", Release: "KC-Release6"},
		{Path: "lifecycle/ideas/other.md", Title: "Other", Type: "idea", Status: "draft", Lineage: "other"},
	}
	mb.artifactDet["kaos"] = map[string]*ArtifactDetail{
		"lifecycle/ideas/mcp.md": {
			Path:           "lifecycle/ideas/mcp.md",
			Frontmatter:    artifact.Frontmatter{Title: "MCP", Type: "idea", Status: "approved", Lineage: "mcp"},
			RawFrontmatter: "title: MCP\ntype: idea\nstatus: approved\nlineage: mcp",
			Body:           "# MCP\n\nBody text.",
			FileSHA:        "abc123",
		},
	}
	// Intentionally unsorted to verify get_lineage sorts by index ASC.
	mb.lineages["kaos"] = map[string]*LineageResult{
		"mcp": {
			Slug: "mcp",
			Artifacts: []LineageArtifact{
				{Path: "lifecycle/backend-plans/mcp-3-be.md", Index: 3, Stage: "backend-plans", Status: "in-development"},
				{Path: "lifecycle/ideas/mcp.md", Index: 1, Stage: "ideas", Status: "approved"},
				{Path: "lifecycle/requirements/mcp-2.md", Index: 2, Stage: "requirements", Status: "approved"},
			},
		},
	}
	mb.questions["kaos"] = []ArtifactQuestions{
		{
			Path:      "lifecycle/requirements/mcp-2.md",
			Title:     "MCP Req",
			Assignees: []artifact.Assignee{{Role: "product-owner", Who: "agent"}},
			Questions: []OpenQuestionItem{
				{Number: 1, Text: "Support stdio?", Answer: "Yes"},
				{Number: 2, Text: "Support SSE?"},
			},
		},
	}
	mb.releases["kaos"] = map[string]*ReleaseStatusResult{
		"KC-Release6": {
			Release: ReleaseMeta{ID: 6, Slug: "KC-Release6", Title: "Release 6", Status: "active"},
			Counts:  ReleaseCounts{Total: 4, Done: 1, InProgress: 2, Blocked: 1, ByStatus: map[string]int{"done": 1, "in-development": 2, "blocked": 1}, CompletionPercent: 25},
		},
	}
	mb.queueSnap = &QueueStatusResult{
		Paused:       false,
		PendingCount: 1,
		NextJob:      &QueueJobSummary{ID: "job-1", Project: "kaos", Agent: "qa", TargetPath: "lifecycle/tests/mcp.md", State: "pending"},
		Pending:      []QueueJobSummary{{ID: "job-1", Project: "kaos", Agent: "qa", TargetPath: "lifecycle/tests/mcp.md", State: "pending"}},
	}
	cost := 0.42
	mb.runs["kaos"] = []RunSummary{
		{RunID: "run-2", Agent: "backend-developer", TargetArtifact: "lifecycle/backend-plans/mcp-3-be.md", Status: "running", RunStatus: "running"},
		{RunID: "run-1", Agent: "qa", TargetArtifact: "lifecycle/tests/mcp.md", Status: "complete", RunStatus: "done", CostUSD: &cost},
	}
	totalMS := 6
	mb.runDetails["run-1"] = &RunDetail{
		RunID:               "run-1",
		Project:             "kaos",
		Agent:               "qa",
		Role:                "qa",
		TargetArtifact:      "lifecycle/tests/mcp.md",
		Status:              "complete",
		RunStatus:           "done",
		ResultText:          "All tests passed",
		MilestonesTotal:     &totalMS,
		MilestonesCompleted: []string{"BE-1", "BE-2"},
		MilestonesRemaining: []string{"BE-3"},
		MilestoneReports:    []index.MilestoneReport{{Milestone: "BE-1", Next: "BE-2"}},
		ArtifactsProduced:   []string{"lifecycle/tests/mcp.md"},
		Commits:             []CommitSummary{{Hash: "deadbeef", Message: "test commit"}},
		DeniedToolCalls:     []map[string]any{},
	}

	srv := NewServer("1.0.0", mb)
	bound := CallerContext{Email: "dev@example.com", BoundProject: "kaos"}

	// 1. list_projects
	resp, tc := callToolJSON(t, srv, CallerContext{}, "list_projects", map[string]any{})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("list_projects failed: %+v / %+v", resp.Error, tc)
	}
	var projects []ProjectInfo
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &projects); err != nil || len(projects) != 2 {
		t.Fatalf("list_projects output: %s", tc.Content[0].Text)
	}

	// 2. list_artifacts with bound project + filters
	resp, tc = callToolJSON(t, srv, bound, "list_artifacts", map[string]any{"type": "idea", "release": "KC-Release6"})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("list_artifacts failed: %+v / %+v", resp.Error, tc)
	}
	var arts []ArtifactSummary
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &arts); err != nil || len(arts) != 1 || arts[0].Path != "lifecycle/ideas/mcp.md" {
		t.Fatalf("list_artifacts filtered output: %s", tc.Content[0].Text)
	}

	// Unbound session without project param returns -32602.
	resp, _ = callToolJSON(t, srv, CallerContext{}, "list_artifacts", map[string]any{})
	if resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
		t.Errorf("expected -32602 when project omitted on unbound session, got %+v", resp)
	}

	// 3. get_artifact valid + traversal error
	resp, tc = callToolJSON(t, srv, bound, "get_artifact", map[string]any{"path": "lifecycle/ideas/mcp.md"})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("get_artifact failed: %+v / %+v", resp.Error, tc)
	}
	var det ArtifactDetail
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &det); err != nil || det.Frontmatter.Title != "MCP" || det.RawFrontmatter == "" {
		t.Fatalf("get_artifact output: %s", tc.Content[0].Text)
	}

	resp, tc = callToolJSON(t, srv, bound, "get_artifact", map[string]any{"path": "../../etc/passwd"})
	if resp.Error != nil || !tc.IsError || !strings.Contains(tc.Content[0].Text, "path security") {
		t.Errorf("expected MCP tool error citing path security for traversal, got resp.Error=%+v tc=%+v", resp.Error, tc)
	}

	// 4. get_lineage sorted monotonically
	resp, tc = callToolJSON(t, srv, bound, "get_lineage", map[string]any{"slug": "mcp"})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("get_lineage failed: %+v / %+v", resp.Error, tc)
	}
	var lin LineageResult
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &lin); err != nil || len(lin.Artifacts) != 3 {
		t.Fatalf("get_lineage output: %s", tc.Content[0].Text)
	}
	if lin.Artifacts[0].Index != 1 || lin.Artifacts[1].Index != 2 || lin.Artifacts[2].Index != 3 {
		t.Errorf("get_lineage not sorted monotonically: %+v", lin.Artifacts)
	}

	// 5. list_questions
	resp, tc = callToolJSON(t, srv, bound, "list_questions", map[string]any{})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("list_questions failed: %+v / %+v", resp.Error, tc)
	}
	var qs []ArtifactQuestions
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &qs); err != nil || len(qs) != 1 || len(qs[0].Questions) != 2 || qs[0].Questions[0].Number != 1 {
		t.Fatalf("list_questions output: %s", tc.Content[0].Text)
	}

	// 6. release_status
	resp, tc = callToolJSON(t, srv, bound, "release_status", map[string]any{"release": "KC-Release6"})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("release_status failed: %+v / %+v", resp.Error, tc)
	}
	var rel ReleaseStatusResult
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &rel); err != nil || rel.Counts.CompletionPercent != 25 || rel.Counts.Total != 4 {
		t.Fatalf("release_status output: %s", tc.Content[0].Text)
	}

	// 7. queue_status
	resp, tc = callToolJSON(t, srv, CallerContext{}, "queue_status", map[string]any{})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("queue_status failed: %+v / %+v", resp.Error, tc)
	}
	var qRes QueueStatusResult
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &qRes); err != nil || qRes.PendingCount != 1 || qRes.NextJob == nil {
		t.Fatalf("queue_status output: %s", tc.Content[0].Text)
	}

	// 8. list_runs default limit=20 and cap=200 + agent filter
	resp, tc = callToolJSON(t, srv, bound, "list_runs", map[string]any{"agent": "qa", "limit": 999})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("list_runs failed: %+v / %+v", resp.Error, tc)
	}
	var runs []RunSummary
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &runs); err != nil || len(runs) != 1 || runs[0].RunID != "run-1" {
		t.Fatalf("list_runs output: %s", tc.Content[0].Text)
	}
	if len(mb.listRunsCalls) != 1 || mb.listRunsCalls[0].limit != maxListRunsLimit {
		t.Errorf("expected limit capped to %d, got %+v", maxListRunsLimit, mb.listRunsCalls)
	}

	// Default limit when omitted
	_, _ = callToolJSON(t, srv, bound, "list_runs", map[string]any{})
	if mb.listRunsCalls[1].limit != defaultListRunsLimit {
		t.Errorf("expected default limit %d, got %d", defaultListRunsLimit, mb.listRunsCalls[1].limit)
	}

	// 9. get_run (works even on unbound session)
	resp, tc = callToolJSON(t, srv, CallerContext{}, "get_run", map[string]any{"run_id": "run-1"})
	if resp.Error != nil || tc.IsError {
		t.Fatalf("get_run failed: %+v / %+v", resp.Error, tc)
	}
	var runDet RunDetail
	if err := json.Unmarshal([]byte(tc.Content[0].Text), &runDet); err != nil || runDet.ResultText != "All tests passed" || len(runDet.Commits) != 1 || len(runDet.MilestonesCompleted) != 2 {
		t.Fatalf("get_run output: %s", tc.Content[0].Text)
	}
}
