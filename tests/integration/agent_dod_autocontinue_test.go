// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	kaoshttp "github.com/kaos-control/kaos-control/internal/http"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/queue"
)

func dodAutoContinueCfgYAML(driver string, maxAutoContinues int, shellCmd string) string {
	shellLine := ""
	if shellCmd != "" {
		escaped := strings.ReplaceAll(shellCmd, "'", "''")
		shellLine = fmt.Sprintf("    shell_command: '%s'\n", escaped)
	}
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
    roles: [product-owner, analyst, reviewer, approver, backend-developer]
  - email: dev@test.local
    roles: [backend-developer, frontend-developer, test-developer]
  - email: qa@test.local
    roles: [qa]

required_plans:
  ticket: [plan-backend, plan-frontend, plan-test]
  epic: []

definition_of_done:
  milestones: true
  completion_marker: true
  max_auto_continues: %d

agents:
  - name: backend-developer
    role: [backend-developer]
    driver: %s
    active_status: in-development
    done_on_success: true
    source_types: [plan-backend]
    allowed_write_paths:
      - internal
      - cmd
%s    git_identity:
      name: Backend Developer Agent
      email: backend-developer@test.local
    prompt_templates:
      backend-developer: "Implement {target_path}"
`, maxAutoContinues, driver, shellLine)
}

func newDoDQueueTestEnv(t *testing.T, cfgYAML string, seeds []seedArtifact) *queueTestEnv {
	t.Helper()

	root := t.TempDir()
	dataDir := t.TempDir()

	for _, s := range []string{
		"ideas", "requirements", "backend-plans", "frontend-plans",
		"test-plans", "tests", "prototypes", "releases", "sprints", "defects",
	} {
		if err := os.MkdirAll(filepath.Join(root, "lifecycle", s), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "lifecycle", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	repo, err := gogit.PlainInit(root, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := repo.Config()
	cfg.User.Name = "Test User"
	cfg.User.Email = "test@test.local"
	if err := repo.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add("lifecycle/config.yaml"); err != nil {
		t.Fatal(err)
	}
	for _, s := range seeds {
		abs := filepath.Join(root, s.relPath)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(s.content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(s.relPath); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wt.Commit("initial commit", &gogit.CommitOptions{
		Author: &object.Signature{Name: "Test User", Email: "test@test.local", When: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	if ref, err := repo.Head(); err == nil && ref.Name().Short() != "main" {
		_ = repo.CreateBranch(&gitconfig.Branch{Name: "main"})
	}

	authStore, err := auth.Open(filepath.Join(dataDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { authStore.Close() })
	for _, u := range []struct{ email, name, pass string }{
		{"admin@test.local", "Admin", "admin-pass-123"},
		{"dev@test.local", "Developer", "dev-pass-123"},
		{"qa@test.local", "QA Engineer", "qa-pass-123"},
	} {
		_ = authStore.CreateUser(u.email, u.name, u.pass, false)
	}

	entry := &config.ProjectEntry{
		Name:        "testproject",
		Path:        root,
		Description: "dod queue test project",
	}
	proj, err := project.Open(entry, dataDir, project.OpenOptions{
		MaxConcurrentAgents:      4,
		DevopsLogDir:             dataDir,
		SkipArchitectureScaffold: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { proj.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	proj.StartWatcher(ctx)
	proj.StartLockReaper(ctx)

	queueStore, err := queue.Open(filepath.Join(dataDir, "queue.db"))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queueStore.Close() })

	appHub := hub.New()
	// Wire full ProjectAccess mirroring cmd/kaos-control/main.go.
	projectLookup := func(name string) (queue.ProjectAccess, bool) {
		if name != "testproject" || proj.Agents == nil {
			return queue.ProjectAccess{}, false
		}
		return queue.ProjectAccess{
			StartRun: func(runCtx context.Context, agentName, targetPath string) (string, error) {
				return proj.Agents.StartRun(runCtx, agentName, targetPath, "", nil)
			},
			StartRunWithOptions: func(runCtx context.Context, agentName, targetPath, resumePrompt string, autoContinueCount int) (string, error) {
				return proj.Agents.StartRunWithOptions(runCtx, agentName, targetPath, agent.StartRunOptions{
					ResumePrompt:      resumePrompt,
					AutoContinueCount: autoContinueCount,
				}, nil)
			},
			MaxAutoContinues: func(agentName string) int {
				ag, ok := proj.Agents.GetAgent(agentName)
				if !ok || ag == nil {
					return 0
				}
				return config.EffectiveDefinitionOfDone(proj.Config(), *ag).MaxAutoContinues
			},
			RecordFeedEvent: func(eventType, actor, artifactPath, runID, summary string) {
				ev := &index.EventRow{
					EventType: eventType,
					Timestamp: time.Now().Unix(),
					Actor:     actor,
					Summary:   summary,
				}
				if artifactPath != "" {
					ap := artifactPath
					ev.ArtifactPath = &ap
				}
				if runID != "" {
					rid := runID
					ev.RunID = &rid
				}
				if err := proj.Idx.InsertEvent(ev); err == nil && proj.Hub != nil {
					proj.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: ev})
				}
			},
			ArtifactStatus: func(relPath string) string {
				row, err := proj.Idx.Get(relPath)
				if err != nil || row == nil {
					return ""
				}
				return row.Status
			},
			Hub: proj.Hub,
		}, true
	}

	dispatcher := queue.New(queueStore, projectLookup, appHub, queue.Config{
		TickInterval: 40 * time.Millisecond,
	})
	dispatcher.Start(ctx)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	srv := kaoshttp.New(kaoshttp.ServerConfig{
		Listener: ln,
		Auth:     authStore,
		Queue:    dispatcher,
		AppHub:   appHub,
	}, map[string]*project.Project{
		"testproject": proj,
	})
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.ListenAndServe(ctx) }()

	baseURL := "http://" + ln.Addr().String()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/api/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	env := &testEnv{
		t:           t,
		projectRoot: root,
		dataDir:     dataDir,
		baseURL:     baseURL,
		cancel:      cancel,
		authStore:   authStore,
		proj:        proj,
	}
	env.login("admin@test.local", "admin-pass-123")

	t.Cleanup(func() {
		cancel()
		select {
		case <-srvDone:
		case <-time.After(5 * time.Second):
		}
	})

	return &queueTestEnv{
		testEnv:    env,
		queueStore: queueStore,
		dispatcher: dispatcher,
		appHub:     appHub,
	}
}

// waitForTerminalRunCount polls the index until at least wantCount terminal
// runs exist for targetPath and returns them ordered oldest-first.
func waitForTerminalRunCount(t *testing.T, idx *index.Index, targetPath string, wantCount int, timeout time.Duration) []*index.AgentRunRow {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rows, err := idx.ListAgentRuns("", 50)
		if err == nil {
			var matched []*index.AgentRunRow
			for _, r := range rows {
				if r.TargetPath == targetPath && r.Status != "running" {
					matched = append(matched, r)
				}
			}
			if len(matched) >= wantCount {
				// ListAgentRuns returns newest-first; reverse to chronological order.
				for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
					matched[i], matched[j] = matched[j], matched[i]
				}
				return matched
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d terminal runs on %s", wantCount, targetPath)
	return nil
}

func TestAutoContinue_ProgressAdvancesAndCompletes(t *testing.T) {
	planRel := "lifecycle/backend-plans/ac4-3-be.md"
	promptDir := t.TempDir()

	// Fake claude captures the -p prompt on each invocation; run 1 commits BE-1..BE-2
	// and exits partial, run 2 commits BE-3..BE-4 and exits complete.
	script := fmt.Sprintf(`
PROMPT=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then
    shift
    PROMPT="$1"
  fi
  shift
done
mkdir -p internal
if [ ! -f internal/.ac_run1 ]; then
  touch internal/.ac_run1
  printf '%%s' "$PROMPT" > "%s/prompt_1.txt"
  for i in 1 2; do
    echo "m$i" > "internal/ac$i.txt"
    git add "internal/ac$i.txt"
    git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i implemented" >/dev/null
  done
  printf '%%s\n' '{"type":"system","subtype":"init","permissionMode":"bypassPermissions","model":"claude-sonnet-4-6"}'
  printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"Checkpoint.\nKAOS-STATUS: partial next=BE-3 reason=\"checkpoint\""}'
