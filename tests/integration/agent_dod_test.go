// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
)

func dodTestCfgYAML(shellCmd string, withDoD bool) string {
	dodBlock := ""
	if withDoD {
		dodBlock = `definition_of_done:
  milestones: true
  completion_marker: true
  max_auto_continues: 0
`
	}
	// Escape shellCmd safely as a YAML single-quoted scalar (doubling single quotes).
	escaped := strings.ReplaceAll(shellCmd, "'", "''")
	return fmt.Sprintf(`git:
  default_branch: main
  branch_template: "ticket/{slug}"

roles:
  - product-owner
  - analyst
  - backend-developer
  - frontend-developer
  - test-developer
  - qa
  - reviewer
  - approver

stages:
  - {name: ideas,          dir: ideas}
  - {name: requirements,   dir: requirements}
  - {name: backend-plans,  dir: backend-plans}
  - {name: frontend-plans, dir: frontend-plans}
  - {name: test-plans,     dir: test-plans}
  - {name: tests,          dir: tests}
  - {name: prototypes,     dir: prototypes}
  - {name: releases,       dir: releases}
  - {name: sprints,        dir: sprints}
  - {name: defects,        dir: defects}

users:
  - email: admin@test.local
    roles: [product-owner, analyst, reviewer, approver]
  - email: dev@test.local
    roles: [backend-developer, frontend-developer, test-developer]
  - email: qa@test.local
    roles: [qa]

required_plans:
  ticket: [plan-backend, plan-frontend, plan-test]
  epic: []

%sagents:
  - name: backend-developer
    role: [backend-developer]
    driver: shell-stub
    active_status: in-development
    done_on_success: true
    source_types: [plan-backend]
    allowed_write_paths:
      - internal
      - cmd
    shell_command: '%s'
    git_identity:
      name: Backend Developer Agent
      email: backend-developer@test.local
    prompt_templates:
      backend-developer: "Implement {target_path}"
`, dodBlock, escaped)
}

