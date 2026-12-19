// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

// Integration tests for the Model Context Protocol (MCP) HTTP Streamable and
// SSE transports, Bearer authentication, multi-tenant project scoping, and
// sandboxed artifact resources (TEST-2 of lifecycle/test-plans/mcp-interface-5-test.md).
package cli_test

import (
	"bufio"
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

	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/mcp"
)

// expectedMCPToolNames lists all 17 tools required by FR-5 through FR-21.
var expectedMCPToolNames = []string{
	// 9 read tools
	"list_projects",
	"list_artifacts",
	"get_artifact",
	"get_lineage",
	"list_questions",
	"release_status",
	"queue_status",
	"list_runs",
	"get_run",
	// 8 write / progress tools
	"create_idea",
	"answer_question",
	"set_status",
	"queue_work",
	"start_run",
	"kill_run",
	"raise_defect",
	"report_progress",
}

// syncBuffer is a goroutine-safe bytes.Buffer used to capture daemon stderr logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// mcpTestEnv manages a real kaos-control daemon subprocess with isolated temp
// config, data, auth DB, git repos, projects, and seeded fixtures.
type mcpTestEnv struct {
	baseURL       string
	authStore     *auth.Store
	cfgHome       string
	projectsDir   string
	dataDir       string
	appCfgPath    string
	projectName   string
	projectRoot   string
	unmappedName  string
	unmappedRoot  string
	outsideFile   string
	envDumpFile   string
	gateFile      string
	currentUser   string
	poEmail       string
	approverEmail string
	analystEmail  string
	qaEmail       string
	viewerEmail   string
	seededRunID   string
	failedRunID   string
	srvStderr     *syncBuffer
}

func startMCPEnv(t *testing.T) *mcpTestEnv {
	t.Helper()

	cu, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}

	const (
		poEmail       = "po@test.local"
		approverEmail = "approver@test.local"
		analystEmail  = "analyst@test.local"
		qaEmail       = "qa@test.local"
		viewerEmail   = "viewer@test.local"
		projectName   = "mcp-main"
		unmappedName  = "mcp-unmapped"
		seededRunID   = "11aa22bb33cc44dd"
		failedRunID   = "55ee66ff77889900"
	)

	port := freePort(t)
	cfgHome := evalSymlinksOrClean(t.TempDir())
	dataDir := evalSymlinksOrClean(t.TempDir())
	projectsDir := filepath.Join(cfgHome, "projects")
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll projectsDir: %v", err)
	}

	// File outside project root used to verify symlink sandbox escape rejection.
	outsideDir := evalSymlinksOrClean(t.TempDir())
	outsideFile := filepath.Join(outsideDir, "secret-outside.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP-SECRET-OUTSIDE-PROJECT\n"), 0o600); err != nil {
		t.Fatalf("WriteFile outsideFile: %v", err)
	}

	// Files used by the gated backend-developer shell-stub agent to expose
	// KAOS_CONTROL_RUN_SECRET and stay active until released by the test.
	agentCtrlDir := evalSymlinksOrClean(t.TempDir())
	envDumpFile := filepath.Join(agentCtrlDir, "agent.env")
	gateFile := filepath.Join(agentCtrlDir, "release.gate")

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

	fastStubCmd := `printf '{"type":"assistant","message":{"content":[{"type":"text","text":"mcp stub completed"}]}}\n{"type":"result","subtype":"success","is_error":false,"result":"mcp stub ok"}\n'`
	gatedStubCmd := fmt.Sprintf(
		`env > %q; while [ ! -f %q ]; do sleep 0.05; done; printf '{"type":"result","subtype":"success","is_error":false,"result":"gated run finished"}\n'`,
		envDumpFile, gateFile,
	)
	longSleepCmd := `sleep 30`

	mainCfg := fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
  - approver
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
required_plans:
  requirement:
    - plan-backend
    - plan-frontend
    - plan-test
users:
  - email: %s
    roles: [product-owner, approver, analyst, devops]
    linux_user: %s
  - email: %s
    roles: [analyst, approver]
  - email: %s
    roles: [analyst]
  - email: %s
    roles: [qa]
  - email: %s
    roles: []
agents:
  - name: requirements-analyst
    roles: [analyst]
    driver: shell-stub
    model: claude-opus-4-6
    active_status: clarifying
    source_types: [idea]
    shell_command: %q
    prompt_templates:
      analyst: "Analyze idea {target_path}"
  - name: planning-analyst
    roles: [analyst]
    driver: shell-stub
    model: claude-opus-4-6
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
      email: "backend-bot@test.local"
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
  - name: idea-capture
    roles: [product-owner]
    driver: inline
    model: claude-sonnet-4-6
    prompt_templates:
      idea-capture: "Capture idea"
      idea-generate: "Generate idea"
      defect-generate: "Generate defect"
  - name: docs-capture
    roles: [product-owner]
    driver: inline
    model: claude-sonnet-4-6
    prompt_templates:
      doc-generate: "Generate doc"
