// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

// CLI integration tests for the `queue` and `agents` subcommand groups.
//
// Tests cover Milestones 2–5 of lifecycle/test-plans/cli-queue-and-agent-runs-5-test.md:
//
//	M2 – Help discovery, project inference (FR-13), authentication precedence
//	     and token hygiene (FR-14), exit codes & stdout/stderr separation (FR-15, NFR-4)
//	M3 – queue pause|resume|add|list|status|cancel (FR-1..FR-6, NFR-3)
//	M4 – agents list|run|runs|show|log [--follow|-f]|kill (FR-7..FR-12)
//	M5 – Loopback query latency target (< 300ms, NFR-2)
package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/queue"
)

// ─── Harness ──────────────────────────────────────────────────────────────────

type queueAgentsEnv struct {
	baseURL      string
	authStore    *auth.Store
	cfgHome      string
	projectsDir  string
	dataDir      string
	projectName  string
	projectRoot  string
	unmappedName string
	unmappedRoot string
	currentUser  string
	adminEmail   string
	analystEmail string
	qaEmail      string
	devEmail     string
	showRunID    string
	failedRunID  string
	killedRunID  string
	commitSHA    string
	commitMsg    string
}

const agentSecretSentinel = "super-secret-agent-token-do-not-leak"

func startQueueAgentsEnv(t *testing.T) *queueAgentsEnv {
	t.Helper()

	cu, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}

	const (
		adminEmail   = "admin@qa-cli.local"
		analystEmail = "analyst@qa-cli.local"
		qaEmail      = "qa@qa-cli.local"
		devEmail     = "dev@qa-cli.local"
		projectName  = "qa-cli-main"
		unmappedName = "qa-cli-unmapped"
		showRunID    = "aa11bb22cc33dd44"
		failedRunID  = "bb22cc33dd44ee55"
		killedRunID  = "cc33dd44ee55ff66"
		commitMsg    = "feat(queue): implement filtered jobs endpoint"
	)

	port := freePort(t)
	cfgHome := evalSymlinksOrClean(t.TempDir())
	dataDir := evalSymlinksOrClean(t.TempDir())
	projectsDir := filepath.Join(cfgHome, "projects")
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll projectsDir: %v", err)
	}

	// ── 1. Main project ──────────────────────────────────────────────────
	projectRoot := evalSymlinksOrClean(t.TempDir())
	for _, stage := range []string{
		"ideas", "requirements", "backend-plans", "frontend-plans",
		"test-plans", "tests", "prototypes", "releases", "defects", "docs", "architecture",
	} {
		if err := os.MkdirAll(filepath.Join(projectRoot, "lifecycle", stage), 0o755); err != nil {
			t.Fatalf("MkdirAll stage %s: %v", stage, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(projectRoot, "nested", "deep", "pkg"), 0o755); err != nil {
		t.Fatalf("MkdirAll nested: %v", err)
	}

	fastStubCmd := `printf '{"type":"assistant","message":{"content":[{"type":"text","text":"fast stub completed"}]}}\n{"type":"result","subtype":"success","is_error":false,"result":"fast stub ok"}\n'`
	// stream-stub waits briefly so --follow attaches while status == "running",
	// emits 3 lines spaced ~120ms apart, then emits a Claude result line.
	streamStubCmd := `sleep 0.4; ` +
		`printf '{"type":"assistant","message":{"content":[{"type":"text","text":"stream-step-1"}]}}\n'; ` +
		`sleep 0.12; ` +
		`printf '{"type":"assistant","message":{"content":[{"type":"text","text":"stream-step-2"}]}}\n'; ` +
		`sleep 0.12; ` +
		`printf '{"type":"assistant","message":{"content":[{"type":"text","text":"stream-step-3"}]}}\n'; ` +
		`sleep 0.12; ` +
		`printf '{"type":"result","subtype":"success","is_error":false,"result":"stream-complete"}\n'`

	mainCfg := fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
  - analyst
  - backend-developer
  - frontend-developer
  - test-developer
  - qa
  - tech-writer
  - devops
stages:
  - {name: ideas,          dir: ideas}
  - {name: requirements,   dir: requirements}
  - {name: backend-plans,  dir: backend-plans}
  - {name: frontend-plans, dir: frontend-plans}
  - {name: test-plans,     dir: test-plans}
  - {name: tests,          dir: tests}
  - {name: prototypes,     dir: prototypes}
  - {name: releases,       dir: releases}
  - {name: defects,        dir: defects}
  - {name: docs,           dir: docs}
users:
  - email: %s
    roles: [product-owner, devops]
    linux_user: %s
  - email: %s
    roles: [analyst]
  - email: %s
    roles: [qa]
  - email: %s
    roles: [backend-developer, frontend-developer, test-developer]
agents:
  - name: requirements-analyst
    roles: [analyst]
    driver: shell-stub
    model: claude-opus-4-6
    auth_token: %q
    active_status: clarifying
    source_types: [idea]
    shell_command: %q
    prompt_templates:
      analyst: "Analyze idea {target_path}"
  - name: planning-analyst
    roles: [analyst]
    driver: shell-stub
    provider: backup-prov
    model: backup-model
    primary_provider: primary-prov
    primary_model: primary-model
    active_status: planning
    source_types: [requirement]
    shell_command: %q
    prompt_templates:
      analyst: "Plan requirement {target_path}"
  - name: backend-developer
    roles: [backend-developer]
    driver: shell-stub
    model: claude-sonnet-4-6
    active_status: in-development
    source_types: [plan-backend]
    git_identity:
      name: "Backend Bot"
      email: "backend-bot@qa-cli.local"
    shell_command: %q
    prompt_templates:
      backend-developer: "Implement backend plan {target_path}"
  - name: frontend-developer
    roles: [frontend-developer]
    driver: shell-stub
    model: claude-sonnet-4-6
    active_status: in-development
    source_types: [plan-frontend]
    shell_command: %q
    prompt_templates:
      frontend-developer: "Implement frontend plan {target_path}"
  - name: test-developer
    roles: [test-developer]
    driver: shell-stub
    model: claude-sonnet-4-6
    active_status: in-development
    source_types: [plan-test]
    shell_command: %q
    prompt_templates:
      test-developer: "Implement test plan {target_path}"
  - name: qa
    roles: [qa]
    driver: shell-stub
    model: claude-sonnet-4-6
    active_status: in-qa
    source_types: [test]
    shell_command: %q
    prompt_templates:
      qa: "Verify test {target_path}"
  - name: tech-writer
    roles: [tech-writer, analyst]
    driver: shell-stub
    model: claude-sonnet-4-6
    active_status: in-development
    source_types: [doc]
    shell_command: %q
    prompt_templates:
      tech-writer: "Document {target_path}"
      analyst: "Document {target_path}"
  - name: slow-stub
    roles: [backend-developer]
    driver: shell-stub
    model: stub-slow
    active_status: in-development
    shell_command: "exec sleep 30"
    prompt_templates:
      backend-developer: "Slow stub {target_path}"
  - name: stream-stub
    roles: [backend-developer]
    driver: shell-stub
    model: stub-stream
    active_status: in-development
    shell_command: %q
    prompt_templates:
      backend-developer: "Stream stub {target_path}"
`, adminEmail, cu.Username, analystEmail, qaEmail, devEmail,
		agentSecretSentinel, fastStubCmd,
		fastStubCmd, fastStubCmd, fastStubCmd, fastStubCmd, fastStubCmd, fastStubCmd,
		streamStubCmd)

	writeTestFile(t, projectRoot, "lifecycle/config.yaml", mainCfg)

	// Seed approved artifacts covering every canonical type + defect + prototype
	// plus dedicated artifacts with distinct lineages for execution tests.
	artifacts := []struct {
		rel     string
		content string
	}{
		{"lifecycle/ideas/q-idea.md", "---\ntitle: Queue Idea\ntype: idea\nstatus: approved\nlineage: q-idea\ncreated: \"2026-12-10T10:00:00Z\"\n---\n\n# Queue Idea\n"},
		{"lifecycle/requirements/q-req-2.md", "---\ntitle: Queue Requirement\ntype: requirement\nstatus: approved\nlineage: q-req\ncreated: \"2026-12-10T10:01:00Z\"\n---\n\n# Queue Requirement\n"},
		{"lifecycle/backend-plans/q-be-3-be.md", "---\ntitle: Queue Backend Plan\ntype: plan-backend\nstatus: approved\nlineage: q-be\ncreated: \"2026-12-10T10:02:00Z\"\n---\n\n# Queue Backend Plan\n"},
		{"lifecycle/frontend-plans/q-fe-4-fe.md", "---\ntitle: Queue Frontend Plan\ntype: plan-frontend\nstatus: approved\nlineage: q-fe\ncreated: \"2026-12-10T10:03:00Z\"\n---\n\n# Queue Frontend Plan\n"},
		{"lifecycle/test-plans/q-test-5-test.md", "---\ntitle: Queue Test Plan\ntype: plan-test\nstatus: approved\nlineage: q-test\ncreated: \"2026-12-10T10:04:00Z\"\n---\n\n# Queue Test Plan\n"},
		{"lifecycle/tests/q-qa-6-test.md", "---\ntitle: Queue QA Test\ntype: test\nstatus: approved\nlineage: q-qa\ncreated: \"2026-12-10T10:05:00Z\"\n---\n\n# Queue QA Test\n"},
		{"lifecycle/docs/q-doc.md", "---\ntitle: Queue Doc\ntype: doc\nstatus: approved\nlineage: q-doc\ncreated: \"2026-12-10T10:06:00Z\"\n---\n\n# Queue Doc\n"},
		{"lifecycle/defects/q-defect-fe.md", "---\ntitle: Frontend Defect\ntype: defect\nstatus: approved\nlineage: q-defect-fe\ncreated: \"2026-12-10T10:07:00Z\"\nassignees:\n  - role: frontend-developer\n    who: agent\n---\n\n# Frontend Defect\n"},
		{"lifecycle/prototypes/q-proto.md", "---\ntitle: Unmapped Prototype\ntype: prototype\nstatus: approved\nlineage: q-proto\ncreated: \"2026-12-10T10:08:00Z\"\n---\n\n# Prototype\n"},
		{"lifecycle/backend-plans/run-immediate-3-be.md", "---\ntitle: Immediate Run Target\ntype: plan-backend\nstatus: approved\nlineage: run-immediate\ncreated: \"2026-12-10T10:09:00Z\"\n---\n\n# Immediate Run Target\n"},
		{"lifecycle/backend-plans/run-locked-3-be.md", "---\ntitle: Locked Run Target\ntype: plan-backend\nstatus: approved\nlineage: run-locked\ncreated: \"2026-12-10T10:10:00Z\"\n---\n\n# Locked Run Target\n"},
		{"lifecycle/backend-plans/run-busy-a-3-be.md", "---\ntitle: Busy Target A\ntype: plan-backend\nstatus: approved\nlineage: run-busy-a\ncreated: \"2026-12-10T10:11:00Z\"\n---\n\n# Busy Target A\n"},
		{"lifecycle/backend-plans/run-busy-b-3-be.md", "---\ntitle: Busy Target B\ntype: plan-backend\nstatus: approved\nlineage: run-busy-b\ncreated: \"2026-12-10T10:12:00Z\"\n---\n\n# Busy Target B\n"},
		{"lifecycle/backend-plans/run-stream-3-be.md", "---\ntitle: Stream Target\ntype: plan-backend\nstatus: approved\nlineage: run-stream\ncreated: \"2026-12-10T10:13:00Z\"\n---\n\n# Stream Target\n"},
		{"lifecycle/backend-plans/run-kill-3-be.md", "---\ntitle: Kill Target\ntype: plan-backend\nstatus: approved\nlineage: run-kill\ncreated: \"2026-12-10T10:14:00Z\"\n---\n\n# Kill Target\n"},
		{"lifecycle/backend-plans/run-qrunning-3-be.md", "---\ntitle: Queue Running Target\ntype: plan-backend\nstatus: approved\nlineage: run-qrunning\ncreated: \"2026-12-10T10:15:00Z\"\n---\n\n# Queue Running Target\n"},
		{"lifecycle/backend-plans/run-override-3-be.md", "---\ntitle: Override Agent Target\ntype: plan-backend\nstatus: approved\nlineage: run-override\ncreated: \"2026-12-10T10:16:00Z\"\n---\n\n# Override Agent Target\n"},
		{"lifecycle/backend-plans/cancel-perm-3-be.md", "---\ntitle: Cancel Permission Target\ntype: plan-backend\nstatus: approved\nlineage: cancel-perm\ncreated: \"2026-12-10T10:17:00Z\"\n---\n\n# Cancel Permission Target\n"},
	}
	for _, a := range artifacts {
		writeTestFile(t, projectRoot, a.rel, a.content)
	}

	initGitRepoWithCommit(t, projectRoot, "seed qa-cli-main fixtures")

	// Author a second commit by backend-bot@qa-cli.local with an explicit timestamp
	// inside the seeded showRunID window so `agents show` returns it in `commits`.
	nowUTC := time.Now().UTC().Truncate(time.Second)
	showStart := nowUTC.Add(-20 * time.Minute)
	commitTime := showStart.Add(30 * time.Second)
	showFinish := showStart.Add(84 * time.Second) // 1m 24s

	writeTestFile(t, projectRoot, "internal/http/queue_parity_stub.txt", "implemented queue jobs endpoint\n")
	commitSHA := gitCommitAt(t, projectRoot, "Backend Bot", "backend-bot@qa-cli.local", commitTime, commitMsg)

	// Pre-seed SQLite index.db with agent_runs rows (done, failed, killed).
	mainCfgLoaded, err := config.LoadProject(projectRoot)
	if err != nil {
		t.Fatalf("LoadProject main: %v", err)
	}
	mainDBDir := filepath.Join(dataDir, projectName)
	if err := os.MkdirAll(mainDBDir, 0o755); err != nil {
		t.Fatalf("MkdirAll mainDBDir: %v", err)
	}
	idx, err := index.Open(filepath.Join(mainDBDir, "index.db"), projectRoot, mainCfgLoaded.Stages)
	if err != nil {
		t.Fatalf("index.Open main: %v", err)
	}

	deniedJSON := `[{"tool_name":"Bash","command":"rm -rf /tmp/danger","path":"internal/","rule":"bash_denylist:rm -rf"}]`
	producedJSON := `["lifecycle/backend-plans/q-be-3-be.md","internal/http/queue_parity_stub.txt"]`

	_, err = idx.DB().Exec(`
		INSERT INTO agent_runs (
			run_id, agent_name, role, target_path, started_at, finished_at,
			status, exit_code, stderr_tail, artifacts_produced_json,
			denied_tool_calls_json, model, total_cost_usd, duration_api_ms,
			num_turns, input_tokens, cache_creation_tokens, cache_read_tokens,
			output_tokens, ttft_ms, metrics_available, driver, provider
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 84000, 4, ?, ?, ?, ?, ?, 1, 'shell-stub', 'anthropic')`,
		showRunID, "backend-developer", "backend-developer", "lifecycle/backend-plans/q-be-3-be.md",
		showStart.Unix(), showFinish.Unix(), "done", 0, "", producedJSON, deniedJSON,
		"claude-sonnet-4-6", 0.042, 12345, 1500, 8900, 2345, 420,
	)
	if err != nil {
		t.Fatalf("insert showRunID: %v", err)
	}

	failStart := nowUTC.Add(-15 * time.Minute)
	failFinish := failStart.Add(45 * time.Second)
	_, err = idx.DB().Exec(`
		INSERT INTO agent_runs (
			run_id, agent_name, role, target_path, started_at, finished_at,
			status, exit_code, stderr_tail, artifacts_produced_json,
			denied_tool_calls_json, model, total_cost_usd, duration_api_ms,
			num_turns, input_tokens, cache_creation_tokens, cache_read_tokens,
			output_tokens, ttft_ms, metrics_available, driver, provider
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', '[]', ?, ?, 45000, 2, 5000, 0, 0, 800, 180, 1, 'shell-stub', 'anthropic')`,
		failedRunID, "qa", "qa", "lifecycle/tests/q-qa-6-test.md",
		failStart.Unix(), failFinish.Unix(), "failed", 1, "integration suite assertion failed",
		"claude-opus-4-6", 1.25,
	)
	if err != nil {
		t.Fatalf("insert failedRunID: %v", err)
	}

	killStart := nowUTC.Add(-10 * time.Minute)
	killFinish := killStart.Add(12 * time.Second)
	_, err = idx.DB().Exec(`
		INSERT INTO agent_runs (
			run_id, agent_name, role, target_path, started_at, finished_at,
			status, exit_code, stderr_tail, artifacts_produced_json,
			denied_tool_calls_json, model, total_cost_usd, duration_api_ms,
			num_turns, input_tokens, cache_creation_tokens, cache_read_tokens,
			output_tokens, ttft_ms, metrics_available, driver, provider
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', '[]', ?, ?, 12000, 1, 2000, 0, 0, 300, 150, 1, 'shell-stub', 'anthropic')`,
		killedRunID, "backend-developer", "backend-developer", "lifecycle/backend-plans/q-be-3-be.md",
		killStart.Unix(), killFinish.Unix(), "killed", -1, "terminated by user",
		"claude-sonnet-4-6", 0.015,
	)
	if err != nil {
		t.Fatalf("insert killedRunID: %v", err)
	}
	_ = idx.Close()

	// Write Claude-style NDJSON run log for showRunID.
	runsLogDir := filepath.Join(mainDBDir, "runs")
	if err := os.MkdirAll(runsLogDir, 0o755); err != nil {
		t.Fatalf("MkdirAll runsLogDir: %v", err)
	}
	showLogLines := strings.Join([]string{
		`# kaos-control agent run aa11bb22cc33dd44`,
		`{"type":"system","subtype":"init","session_id":"sess-show-001"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Inspecting queue handler implementation."},{"type":"tool_use","name":"Read","input":{"file_path":"internal/http/queue.go"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Verified all API parity requirements."}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"Implemented queue parity and verified tests cleanly.","total_cost_usd":0.042,"duration_ms":84000,"num_turns":4}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(runsLogDir, showRunID+".log"), []byte(showLogLines), 0o644); err != nil {
		t.Fatalf("WriteFile showRunID log: %v", err)
	}

	writeTestFile(t, projectsDir, projectName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", projectName, projectRoot))

	// ── 2. Unmapped project (no linux_user binding for current OS user) ──
	unmappedRoot := evalSymlinksOrClean(t.TempDir())
	if err := os.MkdirAll(filepath.Join(unmappedRoot, "lifecycle", "ideas"), 0o755); err != nil {
		t.Fatalf("MkdirAll unmapped: %v", err)
	}
	writeTestFile(t, unmappedRoot, "lifecycle/config.yaml", fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
stages:
  - {name: ideas, dir: ideas}
users:
  - email: %s
    roles: [product-owner]
agents:
  - name: requirements-analyst
    roles: [product-owner]
    driver: shell-stub
    model: claude-opus-4-6
`, adminEmail))
	writeTestFile(t, unmappedRoot, "lifecycle/ideas/unmapped-idea.md", `---
title: Unmapped Idea
type: idea
status: approved
lineage: unmapped-idea
created: "2026-12-01T00:00:00Z"
---

# Unmapped Idea
`)
	writeTestFile(t, projectsDir, unmappedName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", unmappedName, unmappedRoot))

	// ── 3. App config (max_concurrent_agents: 1 + backup-prov provider) ──
	appCfgDir := filepath.Join(cfgHome, "kaos-control")
	if err := os.MkdirAll(appCfgDir, 0o755); err != nil {
		t.Fatalf("MkdirAll appCfgDir: %v", err)
	}
	appCfgPath := filepath.Join(appCfgDir, "config.yaml")
	appCfgContent := fmt.Sprintf(`data_dir: %q
projects_dir: %q
server:
  listen: "127.0.0.1:%d"
limits:
  max_concurrent_agents: 1
providers:
  - name: backup-prov
    base_url: "http://127.0.0.1:11434"
    driver: openai-compatible
`, dataDir, projectsDir, port)
	if err := os.WriteFile(appCfgPath, []byte(appCfgContent), 0o644); err != nil {
		t.Fatalf("writing app config: %v", err)
	}

	// ── 4. Seed auth store ───────────────────────────────────────────────
	store, err := auth.Open(filepath.Join(dataDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for _, u := range []struct{ email, name string }{
		{adminEmail, "Admin"},
		{analystEmail, "Analyst"},
		{qaEmail, "QA"},
		{devEmail, "Developer"},
	} {
		if err := store.CreateUser(u.email, u.name, "test-pass-123", false); err != nil {
			t.Fatalf("CreateUser %s: %v", u.email, err)
		}
	}

	// ── 5. Start daemon subprocess ───────────────────────────────────────
	cmd := newBinCmd(t, "serve", "--config", appCfgPath)
	var srvStderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &srvStderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHealth(t, baseURL, &srvStderr)

	return &queueAgentsEnv{
		baseURL:      baseURL,
		authStore:    store,
		cfgHome:      cfgHome,
		projectsDir:  projectsDir,
		dataDir:      dataDir,
		projectName:  projectName,
		projectRoot:  projectRoot,
		unmappedName: unmappedName,
		unmappedRoot: unmappedRoot,
		currentUser:  cu.Username,
		adminEmail:   adminEmail,
		analystEmail: analystEmail,
		qaEmail:      qaEmail,
		devEmail:     devEmail,
		showRunID:    showRunID,
		failedRunID:  failedRunID,
		killedRunID:  killedRunID,
		commitSHA:    commitSHA,
		commitMsg:    commitMsg,
	}
}

func gitCommitAt(t *testing.T, dir, authorName, authorEmail string, when time.Time, msg string) string {
	t.Helper()
	ts := when.UTC().Format(time.RFC3339)
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME="+authorName,
			"GIT_AUTHOR_EMAIL="+authorEmail,
			"GIT_AUTHOR_DATE="+ts,
			"GIT_COMMITTER_NAME="+authorName,
			"GIT_COMMITTER_EMAIL="+authorEmail,
			"GIT_COMMITTER_DATE="+ts,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("add", ".")
	runGit("-c", "commit.gpgsign=false", "commit", "-m", msg)
	return runGit("rev-parse", "HEAD")
}

func (e *queueAgentsEnv) tokenFor(t *testing.T, email string) string {
	t.Helper()
	tok, err := e.authStore.CreateToken(email, nil)
	if err != nil {
		t.Fatalf("CreateToken(%s): %v", email, err)
	}
	return tok
}

func (e *queueAgentsEnv) runCLI(t *testing.T, dir string, extraEnv []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = e.cliEnv(extraEnv)

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		if ex, ok := err.(*exec.ExitError); ok {
			code = ex.ExitCode()
		} else {
			t.Fatalf("exec error running %v: %v", args, err)
		}
	}
	return outBuf.String(), errBuf.String(), code
}

func (e *queueAgentsEnv) cliEnv(extraEnv []string) []string {
	baseEnv := make([]string, 0, len(os.Environ())+len(extraEnv)+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "XDG_CONFIG_HOME=") ||
			strings.HasPrefix(kv, "KAOS_CONTROL_TOKEN=") ||
			strings.HasPrefix(kv, "KAOS_CONTROL_SERVER=") {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	baseEnv = append(baseEnv, "XDG_CONFIG_HOME="+e.cfgHome)
	baseEnv = append(baseEnv, extraEnv...)
	return baseEnv
}

func (e *queueAgentsEnv) httpJSON(t *testing.T, method, token, path string, body any) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.baseURL+path, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (e *queueAgentsEnv) waitForRunStatus(t *testing.T, token, runID string, wantStatuses ...string) string {
	t.Helper()
	want := make(map[string]bool, len(wantStatuses))
	for _, s := range wantStatuses {
		want[s] = true
	}
	deadline := time.Now().Add(15 * time.Second)
	var lastStatus string
	for time.Now().Before(deadline) {
		st, data := e.httpJSON(t, http.MethodGet, token, fmt.Sprintf("/api/p/%s/agents/runs/%s", url.PathEscape(e.projectName), url.PathEscape(runID)), nil)
		if st == http.StatusOK {
			var env struct {
				Run *index.AgentRunRow `json:"run"`
			}
			if json.Unmarshal(data, &env) == nil && env.Run != nil {
				lastStatus = env.Run.Status
				if want[lastStatus] {
					return lastStatus
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("run %s did not reach %v within timeout (last status=%q)", runID, wantStatuses, lastStatus)
	return ""
}

func (e *queueAgentsEnv) waitForQueueRunning(t *testing.T, token, jobID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, data := e.httpJSON(t, http.MethodGet, token, "/api/queue", nil)
		if st == http.StatusOK {
			var snap struct {
				Running *queue.Job `json:"running"`
			}
			if json.Unmarshal(data, &snap) == nil && snap.Running != nil && snap.Running.ID == jobID {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("queue job %s did not enter running state within timeout", jobID)
}

func (e *queueAgentsEnv) waitForQueueIdle(t *testing.T, token string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, data := e.httpJSON(t, http.MethodGet, token, "/api/queue", nil)
		if st == http.StatusOK {
			var snap struct {
				Running *queue.Job `json:"running"`
			}
			if json.Unmarshal(data, &snap) == nil && snap.Running == nil {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("queue did not become idle within timeout")
}

// ─── Milestone 2: Help, Project Inference, Authentication, Exit Codes ────────

func TestCLIQueueAgents_HelpDiscovery(t *testing.T) {
	stdout, stderr, code := runBin(t, "--help")
	if code != 0 {
		t.Fatalf("--help exited %d; stderr: %s", code, stderr)
	}
	for _, cmdName := range []string{"queue", "agents"} {
		if !strings.Contains(stdout, cmdName) {
			t.Errorf("top-level --help missing %q\nstdout:\n%s", cmdName, stdout)
		}
	}

	subHelpCases := [][]string{
		{"queue", "--help"},
		{"queue", "status", "--help"},
		{"queue", "list", "--help"},
		{"queue", "add", "--help"},
		{"queue", "cancel", "--help"},
		{"queue", "pause", "--help"},
		{"queue", "resume", "--help"},
		{"agents", "--help"},
		{"agents", "list", "--help"},
		{"agents", "run", "--help"},
		{"agents", "runs", "--help"},
		{"agents", "show", "--help"},
		{"agents", "log", "--help"},
		{"agents", "kill", "--help"},
	}
	for _, args := range subHelpCases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			out, errOut, c := runBin(t, args...)
			if c != 0 {
				t.Errorf("%v exited %d, want 0; stderr: %s", args, c, errOut)
			}
			if strings.TrimSpace(out) == "" && strings.TrimSpace(errOut) == "" {
				t.Errorf("%v produced empty help output", args)
			}
		})
	}
}

func TestCLIQueueAgents_ProjectInference(t *testing.T) {
	env := startQueueAgentsEnv(t)
	tok := env.tokenFor(t, env.adminEmail)

	t.Run("NestedSubdirectoryAutoDetects", func(t *testing.T) {
		nestedDir := filepath.Join(env.projectRoot, "nested", "deep", "pkg")
		stdout, stderr, code := env.runCLI(t, nestedDir, nil, "agents", "list", "--token", tok, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 from nested subdir, got %d; stderr: %s", code, stderr)
		}
		var agents []map[string]any
		if err := json.Unmarshal([]byte(stdout), &agents); err != nil {
			t.Fatalf("invalid JSON: %v\nstdout:\n%s", err, stdout)
		}
		if len(agents) == 0 {
			t.Fatal("expected non-empty agents array from auto-detected project")
		}
	})

	t.Run("DotKaosControlYAMLResolvesProject", func(t *testing.T) {
		markerDir := evalSymlinksOrClean(t.TempDir())
		subDir := filepath.Join(markerDir, "work", "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		writeTestFile(t, markerDir, ".kaos-control.yaml", fmt.Sprintf("project: %s\n", env.projectName))

		stdout, stderr, code := env.runCLI(t, subDir, nil, "agents", "list", "--token", tok, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 via .kaos-control.yaml, got %d; stderr: %s", code, stderr)
		}
		var agents []map[string]any
		if err := json.Unmarshal([]byte(stdout), &agents); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if len(agents) == 0 {
			t.Fatal("expected agents resolved via .kaos-control.yaml")
		}
	})

	t.Run("OutsideRegisteredProjectExits1", func(t *testing.T) {
		outsideDir := evalSymlinksOrClean(t.TempDir())
		for _, sub := range [][]string{
			{"agents", "list", "--token", tok},
			{"queue", "add", "lifecycle/ideas/q-idea.md", "--token", tok},
		} {
			stdout, stderr, code := env.runCLI(t, outsideDir, nil, sub...)
			if code != 1 {
				t.Errorf("%v outside project: want exit 1, got %d (stdout=%q stderr=%q)", sub, code, stdout, stderr)
			}
			if !strings.Contains(stderr, "--project") {
				t.Errorf("%v outside project: stderr should suggest --project, got %q", sub, stderr)
			}
		}
	})

	t.Run("AmbiguousProjectRegistrationExits1", func(t *testing.T) {
		// Register a second project pointing to the same root directory to create ambiguity.
		dupYAML := filepath.Join(env.projectsDir, "qa-cli-dup-alias.yaml")
		if err := os.WriteFile(dupYAML, []byte(fmt.Sprintf("name: qa-cli-dup-alias\npath: %q\n", env.projectRoot)), 0o644); err != nil {
			t.Fatalf("writing duplicate project entry: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(dupYAML) })

		stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, "agents", "list", "--token", tok)
		if code != 1 {
			t.Fatalf("ambiguous cwd: want exit 1, got %d (stdout=%q stderr=%q)", code, stdout, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "ambiguous") && !strings.Contains(stderr, "--project") {
			t.Errorf("expected ambiguity diagnostic on stderr, got: %q", stderr)
		}
	})
}

func TestCLIQueueAgents_IdentityAndAuthPrecedence(t *testing.T) {
	env := startQueueAgentsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	analystTok := env.tokenFor(t, env.analystEmail)

	t.Run("TokenFlagAuthenticatesAndNeverLeaks", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, "agents", "list", "--token", adminTok, "--json")
		if code != 0 {
			t.Fatalf("--token failed: exit %d, stderr: %s", code, stderr)
		}
		if strings.Contains(stdout, adminTok) || strings.Contains(stderr, adminTok) {
			t.Fatal("bearer token leaked in stdout or stderr on success")
		}

		// Also verify token never leaks on 403 error.
		outErr, errErr, codeErr := env.runCLI(t, env.projectRoot, nil, "queue", "pause", "--token", analystTok)
		if codeErr != 4 {
			t.Fatalf("expected exit 4 for analyst queue pause, got %d; stderr: %s", codeErr, errErr)
		}
		if strings.Contains(outErr, analystTok) || strings.Contains(errErr, analystTok) {
			t.Fatal("bearer token leaked in stdout or stderr on 403 error")
		}
	})

	t.Run("EnvTokenAuthenticatesAndNeverLeaks", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, env.projectRoot, []string{"KAOS_CONTROL_TOKEN=" + adminTok}, "queue", "status", "--json")
		if code != 0 {
			t.Fatalf("KAOS_CONTROL_TOKEN failed: exit %d, stderr: %s", code, stderr)
		}
		if strings.Contains(stdout, adminTok) || strings.Contains(stderr, adminTok) {
			t.Fatal("KAOS_CONTROL_TOKEN leaked in stdout or stderr")
		}
	})

	t.Run("AsEmailAuthenticatesAndEnforcesServerRole", func(t *testing.T) {
		// Admin via --as succeeds.
		_, stderr, code := env.runCLI(t, env.projectRoot, nil, "agents", "list", "--as", env.adminEmail, "--json")
		if code != 0 {
			t.Fatalf("--as admin failed: exit %d, stderr: %s", code, stderr)
		}
		// Analyst via --as is still blocked from queue pause (403 -> exit 4).
		_, stderr, code = env.runCLI(t, env.projectRoot, nil, "queue", "pause", "--as", env.analystEmail)
		if code != 4 {
			t.Fatalf("--as analyst queue pause: want exit 4, got %d; stderr: %s", code, stderr)
		}
	})

	t.Run("MappedOSUserAuthenticatesOverLoopback", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, "agents", "list", "--json")
		if code != 0 {
			t.Fatalf("mapped linux_user failed: exit %d, stderr: %s", code, stderr)
		}
		var agents []map[string]any
		if err := json.Unmarshal([]byte(stdout), &agents); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if len(agents) == 0 {
			t.Fatal("expected agents list for mapped linux_user")
		}
	})

	t.Run("UnmappedOSUserExits3WithoutMutatingState", func(t *testing.T) {
		// Record queue paused state before call.
		_, beforeBody := env.httpJSON(t, http.MethodGet, adminTok, "/api/queue", nil)
		var beforeSnap struct {
			Paused bool `json:"paused"`
		}
		_ = json.Unmarshal(beforeBody, &beforeSnap)

		// Running against qa-cli-unmapped without token or --as must exit 3.
		_, stderr, code := env.runCLI(t, env.unmappedRoot, nil, "queue", "pause", "--project", env.unmappedName)
		if code != 3 {
			t.Fatalf("unmapped OS user: want exit 3, got %d; stderr: %s", code, stderr)
		}

		// Also verify agents list exits 3 for unmapped project.
		_, stderr2, code2 := env.runCLI(t, env.unmappedRoot, nil, "agents", "list", "--project", env.unmappedName)
		if code2 != 3 {
			t.Fatalf("unmapped OS user agents list: want exit 3, got %d; stderr: %s", code2, stderr2)
		}

		// Verify server queue state was not mutated.
		_, afterBody := env.httpJSON(t, http.MethodGet, adminTok, "/api/queue", nil)
		var afterSnap struct {
			Paused bool `json:"paused"`
		}
		_ = json.Unmarshal(afterBody, &afterSnap)
		if beforeSnap.Paused != afterSnap.Paused {
			t.Fatalf("unmapped user mutated queue paused state: before=%v after=%v", beforeSnap.Paused, afterSnap.Paused)
		}
	})
}

func TestCLIQueueAgents_ExitCodesAndOutputSeparation(t *testing.T) {
	env := startQueueAgentsEnv(t)
	tok := env.tokenFor(t, env.adminEmail)

	usageCases := [][]string{
		{"queue"},
		{"queue", "bogus-subcmd"},
		{"queue", "status", "--unknown-flag"},
		{"queue", "list", "--state", "bogus"},
		{"queue", "add"},
		{"queue", "cancel"},
		{"agents"},
		{"agents", "bogus-subcmd"},
		{"agents", "list", "--unknown-flag"},
		{"agents", "run", "only-one-arg"},
		{"agents", "runs", "--status", "bogus"},
		{"agents", "show"},
		{"agents", "log"},
		{"agents", "kill"},
	}
	for _, args := range usageCases {
		t.Run("Usage_"+strings.Join(args, "_"), func(t *testing.T) {
			stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, args...)
			if code != 2 {
				t.Errorf("%v: want exit 2, got %d (stdout=%q stderr=%q)", args, code, stdout, stderr)
			}
			if stdout != "" {
				t.Errorf("%v: expected empty stdout on usage error, got %q", args, stdout)
			}
			if strings.TrimSpace(stderr) == "" {
				t.Errorf("%v: expected usage message on stderr", args)
			}
		})
	}

	// Verify --json across read subcommands emits strict JSON on stdout with zero ANSI escapes.
	jsonCases := [][]string{
		{"queue", "status", "--token", tok, "--json"},
		{"queue", "list", "--token", tok, "--json"},
		{"agents", "list", "--token", tok, "--json"},
		{"agents", "runs", "--token", tok, "--json"},
		{"agents", "show", env.showRunID, "--token", tok, "--json"},
		{"agents", "log", env.showRunID, "--token", tok, "--json"},
	}
	for _, args := range jsonCases {
		t.Run("StrictJSON_"+args[0]+"_"+args[1], func(t *testing.T) {
			stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, args...)
			if code != 0 {
				t.Fatalf("%v failed: exit %d; stderr: %s", args, code, stderr)
			}
			if strings.Contains(stdout, "\x1b[") {
				t.Errorf("%v: stdout contains ANSI escape sequence: %q", args, stdout)
			}
			var parsed any
			if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
				t.Errorf("%v: stdout is not strict JSON: %v\nstdout:\n%s", args, err, stdout)
			}
		})
	}
}

// ─── Milestone 3: `queue` Subcommands (FR-1 through FR-6) ────────────────────

func TestCLIQueueAgents_QueueSubcommands(t *testing.T) {
	env := startQueueAgentsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	analystTok := env.tokenFor(t, env.analystEmail)
	qaTok := env.tokenFor(t, env.qaEmail)
	devTok := env.tokenFor(t, env.devEmail)

	// Always leave queue resumed on test exit.
	t.Cleanup(func() {
		_, _, _ = env.runCLI(t, env.projectRoot, nil, "queue", "resume", "--token", adminTok)
	})

	// ── 1. queue pause & queue resume (FR-5, FR-6) ───────────────────────
	t.Run("PauseAndResume", func(t *testing.T) {
		// Unauthorised analyst user exits 4 with required role on stderr.
		_, stderr, code := env.runCLI(t, env.projectRoot, nil, "queue", "pause", "--token", analystTok)
		if code != 4 {
			t.Fatalf("analyst queue pause: want exit 4, got %d; stderr: %s", code, stderr)
		}
		if !strings.Contains(stderr, "product-owner") && !strings.Contains(stderr, "devops") {
			t.Errorf("expected required role on stderr, got: %q", stderr)
		}

		_, stderr, code = env.runCLI(t, env.projectRoot, nil, "queue", "resume", "--token", analystTok)
		if code != 4 {
			t.Fatalf("analyst queue resume: want exit 4, got %d; stderr: %s", code, stderr)
		}

		// Authorised admin pauses with custom --reason.
		stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, "queue", "pause", "--reason", "maintenance window", "--token", adminTok)
		if code != 0 {
			t.Fatalf("admin queue pause: want exit 0, got %d; stderr: %s", code, stderr)
		}
		if !strings.Contains(stdout, "maintenance window") {
			t.Errorf("pause stdout missing reason: %q", stdout)
		}

		// Verify queue status table and --json report Paused and "maintenance window".
		stOut, stErr, stCode := env.runCLI(t, env.projectRoot, nil, "queue", "status", "--token", adminTok)
		if stCode != 0 {
			t.Fatalf("queue status failed: exit %d, stderr: %s", stCode, stErr)
		}
		if !strings.Contains(stOut, "Paused") || !strings.Contains(stOut, "maintenance window") {
			t.Errorf("queue status table should show Paused and maintenance window, got:\n%s", stOut)
		}

		stJSON, stJErr, stJCode := env.runCLI(t, env.projectRoot, nil, "queue", "status", "--token", adminTok, "--json")
		if stJCode != 0 {
			t.Fatalf("queue status --json failed: exit %d, stderr: %s", stJCode, stJErr)
		}
		var snap struct {
			Paused      bool   `json:"paused"`
			PauseReason string `json:"pause_reason"`
		}
		if err := json.Unmarshal([]byte(stJSON), &snap); err != nil {
			t.Fatalf("invalid queue status JSON: %v", err)
		}
		if !snap.Paused || snap.PauseReason != "maintenance window" {
			t.Fatalf("unexpected pause snapshot: %+v", snap)
		}

		// HTTP API parity check (NFR-3).
		httpSt, httpBody := env.httpJSON(t, http.MethodGet, adminTok, "/api/queue", nil)
		if httpSt != http.StatusOK {
			t.Fatalf("GET /api/queue returned %d", httpSt)
		}
		var httpSnap struct {
			Paused      bool   `json:"paused"`
			PauseReason string `json:"pause_reason"`
		}
		_ = json.Unmarshal(httpBody, &httpSnap)
		if !httpSnap.Paused || httpSnap.PauseReason != "maintenance window" {
			t.Fatalf("HTTP /api/queue mismatch after CLI pause: %+v", httpSnap)
		}

		// Resume queue and confirm Active.
		_, resErr, resCode := env.runCLI(t, env.projectRoot, nil, "queue", "resume", "--token", adminTok)
		if resCode != 0 {
			t.Fatalf("admin queue resume: want exit 0, got %d; stderr: %s", resCode, resErr)
		}
		stOut2, _, stCode2 := env.runCLI(t, env.projectRoot, nil, "queue", "status", "--token", adminTok)
		if stCode2 != 0 || !strings.Contains(stOut2, "Active") {
			t.Fatalf("expected Active after resume, code=%d stdout:\n%s", stCode2, stOut2)
		}
	})

	// ── 2. queue add (FR-3) ──────────────────────────────────────────────
	// Keep queue paused while verifying deterministic pending enqueue behaviour.
	var pendingIDs []string
	t.Run("AddTypeMappingsAndErrors", func(t *testing.T) {
		_, stderr, code := env.runCLI(t, env.projectRoot, nil, "queue", "pause", "--reason", "enqueue assertions", "--token", adminTok)
		if code != 0 {
			t.Fatalf("pause for add tests failed: exit %d, stderr: %s", code, stderr)
		}

		canonicalCases := []struct {
			artifact  string
			wantAgent string
		}{
			{"lifecycle/ideas/q-idea.md", "requirements-analyst"},
			{"lifecycle/requirements/q-req-2.md", "planning-analyst"},
			{"lifecycle/backend-plans/q-be-3-be.md", "backend-developer"},
			{"lifecycle/frontend-plans/q-fe-4-fe.md", "frontend-developer"},
			{"lifecycle/test-plans/q-test-5-test.md", "test-developer"},
			{"lifecycle/tests/q-qa-6-test.md", "qa"},
			{"lifecycle/docs/q-doc.md", "tech-writer"},
			{"lifecycle/defects/q-defect-fe.md", "frontend-developer"},
		}

		for _, tc := range canonicalCases {
			stdout, errOut, c := env.runCLI(t, env.projectRoot, nil, "queue", "add", tc.artifact, "--token", adminTok, "--json")
			if c != 0 {
				t.Fatalf("queue add %s: want exit 0, got %d; stderr: %s", tc.artifact, c, errOut)
			}
			var created struct {
				ID       string `json:"id"`
				Position int64  `json:"position"`
			}
			if err := json.Unmarshal([]byte(stdout), &created); err != nil {
				t.Fatalf("invalid queue add JSON for %s: %v\nstdout: %s", tc.artifact, err, stdout)
			}
			if created.ID == "" || created.Position <= 0 {
				t.Fatalf("unexpected created job for %s: %+v", tc.artifact, created)
			}
			pendingIDs = append(pendingIDs, created.ID)
		}

		// Verify HTTP GET /api/queue/jobs matches every resolved agent.
		st, body := env.httpJSON(t, http.MethodGet, adminTok, "/api/queue/jobs?state=pending", nil)
		if st != http.StatusOK {
			t.Fatalf("GET /api/queue/jobs failed: %d", st)
		}
		var jobsResp struct {
			Jobs []*queue.Job `json:"jobs"`
		}
		if err := json.Unmarshal(body, &jobsResp); err != nil {
			t.Fatalf("decode /api/queue/jobs: %v", err)
		}
		byArtifact := make(map[string]*queue.Job)
		for _, j := range jobsResp.Jobs {
			byArtifact[j.ArtifactPath] = j
		}
		for _, tc := range canonicalCases {
			j, ok := byArtifact[tc.artifact]
			if !ok {
				t.Fatalf("enqueued job for %s not found in /api/queue/jobs", tc.artifact)
			}
			if j.AgentName != tc.wantAgent {
				t.Errorf("%s: want agent %q, got %q", tc.artifact, tc.wantAgent, j.AgentName)
			}
		}

		// Explicit --agent override (table output).
		outOv, errOv, codeOv := env.runCLI(t, env.projectRoot, nil,
			"queue", "add", "lifecycle/backend-plans/run-override-3-be.md", "--agent", "qa", "--token", adminTok)
		if codeOv != 0 {
			t.Fatalf("queue add --agent override failed: exit %d, stderr: %s", codeOv, errOv)
		}
		if !strings.Contains(outOv, "position") || !strings.Contains(outOv, "qa") {
			t.Errorf("queue add table output missing position/agent: %q", outOv)
		}
		// Find its job ID to clean up later.
		_, b2 := env.httpJSON(t, http.MethodGet, adminTok, "/api/queue/jobs?state=pending", nil)
		var jr2 struct {
			Jobs []*queue.Job `json:"jobs"`
		}
		_ = json.Unmarshal(b2, &jr2)
		for _, j := range jr2.Jobs {
			if j.ArtifactPath == "lifecycle/backend-plans/run-override-3-be.md" {
				pendingIDs = append(pendingIDs, j.ID)
			}
		}

		// Unmapped artifact type (prototype with no --agent) exits 1 prompting --agent.
		_, errProto, codeProto := env.runCLI(t, env.projectRoot, nil, "queue", "add", "lifecycle/prototypes/q-proto.md", "--token", adminTok)
		if codeProto != 1 {
			t.Fatalf("unmapped prototype: want exit 1, got %d; stderr: %s", codeProto, errProto)
		}
		if !strings.Contains(errProto, "--agent") {
			t.Errorf("unmapped prototype stderr should prompt --agent, got: %q", errProto)
		}

		// Duplicate enqueue on an artifact that already has an active job exits 1.
		_, errDup, codeDup := env.runCLI(t, env.projectRoot, nil, "queue", "add", "lifecycle/ideas/q-idea.md", "--token", adminTok)
		if codeDup != 1 {
			t.Fatalf("duplicate enqueue: want exit 1, got %d; stderr: %s", codeDup, errDup)
		}
		if !strings.Contains(strings.ToLower(errDup), "already exists") && !strings.Contains(strings.ToLower(errDup), "active job") {
			t.Errorf("duplicate enqueue stderr missing duplicate warning: %q", errDup)
		}

		// Unauthorised role (qa-only user enqueuing backend-developer) exits 4 with required role on stderr.
		_, errUnauth, codeUnauth := env.runCLI(t, env.projectRoot, nil,
			"queue", "add", "lifecycle/backend-plans/run-immediate-3-be.md", "--agent", "backend-developer", "--token", qaTok)
		if codeUnauth != 4 {
			t.Fatalf("qa enqueue backend-developer: want exit 4, got %d; stderr: %s", codeUnauth, errUnauth)
		}
		if !strings.Contains(errUnauth, "backend-developer") && !strings.Contains(errUnauth, "product-owner") {
			t.Errorf("expected required role on stderr, got: %q", errUnauth)
		}

		// Sandbox traversal path rejected fail-closed (exit 1).
		_, _, codeTrav := env.runCLI(t, env.projectRoot, nil, "queue", "add", "../../etc/passwd", "--token", adminTok)
		if codeTrav != 1 {
			t.Errorf("traversal path in queue add: want exit 1, got %d", codeTrav)
		}
	})

	// ── 3. queue list & >10 terminal jobs (FR-2) ─────────────────────────
	t.Run("ListColumnsFiltersAndOverTenTerminal", func(t *testing.T) {
		// Cancel all 9 pending jobs from AddTypeMappingsAndErrors, plus enqueue+cancel
		// 4 more so we have 13 cancelled terminal jobs (> 10).
		for _, id := range pendingIDs {
			_, stderr, code := env.runCLI(t, env.projectRoot, nil, "queue", "cancel", id, "--token", adminTok)
			if code != 0 {
				t.Fatalf("cancel %s failed: exit %d, stderr: %s", id, code, stderr)
			}
		}
		for i := 0; i < 4; i++ {
			artPath := "lifecycle/ideas/q-idea.md"
			st, b := env.httpJSON(t, http.MethodPost, adminTok, "/api/queue", map[string]string{
				"project":       env.projectName,
				"artifact_path": artPath,
				"agent":         "requirements-analyst",
			})
			if st != http.StatusCreated {
				t.Fatalf("enqueue #%d failed (%d): %s", i, st, string(b))
			}
			var created struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(b, &created)
			dst, _ := env.httpJSON(t, http.MethodDelete, adminTok, "/api/queue/"+created.ID, nil)
			if dst != http.StatusNoContent {
				t.Fatalf("cancel #%d failed: %d", i, dst)
			}
		}

		// Re-enqueue 2 pending jobs so we have both pending and cancelled jobs.
		out1, err1, c1 := env.runCLI(t, env.projectRoot, nil, "queue", "add", "lifecycle/ideas/q-idea.md", "--token", adminTok, "--json")
		if c1 != 0 {
			t.Fatalf("re-enqueue 1 failed: %s", err1)
		}
		var j1 struct{ ID string }
		_ = json.Unmarshal([]byte(out1), &j1)
		out2, err2, c2 := env.runCLI(t, env.projectRoot, nil, "queue", "add", "lifecycle/requirements/q-req-2.md", "--token", adminTok, "--json")
		if c2 != 0 {
			t.Fatalf("re-enqueue 2 failed: %s", err2)
		}
		var j2 struct{ ID string }
		_ = json.Unmarshal([]byte(out2), &j2)

		// Table output must contain all 10 required column headers.
		tblOut, tblErr, tblCode := env.runCLI(t, env.projectRoot, nil, "queue", "list", "--project", env.projectName, "--token", adminTok)
		if tblCode != 0 {
			t.Fatalf("queue list table failed: exit %d, stderr: %s", tblCode, tblErr)
		}
		for _, col := range []string{"ID", "Pos", "Project", "Agent", "Artifact", "State", "Reason", "Enqueued", "Started", "Finished"} {
			if !strings.Contains(tblOut, col) {
				t.Errorf("queue list table missing column header %q\nstdout:\n%s", col, tblOut)
			}
		}

		// Filter --state pending.
		pendOut, pendErr, pendCode := env.runCLI(t, env.projectRoot, nil, "queue", "list", "--project", env.projectName, "--state", "pending", "--token", adminTok, "--json")
		if pendCode != 0 {
			t.Fatalf("queue list --state pending failed: exit %d, stderr: %s", pendCode, pendErr)
		}
		var pendJobs []*queue.Job
		if err := json.Unmarshal([]byte(pendOut), &pendJobs); err != nil {
			t.Fatalf("decode pending JSON: %v", err)
		}
		if len(pendJobs) != 2 {
			t.Fatalf("want 2 pending jobs, got %d", len(pendJobs))
		}
		for _, pj := range pendJobs {
			if pj.State != queue.StatePending || pj.Project != env.projectName {
				t.Errorf("unexpected pending job: %+v", pj)
			}
		}

		// Filter --state cancelled returns > 10 terminal jobs (verifying no 10-job truncation).
		cancOut, cancErr, cancCode := env.runCLI(t, env.projectRoot, nil, "queue", "list", "--project", env.projectName, "--state", "cancelled", "--token", adminTok, "--json")
		if cancCode != 0 {
			t.Fatalf("queue list --state cancelled failed: exit %d, stderr: %s", cancCode, cancErr)
		}
		var cancJobs []*queue.Job
		if err := json.Unmarshal([]byte(cancOut), &cancJobs); err != nil {
			t.Fatalf("decode cancelled JSON: %v", err)
		}
		if len(cancJobs) <= 10 {
			t.Fatalf("expected > 10 cancelled terminal jobs, got %d", len(cancJobs))
		}

		// Filter --limit 3.
		limOut, limErr, limCode := env.runCLI(t, env.projectRoot, nil, "queue", "list", "--state", "cancelled", "--limit", "3", "--token", adminTok, "--json")
		if limCode != 0 {
			t.Fatalf("queue list --limit 3 failed: exit %d, stderr: %s", limCode, limErr)
		}
		var limJobs []*queue.Job
		_ = json.Unmarshal([]byte(limOut), &limJobs)
		if len(limJobs) != 3 {
			t.Fatalf("want 3 jobs with --limit 3, got %d", len(limJobs))
		}

		// Invalid --state bogus exits 2.
		_, _, bogusCode := env.runCLI(t, env.projectRoot, nil, "queue", "list", "--state", "bogus", "--token", adminTok)
		if bogusCode != 2 {
			t.Errorf("invalid --state bogus: want exit 2, got %d", bogusCode)
		}

		// Check queue status pending count reports overall + project-scoped pending count = 2.
		stOut, _, stCode := env.runCLI(t, env.projectRoot, nil, "queue", "status", "--project", env.projectName, "--token", adminTok)
		if stCode != 0 {
			t.Fatalf("queue status failed: exit %d", stCode)
		}
		if !strings.Contains(stOut, "2 (2 in "+env.projectName+")") {
			t.Errorf("queue status missing project-scoped pending count, got:\n%s", stOut)
		}

		// Clean up the 2 pending jobs.
		_, _, _ = env.runCLI(t, env.projectRoot, nil, "queue", "cancel", j1.ID, "--token", adminTok)
		_, _, _ = env.runCLI(t, env.projectRoot, nil, "queue", "cancel", j2.ID, "--token", adminTok)
	})

	// ── 4. queue cancel (FR-4) & queue status with running job (FR-1) ────
	t.Run("CancelPermissionsRunningAndStatusRunningJob", func(t *testing.T) {
		// Queue is paused. Dev enqueues a pending job.
		addOut, addErr, addCode := env.runCLI(t, env.projectRoot, nil,
			"queue", "add", "lifecycle/backend-plans/cancel-perm-3-be.md", "--agent", "backend-developer", "--token", devTok, "--json")
		if addCode != 0 {
			t.Fatalf("dev queue add failed: exit %d, stderr: %s", addCode, addErr)
		}
		var devJob struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(addOut), &devJob)

		// Non-enqueuer without product-owner role (analyst) attempting cancel exits 4.
		_, cancUnauthErr, cancUnauthCode := env.runCLI(t, env.projectRoot, nil, "queue", "cancel", devJob.ID, "--token", analystTok)
		if cancUnauthCode != 4 {
			t.Fatalf("non-enqueuer non-PO cancel: want exit 4, got %d; stderr: %s", cancUnauthCode, cancUnauthErr)
		}

		// Enqueuer (dev) cancelling own pending job exits 0 and transitions to cancelled.
		cancOut, cancErr, cancCode := env.runCLI(t, env.projectRoot, nil, "queue", "cancel", devJob.ID, "--token", devTok)
		if cancCode != 0 {
			t.Fatalf("enqueuer cancel failed: exit %d, stderr: %s", cancCode, cancErr)
		}
		if !strings.Contains(cancOut, devJob.ID) {
			t.Errorf("cancel stdout missing job ID: %q", cancOut)
		}

		// Cancel unknown job ID exits 1.
		_, _, unkCode := env.runCLI(t, env.projectRoot, nil, "queue", "cancel", "nonexistent-job-999", "--token", adminTok)
		if unkCode != 1 {
			t.Errorf("cancel unknown job: want exit 1, got %d", unkCode)
		}

		// Now enqueue a long-running `slow-stub` job, resume the queue, wait for it to run,
		// verify `queue status` displays running job details, verify `queue cancel` exits 1
		// suggesting `kaos-control agents kill`, then kill the underlying run cleanly.
		slowOut, slowErr, slowCode := env.runCLI(t, env.projectRoot, nil,
			"queue", "add", "lifecycle/backend-plans/run-qrunning-3-be.md", "--agent", "slow-stub", "--token", adminTok, "--json")
		if slowCode != 0 {
			t.Fatalf("enqueue slow-stub failed: exit %d, stderr: %s", slowCode, slowErr)
		}
		var slowJob struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(slowOut), &slowJob)

		_, resErr, resCode := env.runCLI(t, env.projectRoot, nil, "queue", "resume", "--token", adminTok)
		if resCode != 0 {
			t.Fatalf("resume failed: exit %d, stderr: %s", resCode, resErr)
		}
		env.waitForQueueRunning(t, adminTok, slowJob.ID)

		// Find the running agent's run_id so we always clean it up on test exit.
		_, runsBody := env.httpJSON(t, http.MethodGet, adminTok,
			fmt.Sprintf("/api/p/%s/agents/runs?status=running", url.PathEscape(env.projectName)), nil)
		var runsResp struct {
			Runs []*index.AgentRunRow `json:"runs"`
		}
		_ = json.Unmarshal(runsBody, &runsResp)
		var runningAgentRunID string
		for _, r := range runsResp.Runs {
			if r.AgentName == "slow-stub" {
				runningAgentRunID = r.RunID
				break
			}
		}
		if runningAgentRunID == "" {
			t.Fatal("could not find running slow-stub agent run_id")
		}
		t.Cleanup(func() {
			_, _, _ = env.runCLI(t, env.projectRoot, nil, "agents", "kill", runningAgentRunID, "--token", adminTok)
		})

		// Verify `queue status` shows Active and the running job details.
		stOut, stErr, stCode := env.runCLI(t, env.projectRoot, nil, "queue", "status", "--token", adminTok)
		if stCode != 0 {
			t.Fatalf("queue status with running job failed: exit %d, stderr: %s", stCode, stErr)
		}
		for _, want := range []string{"Active", slowJob.ID, "slow-stub", "lifecycle/backend-plans/run-qrunning-3-be.md"} {
			if !strings.Contains(stOut, want) {
				t.Errorf("queue status missing %q:\n%s", want, stOut)
			}
		}

		// Verify `queue cancel` on a running job exits 1 and suggests `kaos-control agents kill`.
		_, runCancErr, runCancCode := env.runCLI(t, env.projectRoot, nil, "queue", "cancel", slowJob.ID, "--token", adminTok)
		if runCancCode != 1 {
			t.Fatalf("cancel running job: want exit 1, got %d; stderr: %s", runCancCode, runCancErr)
		}
		if !strings.Contains(runCancErr, "kaos-control agents kill") {
			t.Errorf("cancel running job stderr should suggest 'kaos-control agents kill', got: %q", runCancErr)
		}

		// Stop the running slow-stub cleanly and wait until queue is idle.
		_, killErr, killCode := env.runCLI(t, env.projectRoot, nil, "agents", "kill", runningAgentRunID, "--token", adminTok)
		if killCode != 0 {
			t.Fatalf("kill slow-stub failed: exit %d, stderr: %s", killCode, killErr)
		}
		env.waitForRunStatus(t, adminTok, runningAgentRunID, "killed", "failed", "done")
		env.waitForQueueIdle(t, adminTok)
	})
}

