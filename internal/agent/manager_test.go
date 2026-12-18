// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
)

// newMinimalManager creates a Manager backed by a real SQLite index for use in
// driver-map and semaphore tests. The returned cleanup must be called at test end.
func newMinimalManager(t *testing.T, agents []config.AgentConfig, maxConcurrent int) (*Manager, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	h := hub.New()
	idx, err := index.Open(filepath.Join(tmpDir, "mgr-test.db"), tmpDir, nil,
		index.WithHub(h),
	)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	locks := lock.New(idx, h)
	mgr := New(agents, maxConcurrent, idx, nil, h, locks, nil, tmpDir, "", nil, config.AppAgentConfig{})
	return mgr, func() { idx.Close() }
}

// ---------------------------------------------------------------------------
// T-6: Driver-map wiring
// ---------------------------------------------------------------------------

// TestManager_DriverMapComplete verifies that every expected driver is present
// in the manager's driver map after New() (T-6, T-7 regression guard).
func TestManager_DriverMapComplete(t *testing.T) {
	mgr, cleanup := newMinimalManager(t, nil, 4)
	defer cleanup()

	required := []string{
		"claude-code-cli", "claude-mediated", "claude-env",
		"codex-cli", "openai-compatible", "gemini", "gemini-cli", "shell-stub",
	}
	for _, name := range required {
		if _, ok := mgr.drivers[name]; !ok {
			t.Errorf("driver %q missing from driver map", name)
		}
	}
}

// TestManager_OllamaDriverRejected verifies that StartRun with driver="ollama"
// is explicitly rejected with a helpful deprecation error message.
func TestManager_OllamaDriverRejected(t *testing.T) {
	agents := []config.AgentConfig{
		{
			Name:            "legacy-agent",
			Roles:           []string{"analyst"},
			Driver:          "ollama",
			Model:           "llama3",
			PromptTemplates: map[string]string{"analyst": "test"},
		},
	}
	mgr, cleanup := newMinimalManager(t, agents, 4)
	defer cleanup()

	_, err := mgr.StartRun(context.Background(), "legacy-agent", "lifecycle/ideas/test.md", "analyst", nil)
	if err == nil || !strings.Contains(err.Error(), "no longer supported") {
		t.Fatalf("expected 'no longer supported' error for driver ollama, got: %v", err)
	}
}

// TestManager_OpenAICompatibleDriverWired verifies that StartRun with an openai-compatible
// agent correctly routes to the driver.
func TestManager_OpenAICompatibleDriverWired(t *testing.T) {
	agents := []config.AgentConfig{
		{
			Name:     "openai-agent",
			Roles:    []string{"analyst"},
			Driver:   "openai-compatible",
			Provider: "test-prov",
			Model:    "gemma-4",
			PromptTemplates: map[string]string{
				"analyst": "test prompt {target_path}",
			},
		},
	}
	mgr, cleanup := newMinimalManager(t, agents, 4)
	defer cleanup()

	_, err := mgr.StartRun(context.Background(), "openai-agent", "lifecycle/ideas/test.md", "analyst", nil)
	if err != nil && strings.Contains(err.Error(), "unknown driver") {
		t.Errorf("StartRun returned 'unknown driver' for openai-compatible: %v", err)
	}
}

// TestManager_ClaudeEnvDriverWired verifies that StartRun with a claude-env
// agent does not return an "unknown driver" error (the driver is wired).
func TestManager_ClaudeEnvDriverWired(t *testing.T) {
	agents := []config.AgentConfig{
		{
			Name:      "env-agent",
			Roles:     []string{"analyst"},
			Driver:    "claude-env",
			BaseURL:   "http://localhost:11434",
			AuthToken: "test-token",
			Model:     "claude-opus-4-6",
			PromptTemplates: map[string]string{
				"analyst": "test prompt {target_path}",
			},
		},
	}
	mgr, cleanup := newMinimalManager(t, agents, 4)
	defer cleanup()

	_, err := mgr.StartRun(context.Background(), "env-agent", "lifecycle/ideas/test.md", "analyst", nil)
	if err != nil && strings.Contains(err.Error(), "unknown driver") {
		t.Errorf("StartRun returned 'unknown driver' for claude-env: %v", err)
	}
	// The run may fail for other reasons (e.g. claude binary absent), which is fine.
}