architecture_wizard:
  default_architecture: modular-monolith
  questions:
    - id: offline
      text: "Does this need to work offline?"
      kind: hard
`,
		poEmail, cu.Username,
		approverEmail,
		analystEmail,
		qaEmail,
		viewerEmail,
		fastStubCmd,
		fastStubCmd,
		gatedStubCmd,
		longSleepCmd,
		fastStubCmd,
		fastStubCmd,
	)
	writeTestFile(t, projectRoot, "lifecycle/config.yaml", mainCfg)

	nowUTC := time.Now().UTC()
	startDate := nowUTC.AddDate(0, 0, -5).Format("2006-01-02")
	endDate := nowUTC.AddDate(0, 0, 10).Format("2006-01-02")
	writeTestFile(t, projectRoot, "lifecycle/releases/kc-release6.md", fmt.Sprintf(`---
title: KC-Release6
type: release
status: active
goal: Ship first-class MCP interface
description: HTTP Streamable, SSE, and stdio MCP server with 17 tools
start_date: "%s"
end_date: "%s"
updated_at: "%s"
---

# KC-Release6
`, startDate, endDate, nowUTC.Format(time.RFC3339)))

	// Lineage mcp-demo: 4 artifacts in KC-Release6 ->
	//   done (1): mcp-demo.md
	//   in_progress (1): mcp-demo-2.md (planning)
	//   approved (1): mcp-demo-3-be.md
	//   blocked (1): blocked-q.md
	// Total = 4, Done = 1, InProgress = 1, Blocked = 1, CompletionPercent = 25.0
	writeTestFile(t, projectRoot, "lifecycle/ideas/mcp-demo.md", `---
title: MCP Demo Idea
type: idea
status: done
lineage: mcp-demo
priority: high
release: KC-Release6
created: "2026-12-01T10:00:00Z"
labels:
  - mcp
---

# MCP Demo Idea

Exact body for MCP resource and get_artifact verification.
`)
	writeTestFile(t, projectRoot, "lifecycle/requirements/mcp-demo-2.md", `---
title: MCP Demo Requirements
type: requirement
status: planning
lineage: mcp-demo
parent: lifecycle/ideas/mcp-demo.md
priority: high
release: KC-Release6
created: "2026-12-02T10:00:00Z"
labels:
  - mcp
assignees:
  - role: analyst
    who: agent
---

# MCP Demo Requirements

Detailed requirements for MCP Demo.
`)
	writeTestFile(t, projectRoot, "lifecycle/backend-plans/mcp-demo-3-be.md", `---
title: MCP Demo Backend Plan
type: plan-backend
status: approved
lineage: mcp-demo
parent: lifecycle/requirements/mcp-demo-2.md
priority: high
release: KC-Release6
created: "2026-12-03T10:00:00Z"
---

# MCP Demo Backend Plan

## BE-1. Core Protocol
## BE-2. Integration
`)
	writeTestFile(t, projectRoot, "lifecycle/frontend-plans/mcp-demo-4-fe.md", `---
title: MCP Demo Frontend Plan
type: plan-frontend
status: draft
lineage: mcp-demo
parent: lifecycle/requirements/mcp-demo-2.md
priority: normal
created: "2026-12-04T10:00:00Z"
---

# MCP Demo Frontend Plan
`)

	// Blocked artifact with 2 open questions (tagged KC-Release6).
	writeTestFile(t, projectRoot, "lifecycle/ideas/blocked-q.md", `---
title: Blocked Questions Idea
type: idea
status: blocked
lineage: blocked-q
priority: high
release: KC-Release6
created: "2026-12-05T10:00:00Z"
assignees:
  - role: product-owner
    who: human
---

# Blocked Questions Idea

Needs product owner answers before moving forward.

## Open Questions

1. Should HTTP MCP require Bearer tokens exclusively?
2. Should write tools redact secret keys in audit records?
`)

	// Dedicated artifacts for write tool mutations so read assertions remain stable.
	writeTestFile(t, projectRoot, "lifecycle/ideas/status-target.md", `---
title: Status Transition Target
type: idea
status: draft
lineage: status-target
priority: normal
created: "2026-12-06T10:00:00Z"
---

# Status Transition Target
`)
	writeTestFile(t, projectRoot, "lifecycle/ideas/queue-target.md", `---
