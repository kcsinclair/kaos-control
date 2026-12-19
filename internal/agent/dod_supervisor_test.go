// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
)

func setupDoDSupervisorEnv(t *testing.T, shellCmd string) (string, *Manager, *index.Index, *kgit.Repo, *hub.Hub) {
	t.Helper()
	dir := t.TempDir()
	r, err := gogit.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	planRel := "lifecycle/backend-plans/demo-3-be.md"
	planAbs := filepath.Join(dir, planRel)
	if err := os.MkdirAll(filepath.Dir(planAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	planContent := `---
title: Demo Backend Plan
type: plan-backend
status: approved
lineage: demo
---

# Demo Plan

### BE-1. First milestone
### BE-2. Second milestone
### BE-3. Manual deploy [manual]
`
	if err := os.WriteFile(planAbs, []byte(planContent), 0o644); err != nil {
		t.Fatal(err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add(planRel); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: "Init", Email: "init@example.com", When: time.Now().Add(-5 * time.Minute)}
	if _, err := wt.Commit("initial plan", &gogit.CommitOptions{Author: sig, Committer: sig}); err != nil {
		t.Fatal(err)
	}

	gitRepo, err := kgit.Open(dir)
	if err != nil {
		t.Fatalf("kgit.Open: %v", err)
	}

	stages := []config.Stage{{Name: "backend-plans", Dir: "backend-plans"}}
	idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), dir, stages)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.IndexFile(planAbs); err != nil {
		t.Fatalf("IndexFile: %v", err)
	}

	h := hub.New()
	locks := lock.New(idx, h)
	trueVal := true
	projCfg := &config.Project{
		DefinitionOfDone: &config.DefinitionOfDoneConfig{
			Milestones:       &trueVal,
			CompletionMarker: &trueVal,
		},
	}
	ag := config.AgentConfig{
		Name:          "backend-developer",
		Roles:         []string{"backend-developer"},
		Driver:        "shell-stub",
		ActiveStatus:  "in-development",
		DoneOnSuccess: true,
		AllowedPaths:  []string{"internal"},
		ShellCommand:  shellCmd,
		PromptTemplates: map[string]string{
			"backend-developer": "Implement {target_path}",
		},
	}
	logsDir := t.TempDir()
	mgr := New([]config.AgentConfig{ag}, 2, idx, gitRepo, h, locks, nil, dir, logsDir, nil, config.AppAgentConfig{})
	mgr.SetProjectConfig(projCfg)
	t.Cleanup(mgr.Close)

	return dir, mgr, idx, gitRepo, h
}

func waitForFinishedEvent(t *testing.T, ch <-chan []byte) (milestoneEv *hub.Event, finishedEv hub.Event) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case raw := <-ch:
			var ev hub.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			if ev.Type == "agent.milestone_update" {
				cp := ev
				milestoneEv = &cp
			}
			if ev.Type == "agent.finished" || ev.Type == "agent.failed" {
				return milestoneEv, ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for agent.finished event")
		}
	}
}