else
  printf '%%s' "$PROMPT" > "%s/prompt_2.txt"
  for i in 3 4; do
    echo "m$i" > "internal/ac$i.txt"
    git add "internal/ac$i.txt"
    git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$i implemented" >/dev/null
  done
  printf '%%s\n' '{"type":"system","subtype":"init","permissionMode":"bypassPermissions","model":"claude-sonnet-4-6"}'
  printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"All done.\nKAOS-STATUS: complete"}'
fi
exit 0
`, promptDir, promptDir)
	setupFakeClaudeWithScript(t, script)

	env := newDoDQueueTestEnv(t, dodAutoContinueCfgYAML("claude-code-cli", 2, ""), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("ac4", 4, "", "")},
	})

	resp := env.doRequest("POST", "/api/queue", map[string]any{
		"project":       "testproject",
		"artifact_path": planRel,
		"agent":         "backend-developer",
	})
	requireStatus(t, resp, 201)
	resp.Body.Close()

	runs := waitForTerminalRunCount(t, env.proj.Idx, planRel, 2, 15*time.Second)
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(runs))
	}
	if runs[0].AutoContinueCount != 0 || runs[0].CompletionStatus == nil || *runs[0].CompletionStatus != "partial" {
		t.Fatalf("unexpected run 1: ac=%d status=%v", runs[0].AutoContinueCount, runs[0].CompletionStatus)
	}
	if runs[1].AutoContinueCount != 1 || runs[1].CompletionStatus == nil || *runs[1].CompletionStatus != "complete" {
		t.Fatalf("unexpected run 2: ac=%d status=%v", runs[1].AutoContinueCount, runs[1].CompletionStatus)
	}

	// Verify run 2 received the exact canonical FR-4.2 resume preamble.
	p2Bytes, err := os.ReadFile(filepath.Join(promptDir, "prompt_2.txt"))
	if err != nil {
		t.Fatalf("read prompt_2.txt: %v", err)
	}
	wantPreamble := "RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-2]. Resume implementation at milestone BE-3. Remaining milestones: [BE-3..BE-4]."
	if !strings.HasPrefix(string(p2Bytes), wantPreamble) {
		t.Fatalf("run 2 prompt did not start with expected resume preamble:\ngot:  %q\nwant: %q", string(p2Bytes), wantPreamble)
	}

	// Plan must now be done.
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "done" {
		t.Fatalf("plan status = %v, want done", artRow)
	}
}

func TestAutoContinue_ZeroProgressGuardAbortsLoop(t *testing.T) {
	planRel := "lifecycle/backend-plans/stall-3-be.md"
	// Run 1 commits BE-1 (forward progress -> triggers auto-continue 1).
	// Run 2 makes ZERO commits and ZERO new milestones -> zero-progress guard aborts immediately (no run 3).
	shellCmd := `mkdir -p internal; if [ ! -f internal/.stall_run1 ]; then touch internal/.stall_run1; echo "m1" > internal/s1.txt && git add internal/s1.txt && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-1 done"; echo 'KAOS-STATUS: partial next=BE-2 reason="checkpoint"'; else echo 'KAOS-STATUS: partial next=BE-2 reason="stuck with no changes"'; fi`

	env := newDoDQueueTestEnv(t, dodAutoContinueCfgYAML("shell-stub", 3, shellCmd), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("stall", 4, "", "")},
	})

	ch := make(chan []byte, 128)
	env.proj.Hub.Register(ch)
	defer env.proj.Hub.Unregister(ch)

	resp := env.doRequest("POST", "/api/queue", map[string]any{
		"project":       "testproject",
		"artifact_path": planRel,
		"agent":         "backend-developer",
	})
	requireStatus(t, resp, 201)
	resp.Body.Close()

	// Wait for agent.auto_continue_stalled WS event.
	sawStalled := false
	deadline := time.After(15 * time.Second)
	for !sawStalled {
		select {
		case raw := <-ch:
			var ev hub.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			if ev.Type == "agent.auto_continue_stalled" {
				sawStalled = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for agent.auto_continue_stalled WS event")
		}
	}

	// Give the dispatcher a couple of ticks to confirm NO run 3 is started or enqueued.
	time.Sleep(250 * time.Millisecond)

	pending, err := env.queueStore.ListByState(queue.StatePending)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending jobs after zero-progress abort, got %d", len(pending))
	}
	runs := waitForTerminalRunCount(t, env.proj.Idx, planRel, 2, 5*time.Second)
	if len(runs) != 2 {
		t.Fatalf("expected exactly 2 runs (no run 3), got %d", len(runs))
	}

	// Feed event recorded in index.
	events, err := env.proj.Idx.ListEvents(50, 0, nil)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	sawFeed := false
	for _, ev := range events {
		if ev.EventType == "agent_stalled" {
			sawFeed = true
			break
		}
	}
	if !sawFeed {
		t.Fatalf("expected agent_stalled feed event, got %+v", events)
	}

	// Plan remains in-development.
	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "in-development" {
		t.Fatalf("plan status = %v, want in-development", artRow)
	}
}