title: Queue Work Target
type: idea
status: draft
lineage: queue-target
priority: normal
created: "2026-12-07T10:00:00Z"
---

# Queue Work Target
`)
	writeTestFile(t, projectRoot, "lifecycle/backend-plans/run-target-3-be.md", `---
title: Active Run Target Plan
type: plan-backend
status: approved
lineage: run-target
priority: normal
created: "2026-12-08T10:00:00Z"
---

# Active Run Target Plan

## BE-1. First Milestone
## BE-2. Second Milestone
`)
	writeTestFile(t, projectRoot, "lifecycle/frontend-plans/kill-target-4-fe.md", `---
title: Kill Run Target Plan
type: plan-frontend
status: approved
lineage: kill-target
priority: normal
created: "2026-12-09T10:00:00Z"
---

# Kill Run Target Plan
`)

	// Initialize real git repo before creating the escape symlink (so git add doesn't track it).
	initGitRepoWithCommit(t, projectRoot, "seed mcp-main fixtures")

	// Create a second commit authored by Backend Bot so get_run commits matching
	// [started_at, finished_at] finds an associated commit.
	writeTestFile(t, projectRoot, "lifecycle/docs/backend-note.md", `---
title: Backend Implementation Note
type: doc
status: draft
lineage: backend-note
created: "2026-12-09T12:00:00Z"
---