// ─── Milestone 4: `agents` Subcommands & Live Log Streaming (FR-7..FR-12) ────

func TestCLIQueueAgents_AgentsSubcommands(t *testing.T) {
	env := startQueueAgentsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	// ── 1. agents list (FR-7) ────────────────────────────────────────────
	t.Run("ListFailoverReadyCountAndSecretHygiene", func(t *testing.T) {
		tblOut, tblErr, tblCode := env.runCLI(t, env.projectRoot, nil, "agents", "list", "--token", adminTok)
		if tblCode != 0 {
			t.Fatalf("agents list table failed: exit %d, stderr: %s", tblCode, tblErr)
		}
		for _, col := range []string{"Name", "Roles", "Driver", "Provider", "Model", "Ready Count", "Active Status"} {
			if !strings.Contains(tblOut, col) {
				t.Errorf("agents list table missing header %q\nstdout:\n%s", col, tblOut)
			}
		}
		if !strings.Contains(tblOut, "(failover)") {
			t.Errorf("agents list table missing (failover) indicator for planning-analyst\nstdout:\n%s", tblOut)
		}
		if strings.Contains(tblOut, agentSecretSentinel) {
			t.Fatal("agent auth_token secret leaked into agents list table output")
		}

		jsonOut, jsonErr, jsonCode := env.runCLI(t, env.projectRoot, nil, "agents", "list", "--token", adminTok, "--json")
		if jsonCode != 0 {
			t.Fatalf("agents list --json failed: exit %d, stderr: %s", jsonCode, jsonErr)
		}
		if strings.Contains(jsonOut, agentSecretSentinel) || strings.Contains(jsonOut, `"auth_token"`) {
			t.Fatal("agent auth_token leaked into agents list --json output")
		}
		var agents []struct {
			Name       string `json:"name"`
			ReadyCount int    `json:"ready_count"`
			IsFailover bool   `json:"is_failover"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &agents); err != nil {
			t.Fatalf("invalid agents list JSON: %v", err)
		}
		var sawReadyGT0, sawFailover bool
		for _, ag := range agents {
			if ag.Name == "requirements-analyst" && ag.ReadyCount > 0 {
				sawReadyGT0 = true
			}
			if ag.Name == "planning-analyst" && ag.IsFailover {
				sawFailover = true
			}
		}
		if !sawReadyGT0 {
			t.Errorf("expected requirements-analyst ready_count > 0; agents=%+v", agents)
		}
		if !sawFailover {
			t.Errorf("expected planning-analyst is_failover == true; agents=%+v", agents)
		}
	})

	// ── 2. agents run (FR-8) ─────────────────────────────────────────────
	t.Run("RunImmediateUnauthLockConflictConcurrencyAndSandbox", func(t *testing.T) {
		// Unauthorised role (qa trying to run backend-developer) exits 4.
		_, unauthErr, unauthCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "backend-developer", "lifecycle/backend-plans/run-immediate-3-be.md", "--token", qaTok)
		if unauthCode != 4 {
			t.Fatalf("qa agents run backend-developer: want exit 4, got %d; stderr: %s", unauthCode, unauthErr)
		}

		// Sandbox traversal path rejected fail-closed (exit 1).
		_, _, travCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "backend-developer", "../../etc/passwd", "--token", adminTok)
		if travCode != 1 {
			t.Errorf("traversal path in agents run: want exit 1, got %d", travCode)
		}

		// Authorised immediate run on approved artifact exits 0 and outputs run_id (JSON).
		runOut, runErr, runCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "backend-developer", "lifecycle/backend-plans/run-immediate-3-be.md", "--token", adminTok, "--json")
		if runCode != 0 {
			t.Fatalf("agents run immediate failed: exit %d, stderr: %s", runCode, runErr)
		}
		var started struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal([]byte(runOut), &started); err != nil || started.RunID == "" {
			t.Fatalf("expected valid run_id JSON, got: %q (err=%v)", runOut, err)
		}
		env.waitForRunStatus(t, adminTok, started.RunID, "done", "failed")

		// Lineage lock conflict: acquire lock on lineage "run-locked" via HTTP API,
		// then verify `agents run` exits 1 reporting the lock holder.
		lockSt, lockBody := env.httpJSON(t, http.MethodPost, adminTok,
			fmt.Sprintf("/api/p/%s/locks", url.PathEscape(env.projectName)),
			map[string]string{"lineage": "run-locked", "kind": "editor"})
		if lockSt != http.StatusOK {
			t.Fatalf("acquire lock failed (%d): %s", lockSt, string(lockBody))
		}
		t.Cleanup(func() {
			_, _ = env.httpJSON(t, http.MethodDelete, adminTok,
				fmt.Sprintf("/api/p/%s/locks/run-locked", url.PathEscape(env.projectName)), nil)
		})

		_, lockErr, lockCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "backend-developer", "lifecycle/backend-plans/run-locked-3-be.md", "--token", adminTok)
		if lockCode != 1 {
			t.Fatalf("lineage lock conflict: want exit 1, got %d; stderr: %s", lockCode, lockErr)
		}
		if !strings.Contains(lockErr, env.adminEmail) && !strings.Contains(strings.ToLower(lockErr), "locked") {
			t.Errorf("lock conflict stderr should report lock holder, got: %q", lockErr)
		}
		_, _ = env.httpJSON(t, http.MethodDelete, adminTok,
			fmt.Sprintf("/api/p/%s/locks/run-locked", url.PathEscape(env.projectName)), nil)

		// Concurrency limit reached (max_concurrent_agents: 1): start slow-stub on run-busy-a,
		// then immediately run backend-developer on run-busy-b -> exits 1 suggesting `kaos-control queue add`.
		busyOut, busyErr, busyCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "slow-stub", "lifecycle/backend-plans/run-busy-a-3-be.md", "--token", adminTok)
		if busyCode != 0 {
			t.Fatalf("start slow-stub failed: exit %d, stderr: %s", busyCode, busyErr)
		}
		if !strings.Contains(busyOut, "Started agent run") {
			t.Errorf("agents run text output missing confirmation: %q", busyOut)
		}
		// Extract run_id from "Started agent run <id> (...)"
		fields := strings.Fields(busyOut)
		if len(fields) < 4 {
			t.Fatalf("unexpected agents run output: %q", busyOut)
		}
		slowRunID := fields[3]
		t.Cleanup(func() {
			_, _, _ = env.runCLI(t, env.projectRoot, nil, "agents", "kill", slowRunID, "--token", adminTok)
		})

		_, concErr, concCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "backend-developer", "lifecycle/backend-plans/run-busy-b-3-be.md", "--token", adminTok)
		if concCode != 1 {
			t.Fatalf("concurrency limit: want exit 1, got %d; stderr: %s", concCode, concErr)
		}
		if !strings.Contains(concErr, "kaos-control queue add") {
			t.Errorf("concurrency limit stderr should suggest 'kaos-control queue add', got: %q", concErr)
		}

		// Cleanly kill slow-stub and wait for slot release.
		_, _, _ = env.runCLI(t, env.projectRoot, nil, "agents", "kill", slowRunID, "--token", adminTok)
		env.waitForRunStatus(t, adminTok, slowRunID, "killed", "failed", "done")
	})

	// ── 3. agents runs (FR-9) ────────────────────────────────────────────
	t.Run("RunsFiltersAndFormatting", func(t *testing.T) {
		tblOut, tblErr, tblCode := env.runCLI(t, env.projectRoot, nil, "agents", "runs", "--token", adminTok)
		if tblCode != 0 {
			t.Fatalf("agents runs table failed: exit %d, stderr: %s", tblCode, tblErr)
		}
		for _, want := range []string{"Run ID", "Agent", "Target Artifact", "Status", "Duration", "Cost ($)", "Model", "Started", "$0.042", "$1.25", "1m 24s"} {
			if !strings.Contains(tblOut, want) {
				t.Errorf("agents runs table missing %q\nstdout:\n%s", want, tblOut)
			}
		}

		// --status failed filter.
		failOut, failErr, failCode := env.runCLI(t, env.projectRoot, nil, "agents", "runs", "--status", "failed", "--token", adminTok, "--json")
		if failCode != 0 {
			t.Fatalf("agents runs --status failed: exit %d, stderr: %s", failCode, failErr)
		}
		var failRuns []*index.AgentRunRow
		if err := json.Unmarshal([]byte(failOut), &failRuns); err != nil {
			t.Fatalf("decode failed runs JSON: %v", err)
		}
		if len(failRuns) == 0 {
			t.Fatal("expected at least 1 failed run")
		}
		for _, r := range failRuns {
			if r.Status != "failed" {
				t.Errorf("expected only failed runs, got %s (%s)", r.Status, r.RunID)
			}
		}

		// --target filter.
		tgtOut, tgtErr, tgtCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "runs", "--target", "lifecycle/backend-plans/q-be-3-be.md", "--token", adminTok, "--json")
		if tgtCode != 0 {
			t.Fatalf("agents runs --target failed: exit %d, stderr: %s", tgtCode, tgtErr)
		}
		var tgtRuns []*index.AgentRunRow
		_ = json.Unmarshal([]byte(tgtOut), &tgtRuns)
		if len(tgtRuns) != 2 {
			t.Fatalf("want 2 runs for q-be-3-be.md (done + killed), got %d", len(tgtRuns))
		}

		// Combined --target + --status + --limit filter.
		combOut, combErr, combCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "runs", "--target", "lifecycle/backend-plans/q-be-3-be.md", "--status", "killed", "--limit", "1", "--token", adminTok, "--json")
		if combCode != 0 {
			t.Fatalf("agents runs combined filter failed: exit %d, stderr: %s", combCode, combErr)
		}
		var combRuns []*index.AgentRunRow
		_ = json.Unmarshal([]byte(combOut), &combRuns)
		if len(combRuns) != 1 || combRuns[0].RunID != env.killedRunID {
			t.Fatalf("combined filter: want [%s], got %+v", env.killedRunID, combRuns)
		}
	})

	// ── 4. agents show (FR-10) ───────────────────────────────────────────
	t.Run("ShowAllSixSectionsAndJSON", func(t *testing.T) {
		out, stderr, code := env.runCLI(t, env.projectRoot, nil, "agents", "show", env.showRunID, "--token", adminTok)
		if code != 0 {
			t.Fatalf("agents show failed: exit %d, stderr: %s", code, stderr)
		}
		shortSHA := env.commitSHA[:7]
		for _, want := range []string{
			"Run Metadata:",
			env.showRunID,
			"backend-developer",
			"Model & Token Usage:",
			"claude-sonnet-4-6",
			"$0.042",
			"12,345",
			"8,900",
			"1,500",
			"2,345",
			"420",
			"Produced Artifacts:",
			"internal/http/queue_parity_stub.txt",
			"Associated Git Commits:",
			shortSHA,
			env.commitMsg,
			"Tool Denials:",
			"tool=Bash",
			"rm -rf /tmp/danger",
			"bash_denylist:rm -rf",
			"Result Summary:",
			"Implemented queue parity and verified tests cleanly.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("agents show missing %q\nstdout:\n%s", want, out)
			}
		}

		// --json emits structured {run, result, commits}.
		jOut, jErr, jCode := env.runCLI(t, env.projectRoot, nil, "agents", "show", env.showRunID, "--token", adminTok, "--json")
		if jCode != 0 {
			t.Fatalf("agents show --json failed: exit %d, stderr: %s", jCode, jErr)
		}
		var payload struct {
			Run     *index.AgentRunRow `json:"run"`
			Result  *agent.RunResult   `json:"result"`
			Commits []*kgit.CommitInfo `json:"commits"`
		}
		if err := json.Unmarshal([]byte(jOut), &payload); err != nil {
			t.Fatalf("invalid agents show JSON: %v\nstdout:\n%s", err, jOut)
		}
		if payload.Run == nil || payload.Run.RunID != env.showRunID {
			t.Fatalf("unexpected run in show JSON: %+v", payload.Run)
		}
		if payload.Result == nil || !strings.Contains(payload.Result.Result, "Implemented queue parity") {
			t.Fatalf("unexpected result in show JSON: %+v", payload.Result)
		}
		if len(payload.Commits) == 0 || !strings.HasPrefix(payload.Commits[0].SHA, shortSHA) {
			t.Fatalf("expected commit %s in show JSON, got %+v", shortSHA, payload.Commits)
		}
	})

	// ── 5. agents log: formatted, --raw, --json, and --follow / -f (FR-11)
	t.Run("LogFormattedRawJSONAndFollowWS", func(t *testing.T) {
		// Default human-readable formatting strips NDJSON envelopes.
		fmtOut, fmtErr, fmtCode := env.runCLI(t, env.projectRoot, nil, "agents", "log", env.showRunID, "--token", adminTok)
		if fmtCode != 0 {
			t.Fatalf("agents log failed: exit %d, stderr: %s", fmtCode, fmtErr)
		}
		for _, want := range []string{
			"Inspecting queue handler implementation.",
			"[tool: Read]",
			"internal/http/queue.go",
			"Verified all API parity requirements.",
		} {
			if !strings.Contains(fmtOut, want) {
				t.Errorf("formatted log missing %q\nstdout:\n%s", want, fmtOut)
			}
		}
		for _, clutter := range []string{`"type":"assistant"`, `"type":"system"`, `sess-show-001`} {
			if strings.Contains(fmtOut, clutter) {
				t.Errorf("formatted log still contains raw NDJSON clutter %q\nstdout:\n%s", clutter, fmtOut)
			}
		}

		// --raw outputs verbatim NDJSON lines.
		rawOut, rawErr, rawCode := env.runCLI(t, env.projectRoot, nil, "agents", "log", env.showRunID, "--raw", "--token", adminTok)
		if rawCode != 0 {
			t.Fatalf("agents log --raw failed: exit %d, stderr: %s", rawCode, rawErr)
		}
		if !strings.Contains(rawOut, `"type":"system"`) || !strings.Contains(rawOut, `"type":"assistant"`) || !strings.Contains(rawOut, `"type":"result"`) {
			t.Errorf("raw log missing expected verbatim NDJSON lines:\n%s", rawOut)
		}

		// --json outputs valid JSON object.
		jsonOut, jsonErr, jsonCode := env.runCLI(t, env.projectRoot, nil, "agents", "log", env.showRunID, "--json", "--token", adminTok)
		if jsonCode != 0 {
			t.Fatalf("agents log --json failed: exit %d, stderr: %s", jsonCode, jsonErr)
		}
		var logJSON struct {
			RunID string `json:"run_id"`
			Lines []any  `json:"lines"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &logJSON); err != nil {
			t.Fatalf("invalid agents log --json: %v", err)
		}
		if logJSON.RunID != env.showRunID || len(logJSON.Lines) == 0 {
			t.Fatalf("unexpected log JSON: %+v", logJSON)
		}

		// Live WebSocket streaming with --follow and -f shorthand.
		for _, flagName := range []string{"--follow", "-f"} {
			t.Run("Live_"+flagName, func(t *testing.T) {
				startOut, startErr, startCode := env.runCLI(t, env.projectRoot, nil,
					"agents", "run", "stream-stub", "lifecycle/backend-plans/run-stream-3-be.md", "--token", adminTok, "--json")
				if startCode != 0 {
					t.Fatalf("start stream-stub failed: exit %d, stderr: %s", startCode, startErr)
				}
				var started struct {
					RunID string `json:"run_id"`
				}
				if err := json.Unmarshal([]byte(startOut), &started); err != nil || started.RunID == "" {
					t.Fatalf("decode stream-stub run_id: %v (%s)", err, startOut)
				}

				cmd := exec.Command(binPath, "agents", "log", started.RunID, flagName, "--token", adminTok)
				cmd.Dir = env.projectRoot
				cmd.Env = env.cliEnv(nil)
				var outBuf, errBuf bytes.Buffer
				cmd.Stdout = &outBuf
				cmd.Stderr = &errBuf

				doneCh := make(chan error, 1)
				if err := cmd.Start(); err != nil {
					t.Fatalf("start agents log %s: %v", flagName, err)
				}
				go func() { doneCh <- cmd.Wait() }()

				select {
				case err := <-doneCh:
					if err != nil {
						t.Fatalf("agents log %s exited non-zero: %v\nstdout:\n%s\nstderr:\n%s",
							flagName, err, outBuf.String(), errBuf.String())
					}
				case <-time.After(15 * time.Second):
					_ = cmd.Process.Kill()
					t.Fatalf("agents log %s hung waiting for completion\nstdout:\n%s\nstderr:\n%s",
						flagName, outBuf.String(), errBuf.String())
				}

				outStr := outBuf.String()
				for _, want := range []string{"stream-step-1", "stream-step-2", "stream-step-3"} {
					if !strings.Contains(outStr, want) {
						t.Errorf("agents log %s missing streamed line %q\nstdout:\n%s\nstderr:\n%s",
							flagName, want, outStr, errBuf.String())
					}
				}
				// Ensure run finished and concurrency slot is released before next subtest.
				env.waitForRunStatus(t, adminTok, started.RunID, "done", "failed")
			})
		}
	})

	// ── 6. agents kill (FR-12) ───────────────────────────────────────────
	t.Run("KillUnauthAndAuthorised", func(t *testing.T) {
		startOut, startErr, startCode := env.runCLI(t, env.projectRoot, nil,
			"agents", "run", "slow-stub", "lifecycle/backend-plans/run-kill-3-be.md", "--token", adminTok, "--json")
		if startCode != 0 {
			t.Fatalf("start slow-stub failed: exit %d, stderr: %s", startCode, startErr)
		}
		var started struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal([]byte(startOut), &started); err != nil || started.RunID == "" {
			t.Fatalf("decode run_id: %v", err)
		}
		t.Cleanup(func() {
			_, _, _ = env.runCLI(t, env.projectRoot, nil, "agents", "kill", started.RunID, "--token", adminTok)
		})

		// Unauthorised user (qa-only) running agents kill exits 4 and run remains running.
		_, unauthErr, unauthCode := env.runCLI(t, env.projectRoot, nil, "agents", "kill", started.RunID, "--token", qaTok)
		if unauthCode != 4 {
			t.Fatalf("qa agents kill: want exit 4, got %d; stderr: %s", unauthCode, unauthErr)
		}

		showRunningOut, _, showRunningCode := env.runCLI(t, env.projectRoot, nil, "agents", "show", started.RunID, "--token", adminTok, "--json")
		if showRunningCode != 0 {
			t.Fatalf("agents show while running failed: exit %d", showRunningCode)
		}
		var stillRunning struct {
			Run *index.AgentRunRow `json:"run"`
		}
		_ = json.Unmarshal([]byte(showRunningOut), &stillRunning)
		if stillRunning.Run == nil || stillRunning.Run.Status != "running" {
			t.Fatalf("expected run to remain running after 403 kill, got: %+v", stillRunning.Run)
		}

		// Authorised product-owner kills the run promptly -> exit 0 and status: "killed".
		killStart := time.Now()
		killOut, killErr, killCode := env.runCLI(t, env.projectRoot, nil, "agents", "kill", started.RunID, "--token", adminTok)
		if killCode != 0 {
			t.Fatalf("admin agents kill failed: exit %d, stderr: %s", killCode, killErr)
		}
		if !strings.Contains(killOut, started.RunID) {
			t.Errorf("agents kill output missing run_id: %q", killOut)
		}

		finalStatus := env.waitForRunStatus(t, adminTok, started.RunID, "killed")
		if finalStatus != "killed" {
			t.Fatalf("want status=killed, got %q", finalStatus)
		}
		if elapsed := time.Since(killStart); elapsed > 5*time.Second {
			t.Errorf("kill took too long (%v), expected prompt termination", elapsed)
		}

		// Verify follow-up `agents show <run-id> --json` reports status: "killed".
		showKilledOut, showKilledErr, showKilledCode := env.runCLI(t, env.projectRoot, nil, "agents", "show", started.RunID, "--token", adminTok, "--json")
		if showKilledCode != 0 {
			t.Fatalf("agents show after kill failed: exit %d, stderr: %s", showKilledCode, showKilledErr)
		}
		var killedEnv struct {
			Run *index.AgentRunRow `json:"run"`
		}
		if err := json.Unmarshal([]byte(showKilledOut), &killedEnv); err != nil {
			t.Fatalf("decode show after kill: %v", err)
		}
		if killedEnv.Run == nil || killedEnv.Run.Status != "killed" {
			t.Fatalf("expected status \"killed\" from agents show --json, got: %+v", killedEnv.Run)
		}
	})
}