func makeMilestonePlan(lineage string, count int, extraBody string, extraFM string) string {
	var sb strings.Builder
	sb.WriteString("---\n")
	sb.WriteString("title: Backend Plan\n")
	sb.WriteString("type: plan-backend\n")
	sb.WriteString("status: approved\n")
	sb.WriteString("lineage: " + lineage + "\n")
	if extraFM != "" {
		sb.WriteString(extraFM)
		if !strings.HasSuffix(extraFM, "\n") {
			sb.WriteString("\n")
		}
	}
	sb.WriteString("---\n\n# Backend Plan\n\n")
	for i := 1; i <= count; i++ {
		sb.WriteString(fmt.Sprintf("### BE-%d. Milestone %d\nDetails for BE-%d.\n\n", i, i, i))
	}
	if extraBody != "" {
		sb.WriteString(extraBody)
		if !strings.HasSuffix(extraBody, "\n") {
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func toStringSlice(raw any) []string {
	arr, _ := raw.([]any)
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestAgentDoD_PartialMilestones_StaysInDevelopment(t *testing.T) {
	planRel := "lifecycle/backend-plans/partial14-3-be.md"
	shellCmd := `mkdir -p internal && for i in 1 2 3 4 5 6; do echo "m$i" > "internal/m$i.txt" && git add "internal/m$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i implemented"; done && echo 'KAOS-STATUS: partial next=BE-7 reason="checkpoint"'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("partial14", 14, "", "")},
	})
	env.login("dev@test.local", "dev-pass-123")

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["status"] != "done" {
		t.Fatalf("run status = %v, want done", run["status"])
	}
	if run["completion_status"] != "partial" {
		t.Fatalf("completion_status = %v, want partial", run["completion_status"])
	}
	if run["milestones_total"] != float64(14) {
		t.Fatalf("milestones_total = %v, want 14", run["milestones_total"])
	}
	completed := toStringSlice(run["milestones_completed"])
	remaining := toStringSlice(run["milestones_remaining"])
	if len(completed) != 6 || len(remaining) != 8 {
		t.Fatalf("completed=%v (%d) remaining=%v (%d), want 6 and 8", completed, len(completed), remaining, len(remaining))
	}

	// Plan must stay in-development (NOT done).
	artRow, err := env.proj.Idx.Get(planRel)
	if err != nil || artRow == nil {
		t.Fatalf("Idx.Get: %v, %v", artRow, err)
	}
	if artRow.Status != "in-development" {
		t.Fatalf("plan status = %q, want in-development", artRow.Status)
	}

	// GET /api/p/testproject/artifacts includes milestone_progress (6/14) on the plan.
	resp := env.doRequest("GET", "/api/p/testproject/artifacts", nil)
	requireStatus(t, resp, 200)
	listData := readJSON(t, resp)
	items, _ := listData["artifacts"].([]any)
	foundPlan := false
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["path"] != planRel {
			continue
		}
		foundPlan = true
		mp, _ := item["milestone_progress"].(map[string]any)
		if mp == nil {
			t.Fatalf("expected milestone_progress on %s", planRel)
		}
		if mp["completion_status"] != "partial" || mp["milestones_total"] != float64(14) || len(toStringSlice(mp["milestones_completed"])) != 6 {
			t.Fatalf("unexpected milestone_progress: %+v", mp)
		}
	}
	if !foundPlan {
		t.Fatalf("plan %s not found in GET /artifacts", planRel)
	}

	// Reopen SQLite index directly on disk to verify milestone persistence across restarts.
	dbPath := filepath.Join(env.dataDir, "testproject", "index.db")
	reopened, err := index.Open(dbPath, env.projectRoot, env.proj.Config().Stages)
	if err != nil {
		t.Fatalf("reopen index.db at %s: %v", dbPath, err)
	}
	defer reopened.Close()
	persisted, err := reopened.GetAgentRun(runID)
	if err != nil || persisted == nil {
		t.Fatalf("GetAgentRun after reopen: %v, %v", persisted, err)
	}
	if persisted.CompletionStatus == nil || *persisted.CompletionStatus != "partial" {
		t.Fatalf("persisted CompletionStatus = %v, want partial", persisted.CompletionStatus)
	}
	if persisted.MilestonesTotal == nil || *persisted.MilestonesTotal != 14 || len(persisted.MilestonesCompleted) != 6 || len(persisted.MilestonesRemaining) != 8 {
		t.Fatalf("persisted milestone counts mismatch: %+v", persisted)
	}
}

func TestAgentDoD_AllMilestonesCommitted_TransitionsToDone(t *testing.T) {
	planRel := "lifecycle/backend-plans/all5-3-be.md"
	shellCmd := `mkdir -p internal && for i in 1 2 3 4 5; do echo "m$i" > "internal/a$i.txt" && git add "internal/a$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i done"; done && echo 'KAOS-STATUS: complete'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("all5", 5, "", "")},
	})
	env.login("dev@test.local", "dev-pass-123")

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["completion_status"] != "complete" {
		t.Fatalf("completion_status = %v, want complete", run["completion_status"])
	}
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "done" {
		t.Fatalf("plan status = %v, want done", artRow)
	}
}

func TestAgentDoD_MarkerOverride_CompleteClaimWithMissingCommits(t *testing.T) {
	planRel := "lifecycle/backend-plans/override5-3-be.md"
	shellCmd := `mkdir -p internal && for i in 1 2; do echo "m$i" > "internal/o$i.txt" && git add "internal/o$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i done"; done && echo 'KAOS-STATUS: complete'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("override5", 5, "", "")},
	})
	env.login("dev@test.local", "dev-pass-123")

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["completion_status"] != "partial" {
		t.Fatalf("completion_status = %v, want partial", run["completion_status"])
	}
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "in-development" {
		t.Fatalf("plan status = %v, want in-development", artRow)
	}

	errDetails, _ := run["error_details"].(map[string]any)
	if errDetails == nil || errDetails["marker_mismatch"] != true {
		t.Fatalf("expected error_details.marker_mismatch=true, got %+v", errDetails)
	}

	// Verify run log records the DoD mismatch warning.
	logResp := env.doRequest("GET", "/api/p/testproject/agents/runs/"+runID+"/log", nil)
	requireStatus(t, logResp, 200)
	logBytes, err := io.ReadAll(logResp.Body)
	logResp.Body.Close()
	if err != nil {
		t.Fatalf("read log body: %v", err)
	}
	if !strings.Contains(string(logBytes), "dod_warning:") {
		t.Fatalf("expected dod_warning in run log, got:\n%s", string(logBytes))
	}
}

func TestAgentDoD_MarkerPartialOverridesCommits(t *testing.T) {
	planRel := "lifecycle/backend-plans/partial3-3-be.md"
	shellCmd := `mkdir -p internal && for i in 1 2 3; do echo "m$i" > "internal/p$i.txt" && git add "internal/p$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i done"; done && echo 'KAOS-STATUS: partial next=BE-3 reason="needs polish"'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("partial3", 3, "", "")},
	})
	env.login("dev@test.local", "dev-pass-123")

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["completion_status"] != "partial" {
		t.Fatalf("completion_status = %v, want partial", run["completion_status"])
	}
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "in-development" {
		t.Fatalf("plan status = %v, want in-development", artRow)
	}
}