# Backend Implementation Note
`)
	runGitAuthor := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = projectRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGitAuthor("add", "lifecycle/docs/backend-note.md")
	runGitAuthor("-c", "commit.gpgsign=false",
		"-c", "user.name=Backend Bot",
		"-c", "user.email=backend-bot@test.local",
		"commit", "-m", "feat(mcp): implement backend milestone")

	// Symlink inside lifecycle/ideas/ pointing outside projectRoot (sandbox escape fixture).
	escapeLink := filepath.Join(projectRoot, "lifecycle", "ideas", "escape-link.md")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatalf("Symlink escape-link.md: %v", err)
	}

	// Pre-seed SQLite index.db with agent_runs rows & NDJSON log for list_runs/get_run.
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

	runStart := nowUTC.Add(-5 * time.Minute).Unix()
	runEnd := nowUTC.Add(1 * time.Minute).Unix() // brackets the Backend Bot commit above
	failStart := nowUTC.Add(-15 * time.Minute).Unix()
	failEnd := nowUTC.Add(-14 * time.Minute).Unix()

	_, err = idx.DB().Exec(`
		INSERT INTO agent_runs (
			run_id, agent_name, role, target_path, started_at, finished_at,
			status, exit_code, stderr_tail, artifacts_produced_json,
			denied_tool_calls_json, model, total_cost_usd, duration_api_ms,
			num_turns, input_tokens, cache_creation_tokens, cache_read_tokens,
			output_tokens, ttft_ms, metrics_available, driver, provider,
			completion_status, milestones_total, milestones_completed,
			milestones_remaining, milestone_reports_json
		) VALUES (
			?, 'backend-developer', 'backend-developer', 'lifecycle/backend-plans/mcp-demo-3-be.md',
			?, ?, 'done', 0, '', '["lifecycle/docs/backend-note.md"]',
			'[{"tool":"Bash","reason":"blocked command"}]',
			'claude-sonnet-4-6', 0.42, 1200, 4, 15000, 0, 0, 2500, 150, 1,
			'shell-stub', 'anthropic', 'complete', 2, '["BE-1","BE-2"]', '[]',
			'[{"milestone":"BE-1","next":"BE-2","note":"protocol ready","timestamp":"2026-12-19T00:00:00Z"}]'
		)`,
		seededRunID, runStart, runEnd,
	)
	if err != nil {
		t.Fatalf("insert seededRunID: %v", err)
	}

	_, err = idx.DB().Exec(`
		INSERT INTO agent_runs (
			run_id, agent_name, role, target_path, started_at, finished_at,
			status, exit_code, stderr_tail, artifacts_produced_json,
			denied_tool_calls_json, model, total_cost_usd, duration_api_ms,
			num_turns, input_tokens, cache_creation_tokens, cache_read_tokens,
			output_tokens, ttft_ms, metrics_available, driver, provider
		) VALUES (
			?, 'qa', 'qa', 'lifecycle/ideas/mcp-demo.md',
			?, ?, 'failed', 1, 'assertion failed', '[]', '[]',
			'claude-sonnet-4-6', 0.12, 800, 2, 4000, 0, 0, 800, 100, 1,
			'shell-stub', 'anthropic'
		)`,
		failedRunID, failStart, failEnd,
	)
	if err != nil {
		t.Fatalf("insert failedRunID: %v", err)
	}
	_ = idx.Close()

	// Seed NDJSON run log so get_run extracts result_text.
	runsLogDir := filepath.Join(mainDBDir, "runs")
	if err := os.MkdirAll(runsLogDir, 0o755); err != nil {
		t.Fatalf("MkdirAll runsLogDir: %v", err)
	}
	seededLog := `{"type":"assistant","message":{"content":[{"type":"text","text":"Working on BE-1 and BE-2"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"result":"All backend milestones completed successfully","total_cost_usd":0.42}` + "\n"
	if err := os.WriteFile(filepath.Join(runsLogDir, seededRunID+".log"), []byte(seededLog), 0o644); err != nil {
		t.Fatalf("WriteFile seeded run log: %v", err)
	}

	writeTestFile(t, projectsDir, projectName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", projectName, projectRoot))

	// ── 2. Unmapped project (no linux_user binding) ──────────────────────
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
`, poEmail))
	writeTestFile(t, unmappedRoot, "lifecycle/ideas/unmapped-idea.md", `---
title: Unmapped MCP Idea
type: idea
status: draft
lineage: unmapped-idea
created: "2026-12-01T00:00:00Z"
---

# Unmapped MCP Idea
`)
	writeTestFile(t, projectsDir, unmappedName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", unmappedName, unmappedRoot))

	// ── 3. App config ────────────────────────────────────────────────────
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
		t.Fatalf("writing app config: %v", err)
	}

	// ── 4. Seed auth store ───────────────────────────────────────────────
	store, err := auth.Open(filepath.Join(dataDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	seedUsers := []struct {
		email, name string
		admin       bool
	}{
		{poEmail, "Product Owner", true},
		{approverEmail, "Approver", false},
		{analystEmail, "Analyst", false},
		{qaEmail, "QA", false},
		{viewerEmail, "Viewer", false},
	}
	for _, u := range seedUsers {
		if err := store.CreateUser(u.email, u.name, "test-pass-123", u.admin); err != nil {
			t.Fatalf("CreateUser %s: %v", u.email, err)
		}
	}

	// ── 5. Start daemon subprocess ───────────────────────────────────────
	cmd := newBinCmd(t, "serve", "--config", appCfgPath)
	srvStderr := &syncBuffer{}
	cmd.Stdout = srvStderr
	cmd.Stderr = srvStderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting server: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(gateFile, []byte("go"), 0o644)
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHealthSync(t, baseURL, srvStderr)

	return &mcpTestEnv{
		baseURL:       baseURL,
		authStore:     store,
		cfgHome:       cfgHome,
		projectsDir:   projectsDir,
		dataDir:       dataDir,
		appCfgPath:    appCfgPath,
		projectName:   projectName,
		projectRoot:   projectRoot,
		unmappedName:  unmappedName,
		unmappedRoot:  unmappedRoot,
		outsideFile:   outsideFile,
		envDumpFile:   envDumpFile,
		gateFile:      gateFile,
		currentUser:   cu.Username,
		poEmail:       poEmail,
		approverEmail: approverEmail,
		analystEmail:  analystEmail,
		qaEmail:       qaEmail,
		viewerEmail:   viewerEmail,
		seededRunID:   seededRunID,
		failedRunID:   failedRunID,
		srvStderr:     srvStderr,
	}
}

func waitForHealthSync(t *testing.T, baseURL string, srvStderr *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/api/health") //nolint:gosec
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become ready; stderr:\n%s", baseURL, srvStderr.String())
}

func (e *mcpTestEnv) tokenFor(t *testing.T, email string) string {
	t.Helper()
	tok, err := e.authStore.CreateToken(email, nil)
	if err != nil {
		t.Fatalf("CreateToken(%s): %v", email, err)
	}
	return tok
}

func (e *mcpTestEnv) expiredTokenFor(t *testing.T, email string) string {
	t.Helper()
	past := time.Now().UTC().Add(-1 * time.Hour)
	tok, err := e.authStore.CreateToken(email, &past)
	if err != nil {
		t.Fatalf("CreateToken(expired, %s): %v", email, err)
	}
	return tok
}

func (e *mcpTestEnv) sessionCookieFor(t *testing.T, email string) *http.Cookie {
	t.Helper()
	sessID, err := e.authStore.CreateSession(email)
	if err != nil {
		t.Fatalf("CreateSession(%s): %v", email, err)
	}
	return &http.Cookie{Name: "kc_session", Value: sessID}
}

// ─── Reusable MCP JSON-RPC HTTP Client ────────────────────────────────────────

type mcpHTTPClient struct {
	endpoint   string
	token      string
	headers    map[string]string
	sessionID  string
	nextID     int
	httpClient *http.Client
}

func newMCPHTTPClient(endpoint, token string) *mcpHTTPClient {
	return &mcpHTTPClient{
		endpoint:   endpoint,
		token:      token,
		headers:    map[string]string{},
		nextID:     1,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *mcpHTTPClient) rawPost(t *testing.T, payload any) (int, http.Header, []byte) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal rpc payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, c.endpoint, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.sessionID != "" {
		req.Header.Set(mcp.HeaderMCPSessionID, c.sessionID)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", c.endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if sid := strings.TrimSpace(resp.Header.Get(mcp.HeaderMCPSessionID)); sid != "" {
		c.sessionID = sid
	}
	return resp.StatusCode, resp.Header, body
}

func (c *mcpHTTPClient) rpcCall(t *testing.T, method string, params any) (mcp.Response, http.Header) {
	t.Helper()
	id := c.nextID
	c.nextID++
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		req["params"] = params
	}
	code, hdr, body := c.rawPost(t, req)
	if code != http.StatusOK {
		t.Fatalf("RPC %s expected HTTP 200, got %d; body=%s", method, code, string(body))
	}
	var env mcp.Response
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal RPC %s response: %v; body=%s", method, err, string(body))
	}
	if env.JSONRPC != "2.0" {
		t.Errorf("RPC %s jsonrpc = %q, want 2.0", method, env.JSONRPC)
	}
	return env, hdr
}