func TestSuperviseDoDPartialOverrideAndComplete(t *testing.T) {
	// Run 1: commits only BE-1, falsely claims KAOS-STATUS: complete.
	cmd1 := `mkdir -p internal && echo "be1" > internal/be1.txt && git add internal/be1.txt && git -c user.name=Dev -c user.email=dev@example.com commit -m "feat: BE-1 done" && echo "KAOS-STATUS: complete"`
	dir, mgr, idx, _, h := setupDoDSupervisorEnv(t, cmd1)
	planRel := "lifecycle/backend-plans/demo-3-be.md"

	ch := make(chan []byte, 64)
	h.Register(ch)
	defer h.Unregister(ch)

	runID1, err := mgr.StartRunWithOptions(context.Background(), "backend-developer", planRel, StartRunOptions{
		Role: "backend-developer",
	}, nil)
	if err != nil {
		t.Fatalf("StartRunWithOptions 1: %v", err)
	}
	msEv, finEv := waitForFinishedEvent(t, ch)
	if finEv.Type != "agent.finished" {
		t.Fatalf("expected agent.finished, got %s: %+v", finEv.Type, finEv.Payload)
	}
	if msEv == nil {
		t.Fatal("expected agent.milestone_update event to be broadcast")
	}
	payload := finEv.Payload.(map[string]any)
	if payload["completion_status"] != "partial" {
		t.Fatalf("completion_status = %v, want partial", payload["completion_status"])
	}
	if payload["marker_mismatch"] != true {
		t.Fatalf("marker_mismatch = %v, want true", payload["marker_mismatch"])
	}
	if payload["forward_progress"] != true {
		t.Fatalf("forward_progress = %v, want true", payload["forward_progress"])
	}

	// Plan must remain in-development, NOT done.
	artRow, err := idx.Get(planRel)
	if err != nil || artRow == nil {
		t.Fatalf("idx.Get: %v, %v", artRow, err)
	}
	if artRow.Status != "in-development" {
		t.Fatalf("plan status = %q, want in-development", artRow.Status)
	}

	// Run record must persist DoD fields.
	runRow, err := idx.GetAgentRun(runID1)
	if err != nil || runRow == nil {
		t.Fatalf("GetAgentRun: %v, %v", runRow, err)
	}
	if runRow.CompletionStatus == nil || *runRow.CompletionStatus != "partial" {
		t.Fatalf("runRow.CompletionStatus = %v, want partial", runRow.CompletionStatus)
	}
	if !reflect.DeepEqual(runRow.MilestonesCompleted, []string{"BE-1"}) ||
		!reflect.DeepEqual(runRow.MilestonesRemaining, []string{"BE-2"}) ||
		!reflect.DeepEqual(runRow.MilestonesManual, []string{"BE-3"}) {
		t.Fatalf("unexpected runRow milestones: completed=%v remaining=%v manual=%v",
			runRow.MilestonesCompleted, runRow.MilestonesRemaining, runRow.MilestonesManual)
	}

	// Run 2: commits BE-2 and outputs KAOS-STATUS: complete -> plan becomes done.
	ag, _ := mgr.GetAgent("backend-developer")
	ag.ShellCommand = `echo "be2" > internal/be2.txt && git add internal/be2.txt && git -c user.name=Dev -c user.email=dev@example.com commit -m "feat: BE-2 done" && echo "KAOS-STATUS: complete"`
	mgr.SetAgents([]config.AgentConfig{*ag})

	runID2, err := mgr.StartRunWithOptions(context.Background(), "backend-developer", planRel, StartRunOptions{
		Role:              "backend-developer",
		ResumePrompt:      BuildResumePrompt(runRow.MilestonesCompleted, runRow.MilestonesRemaining),
		AutoContinueCount: 1,
	}, nil)
	if err != nil {
		t.Fatalf("StartRunWithOptions 2: %v", err)
	}
	_, finEv2 := waitForFinishedEvent(t, ch)
	payload2 := finEv2.Payload.(map[string]any)
	if payload2["completion_status"] != "complete" {
		t.Fatalf("run 2 completion_status = %v, want complete", payload2["completion_status"])
	}
	if payload2["auto_continue_count"] != float64(1) {
		t.Fatalf("run 2 auto_continue_count = %v, want 1", payload2["auto_continue_count"])
	}

	// Plan must now be done on disk and in index.
	artRow2, _ := idx.Get(planRel)
	if artRow2.Status != "done" {
		t.Fatalf("plan status after run 2 = %q, want done", artRow2.Status)
	}
	rawPlan, _ := os.ReadFile(filepath.Join(dir, planRel))
	if !strings.Contains(string(rawPlan), "status: done") {
		t.Fatalf("disk plan missing status: done:\n%s", string(rawPlan))
	}
	runRow2, _ := idx.GetAgentRun(runID2)
	if runRow2.AutoContinueCount != 1 {
		t.Fatalf("runRow2.AutoContinueCount = %d, want 1", runRow2.AutoContinueCount)
	}
}