func TestAgentDoD_ManualMilestonesExcludedFromDeveloperDone(t *testing.T) {
	planRel := "lifecycle/backend-plans/manual4-3-be.md"
	planContent := makeMilestonePlan(
		"manual4",
		2,
		"### BE-3. Deploy to prod [manual]\nHuman step.\n\n### BE-4. Verify DNS\nFrontmatter manual step.\n",
		"manual_milestones:\n  - BE-4\n",
	)
	shellCmd := `mkdir -p internal && for i in 1 2; do echo "m$i" > "internal/man$i.txt" && git add "internal/man$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i done"; done && echo 'KAOS-STATUS: complete'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: planContent},
	})
	env.login("dev@test.local", "dev-pass-123")

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["completion_status"] != "complete" {
		t.Fatalf("completion_status = %v, want complete", run["completion_status"])
	}
	manual := toStringSlice(run["milestones_manual"])
	if !reflect.DeepEqual(manual, []string{"BE-3", "BE-4"}) {
		t.Fatalf("milestones_manual = %v, want [BE-3 BE-4]", manual)
	}
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "done" {
		t.Fatalf("plan status = %v, want done", artRow)
	}
}

func TestAgentDoD_CrossRunCommitAccumulation(t *testing.T) {
	planRel := "lifecycle/backend-plans/cross5-3-be.md"
	// Stateful stub script: run 1 commits BE-1..BE-3, run 2 commits BE-4..BE-5.
	shellCmd := `mkdir -p internal; if [ ! -f internal/.run1_done ]; then touch internal/.run1_done; for i in 1 2 3; do echo "c$i" > "internal/c$i.txt" && git add "internal/c$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i done"; done; echo 'KAOS-STATUS: partial next=BE-4 reason="checkpoint"'; else for i in 4 5; do echo "c$i" > "internal/c$i.txt" && git add "internal/c$i.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i done"; done; echo 'KAOS-STATUS: complete'; fi`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("cross5", 5, "", "")},
	})
	env.login("dev@test.local", "dev-pass-123")

	// Run 1: BE-1..BE-3 -> partial, stays in-development.
	runID1 := startAgentRun(t, env, "backend-developer", planRel)
	run1 := waitForRunCompletion(t, env, runID1)
	if run1["completion_status"] != "partial" {
		t.Fatalf("run 1 completion_status = %v, want partial", run1["completion_status"])
	}
	art1, _ := env.proj.Idx.Get(planRel)
	if art1 == nil || art1.Status != "in-development" {
		t.Fatalf("after run 1 plan status = %v, want in-development", art1)
	}

	// Run 2: BE-4..BE-5 -> accumulates BE-1..BE-5 across both runs and transitions to done.
	runID2 := startAgentRun(t, env, "backend-developer", planRel)
	run2 := waitForRunCompletion(t, env, runID2)
	if run2["completion_status"] != "complete" {
		t.Fatalf("run 2 completion_status = %v, want complete", run2["completion_status"])
	}
	if len(toStringSlice(run2["milestones_completed"])) != 5 {
		t.Fatalf("run 2 completed = %v, want all 5 milestones", run2["milestones_completed"])
	}
	art2, _ := env.proj.Idx.Get(planRel)
	if art2 == nil || art2.Status != "done" {
		t.Fatalf("after run 2 plan status = %v, want done", art2)
	}
}

func TestAgentDoD_NonMilestoneArtifactsAndQA(t *testing.T) {
	ideaRel := "lifecycle/ideas/nonms.md"
	testRel := "lifecycle/tests/nonms-6-test.md"

	cfgYAML := `git:
  default_branch: main
  branch_template: "ticket/{slug}"

roles:
  - product-owner
  - analyst
  - backend-developer
  - qa
  - approver

stages:
  - {name: ideas,        dir: ideas}
  - {name: requirements, dir: requirements}
  - {name: tests,        dir: tests}
  - {name: defects,      dir: defects}

users:
  - email: admin@test.local
    roles: [product-owner, analyst, approver]
  - email: qa@test.local
    roles: [qa]

definition_of_done:
  milestones: true
  completion_marker: true

agents:
  - name: requirements-analyst
    role: [analyst]
    driver: shell-stub
    active_status: clarifying
    done_on_success: true
    allowed_write_paths:
      - lifecycle/requirements
    shell_command: 'if [ -f .create_req ]; then printf -- "---\ntitle: NonMS Req\ntype: requirement\nstatus: draft\nlineage: nonms\n---\n\n# Req\n" > lifecycle/requirements/nonms-2.md; fi; echo "KAOS-STATUS: complete"'
    git_identity:
      name: Analyst
      email: analyst@test.local
    prompt_templates:
      analyst: "Write requirement for {target_path}"

  - name: qa
    role: [qa]
    driver: shell-stub
    active_status: in-qa
    done_on_success: true
    allowed_write_paths:
      - lifecycle/defects
    shell_command: 'echo "Looks fine without running tests" && echo "KAOS-STATUS: complete"'
    git_identity:
      name: QA
      email: qa@test.local
    prompt_templates:
      qa: "Verify {target_path}"
`
	env := newAgentTestEnvWithCfg(t, cfgYAML, []seedArtifact{
		{
			relPath: ideaRel,
			content: "---\ntitle: NonMS Idea\ntype: idea\nstatus: approved\nlineage: nonms\n---\nIdea.\n",
		},
		{
			relPath: testRel,
			content: "---\ntitle: NonMS Test\ntype: test\nstatus: approved\nlineage: nonms\n---\nTest doc.\n",
		},
	})
	env.login("admin@test.local", "admin-pass-123")

	// 1. requirements-analyst produces NO requirement -> partial, idea stays clarifying (NOT done).
	runID1 := startAgentRun(t, env, "requirements-analyst", ideaRel)
	run1 := waitForRunCompletion(t, env, runID1)
	if run1["completion_status"] != "partial" {
		t.Fatalf("analyst run without requirement: completion_status = %v, want partial", run1["completion_status"])
	}
	ideaRow1, _ := env.proj.Idx.Get(ideaRel)
	if ideaRow1 == nil || ideaRow1.Status == "done" {
		t.Fatalf("idea must not become done when requirement missing; got %v", ideaRow1)
	}

	// 2. Enable requirement creation -> requirements-analyst now produces valid requirement -> complete & done.
	if err := os.WriteFile(filepath.Join(env.projectRoot, ".create_req"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	runID2 := startAgentRun(t, env, "requirements-analyst", ideaRel)
	run2 := waitForRunCompletion(t, env, runID2)
	if run2["completion_status"] != "complete" {
		t.Fatalf("analyst run with requirement: completion_status = %v, want complete", run2["completion_status"])
	}
	ideaRow2, _ := env.proj.Idx.Get(ideaRel)
	if ideaRow2 == nil || ideaRow2.Status != "done" {
		t.Fatalf("idea status = %v, want done", ideaRow2)
	}

	// 3. QA run without executing any test command -> partial, test artifact NOT reset to approved.
	env.login("qa@test.local", "qa-pass-123")
	qaRunID := startAgentRun(t, env, "qa", testRel)
	qaRun := waitForRunCompletion(t, env, qaRunID)
	if qaRun["completion_status"] != "partial" {
		t.Fatalf("QA run without test command: completion_status = %v, want partial", qaRun["completion_status"])
	}
	testRow, _ := env.proj.Idx.Get(testRel)
	if testRow == nil || testRow.Status == "approved" {
		t.Fatalf("test artifact must not reset to approved on partial QA run; got %v", testRow)
	}
}

func TestAgentDoD_WebSocketEvents(t *testing.T) {
	planRel := "lifecycle/backend-plans/ws-3-be.md"
	planContent := makeMilestonePlan("ws", 3, "### BE-4. Manual step [manual]\n", "")
	shellCmd := `mkdir -p internal && echo "1" > internal/ws1.txt && git add internal/ws1.txt && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-1 done" && echo 'KAOS-STATUS: partial next=BE-2 reason="checkpoint"'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: planContent},
	})
	env.login("dev@test.local", "dev-pass-123")

	ch := make(chan []byte, 128)
	env.proj.Hub.Register(ch)
	defer env.proj.Hub.Unregister(ch)

	runID := startAgentRun(t, env, "backend-developer", planRel)

	var milestonePayload, finishedPayload map[string]any
	deadline := time.After(15 * time.Second)
	for finishedPayload == nil {
		select {
		case raw := <-ch:
			var ev hub.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			p, _ := ev.Payload.(map[string]any)
			if p["run_id"] != runID {
				continue
			}
			if ev.Type == "agent.milestone_update" {
				milestonePayload = p
			}
			if ev.Type == "agent.finished" {
				finishedPayload = p
			}
		case <-deadline:
			t.Fatal("timed out waiting for agent.milestone_update and agent.finished WS events")
		}
	}

	assertPayload := func(name string, p map[string]any) {
		t.Helper()
		if p == nil {
			t.Fatalf("missing %s event", name)
		}
		if p["completion_status"] != "partial" {
			t.Errorf("%s completion_status = %v, want partial", name, p["completion_status"])
		}
		if p["milestones_total"] != float64(3) {
			t.Errorf("%s milestones_total = %v, want 3", name, p["milestones_total"])
		}
		if !reflect.DeepEqual(toStringSlice(p["milestones_completed"]), []string{"BE-1"}) {
			t.Errorf("%s milestones_completed = %v, want [BE-1]", name, p["milestones_completed"])
		}
		if !reflect.DeepEqual(toStringSlice(p["milestones_remaining"]), []string{"BE-2", "BE-3"}) {
			t.Errorf("%s milestones_remaining = %v, want [BE-2 BE-3]", name, p["milestones_remaining"])
		}
		if !reflect.DeepEqual(toStringSlice(p["milestones_manual"]), []string{"BE-4"}) {
			t.Errorf("%s milestones_manual = %v, want [BE-4]", name, p["milestones_manual"])
		}
	}

	assertPayload("agent.milestone_update", milestonePayload)
	assertPayload("agent.finished", finishedPayload)
}