func TestAutoContinue_MaxBudgetExhausted(t *testing.T) {
	planRel := "lifecycle/backend-plans/budget-3-be.md"
	// Commits 1 milestone per run on a 5-milestone plan; max_auto_continues=1 -> exactly 2 runs execute.
	shellCmd := `mkdir -p internal; N=1; if [ -f internal/.step ]; then N=$(cat internal/.step); fi; echo $((N+1)) > internal/.step; echo "step $N" > "internal/b$N.txt" && git add "internal/b$N.txt" && git -c user.name=Dev -c user.email=dev@test.local commit -m "feat: BE-$N done"; NEXT=$((N+1)); echo "KAOS-STATUS: partial next=BE-$NEXT reason=\"budget test\""`

	env := newDoDQueueTestEnv(t, dodAutoContinueCfgYAML("shell-stub", 1, shellCmd), []seedArtifact{
		{relPath: planRel, content: makeMilestonePlan("budget", 5, "", "")},
	})

	ch := make(chan []byte, 128)
	env.proj.Hub.Register(ch)
	defer env.proj.Hub.Unregister(ch)

	resp := env.doRequest("POST", "/api/queue", map[string]any{
		"project":       "testproject",
		"artifact_path": planRel,
		"agent":         "backend-developer",
	})
	requireStatus(t, resp, 201)
	resp.Body.Close()

	// Wait for agent.auto_continue_exhausted WS event.
	sawExhausted := false
	deadline := time.After(15 * time.Second)
	for !sawExhausted {
		select {
		case raw := <-ch:
			var ev hub.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}
			if ev.Type == "agent.auto_continue_exhausted" {
				sawExhausted = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for agent.auto_continue_exhausted WS event")
		}
	}

	time.Sleep(250 * time.Millisecond)

	pending, _ := env.queueStore.ListByState(queue.StatePending)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending jobs after budget exhausted, got %d", len(pending))
	}
	runs := waitForTerminalRunCount(t, env.proj.Idx, planRel, 2, 5*time.Second)
	if len(runs) != 2 {
		t.Fatalf("expected exactly 2 runs (initial + 1 auto-continue), got %d", len(runs))
	}

	events, err := env.proj.Idx.ListEvents(50, 0, nil)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	sawFeed := false
	for _, ev := range events {
		if ev.EventType == "agent_auto_continue_exhausted" {
			sawFeed = true
			break
		}
	}
	if !sawFeed {
		t.Fatalf("expected agent_auto_continue_exhausted feed event, got %+v", events)
	}

	artRow, _ := env.proj.Idx.Get(planRel)
	if artRow == nil || artRow.Status != "in-development" {
		t.Fatalf("plan status = %v, want in-development", artRow)
	}
}