// TestManager_UnknownDriverReturnsError verifies that an agent referencing a
// truly unknown driver returns an error containing "unknown driver" (T-6).
func TestManager_UnknownDriverReturnsError(t *testing.T) {
	agents := []config.AgentConfig{
		{
			Name:   "mystery-agent",
			Roles:  []string{"analyst"},
			Driver: "truly-unknown-driver",
			PromptTemplates: map[string]string{
				"analyst": "test prompt",
			},
		},
	}
	mgr, cleanup := newMinimalManager(t, agents, 4)
	defer cleanup()

	_, err := mgr.StartRun(context.Background(), "mystery-agent", "", "analyst", nil)
	if err == nil {
		t.Fatal("expected error for unknown driver, got nil")
	}
	if !strings.Contains(err.Error(), "unknown driver") {
		t.Errorf("expected 'unknown driver' in error, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// T-6: Semaphore behaviour
// ---------------------------------------------------------------------------

// stubAgent returns an AgentConfig for the shell-stub driver with an optional
// shell command. An empty shellCmd uses the stub's default (quick result event).
func stubAgent(name, shellCmd string) config.AgentConfig {
	return config.AgentConfig{
		Name:         name,
		Roles:        []string{"analyst"},
		Driver:       "shell-stub",
		ShellCommand: shellCmd,
		PromptTemplates: map[string]string{
			"analyst": "test",
		},
	}
}

// waitForRunStatus polls GetRun until the run's status differs from "running"
// or the deadline is reached. Returns true when the status changed.
func waitForRunStatus(mgr *Manager, runID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		row, err := mgr.GetRun(runID)
		if err == nil && row != nil && row.Status != "running" {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// TestManager_SemaphoreErrBusy verifies that when max_concurrent_agents=1 is
// reached, the next StartRun returns ErrBusy (T-6).
func TestManager_SemaphoreErrBusy(t *testing.T) {
	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{
		stubAgent("stub", "sleep 60"),
	}, 1)
	defer cleanup()

	ctx := context.Background()

	// Run 1: long-running, holds the semaphore.
	runID1, err := mgr.StartRun(ctx, "stub", "target/one.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun run1: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Kill(runID1)
		waitForRunStatus(mgr, runID1, 3*time.Second)
	})

	// Run 2: semaphore is full → ErrBusy.
	_, err2 := mgr.StartRun(ctx, "stub", "target/two.md", "analyst", nil)
	if err2 != ErrBusy {
		t.Errorf("expected ErrBusy when semaphore is full, got: %v", err2)
	}
}

// TestManager_SemaphoreReleasedAfterRun verifies that the semaphore slot is
// released once a run finishes (T-6).
func TestManager_SemaphoreReleasedAfterRun(t *testing.T) {
	mgr, cleanup := newMinimalManager(t, []config.AgentConfig{
		stubAgent("stub", ""), // default: quick exit
	}, 1)
	defer cleanup()

	ctx := context.Background()

	// Run 1: quick exit.
	runID1, err := mgr.StartRun(ctx, "stub", "target/one.md", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun run1: %v", err)
	}

	// Wait for run1 to complete and release the semaphore.
	if !waitForRunStatus(mgr, runID1, 5*time.Second) {
		t.Fatal("run1 did not complete within 5s")
	}

	// Run 2: semaphore should be free — must not get ErrBusy.
	runID2, err2 := mgr.StartRun(ctx, "stub", "target/two.md", "analyst", nil)
	if err2 == ErrBusy {
		t.Error("semaphore not released after run1 completed")
	}
	// Clean up run2 if it started successfully.
	if err2 == nil {
		t.Cleanup(func() {
			_ = mgr.Kill(runID2)
			waitForRunStatus(mgr, runID2, 3*time.Second)
		})
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func newGitManager(t *testing.T, agents []config.AgentConfig) (*Manager, *kgit.Repo, *hub.Hub, string, func()) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git CLI not found in PATH")
	}
	dir := t.TempDir()
	runGit(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "seed.txt")
	runGit(t, dir, "commit", "-m", "initial")
	runGit(t, dir, "repack", "-ad")

	repo, err := kgit.Open(dir)
	if err != nil {
		t.Fatalf("kgit.Open: %v", err)
	}
	// Warm up go-git's packfile index cache just like a long-lived daemon.
	if _, err := repo.Status(); err != nil {
		t.Fatalf("initial repo.Status: %v", err)
	}

	h := hub.New()
	dbDir := t.TempDir()
	idx, err := index.Open(filepath.Join(dbDir, "mgr-git-test.db"), dir, nil, index.WithHub(h))
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	locks := lock.New(idx, h)
	mgr := New(agents, 2, idx, repo, h, locks, nil, dir, "", nil, config.AppAgentConfig{})
	return mgr, repo, h, dir, func() { idx.Close() }
}

// TestManager_EndOfRunCommitSurvivesMidRunRepack verifies that when git gc /
// git repack -ad runs while an agent is executing, the end-of-run auto-commit
// still discovers and commits the agent's changes instead of failing with
// "git status: object not found".
func TestManager_EndOfRunCommitSurvivesMidRunRepack(t *testing.T) {
	// The stub simulates an external commit + repack/gc behind the open Repo
	// handle, then writes a new file inside the agent's allowed path.
	cmd := `
set -e
echo "external" > external.txt
GIT_AUTHOR_NAME=Ext GIT_AUTHOR_EMAIL=ext@example.com GIT_COMMITTER_NAME=Ext GIT_COMMITTER_EMAIL=ext@example.com git add external.txt
GIT_AUTHOR_NAME=Ext GIT_AUTHOR_EMAIL=ext@example.com GIT_COMMITTER_NAME=Ext GIT_COMMITTER_EMAIL=ext@example.com git commit -q -m "external mid-run commit"
git repack -q -ad
git gc -q --prune=now
mkdir -p out
echo "agent work" > out/result.txt
printf '{"type":"result","subtype":"success","is_error":false}\n'
`
	ag := stubAgent("stub", cmd)
	ag.AllowedPaths = []string{"out/"}

	mgr, repo, _, _, cleanup := newGitManager(t, []config.AgentConfig{ag})
	defer cleanup()

	runID, err := mgr.StartRun(context.Background(), "stub", "", "analyst", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if !waitForRunStatus(mgr, runID, 10*time.Second) {
		t.Fatal("run did not complete within 10s")
	}

	row, err := mgr.GetRun(runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.Status != "done" {
		t.Fatalf("status = %q, want done", row.Status)
	}
	if len(row.ErrorDetails) != 0 {
		t.Errorf("expected no error_details on clean commit, got %+v", row.ErrorDetails)
	}

	summary, err := repo.Status()
	if err != nil {
		t.Fatalf("repo.Status after run: %v", err)
	}
	if summary.Dirty {
		t.Errorf("expected clean working tree after end-of-run commit, got Dirty=true")
	}
	wantPrefix := "agent(stub): run " + runID + " [done]"
	if summary.HeadMessage != wantPrefix {
		t.Errorf("HeadMessage = %q, want %q", summary.HeadMessage, wantPrefix)
	}
}

// TestManager_EndOfRunGitFailureSurfacedOnRun verifies that if end-of-run git
// status or commit still fails after reopening the repository, the failure is
// NOT silently dropped: it is persisted in the run's error_details and
// remediation, broadcast on the terminal WS event, and noted in the activity
// feed summary.
func TestManager_EndOfRunGitFailureSurfacedOnRun(t *testing.T) {
	cases := []struct {
		name   string
		cmd    string
		wantOp string
	}{
		{
			name: "status fails when objects are unrecoverable",
			// Removing all packfiles while HEAD still points to a packed commit
			// causes ModifiedFiles (git status) to fail with object not found
			// even after reopening the repository.
			cmd: `
set -e
mkdir -p out
echo "uncommitted work" > out/result.txt
rm -rf .git/objects/pack/*
printf '{"type":"result","subtype":"success","is_error":false}\n'
`,
			wantOp: "status",
		},
		{
			name: "commit fails when HEAD is missing",
			// Removing .git/HEAD lets ModifiedFiles see the untracked file,
			// then AddAndCommit fails with reference not found.
			cmd: `
set -e
mkdir -p out
echo "uncommitted work" > out/result.txt
rm -rf .git/HEAD .git/refs
printf '{"type":"result","subtype":"success","is_error":false}\n'
`,
			wantOp: "commit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ag := stubAgent("stub", tc.cmd)
			ag.AllowedPaths = []string{"out/"}

			mgr, _, h, _, cleanup := newGitManager(t, []config.AgentConfig{ag})
			defer cleanup()

			evCh := make(chan []byte, 64)
			h.Register(evCh)
			defer h.Unregister(evCh)

			runID, err := mgr.StartRun(context.Background(), "stub", "", "analyst", nil)
			if err != nil {
				t.Fatalf("StartRun: %v", err)
			}
			if !waitForRunStatus(mgr, runID, 10*time.Second) {
				t.Fatal("run did not complete within 10s")
			}

			row, err := mgr.GetRun(runID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if row.ErrorDetails == nil {
				t.Fatal("expected error_details to be populated on git failure, got nil")
			}
			if got, _ := row.ErrorDetails["git_operation"].(string); got != tc.wantOp {
				t.Errorf("error_details.git_operation = %q, want %q", got, tc.wantOp)
			}
			if got, _ := row.ErrorDetails["git_error"].(string); got == "" {
				t.Errorf("expected non-empty error_details.git_error, got %+v", row.ErrorDetails)
			}
			if got, _ := row.ErrorDetails["uncommitted_changes"].(bool); !got {
				t.Errorf("error_details.uncommitted_changes = %v, want true", row.ErrorDetails["uncommitted_changes"])
			}
			if len(row.Remediation) == 0 {
				t.Errorf("expected remediation note about uncommitted changes, got empty")
			}

			// Drain hub events and assert both agent.finished and feed.new surfaced the git failure.
			var sawFinished, sawFeed bool
			deadline := time.After(2 * time.Second)
			for !(sawFinished && sawFeed) {
				select {
				case raw := <-evCh:
					var evt struct {
						Type    string         `json:"type"`
						Payload map[string]any `json:"payload"`
					}
					if err := json.Unmarshal(raw, &evt); err != nil {
						continue
					}
					if evt.Type == "agent.finished" && evt.Payload["run_id"] == runID {
						sawFinished = true
						if got, _ := evt.Payload["uncommitted_changes"].(bool); !got {
							t.Errorf("agent.finished payload uncommitted_changes = %v, want true", evt.Payload["uncommitted_changes"])
						}
						if got, _ := evt.Payload["git_error"].(string); got == "" {
							t.Errorf("agent.finished payload missing git_error: %+v", evt.Payload)
						}
						if _, ok := evt.Payload["error_details"].(map[string]any); !ok {
							t.Errorf("agent.finished payload missing error_details: %+v", evt.Payload)
						}
					}
					if evt.Type == "feed.new" {
						if summary, _ := evt.Payload["summary"].(string); strings.Contains(summary, "uncommitted changes") {
							sawFeed = true
						}
					}
				case <-deadline:
					t.Fatalf("timed out waiting for hub events (sawFinished=%v, sawFeed=%v)", sawFinished, sawFeed)
				}
			}
		})
	}
}