// ─── Milestone 5: Loopback Query Latency Target (NFR-2) ──────────────────────

func TestCLIQueueAgents_LoopbackLatency(t *testing.T) {
	env := startQueueAgentsEnv(t)
	tok := env.tokenFor(t, env.adminEmail)

	// Populate queue with pending + cancelled jobs while paused so the queries
	// operate on realistic non-empty data.
	_, _, code := env.runCLI(t, env.projectRoot, nil, "queue", "pause", "--reason", "latency bench", "--token", tok)
	if code != 0 {
		t.Fatalf("queue pause failed: exit %d", code)
	}
	t.Cleanup(func() {
		_, _, _ = env.runCLI(t, env.projectRoot, nil, "queue", "resume", "--token", tok)
	})

	for _, art := range []string{
		"lifecycle/ideas/q-idea.md",
		"lifecycle/requirements/q-req-2.md",
		"lifecycle/backend-plans/q-be-3-be.md",
		"lifecycle/frontend-plans/q-fe-4-fe.md",
		"lifecycle/test-plans/q-test-5-test.md",
	} {
		_, stderr, c := env.runCLI(t, env.projectRoot, nil, "queue", "add", art, "--token", tok, "--json")
		if c != 0 {
			t.Fatalf("seed queue job %s failed: exit %d, stderr: %s", art, c, stderr)
		}
	}

	// Warm up one CLI invocation to prime OS page cache / dynamic loader.
	_, _, _ = env.runCLI(t, env.projectRoot, nil, "queue", "status", "--token", tok, "--json")

	const budget = 300 * time.Millisecond
	queries := []struct {
		name string
		args []string
	}{
		{"queue_status", []string{"queue", "status", "--token", tok, "--json"}},
		{"queue_list", []string{"queue", "list", "--token", tok, "--json"}},
		{"agents_list", []string{"agents", "list", "--token", tok, "--json"}},
		{"agents_runs", []string{"agents", "runs", "--token", tok, "--json"}},
	}

	for _, q := range queries {
		t.Run(q.name, func(t *testing.T) {
			start := time.Now()
			stdout, stderr, c := env.runCLI(t, env.projectRoot, nil, q.args...)
			elapsed := time.Since(start)
			if c != 0 {
				t.Fatalf("%s failed: exit %d, stderr: %s", q.name, c, stderr)
			}
			var parsed any
			if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
				t.Fatalf("%s returned invalid JSON: %v", q.name, err)
			}
			t.Logf("%s latency: %v (budget %v)", q.name, elapsed, budget)
			if elapsed >= budget {
				t.Errorf("%s took %v, exceeds NFR-2 loopback budget of %v", q.name, elapsed, budget)
			}
		})
	}
}