func TestAgentDoD_GitCommitVerificationPerformance(t *testing.T) {
	dir := t.TempDir()
	r, err := gogit.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Now().Add(-400 * time.Second)
	filePath := filepath.Join(dir, "work.txt")
	for i := 1; i <= 200; i++ {
		if err := os.WriteFile(filePath, []byte(fmt.Sprintf("commit %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add("work.txt"); err != nil {
			t.Fatal(err)
		}
		msg := fmt.Sprintf("chore: work %d", i)
		if i > 190 {
			msg = fmt.Sprintf("feat: BE-%d implemented", i-190)
		}
		sig := &object.Signature{
			Name:  "Perf Dev",
			Email: "perf@test.local",
			When:  baseTime.Add(time.Duration(i) * time.Second),
		}
		if _, err := wt.Commit(msg, &gogit.CommitOptions{Author: sig, Committer: sig}); err != nil {
			t.Fatal(err)
		}
	}

	gitRepo, err := kgit.Open(dir)
	if err != nil {
		t.Fatalf("kgit.Open: %v", err)
	}

	planRaw := []byte(makeMilestonePlan("perf", 10, "", ""))
	dodCfg := config.ResolvedDefinitionOfDone{
		Configured:       true,
		Milestones:       true,
		CompletionMarker: true,
	}

	start := time.Now()
	commits, err := gitRepo.CommitsSinceFull(baseTime)
	if err != nil {
		t.Fatalf("CommitsSinceFull: %v", err)
	}
	eval := agent.EvaluateDoD(agent.DoDEvalInput{
		TargetPath:    "lifecycle/backend-plans/perf-3-be.md",
		TargetRaw:     planRaw,
		DoneOnSuccess: true,
		DoDConfig:     dodCfg,
		Commits:       commits,
		RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
	})
	elapsed := time.Since(start)

	if len(commits) != 200 {
		t.Fatalf("len(commits) = %d, want 200", len(commits))
	}
	if eval.CompletionStatus != "complete" || !eval.ShouldMarkDone {
		t.Fatalf("unexpected eval: %+v", eval)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("NFR-1 budget exceeded: CommitsSinceFull + EvaluateDoD took %v (limit 500ms)", elapsed)
	}
}

func TestAgentDoD_BackwardCompatibility_NoMilestonesNoConfig(t *testing.T) {
	planRel := "lifecycle/backend-plans/legacy-3-be.md"
	legacyPlan := `---
title: Legacy Plan Without Milestones
type: plan-backend
status: approved
lineage: legacy
---

# Legacy Plan

Just prose instructions without any milestone headings.
`
	shellCmd := `echo "done without milestones"`
	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, false), []seedArtifact{
		{relPath: planRel, content: legacyPlan},
	})
	env.login("dev@test.local", "dev-pass-123")

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["status"] != "done" {
		t.Fatalf("run status = %v, want done", run["status"])
	}
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "done" {
		t.Fatalf("legacy plan status = %v, want done", artRow)
	}
}