func (c *mcpHTTPClient) initialize(t *testing.T) (mcp.InitializeResult, string) {
	t.Helper()
	resp, hdr := c.rpcCall(t, "initialize", map[string]any{
		"protocolVersion": mcp.ProtocolVersion,
		"clientInfo":      map[string]any{"name": "integration-test", "version": "1.0.0"},
	})
	if resp.Error != nil {
		t.Fatalf("initialize error: %+v", resp.Error)
	}
	var out mcp.InitializeResult
	decodeRPCResult(t, resp.Result, &out)
	return out, strings.TrimSpace(hdr.Get(mcp.HeaderMCPSessionID))
}

func (c *mcpHTTPClient) callToolRaw(t *testing.T, name string, args map[string]any) (mcp.Response, mcp.ToolCallResult) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	resp, _ := c.rpcCall(t, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	var tc mcp.ToolCallResult
	if resp.Error == nil && resp.Result != nil {
		decodeRPCResult(t, resp.Result, &tc)
	}
	return resp, tc
}

func (c *mcpHTTPClient) callTool(t *testing.T, name string, args map[string]any, dst any) {
	t.Helper()
	resp, tc := c.callToolRaw(t, name, args)
	if resp.Error != nil {
		t.Fatalf("tool %s returned RPC error %d: %s", name, resp.Error.Code, resp.Error.Message)
	}
	if tc.IsError {
		t.Fatalf("tool %s returned isError=true: %s", name, toolResultText(tc))
	}
	if dst != nil {
		txt := toolResultText(tc)
		if err := json.Unmarshal([]byte(txt), dst); err != nil {
			t.Fatalf("unmarshal tool %s JSON payload: %v\nraw=%s", name, err, txt)
		}
	}
}

func (c *mcpHTTPClient) deleteSession(t *testing.T) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, c.endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest DELETE: %v", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.sessionID != "" {
		req.Header.Set(mcp.HeaderMCPSessionID, c.sessionID)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE %s: %v", c.endpoint, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func decodeRPCResult(t *testing.T, res any, dst any) {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal rpc result: %v", err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("unmarshal rpc result: %v\nraw=%s", err, string(b))
	}
}