func TestResumeAPI_DispatchesInDevelopmentPlan(t *testing.T) {
	planRel := "lifecycle/backend-plans/resumeapi-3-be.md"
	promptDir := t.TempDir()

	// Fake claude records each invocation's prompt to prompt_1.txt, prompt_2.txt, etc.
	script := fmt.Sprintf(`
PROMPT=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then
    shift
    PROMPT="$1"
  fi
  shift
done
COUNT=1
if [ -f "%s/count" ]; then COUNT=$(cat "%s/count"); fi
echo $((COUNT+1)) > "%s/count"
printf '%%s' "$PROMPT" > "%s/prompt_${COUNT}.txt"
printf '%%s\n' '{"type":"system","subtype":"init","permissionMode":"bypassPermissions","model":"claude-sonnet-4-6"}'
printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"KAOS-STATUS: partial next=BE-2 reason=\"still working\""}'
exit 0
`, promptDir, promptDir, promptDir, promptDir)
	setupFakeClaudeWithScript(t, script)

	// Seed the plan ALREADY in `in-development` (NOT approved).
	inDevPlan := strings.Replace(makeMilestonePlan("resumeapi", 3, "", ""), "status: approved", "status: in-development", 1)
	env := newDoDQueueTestEnv(t, dodAutoContinueCfgYAML("claude-code-cli", 0, ""), []seedArtifact{
		{relPath: planRel, content: inDevPlan},
	})

	// 1. POST /api/queue with resume_prompt -> 201 and dispatcher executes it (NOT skipped despite status != approved).
	queueResume := "RESUME INSTRUCTION: Previous run completed milestones [BE-1]. Resume implementation at milestone BE-2. Remaining milestones: [BE-2..BE-3]."
	qResp := env.doRequest("POST", "/api/queue", map[string]any{
		"project":       "testproject",
		"artifact_path": planRel,
		"agent":         "backend-developer",
		"resume_prompt": queueResume,
	})
	requireStatus(t, qResp, 201)
	qData := readJSON(t, qResp)
	jobID, _ := qData["id"].(string)
	if jobID == "" {
		t.Fatalf("expected id in 201 response: %+v", qData)
	}
	finalJob := env.waitForJobState(jobID, "completed", "failed", "skipped")
	if finalJob["state"] != "completed" {
		t.Fatalf("expected queue job to complete (not skipped), got %+v", finalJob)
	}
	p1, err := os.ReadFile(filepath.Join(promptDir, "prompt_1.txt"))
	if err != nil {
		t.Fatalf("read prompt_1.txt: %v", err)
	}
	if !strings.Contains(string(p1), queueResume) {
		t.Fatalf("queue-dispatched prompt missing resume_prompt:\n%s", string(p1))
	}

	// 2. POST /api/p/testproject/agents/backend-developer/run with resume_prompt -> 202 and prompt contains preamble.
	directResume := "RESUME INSTRUCTION: Direct API resume at BE-2."
	rResp := env.doRequest("POST", "/api/p/testproject/agents/backend-developer/run", map[string]any{
		"target_path":   planRel,
		"resume_prompt": directResume,
	})
	requireStatus(t, rResp, 202)
	rData := readJSON(t, rResp)
	runID, _ := rData["run_id"].(string)
	if runID == "" {
		t.Fatalf("expected run_id in 202 response: %+v", rData)
	}
	waitForRunCompletion(t, env.testEnv, runID)

	p2, err := os.ReadFile(filepath.Join(promptDir, "prompt_2.txt"))
	if err != nil {
		t.Fatalf("read prompt_2.txt: %v", err)
	}
	if !strings.Contains(string(p2), directResume) {
		t.Fatalf("direct-run prompt missing resume_prompt:\n%s", string(p2))
	}
}