func TestAgentDoD_NFR4_AutoCommitBeforeEvaluation(t *testing.T) {
	planRel := "lifecycle/backend-plans/nfr4-3-be.md"
	// Stub edits a file inside allowed_write_paths WITHOUT running git commit itself.
	// Supervisor auto-commit must commit the dirty file BEFORE DoD evaluates git state,
	// so the repo is clean, HEAD advanced (forward progress), and DoD evaluates cleanly.
	shellCmd := `mkdir -p internal && echo "uncommitted edit" > internal/auto_commit_file.txt && echo 'KAOS-STATUS: partial next=BE-1 reason="edited without manual commit"'`

	env := newAgentTestEnvWithCfg(t, dodTestCfgYAML(shellCmd, true), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("nfr4", 2, "", "")},
	})
	env.login("dev@test.local", "dev-pass-123")

	ch := make(chan []byte, 64)
	env.proj.Hub.Register(ch)
	defer env.proj.Hub.Unregister(ch)

	runID := startAgentRun(t, env, "backend-developer", planRel)
	run := waitForRunCompletion(t, env, runID)

	if run["completion_status"] != "partial" {
		t.Fatalf("completion_status = %v, want partial", run["completion_status"])
	}

	// Verify auto-commit committed internal/auto_commit_file.txt (HEAD message is the agent auto-commit).
	status, err := env.proj.Git.Status()
	if err != nil {
		t.Fatalf("Git.Status: %v", err)
	}
	if !strings.HasPrefix(status.HeadMessage, "agent(backend-developer): run "+runID) {
		t.Fatalf("expected auto-commit at HEAD for run %s, got HeadMessage=%q", runID, status.HeadMessage)
	}
	produced := toStringSlice(run["artifacts_produced"])
	foundProduced := false
	for _, p := range produced {
		if p == "internal/auto_commit_file.txt" {
			foundProduced = true
			break
		}
	}
	if !foundProduced {
		t.Fatalf("expected internal/auto_commit_file.txt in artifacts_produced, got %v", produced)
	}
	r, err := gogit.PlainOpen(env.projectRoot)
	if err != nil {
		t.Fatalf("PlainOpen: %v", err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatalf("Worktree: %v", err)
	}
	wtStatus, err := wt.Status()
	if err != nil {
		t.Fatalf("wt.Status: %v", err)
	}
	if fs, dirty := wtStatus["internal/auto_commit_file.txt"]; dirty {
		t.Fatalf("expected internal/auto_commit_file.txt to be cleanly committed, got status=%+v", fs)
	}

	// Verify agent.finished reported forward_progress=true (proving auto-commit happened BEFORE postAgentHeadSHA / DoD).
	var sawForward bool
	deadline := time.After(5 * time.Second)
	for {
		select {
		case raw := <-ch:
			var ev hub.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			p, _ := ev.Payload.(map[string]any)
			if ev.Type == "agent.finished" && p["run_id"] == runID {
				sawForward, _ = p["forward_progress"].(bool)
				goto done
			}
		case <-deadline:
			t.Fatal("timed out waiting for agent.finished event")
		}
	}
done:
	if !sawForward {
		t.Fatal("expected forward_progress=true from auto-commit before DoD evaluation")
	}
}