func toolResultText(tc mcp.ToolCallResult) string {
	var parts []string
	for _, block := range tc.Content {
		if block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func assertAll17Tools(t *testing.T, tools []mcp.ToolDefinition) {
	t.Helper()
	if len(tools) != len(expectedMCPToolNames) {
		names := make([]string, 0, len(tools))
		for _, td := range tools {
			names = append(names, td.Name)
		}
		t.Fatalf("tools/list returned %d tools (%v), want %d (%v)", len(tools), names, len(expectedMCPToolNames), expectedMCPToolNames)
	}
	byName := make(map[string]mcp.ToolDefinition, len(tools))
	for _, td := range tools {
		byName[td.Name] = td
		if td.InputSchema == nil || td.InputSchema["type"] != "object" {
			t.Errorf("tool %q missing valid object inputSchema: %+v", td.Name, td.InputSchema)
		}
	}
	for _, want := range expectedMCPToolNames {
		if _, ok := byName[want]; !ok {
			t.Errorf("tools/list missing expected tool %q", want)
		}
	}
}

// ─── TEST-2: HTTP Streamable, SSE, Auth, Multi-tenant Scoping & Resources ────

func TestMCPHTTP_AuthAndTransportSecurity(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)
	expiredToken := env.expiredTokenFor(t, env.poEmail)
	poCookie := env.sessionCookieFor(t, env.poEmail)

	initPayload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`

	t.Run("UnauthenticatedReturns401", func(t *testing.T) {
		endpoints := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/mcp", initPayload},
			{http.MethodGet, "/mcp/sse", ""},
			{http.MethodPost, "/api/p/" + env.projectName + "/mcp", initPayload},
		}
		for _, ep := range endpoints {
			var r io.Reader
			if ep.body != "" {
				r = strings.NewReader(ep.body)
			}
			req, err := http.NewRequest(ep.method, env.baseURL+ep.path, r)
			if err != nil {
				t.Fatalf("NewRequest %s %s: %v", ep.method, ep.path, err)
			}
			if ep.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", ep.method, ep.path, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s %s without auth: status = %d, want 401", ep.method, ep.path, resp.StatusCode)
			}
		}
	})

	t.Run("InvalidAndExpiredBearerReturn401", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tok  string
		}{
			{"InvalidToken", "not-a-valid-bearer-token-at-all"},
			{"ExpiredToken", expiredToken},
		} {
			req, _ := http.NewRequest(http.MethodPost, env.baseURL+"/mcp", strings.NewReader(initPayload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tc.tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s POST /mcp: %v", tc.name, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s POST /mcp: status = %d, want 401", tc.name, resp.StatusCode)
			}
		}
	})

	t.Run("SessionCookieOnlyReturns401", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, env.baseURL+"/mcp", strings.NewReader(initPayload))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(poCookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("cookie POST /mcp: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("cookie-only POST /mcp: status = %d, want 401 (FR-1)", resp.StatusCode)
		}
	})

	t.Run("ValidBearerInitializeSucceeds", func(t *testing.T) {
		client := newMCPHTTPClient(env.baseURL+"/mcp", poToken)
		initRes, sessID := client.initialize(t)
		if initRes.ServerInfo.Name != "kaos-control" {
			t.Errorf("serverInfo.name = %q, want kaos-control", initRes.ServerInfo.Name)
		}
		if strings.TrimSpace(initRes.Instructions) == "" {
			t.Error("expected non-empty initialize instructions (FR-4)")
		}
		if sessID == "" {
			t.Error("expected non-empty Mcp-Session-Id header on initialize")
		}
	})
}

func TestMCPHTTP_StreamableAndSSE(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)

	t.Run("StreamableHTTPInitializeToolsListAndDelete", func(t *testing.T) {
		client := newMCPHTTPClient(env.baseURL+"/mcp", poToken)
		_, sessID := client.initialize(t)
		if sessID == "" {
			t.Fatal("expected Mcp-Session-Id header from initialize")
		}

		// Send notifications/initialized -> 202 Accepted with empty body.
		code, _, _ := client.rawPost(t, map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/initialized",
		})
		if code != http.StatusAccepted {
			t.Errorf("notifications/initialized HTTP status = %d, want 202", code)
		}

		resp, _ := client.rpcCall(t, "tools/list", nil)
		if resp.Error != nil {
			t.Fatalf("tools/list RPC error: %+v", resp.Error)
		}
		var listRes struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		}
		decodeRPCResult(t, resp.Result, &listRes)
		assertAll17Tools(t, listRes.Tools)

		// DELETE /mcp cleans up the session and returns 204 No Content.
		delStatus := client.deleteSession(t)
		if delStatus != http.StatusNoContent {
			t.Errorf("DELETE /mcp status = %d, want 204", delStatus)
		}
	})

	t.Run("SSEEndpointHandshakeAndMessageDelivery", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, env.baseURL+"/mcp/sse", nil)
		if err != nil {
			t.Fatalf("NewRequest GET /mcp/sse: %v", err)
		}
		sseReq.Header.Set("Authorization", "Bearer "+poToken)

		sseResp, err := http.DefaultClient.Do(sseReq)
		if err != nil {
			t.Fatalf("GET /mcp/sse: %v", err)
		}
		defer sseResp.Body.Close()

		if sseResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /mcp/sse status = %d, want 200", sseResp.StatusCode)
		}
		ct := sseResp.Header.Get("Content-Type")
		if !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("GET /mcp/sse Content-Type = %q, want text/event-stream", ct)
		}

		type sseEvent struct {
			event string
			data  string
		}
		eventsCh := make(chan sseEvent, 16)
		errCh := make(chan error, 1)

		go func() {
			sc := bufio.NewScanner(sseResp.Body)
			sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			var curEvent, curData string
			for sc.Scan() {
				line := sc.Text()
				if line == "" {
					if curEvent != "" || curData != "" {
						eventsCh <- sseEvent{event: curEvent, data: curData}
						curEvent, curData = "", ""
					}
					continue
				}
				if strings.HasPrefix(line, ":") {
					continue
				}
				if v, ok := strings.CutPrefix(line, "event:"); ok {
					curEvent = strings.TrimSpace(v)
				} else if v, ok := strings.CutPrefix(line, "data:"); ok {
					curData = strings.TrimSpace(v)
				}
			}
			if err := sc.Err(); err != nil {
				errCh <- err
			}
		}()

		// 1. Expect initial event: endpoint with session URL.
		var endpointPath string
		select {
		case ev := <-eventsCh:
			if ev.event != "endpoint" {
				t.Fatalf("first SSE event = %q, want endpoint (data=%q)", ev.event, ev.data)
			}
			endpointPath = ev.data
		case err := <-errCh:
			t.Fatalf("SSE read error before endpoint: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for SSE event: endpoint")
		}
		if !strings.Contains(endpointPath, "sessionId=") {
			t.Fatalf("SSE endpoint URL %q missing sessionId=", endpointPath)
		}

		// 2. POST tools/list to the SSE session endpoint -> 202 Accepted.
		postURL := env.baseURL + endpointPath
		postReq, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, strings.NewReader(`{"jsonrpc":"2.0","id":77,"method":"tools/list"}`))
		if err != nil {
			t.Fatalf("NewRequest POST %s: %v", postURL, err)
		}
		postReq.Header.Set("Content-Type", "application/json")
		postReq.Header.Set("Authorization", "Bearer "+poToken)
		postResp, err := http.DefaultClient.Do(postReq)
		if err != nil {
			t.Fatalf("POST %s: %v", postURL, err)
		}
		_, _ = io.Copy(io.Discard, postResp.Body)
		postResp.Body.Close()
		if postResp.StatusCode != http.StatusAccepted {
			t.Fatalf("POST SSE endpoint status = %d, want 202", postResp.StatusCode)
		}

		// 3. Receive matching event: message over the SSE stream.
		select {
		case ev := <-eventsCh:
			if ev.event != "message" {
				t.Fatalf("second SSE event = %q, want message (data=%q)", ev.event, ev.data)
			}
			var rpcResp mcp.Response
			if err := json.Unmarshal([]byte(ev.data), &rpcResp); err != nil {
				t.Fatalf("unmarshal SSE message JSON-RPC: %v; raw=%s", err, ev.data)
			}
			if string(rpcResp.ID) != "77" {
				t.Errorf("SSE response id = %s, want 77", string(rpcResp.ID))
			}
			if rpcResp.Error != nil {
				t.Fatalf("SSE tools/list RPC error: %+v", rpcResp.Error)
			}
			var listRes struct {
				Tools []mcp.ToolDefinition `json:"tools"`
			}
			decodeRPCResult(t, rpcResp.Result, &listRes)
			assertAll17Tools(t, listRes.Tools)
		case err := <-errCh:
			t.Fatalf("SSE read error waiting for message: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for SSE event: message")
		}
	})
}

func TestMCPHTTP_ProjectScopingAndResources(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)

	t.Run("ProjectBoundEndpointOmitsProjectArg", func(t *testing.T) {
		client := newMCPHTTPClient(env.baseURL+"/api/p/"+env.projectName+"/mcp", poToken)
		var items []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{}, &items)
		if len(items) == 0 {
			t.Fatal("expected artifacts from project-bound /api/p/{project}/mcp without project arg")
		}
		foundDemo := false
		for _, it := range items {
			if it.Path == "lifecycle/ideas/mcp-demo.md" {
				foundDemo = true
				break
			}
		}
		if !foundDemo {
			t.Errorf("expected lifecycle/ideas/mcp-demo.md in list_artifacts output, got %+v", items)
		}
	})

	t.Run("UnboundEndpointRequiresProjectArg", func(t *testing.T) {
		client := newMCPHTTPClient(env.baseURL+"/mcp", poToken)

		// Explicit project succeeds.
		var items []mcp.ArtifactSummary
		client.callTool(t, "list_artifacts", map[string]any{"project": env.projectName}, &items)
		if len(items) == 0 {
			t.Fatal("expected artifacts when project is passed explicitly on /mcp")
		}

		// Omitting project returns an MCP / JSON-RPC error.
		resp, tc := client.callToolRaw(t, "list_artifacts", map[string]any{})
		if resp.Error == nil && !tc.IsError {
			t.Fatalf("expected error when omitting project on unbound /mcp, got resp=%+v tc=%+v", resp, tc)
		}
		if resp.Error != nil && resp.Error.Code != mcp.ErrCodeInvalidParams {
			t.Errorf("expected JSON-RPC error code %d, got %d (%s)", mcp.ErrCodeInvalidParams, resp.Error.Code, resp.Error.Message)
		}
	})

	t.Run("ResourcesTemplatesReadAndSandboxing", func(t *testing.T) {
		client := newMCPHTTPClient(env.baseURL+"/mcp", poToken)

		// 1. resources/templates/list includes kaos-control://{project}/artifact/{path} with text/markdown.
		tmplResp, _ := client.rpcCall(t, "resources/templates/list", nil)
		if tmplResp.Error != nil {
			t.Fatalf("resources/templates/list error: %+v", tmplResp.Error)
		}
		var tmplOut struct {
			ResourceTemplates []mcp.ResourceTemplate `json:"resourceTemplates"`
		}
		decodeRPCResult(t, tmplResp.Result, &tmplOut)
		foundTemplate := false
		for _, rt := range tmplOut.ResourceTemplates {
			if rt.URITemplate == "kaos-control://{project}/artifact/{path}" && rt.MimeType == "text/markdown" {
				foundTemplate = true
				break
			}
		}
		if !foundTemplate {
			t.Fatalf("resources/templates/list missing kaos-control://{project}/artifact/{path} (text/markdown): %+v", tmplOut.ResourceTemplates)
		}

		// 2. resources/read returns exact byte-for-byte content from disk.
		diskBytes, err := os.ReadFile(filepath.Join(env.projectRoot, "lifecycle", "ideas", "mcp-demo.md"))
		if err != nil {
			t.Fatalf("ReadFile mcp-demo.md: %v", err)
		}
		uri := fmt.Sprintf("kaos-control://%s/artifact/lifecycle/ideas/mcp-demo.md", env.projectName)
		readResp, _ := client.rpcCall(t, "resources/read", map[string]any{"uri": uri})
		if readResp.Error != nil {
			t.Fatalf("resources/read error: %+v", readResp.Error)
		}
		var readOut struct {
			Contents []mcp.ResourceContents `json:"contents"`
		}
		decodeRPCResult(t, readResp.Result, &readOut)
		if len(readOut.Contents) != 1 {
			t.Fatalf("resources/read returned %d contents, want 1", len(readOut.Contents))
		}
		if readOut.Contents[0].Text != string(diskBytes) {
			t.Errorf("resources/read text mismatch:\ngot:\n%q\nwant:\n%q", readOut.Contents[0].Text, string(diskBytes))
		}
		if readOut.Contents[0].MimeType != "text/markdown" {
			t.Errorf("resources/read mimeType = %q, want text/markdown", readOut.Contents[0].MimeType)
		}

		// 3. Path traversal ../../etc/passwd is rejected with path security error.
		travURI := fmt.Sprintf("kaos-control://%s/artifact/../../etc/passwd", env.projectName)
		travResp, _ := client.rpcCall(t, "resources/read", map[string]any{"uri": travURI})
		if travResp.Error == nil {
			t.Fatalf("expected error for traversal URI %q, got success: %+v", travURI, travResp.Result)
		}
		if !strings.Contains(strings.ToLower(travResp.Error.Message), "path") && !strings.Contains(strings.ToLower(travResp.Error.Message), "traversal") {
			t.Errorf("expected path security error for traversal URI, got: %s", travResp.Error.Message)
		}

		// 4. Symlink pointing outside project root is rejected with path security error.
		symURI := fmt.Sprintf("kaos-control://%s/artifact/lifecycle/ideas/escape-link.md", env.projectName)
		symResp, _ := client.rpcCall(t, "resources/read", map[string]any{"uri": symURI})
		if symResp.Error == nil {
			t.Fatalf("expected error for symlink escape URI %q, got success: %+v", symURI, symResp.Result)
		}
		if strings.Contains(symResp.Error.Message, "TOP-SECRET-OUTSIDE-PROJECT") {
			t.Fatal("outside file contents leaked in error message")
		}
		if !strings.Contains(strings.ToLower(symResp.Error.Message), "path") && !strings.Contains(strings.ToLower(symResp.Error.Message), "escape") && !strings.Contains(strings.ToLower(symResp.Error.Message), "outside") {
			t.Errorf("expected path security error for symlink escape URI, got: %s", symResp.Error.Message)
		}
	})
}
