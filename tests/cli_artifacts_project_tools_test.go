// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

// CLI integration tests for the `artifacts`, `questions`, `doctor`/`lint`,
// `project`, `releases show`, `defects`, and `reports usage` subcommand groups.
//
// Tests cover Milestones 2–5 of lifecycle/test-plans/cli-artifacts-and-project-tools-5-test.md:
//
//	M2 – Help discovery, project inference (FR-16), identity/auth precedence
//	     and token redaction (FR-17), exit codes & stdout/stderr separation (FR-18, NFR-4)
//	M3 – artifacts list|show|lineage|status (FR-1..FR-4), questions list|answer (FR-5..FR-6)
//	M4 – doctor/lint [--fix] (FR-7..FR-8), project list|register|reload (FR-9..FR-11),
//	     releases show (FR-12), defects list|raise --from-run (FR-13..FR-14),
//	     reports usage (FR-15)
//	M5 – Warm-index performance budget (< 500ms on 2,000 artifacts, NFR-2)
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

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/initcmd"
	"github.com/kaos-control/kaos-control/internal/lint"
)

// ─── Harness ──────────────────────────────────────────────────────────────────

type cliToolsEnv struct {
	baseURL       string
	authStore     *auth.Store
	cfgHome       string
	projectsDir   string
	dataDir       string
	projectName   string
	projectRoot   string
	unmappedName  string
	unmappedRoot  string
	lintProjName  string
	lintProjRoot  string
	currentUser   string
	adminEmail    string
	approverEmail string
	qaEmail       string
	failedRunID   string
}

func evalSymlinksOrClean(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", abs, err)
	}
}

func initGitRepoWithCommit(t *testing.T, dir, msg string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test Runner")
	runGit("config", "user.email", "test@cli-tools.local")
	runGit("add", ".")
	runGit("-c", "commit.gpgsign=false", "commit", "-m", msg)
}

// startCLIToolsEnv launches a real kaos-control daemon with isolated config,
// auth DB, and seeded projects (main project, unmapped-user project, and
// lint-diagnostics project).
func startCLIToolsEnv(t *testing.T) *cliToolsEnv {
	t.Helper()

	cu, err := user.Current()
	if err != nil {
		t.Fatalf("user.Current: %v", err)
	}

	const (
		adminEmail    = "admin@cli-tools.local"
		approverEmail = "approver@cli-tools.local"
		qaEmail       = "qa@cli-tools.local"
		projectName   = "cli-tools-main"
		unmappedName  = "cli-tools-unmapped"
		lintProjName  = "cli-tools-lint"
		failedRunID   = "a1b2c3d4e5f60708"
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
	// Nested subdirectory for cwd auto-detection tests.
	if err := os.MkdirAll(filepath.Join(projectRoot, "nested", "deep", "pkg"), 0o755); err != nil {
		t.Fatalf("MkdirAll nested: %v", err)
	}

	mainCfg := fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
  - analyst
  - approver
  - backend-developer
  - frontend-developer
  - test-developer
  - qa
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
    roles: [product-owner, analyst, devops]
    linux_user: %s
  - email: %s
    roles: [analyst, approver]
  - email: %s
    roles: [qa]
agents:
  - name: backend-developer
    roles: [backend-developer]
    driver: shell-stub
    model: claude-sonnet-4-6
  - name: analyst
    roles: [analyst]
    driver: shell-stub
    model: claude-opus-4-6
`, adminEmail, cu.Username, approverEmail, qaEmail)
	writeTestFile(t, projectRoot, "lifecycle/config.yaml", mainCfg)

	// Seed release KC-Release6 with end_date 10 days from today (UTC).
	nowUTC := time.Now().UTC()
	endDate := nowUTC.AddDate(0, 0, 10).Format("2006-01-02")
	startDate := nowUTC.AddDate(0, 0, -5).Format("2006-01-02")
	writeTestFile(t, projectRoot, "lifecycle/releases/kc-release6.md", fmt.Sprintf(`---
title: KC-Release6
type: release
status: active
goal: Ship first-class CLI tools
description: CLI commands for artifacts, questions, releases, defects, lint, and reports
start_date: "%s"
end_date: "%s"
updated_at: "%s"
---

# KC-Release6
`, startDate, endDate, nowUTC.Format(time.RFC3339)))

	// Seed alpha-feat full lineage (indices 0, 2, 3, 4, 5, 6, 7) with 4 items in KC-Release6:
	//   done (idea), in-development (backend plan), draft (test), blocked (questions doc)
	writeTestFile(t, projectRoot, "lifecycle/ideas/alpha-feat.md", `---
title: Alpha Feature Idea
type: idea
status: done
lineage: alpha-feat
priority: high
release: KC-Release6
created: "2026-12-01T10:00:00Z"
labels:
  - cli
---

# Alpha Feature Idea
`)
	writeTestFile(t, projectRoot, "lifecycle/requirements/alpha-feat-2.md", `---
title: Alpha Feature Requirements
type: requirement
status: planning
lineage: alpha-feat
parent: lifecycle/ideas/alpha-feat.md
priority: high
release: KC-Release5
created: "2026-12-02T10:00:00Z"
labels:
  - cli
  - backend
assignees:
  - role: analyst
    who: agent
---

# Alpha Feature Requirements

Detailed requirements for Alpha Feature.
`)
	writeTestFile(t, projectRoot, "lifecycle/backend-plans/alpha-feat-3-be.md", `---
title: Alpha Feature Backend Plan
type: plan-backend
status: approved
lineage: alpha-feat
parent: lifecycle/requirements/alpha-feat-2.md
priority: normal
release: KC-Release5
created: "2026-12-03T10:00:00Z"
---

# Alpha Backend Plan
`)
	writeTestFile(t, projectRoot, "lifecycle/frontend-plans/alpha-feat-4-fe.md", `---
title: Alpha Feature Frontend Plan
type: plan-frontend
status: draft
lineage: alpha-feat
parent: lifecycle/requirements/alpha-feat-2.md
priority: normal
release: KC-Release5
created: "2026-12-04T10:00:00Z"
---

# Alpha Frontend Plan
`)
	writeTestFile(t, projectRoot, "lifecycle/test-plans/alpha-feat-5-test.md", `---
title: Alpha Feature Test Plan
type: plan-test
status: draft
lineage: alpha-feat
parent: lifecycle/requirements/alpha-feat-2.md
priority: normal
release: KC-Release5
created: "2026-12-05T10:00:00Z"
---

# Alpha Test Plan
`)
	writeTestFile(t, projectRoot, "lifecycle/tests/alpha-feat-6-test.md", `---
title: Alpha Feature Integration Tests
type: test
status: draft
lineage: alpha-feat
parent: lifecycle/test-plans/alpha-feat-5-test.md
priority: normal
release: KC-Release6
created: "2026-12-06T10:00:00Z"
---

# Alpha Tests
`)
	writeTestFile(t, projectRoot, "lifecycle/defects/alpha-feat-7-defect.md", `---
title: Alpha Null Pointer Defect
type: defect
status: in-development
lineage: alpha-feat
parent: lifecycle/backend-plans/alpha-feat-3-be.md
priority: critical
release: KC-Release6
created: "2026-12-07T10:00:00Z"
assignees:
  - role: backend-developer
    who: agent
---

# Alpha Null Pointer Defect
`)

	// Seed a second defect with different status and severity for defects list filtering.
	writeTestFile(t, projectRoot, "lifecycle/defects/beta-minor-defect.md", `---
title: Beta Styling Glitch
type: defect
status: draft
lineage: beta-minor-defect
priority: low
created: "2026-12-08T10:00:00Z"
assignees:
  - role: frontend-developer
    who: agent
---

# Beta Styling Glitch
`)

	// Seed a draft idea specifically for status transition testing.
	writeTestFile(t, projectRoot, "lifecycle/ideas/transition-target.md", `---
title: Transition Target Idea
type: idea
status: draft
lineage: transition-target
priority: normal
created: "2026-12-09T10:00:00Z"
---

# Transition Target Idea
`)

	// Seed a blocked artifact with 2 open questions (also tagged KC-Release6 so
	// KC-Release6 has 4 artifacts: done, in-development, draft, blocked → 25%).
	writeTestFile(t, projectRoot, "lifecycle/ideas/blocked-questions.md", `---
title: Blocked Questions Artifact
type: idea
status: blocked
lineage: blocked-questions
priority: high
release: KC-Release6
created: "2026-12-10T10:00:00Z"
assignees:
  - role: product-owner
    who: human
---

# Blocked Questions Artifact

Waiting for product decisions before proceeding.

## Open Questions

1. Should the CLI default to UTC or local timezone?
2. Should warnings cause a non-zero exit code?
`)

	initGitRepoWithCommit(t, projectRoot, "seed cli-tools-main fixtures")

	// Pre-seed SQLite index.db with agent_runs rows (agent_runs survives index.Open).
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

	recentStart1 := nowUTC.Add(-2 * time.Hour).Unix()
	recentFin1 := nowUTC.Add(-2*time.Hour + 45*time.Second).Unix()
	recentStart2 := nowUTC.Add(-1 * time.Hour).Unix()
	recentFin2 := nowUTC.Add(-1*time.Hour + 30*time.Second).Unix()
	recentStart3 := nowUTC.Add(-30 * time.Minute).Unix()
	recentFin3 := nowUTC.Add(-30*time.Minute + 20*time.Second).Unix()
	oldStart := nowUTC.AddDate(0, 0, -30).Unix()
	oldFin := oldStart + 15

	seedRuns := []struct {
		runID, agentName, role, targetPath, status, model, stderrTail string
		startedAt, finishedAt                                         int64
		exitCode                                                      int
		costUSD                                                       float64
		inputTok, outputTok                                           int64
	}{
		{
			// Run targeting alpha-feat-2.md (for artifacts show + reports usage).
			runID:      "1111222233334444",
			agentName:  "analyst",
			role:       "analyst",
			targetPath: "lifecycle/requirements/alpha-feat-2.md",
			status:     "done",
			model:      "claude-opus-4-6",
			startedAt:  recentStart1,
			finishedAt: recentFin1,
			exitCode:   0,
			costUSD:    0.500,
			inputTok:   100000,
			outputTok:  4500,
		},
		{
			// Succeeded backend run (contributes to $1.234 total and 123,456 input tokens).
			runID:      "5555666677778888",
			agentName:  "backend-developer",
			role:       "backend-developer",
			targetPath: "lifecycle/backend-plans/alpha-feat-3-be.md",
			status:     "done",
			model:      "claude-sonnet-4-6",
			startedAt:  recentStart2,
			finishedAt: recentFin2,
			exitCode:   0,
			costUSD:    0.500,
			inputTok:   20000,
			outputTok:  2100,
		},
		{
			// Failed backend run (used by defects raise --from-run + reports usage).
			runID:      failedRunID,
			agentName:  "backend-developer",
			role:       "backend-developer",
			targetPath: "lifecycle/backend-plans/alpha-feat-3-be.md",
			status:     "failed",
			model:      "claude-sonnet-4-6",
			stderrTail: "panic: nil pointer dereference in handler",
			startedAt:  recentStart3,
			finishedAt: recentFin3,
			exitCode:   1,
			costUSD:    0.234,
			inputTok:   3456,
			outputTok:  400,
		},
		{
			// Old run (30 days ago) — must be excluded by --since 7d.
			runID:      "9999aaaabbbbcccc",
			agentName:  "analyst",
			role:       "analyst",
			targetPath: "lifecycle/ideas/alpha-feat.md",
			status:     "done",
			model:      "claude-opus-4-6",
			startedAt:  oldStart,
			finishedAt: oldFin,
			exitCode:   0,
			costUSD:    9.99,
			inputTok:   500000,
			outputTok:  10000,
		},
	}
	for _, r := range seedRuns {
		_, err := idx.DB().Exec(`
			INSERT INTO agent_runs (
				run_id, agent_name, role, target_path, started_at, finished_at,
				status, exit_code, stderr_tail, artifacts_produced_json,
				denied_tool_calls_json, model, total_cost_usd, duration_api_ms,
				num_turns, input_tokens, cache_creation_tokens, cache_read_tokens,
				output_tokens, ttft_ms, metrics_available, driver, provider
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '[]', '[]', ?, ?, 1500, 3, ?, 0, 0, ?, 200, 1, 'shell-stub', 'anthropic')`,
			r.runID, r.agentName, r.role, r.targetPath, r.startedAt, r.finishedAt,
			r.status, r.exitCode, r.stderrTail, r.model, r.costUSD, r.inputTok, r.outputTok,
		)
		if err != nil {
			t.Fatalf("insert agent_run %s: %v", r.runID, err)
		}
	}
	_ = idx.Close()

	// Write NDJSON run log for failedRunID at <dataDir>/<projectName>/runs/<runID>.log.
	runsLogDir := filepath.Join(mainDBDir, "runs")
	if err := os.MkdirAll(runsLogDir, 0o755); err != nil {
		t.Fatalf("MkdirAll runsLogDir: %v", err)
	}
	runLogContent := strings.Join([]string{
		`{"type":"assistant","message":"Running verification suite..."}`,
		`{"type":"tool_result","content":"FAIL TestHandler (0.04s): expected 200 got 500"}`,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"integration assertion failed: expected 200 got 500","total_cost_usd":0.234,"duration_ms":20000,"num_turns":3}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(runsLogDir, failedRunID+".log"), []byte(runLogContent), 0o644); err != nil {
		t.Fatalf("WriteFile run log: %v", err)
	}

	// Register main project.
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
`, adminEmail))
	writeTestFile(t, unmappedRoot, "lifecycle/ideas/unmapped-idea.md", `---
title: Unmapped Project Idea
type: idea
status: draft
lineage: unmapped-idea
created: "2026-12-01T00:00:00Z"
---

# Unmapped Project Idea
`)
	writeTestFile(t, projectsDir, unmappedName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", unmappedName, unmappedRoot))

	// ── 3. Lint diagnostics project (scaffolded with promoted go-vue stack) ──
	lintProjRoot := evalSymlinksOrClean(t.TempDir())
	if _, err := initcmd.ScaffoldProject(initcmd.ScaffoldOptions{
		ProjectRoot: lintProjRoot,
		ProjectName: lintProjName,
		OwnerEmail:  adminEmail,
	}); err != nil {
		t.Fatalf("ScaffoldProject lintProj: %v", err)
	}
	// Promote go-vue.md from catalog to architecture root so directive drift rule activates.
	catalogStack := filepath.Join(lintProjRoot, "lifecycle", "architecture", "tech-stacks", "go-vue.md")
	stackBytes, err := os.ReadFile(catalogStack)
	if err != nil {
		t.Fatalf("reading catalog go-vue.md: %v", err)
	}
	promotedBytes, _ := artifact.RemoveFrontmatterListItem(stackBytes, "labels", "catalog")
	if err := os.WriteFile(filepath.Join(lintProjRoot, "lifecycle", "architecture", "go-vue.md"), promotedBytes, 0o644); err != nil {
		t.Fatalf("writing promoted go-vue.md: %v", err)
	}

	// Patch lint project's lifecycle/config.yaml to:
	//  - include qa user (for non-PO --fix 403 check) and linux_user for admin
	//  - introduce allowed_write_paths drift on backend-developer
	lintCfgPath := filepath.Join(lintProjRoot, "lifecycle", "config.yaml")
	lintCfgRaw, err := os.ReadFile(lintCfgPath)
	if err != nil {
		t.Fatalf("reading lint config.yaml: %v", err)
	}
	lintCfgStr := string(lintCfgRaw)
	// Add qa user right under users:
	lintCfgStr = strings.Replace(lintCfgStr,
		fmt.Sprintf("  - email: %s", adminEmail),
		fmt.Sprintf("  - email: %s\n    linux_user: %s", adminEmail, cu.Username),
		1)
	if !strings.Contains(lintCfgStr, qaEmail) {
		lintCfgStr = strings.Replace(lintCfgStr,
			"users:\n",
			fmt.Sprintf("users:\n  - email: %s\n    roles: [qa]\n", qaEmail),
			1)
	}
	// Introduce directive write-path drift.
	driftedCfg := strings.Replace(lintCfgStr, "allowed_write_paths:\n      - internal/", "allowed_write_paths:\n      - custom-drift-dir/\n      - internal/", 1)
	if driftedCfg == lintCfgStr {
		driftedCfg = strings.Replace(lintCfgStr, "allowed_write_paths:", "allowed_write_paths:\n      - custom-drift-dir/", 1)
	}
	if err := os.WriteFile(lintCfgPath, []byte(driftedCfg), 0o644); err != nil {
		t.Fatalf("writing drifted lint config.yaml: %v", err)
	}

	// Seed all 6 artifact lint fixtures into lintProjRoot:
	// (a) missing title & lineage (ERROR: missing-frontmatter)
	writeTestFile(t, lintProjRoot, "lifecycle/ideas/missing-fields.md", `---
type: idea
status: draft
created: "2026-12-01T00:00:00Z"
---

# Missing title and lineage
`)
	// (b) broken parent (ERROR: broken-parent)
	writeTestFile(t, lintProjRoot, "lifecycle/requirements/broken-par-2.md", `---
title: Broken Parent Req
type: requirement
status: draft
lineage: broken-par
parent: lifecycle/ideas/does-not-exist.md
created: "2026-12-01T00:00:00Z"
---

# Broken Parent
`)
	// (c) invalid lineage index (-1 is forbidden by §3.3; ERROR: invalid-lineage-index)
	writeTestFile(t, lintProjRoot, "lifecycle/ideas/bad-idx-1.md", `---
title: Bad Index Idea
type: idea
status: draft
lineage: bad-idx
created: "2026-12-01T00:00:00Z"
---

# Bad Index -1
`)
	// (d) misplaced type: requirement under lifecycle/ideas/ (WARNING: misplaced-artifact, fixable)
	// plus a valid parent idea and a child plan referencing the misplaced path so we verify inbound link rewriting.
	writeTestFile(t, lintProjRoot, "lifecycle/ideas/misplaced-lin.md", `---
title: Misplaced Lineage Idea
type: idea
status: draft
lineage: misplaced-lin
created: "2026-12-01T00:00:00Z"
---

# Misplaced Lineage Idea
`)
	writeTestFile(t, lintProjRoot, "lifecycle/ideas/misplaced-lin-2.md", `---
title: Misplaced Requirement
type: requirement
status: draft
lineage: misplaced-lin
parent: lifecycle/ideas/misplaced-lin.md
created: "2026-12-02T00:00:00Z"
---

# Misplaced Requirement
`)
	writeTestFile(t, lintProjRoot, "lifecycle/backend-plans/misplaced-lin-3-be.md", `---
title: Child Plan of Misplaced Req
type: plan-backend
status: draft
lineage: misplaced-lin
parent: lifecycle/ideas/misplaced-lin-2.md
created: "2026-12-03T00:00:00Z"
---

# Child Plan
`)
	// (e) type: doc with ## Open Questions (WARNING: unintended-open-questions)
	writeTestFile(t, lintProjRoot, "lifecycle/docs/guide.md", `---
title: Operator Guide
type: doc
status: approved
lineage: guide
created: "2026-12-01T00:00:00Z"
---

# Operator Guide

## Open Questions

This explanatory doc accidentally has an Open Questions heading.
`)
	// (f) unparseable plain-text lines under ## Open Questions (ERROR: unparseable-open-questions, fixable)
	// with exact intro & appendix sections that must stay byte-for-byte intact after --fix.
	writeTestFile(t, lintProjRoot, "lifecycle/ideas/unparseable-oq.md", `---
title: Unparseable Open Questions
type: idea
status: draft
lineage: unparseable-oq
created: "2026-12-01T00:00:00Z"
---

# Intro

Exact intro text   with preserved spacing.

## Open Questions

Plain paragraph question one?
Plain paragraph question two?

## Appendix

Exact appendix text untouched.
`)

	writeTestFile(t, projectsDir, lintProjName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", lintProjName, lintProjRoot))

	// ── 4. App config ────────────────────────────────────────────────────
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

	// ── 5. Seed auth store ───────────────────────────────────────────────
	store, err := auth.Open(filepath.Join(dataDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for _, u := range []struct{ email, name string }{
		{adminEmail, "Admin"},
		{approverEmail, "Approver"},
		{qaEmail, "QA"},
	} {
		if err := store.CreateUser(u.email, u.name, "test-pass-123", false); err != nil {
			t.Fatalf("CreateUser %s: %v", u.email, err)
		}
	}

	// ── 6. Start daemon subprocess ───────────────────────────────────────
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

	return &cliToolsEnv{
		baseURL:       baseURL,
		authStore:     store,
		cfgHome:       cfgHome,
		projectsDir:   projectsDir,
		dataDir:       dataDir,
		projectName:   projectName,
		projectRoot:   projectRoot,
		unmappedName:  unmappedName,
		unmappedRoot:  unmappedRoot,
		lintProjName:  lintProjName,
		lintProjRoot:  lintProjRoot,
		currentUser:   cu.Username,
		adminEmail:    adminEmail,
		approverEmail: approverEmail,
		qaEmail:       qaEmail,
		failedRunID:   failedRunID,
	}
}

func waitForHealth(t *testing.T, baseURL string, srvStderr *bytes.Buffer) {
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

func (e *cliToolsEnv) tokenFor(t *testing.T, email string) string {
	t.Helper()
	tok, err := e.authStore.CreateToken(email, nil)
	if err != nil {
		t.Fatalf("CreateToken(%s): %v", email, err)
	}
	return tok
}

// runCLI runs binPath with isolated XDG_CONFIG_HOME (clearing any ambient
// KAOS_CONTROL_TOKEN / KAOS_CONTROL_SERVER from the parent environment).
func (e *cliToolsEnv) runCLI(t *testing.T, dir string, extraEnv []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	if dir != "" {
		cmd.Dir = dir
	}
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
	cmd.Env = baseEnv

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

// httpGetArtifact fetches an artifact directly from the daemon HTTP API so we
// can verify index-is-a-cache parity after every CLI mutation.
func (e *cliToolsEnv) httpGetArtifact(t *testing.T, token, projName, relPath string) (*index.ArtifactRow, int) {
	t.Helper()
	segs := strings.Split(filepath.ToSlash(relPath), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	endpoint := fmt.Sprintf("%s/api/p/%s/artifacts/%s", e.baseURL, url.PathEscape(projName), strings.Join(segs, "/"))
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP GET %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode
	}
	var payload struct {
		Artifact *index.ArtifactRow `json:"artifact"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode artifact %s: %v", relPath, err)
	}
	return payload.Artifact, resp.StatusCode
}

// ─── Milestone 2: Help, Project Inference, Auth Precedence, Exit Codes ───────

func TestCLI_HelpDiscovery(t *testing.T) {
	stdout, stderr, code := runBin(t, "--help")
	if code != 0 {
		t.Fatalf("--help exited %d; stderr: %s", code, stderr)
	}
	for _, cmdName := range []string{
		"artifacts", "questions", "doctor", "lint",
		"project", "releases", "defects", "reports",
	} {
		if !strings.Contains(stdout, cmdName) {
			t.Errorf("top-level --help missing %q\nstdout:\n%s", cmdName, stdout)
		}
	}

	subHelpCases := [][]string{
		{"artifacts", "--help"},
		{"artifacts", "list", "--help"},
		{"artifacts", "show", "--help"},
		{"artifacts", "lineage", "--help"},
		{"artifacts", "status", "--help"},
		{"questions", "--help"},
		{"questions", "list", "--help"},
		{"questions", "answer", "--help"},
		{"doctor", "--help"},
		{"lint", "--help"},
		{"project", "--help"},
		{"project", "list", "--help"},
		{"project", "register", "--help"},
		{"project", "reload", "--help"},
		{"releases", "--help"},
		{"releases", "show", "--help"},
		{"defects", "--help"},
		{"defects", "list", "--help"},
		{"defects", "raise", "--help"},
		{"reports", "--help"},
		{"reports", "usage", "--help"},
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

func TestCLI_ProjectInference(t *testing.T) {
	env := startCLIToolsEnv(t)
	tok := env.tokenFor(t, env.adminEmail)

	t.Run("NestedSubdirectoryAutoDetects", func(t *testing.T) {
		nestedDir := filepath.Join(env.projectRoot, "nested", "deep", "pkg")
		stdout, stderr, code := env.runCLI(t, nestedDir, nil, "artifacts", "list", "--token", tok, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 from nested subdir, got %d; stderr: %s", code, stderr)
		}
		var items []*index.ArtifactRow
		if err := json.Unmarshal([]byte(stdout), &items); err != nil {
			t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
		}
		if len(items) == 0 {
			t.Fatal("expected seeded artifacts from inferred main project, got 0")
		}
	})

	t.Run("DotKaosControlYAMLResolvesProject", func(t *testing.T) {
		markerDir := evalSymlinksOrClean(t.TempDir())
		subDir := filepath.Join(markerDir, "sub", "dir")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, markerDir, ".kaos-control.yaml", fmt.Sprintf("project: %s\n", env.projectName))

		stdout, stderr, code := env.runCLI(t, subDir, nil, "artifacts", "list", "--token", tok, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 via .kaos-control.yaml, got %d; stderr: %s", code, stderr)
		}
		var items []*index.ArtifactRow
		if err := json.Unmarshal([]byte(stdout), &items); err != nil {
			t.Fatalf("invalid JSON: %v\nstdout: %s", err, stdout)
		}
		if len(items) == 0 {
			t.Fatal("expected artifacts from project named in .kaos-control.yaml")
		}
	})

	t.Run("OutsideRegisteredProjectExitsOne", func(t *testing.T) {
		outsideDir := evalSymlinksOrClean(t.TempDir())
		stdout, stderr, code := env.runCLI(t, outsideDir, nil, "artifacts", "list", "--token", tok)
		if code != 1 {
			t.Fatalf("expected exit 1 outside registered project, got %d; stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "--project") {
			t.Errorf("expected stderr to guide user to --project, got: %q", stderr)
		}
		if strings.TrimSpace(stdout) != "" {
			t.Errorf("expected empty stdout on error, got: %q", stdout)
		}
	})

	t.Run("AmbiguousCwdMatchingMultipleProjectsExitsOne", func(t *testing.T) {
		// Temporarily write a second registry entry pointing at the exact same root
		// so cwd matches two registered projects.
		dupPath := filepath.Join(env.projectsDir, "cli-tools-duplicate.yaml")
		if err := os.WriteFile(dupPath, []byte(fmt.Sprintf("name: cli-tools-duplicate\npath: %q\n", env.projectRoot)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(dupPath) })

		stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, "artifacts", "list", "--token", tok)
		if code != 1 {
			t.Fatalf("expected exit 1 on ambiguous cwd, got %d; stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "ambiguous") {
			t.Errorf("expected stderr to mention ambiguity, got: %q", stderr)
		}
	})
}

func TestCLI_IdentityAndAuthPrecedence(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	t.Run("BearerTokenFlagAndRedaction", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "list", "--project", env.projectName, "--token", adminTok, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 with --token, got %d; stderr: %s", code, stderr)
		}
		if strings.Contains(stdout, adminTok) || strings.Contains(stderr, adminTok) {
			t.Fatal("bearer token leaked in stdout or stderr on success")
		}

		// Also verify token never leaks on an authorization failure (403 → exit 4).
		stdout, stderr, code = env.runCLI(t, "", nil,
			"lint", "--fix", "--project", env.lintProjName, "--token", qaTok)
		if code != 4 {
			t.Fatalf("expected exit 4 for qa lint --fix, got %d; stderr: %s", code, stderr)
		}
		if strings.Contains(stdout, qaTok) || strings.Contains(stderr, qaTok) {
			t.Fatal("bearer token leaked in stdout or stderr on 403 error")
		}
	})

	t.Run("BearerTokenEnvVarAndRedaction", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, "", []string{"KAOS_CONTROL_TOKEN=" + adminTok},
			"artifacts", "list", "--project", env.projectName, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 with KAOS_CONTROL_TOKEN, got %d; stderr: %s", code, stderr)
		}
		if strings.Contains(stdout, adminTok) || strings.Contains(stderr, adminTok) {
			t.Fatal("KAOS_CONTROL_TOKEN leaked in stdout or stderr")
		}
	})

	t.Run("MappedLinuxUserAuthenticatesOverLoopback", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, env.projectRoot, nil, "artifacts", "list", "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 via mapped linux_user (%s), got %d; stderr: %s", env.currentUser, code, stderr)
		}
		var items []*index.ArtifactRow
		if err := json.Unmarshal([]byte(stdout), &items); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if len(items) == 0 {
			t.Fatal("expected artifacts via linux_user auth")
		}
	})

	t.Run("UnmappedLinuxUserExitsThreeWithoutMutation", func(t *testing.T) {
		targetRel := "lifecycle/ideas/unmapped-idea.md"
		targetAbs := filepath.Join(env.unmappedRoot, filepath.FromSlash(targetRel))
		beforeDisk, err := os.ReadFile(targetAbs)
		if err != nil {
			t.Fatalf("reading unmapped artifact: %v", err)
		}

		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "status", "--project", env.unmappedName, targetRel, "clarifying")
		if code != 3 {
			t.Fatalf("expected exit 3 for unmapped linux_user, got %d; stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "identity") {
			t.Errorf("expected identity error on stderr, got: %q", stderr)
		}
		afterDisk, err := os.ReadFile(targetAbs)
		if err != nil {
			t.Fatalf("re-reading unmapped artifact: %v", err)
		}
		if string(beforeDisk) != string(afterDisk) {
			t.Fatal("unmapped user caused disk mutation despite exit 3")
		}
	})

	t.Run("AsEmailLoopbackEnforcesServerRoleChecks", func(t *testing.T) {
		// Read succeeds as qa via --as.
		_, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "list", "--project", env.projectName, "--as", env.qaEmail, "--json")
		if code != 0 {
			t.Fatalf("expected exit 0 for --as qa read, got %d; stderr: %s", code, stderr)
		}
		// Admin-only mutation fails with exit 4 as qa via --as.
		_, stderr, code = env.runCLI(t, "", nil,
			"lint", "--fix", "--project", env.lintProjName, "--as", env.qaEmail)
		if code != 4 {
			t.Fatalf("expected exit 4 for --as qa lint --fix, got %d; stderr: %s", code, stderr)
		}
	})
}

func TestCLI_ExitCodesAndOutputSeparation(t *testing.T) {
	env := startCLIToolsEnv(t)
	tok := env.tokenFor(t, env.adminEmail)

	usageErrorCases := [][]string{
		{"artifacts", "list", "--no-such-flag"},
		{"artifacts", "show"},
		{"artifacts", "lineage"},
		{"artifacts", "status", "lifecycle/ideas/alpha-feat.md"},
		{"questions", "answer", "lifecycle/ideas/blocked-questions.md", "1"},
		{"releases", "show"},
		{"project", "register"},
		{"project", "reload"},
		{"defects", "raise", "--project", env.projectName},
	}
	for _, args := range usageErrorCases {
		t.Run("UsageExit2_"+strings.Join(args[:2], "_"), func(t *testing.T) {
			stdout, stderr, code := env.runCLI(t, "", nil, args...)
			if code != 2 {
				t.Errorf("%v: expected exit 2, got %d; stdout=%q stderr=%q", args, code, stdout, stderr)
			}
			if strings.TrimSpace(stdout) != "" {
				t.Errorf("%v: expected empty stdout on usage error, got: %q", args, stdout)
			}
			if strings.TrimSpace(stderr) == "" {
				t.Errorf("%v: expected diagnostic message on stderr", args)
			}
		})
	}

	// Verify --json stdout is strictly valid JSON with no ANSI escape codes or log lines.
	stdout, stderr, code := env.runCLI(t, "", nil,
		"artifacts", "list", "--project", env.projectName, "--token", tok, "--json")
	if code != 0 {
		t.Fatalf("artifacts list --json failed (%d): %s", code, stderr)
	}
	if strings.Contains(stdout, "\x1b[") {
		t.Errorf("stdout contains ANSI escape codes: %q", stdout)
	}
	var parsed any
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("--json stdout is not strict JSON: %v\nstdout: %s", err, stdout)
	}
}

// ─── Milestone 3: artifacts & questions ───────────────────────────────────────

func TestCLI_Artifacts_ListShowLineageStatus(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	approverTok := env.tokenFor(t, env.approverEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	t.Run("List_FiltersTableAndJSON", func(t *testing.T) {
		// Table output contains all 7 columns.
		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "list", "--project", env.projectName, "--token", adminTok)
		if code != 0 {
			t.Fatalf("artifacts list failed (%d): %s", code, stderr)
		}
		headerLine := strings.Split(stdout, "\n")[0]
		for _, col := range []string{"PATH", "TYPE", "STATUS", "LINEAGE", "PRIORITY", "RELEASE", "TITLE"} {
			if !strings.Contains(headerLine, col) {
				t.Errorf("table header missing column %q; header: %q", col, headerLine)
			}
		}

		// Filter by --type requirement --status planning --lineage alpha-feat --release KC-Release5.
		stdout, stderr, code = env.runCLI(t, "", nil,
			"artifacts", "list", "--project", env.projectName, "--token", adminTok,
			"--type", "requirement", "--status", "planning",
			"--lineage", "alpha-feat", "--release", "KC-Release5", "--json")
		if code != 0 {
			t.Fatalf("filtered artifacts list failed (%d): %s", code, stderr)
		}
		var items []*index.ArtifactRow
		if err := json.Unmarshal([]byte(stdout), &items); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, stdout)
		}
		if len(items) != 1 || items[0].Path != "lifecycle/requirements/alpha-feat-2.md" {
			t.Fatalf("expected exactly [alpha-feat-2.md], got %d items: %+v", len(items), items)
		}

		// Filter by --release KC-Release6 returns all 4 seeded KC-Release6 items.
		stdout, stderr, code = env.runCLI(t, "", nil,
			"artifacts", "list", "--project", env.projectName, "--token", adminTok,
			"--release", "KC-Release6", "--json")
		if code != 0 {
			t.Fatalf("release-filtered list failed (%d): %s", code, stderr)
		}
		var relItems []*index.ArtifactRow
		if err := json.Unmarshal([]byte(stdout), &relItems); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if len(relItems) != 4 {
			t.Fatalf("expected 4 KC-Release6 artifacts, got %d", len(relItems))
		}
	})

	t.Run("Show_FrontmatterParentChildrenRunsHistory", func(t *testing.T) {
		target := "lifecycle/requirements/alpha-feat-2.md"

		// Human text mode (also exercises trailing --token after positional arg).
		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "show", target, "--project", env.projectName, "--token", adminTok)
		if code != 0 {
			t.Fatalf("artifacts show failed (%d): %s", code, stderr)
		}
		for _, want := range []string{
			"Alpha Feature Requirements",
			"lifecycle/ideas/alpha-feat.md",
			"lifecycle/backend-plans/alpha-feat-3-be.md",
			"lifecycle/frontend-plans/alpha-feat-4-fe.md",
			"lifecycle/test-plans/alpha-feat-5-test.md",
			"1111222233334444",
			"seed cli-tools-main fixtures",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("artifacts show text missing %q\nstdout:\n%s", want, stdout)
			}
		}

		// JSON mode.
		stdout, stderr, code = env.runCLI(t, "", nil,
			"artifacts", "show", target, "--project", env.projectName, "--token", adminTok, "--json")
		if code != 0 {
			t.Fatalf("artifacts show --json failed (%d): %s", code, stderr)
		}
		var payload struct {
			Artifact *index.ArtifactRow   `json:"artifact"`
			Parent   string               `json:"parent"`
			Children []*index.ArtifactRow `json:"children"`
			Runs     []*index.AgentRunRow `json:"runs"`
			History  []map[string]any     `json:"history"`
		}
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("invalid show JSON: %v\n%s", err, stdout)
		}
		if payload.Artifact == nil || payload.Artifact.Path != target {
			t.Fatalf("unexpected artifact in show JSON: %+v", payload.Artifact)
		}
		if payload.Parent != "lifecycle/ideas/alpha-feat.md" {
			t.Errorf("parent = %q, want lifecycle/ideas/alpha-feat.md", payload.Parent)
		}
		if len(payload.Children) != 3 {
			t.Errorf("expected 3 immediate children (be/fe/test plans), got %d", len(payload.Children))
		}
		if len(payload.Runs) != 1 || payload.Runs[0].RunID != "1111222233334444" {
			t.Errorf("expected seeded run 1111222233334444, got %+v", payload.Runs)
		}
		if len(payload.History) == 0 {
			t.Error("expected non-empty git history in show JSON")
		}
	})

	t.Run("Lineage_ChronologicalOrderAndUnknownSlug", func(t *testing.T) {
		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "lineage", "alpha-feat", "--project", env.projectName, "--token", adminTok, "--json")
		if code != 0 {
			t.Fatalf("artifacts lineage --json failed (%d): %s", code, stderr)
		}
		var chain []*index.ArtifactRow
		if err := json.Unmarshal([]byte(stdout), &chain); err != nil {
			t.Fatalf("invalid lineage JSON: %v\n%s", err, stdout)
		}
		wantOrder := []struct {
			idx  int
			path string
			typ  string
		}{
			{0, "lifecycle/ideas/alpha-feat.md", "idea"},
			{2, "lifecycle/requirements/alpha-feat-2.md", "requirement"},
			{3, "lifecycle/backend-plans/alpha-feat-3-be.md", "plan-backend"},
			{4, "lifecycle/frontend-plans/alpha-feat-4-fe.md", "plan-frontend"},
			{5, "lifecycle/test-plans/alpha-feat-5-test.md", "plan-test"},
			{6, "lifecycle/tests/alpha-feat-6-test.md", "test"},
			{7, "lifecycle/defects/alpha-feat-7-defect.md", "defect"},
		}
		if len(chain) != len(wantOrder) {
			t.Fatalf("lineage length = %d, want %d", len(chain), len(wantOrder))
		}
		for i, w := range wantOrder {
			if chain[i].Index != w.idx || chain[i].Path != w.path || chain[i].Type != w.typ {
				t.Errorf("chain[%d] = (idx=%d, path=%s, type=%s), want (%d, %s, %s)",
					i, chain[i].Index, chain[i].Path, chain[i].Type, w.idx, w.path, w.typ)
			}
		}

		// Human text mode.
		stdout, stderr, code = env.runCLI(t, "", nil,
			"artifacts", "lineage", "alpha-feat", "--project", env.projectName, "--token", adminTok)
		if code != 0 {
			t.Fatalf("artifacts lineage text failed (%d): %s", code, stderr)
		}
		for _, w := range wantOrder {
			if !strings.Contains(stdout, w.path) {
				t.Errorf("lineage text output missing %s", w.path)
			}
		}

		// Unknown slug exits 1.
		_, _, code = env.runCLI(t, "", nil,
			"artifacts", "lineage", "no-such-lineage", "--project", env.projectName, "--token", adminTok)
		if code != 1 {
			t.Errorf("unknown lineage slug: expected exit 1, got %d", code)
		}
	})

	t.Run("Status_ValidTransitionRoleDenialAndRequiredPlanGateParity", func(t *testing.T) {
		target := "lifecycle/ideas/transition-target.md"
		targetAbs := filepath.Join(env.projectRoot, filepath.FromSlash(target))

		// 1. Disallowed role (qa) gets exit 4 and leaves disk untouched.
		beforeDisk, err := os.ReadFile(targetAbs)
		if err != nil {
			t.Fatal(err)
		}
		_, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "status", target, "clarifying", "--project", env.projectName, "--token", qaTok)
		if code != 4 {
			t.Fatalf("qa status transition: expected exit 4, got %d; stderr: %s", code, stderr)
		}
		afterDeniedDisk, err := os.ReadFile(targetAbs)
		if err != nil {
			t.Fatal(err)
		}
		if string(beforeDisk) != string(afterDeniedDisk) {
			t.Fatal("denied status transition mutated file on disk")
		}

		// 2. Valid transition by authorised role (approver has analyst role → draft → clarifying) with --note.
		const noteText = "cli-integration-transition-note"
		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "status", target, "clarifying",
			"--note", noteText, "--project", env.projectName, "--token", approverTok, "--json")
		if code != 0 {
			t.Fatalf("valid status transition failed (%d): %s", code, stderr)
		}
		var transResp struct {
			Artifact *index.ArtifactRow `json:"artifact"`
		}
		if err := json.Unmarshal([]byte(stdout), &transResp); err != nil || transResp.Artifact == nil {
			t.Fatalf("invalid transition JSON: %v\n%s", err, stdout)
		}
		if transResp.Artifact.Status != "clarifying" {
			t.Errorf("transition response status = %q, want clarifying", transResp.Artifact.Status)
		}

		// Verify on disk AND via follow-up HTTP API read (index-is-a-cache).
		diskRaw, err := os.ReadFile(targetAbs)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(diskRaw), "status: clarifying") {
			t.Errorf("on-disk file not updated to clarifying:\n%s", string(diskRaw))
		}
		row, httpCode := env.httpGetArtifact(t, adminTok, env.projectName, target)
		if httpCode != http.StatusOK || row.Status != "clarifying" {
			t.Errorf("HTTP API read after transition: code=%d status=%q, want 200/clarifying", httpCode, row.Status)
		}

		// Verify --note was recorded in the git commit message body for the transition.
		gitLogCmd := exec.Command("git", "log", "-1", "--pretty=%B", "--", target)
		gitLogCmd.Dir = env.projectRoot
		gitLogOut, err := gitLogCmd.CombinedOutput()
		if err != nil || !strings.Contains(string(gitLogOut), noteText) {
			t.Errorf("expected --note %q to be recorded in git commit message; err=%v out=%q", noteText, err, string(gitLogOut))
		}

		// 3. Required-plans gate: requirement planning → in-development by non-PO approver
		// while plan-frontend and plan-test are still draft → exit 4 naming missing plan types.
		reqPath := "lifecycle/requirements/alpha-feat-2.md"
		_, stderr, code = env.runCLI(t, "", nil,
			"artifacts", "status", reqPath, "in-development",
			"--project", env.projectName, "--token", approverTok)
		if code != 4 {
			t.Fatalf("gate_not_ready transition: expected exit 4, got %d; stderr: %s", code, stderr)
		}
		for _, missingType := range []string{"plan-frontend", "plan-test"} {
			if !strings.Contains(stderr, missingType) {
				t.Errorf("expected stderr to list missing plan %q, got: %q", missingType, stderr)
			}
		}

		// Verify HTTP/CLI parity: direct HTTP POST returns 409 gate_not_ready with same missing plans.
		httpReq, _ := http.NewRequest(http.MethodPost,
			fmt.Sprintf("%s/api/p/%s/artifacts/%s/transition", env.baseURL, env.projectName, reqPath),
			strings.NewReader(`{"target_status":"in-development"}`))
		httpReq.Header.Set("Authorization", "Bearer "+approverTok)
		httpReq.Header.Set("Content-Type", "application/json")
		httpResp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			t.Fatalf("direct HTTP transition: %v", err)
		}
		defer httpResp.Body.Close()
		if httpResp.StatusCode != http.StatusConflict {
			t.Errorf("HTTP parity: expected 409 Conflict for gate_not_ready, got %d", httpResp.StatusCode)
		}
	})
}

func TestCLI_Questions_ListAndAnswer(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	target := "lifecycle/ideas/blocked-questions.md"
	targetAbs := filepath.Join(env.projectRoot, filepath.FromSlash(target))

	// 1. questions list (text + JSON).
	stdout, stderr, code := env.runCLI(t, "", nil,
		"questions", "list", "--project", env.projectName, "--token", adminTok)
	if code != 0 {
		t.Fatalf("questions list failed (%d): %s", code, stderr)
	}
	for _, want := range []string{
		target,
		"product-owner:human",
		"2 total",
		"1.",
		"2.",
		"UTC or local timezone",
		"non-zero exit code",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("questions list text missing %q\nstdout:\n%s", want, stdout)
		}
	}

	stdout, stderr, code = env.runCLI(t, "", nil,
		"questions", "list", "--project", env.projectName, "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("questions list --json failed (%d): %s", code, stderr)
	}
	var qList []struct {
		Path      string `json:"path"`
		Questions []struct {
			Number int    `json:"number"`
			Index  int    `json:"index"`
			Text   string `json:"text"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(stdout), &qList); err != nil {
		t.Fatalf("invalid questions list JSON: %v\n%s", err, stdout)
	}
	if len(qList) != 1 || qList[0].Path != target || len(qList[0].Questions) != 2 {
		t.Fatalf("unexpected questions list JSON: %+v", qList)
	}
	if qList[0].Questions[0].Number != 1 || qList[0].Questions[1].Number != 2 {
		t.Errorf("expected 1-based numbering 1, 2; got %+v", qList[0].Questions)
	}

	// 2. Non-product-owner caller exits 4 with no file mutation.
	beforeDisk, err := os.ReadFile(targetAbs)
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, code = env.runCLI(t, "", nil,
		"questions", "answer", target, "1", "Unauthorized answer",
		"--project", env.projectName, "--token", qaTok)
	if code != 4 {
		t.Fatalf("qa questions answer: expected exit 4, got %d; stderr: %s", code, stderr)
	}
	afterDeniedDisk, err := os.ReadFile(targetAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeDisk) != string(afterDeniedDisk) {
		t.Fatal("denied questions answer mutated file on disk")
	}

	// 3. Invalid indices: non-numeric exits 2, out-of-range exits 1.
	_, _, code = env.runCLI(t, "", nil,
		"questions", "answer", target, "abc", "Some answer",
		"--project", env.projectName, "--token", adminTok)
	if code != 2 {
		t.Errorf("non-numeric question index: expected exit 2, got %d", code)
	}
	_, _, code = env.runCLI(t, "", nil,
		"questions", "answer", target, "9", "Some answer",
		"--project", env.projectName, "--token", adminTok)
	if code != 1 {
		t.Errorf("out-of-range question index: expected exit 1, got %d", code)
	}

	// 4. Answering question 1 keeps ## Open Questions and status: blocked.
	stdout, stderr, code = env.runCLI(t, "", nil,
		"questions", "answer", target, "1", "Default to UTC for determinism.",
		"--project", env.projectName, "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("answering Q1 failed (%d): %s", code, stderr)
	}
	var ans1 struct {
		Resolved bool   `json:"resolved"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal([]byte(stdout), &ans1); err != nil {
		t.Fatalf("invalid Q1 JSON: %v\n%s", err, stdout)
	}
	if ans1.Resolved || ans1.Status != "blocked" {
		t.Errorf("after Q1: resolved=%v status=%q, want false/blocked", ans1.Resolved, ans1.Status)
	}
	disk1, _ := os.ReadFile(targetAbs)
	if !strings.Contains(string(disk1), "> Default to UTC for determinism.") ||
		!strings.Contains(string(disk1), "## Open Questions") ||
		!strings.Contains(string(disk1), "status: blocked") {
		t.Errorf("after Q1 disk state unexpected:\n%s", string(disk1))
	}
	row1, _ := env.httpGetArtifact(t, adminTok, env.projectName, target)
	if row1 == nil || row1.Status != "blocked" {
		t.Errorf("HTTP API after Q1: expected blocked, got %+v", row1)
	}

	// 5. Answering question 2 (final) renames heading to ## Resolved Questions
	// and auto-unblocks to status: draft on disk and in index.
	stdout, stderr, code = env.runCLI(t, "", nil,
		"questions", "answer", target, "2", "Warnings alone exit 0.",
		"--project", env.projectName, "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("answering Q2 failed (%d): %s", code, stderr)
	}
	var ans2 struct {
		Resolved bool   `json:"resolved"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal([]byte(stdout), &ans2); err != nil {
		t.Fatalf("invalid Q2 JSON: %v\n%s", err, stdout)
	}
	if !ans2.Resolved || ans2.Status != "draft" {
		t.Errorf("after Q2: resolved=%v status=%q, want true/draft", ans2.Resolved, ans2.Status)
	}
	disk2, _ := os.ReadFile(targetAbs)
	disk2Str := string(disk2)
	if !strings.Contains(disk2Str, "> Warnings alone exit 0.") {
		t.Errorf("Q2 blockquote answer missing on disk:\n%s", disk2Str)
	}
	if !strings.Contains(disk2Str, "## Resolved Questions") || strings.Contains(disk2Str, "## Open Questions") {
		t.Errorf("heading not renamed to ## Resolved Questions on disk:\n%s", disk2Str)
	}
	if !strings.Contains(disk2Str, "status: draft") {
		t.Errorf("artifact not auto-unblocked to status: draft on disk:\n%s", disk2Str)
	}
	row2, httpCode := env.httpGetArtifact(t, adminTok, env.projectName, target)
	if httpCode != http.StatusOK || row2.Status != "draft" {
		t.Errorf("HTTP API after Q2: code=%d status=%q, want 200/draft", httpCode, row2.Status)
	}
}

// ─── Milestone 4: doctor/lint, project, releases show, defects, reports ──────

func TestCLI_DoctorAndLint(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	// 1. Both `doctor` (text) and `lint --json` report all 7 rules and exit 1 while errors remain.
	docOut, docErr, docCode := env.runCLI(t, "", nil,
		"doctor", "--project", env.lintProjName, "--token", adminTok)
	if docCode != 1 {
		t.Fatalf("doctor: expected exit 1 while errors remain, got %d; stderr: %s", docCode, docErr)
	}
	for _, want := range []string{
		lint.RuleMissingFrontmatter,
		lint.RuleBrokenParent,
		lint.RuleInvalidLineageIndex,
		lint.RuleMisplacedArtifact,
		lint.RuleUnintendedOpenQuestions,
		lint.RuleUnparseableOpenQuestions,
		lint.RuleDirectiveWritePathsDrift,
		"ERROR",
		"WARNING",
	} {
		if !strings.Contains(docOut, want) {
			t.Errorf("doctor output missing %q\nstdout:\n%s", want, docOut)
		}
	}

	lintOut, lintErr, lintCode := env.runCLI(t, "", nil,
		"lint", "--project", env.lintProjName, "--token", adminTok, "--json")
	if lintCode != 1 {
		t.Fatalf("lint --json: expected exit 1 while errors remain, got %d; stderr: %s", lintCode, lintErr)
	}
	var rep lint.Report
	if err := json.Unmarshal([]byte(lintOut), &rep); err != nil {
		t.Fatalf("invalid lint JSON: %v\n%s", err, lintOut)
	}
	assertHasRule := func(r lint.Report, rule string, sev lint.Severity) {
		t.Helper()
		for _, f := range r.Findings {
			if f.Rule == rule && f.Severity == sev {
				return
			}
		}
		t.Errorf("expected finding (%s, %s); got findings: %+v", rule, sev, r.Findings)
	}
	assertHasRule(rep, lint.RuleMissingFrontmatter, lint.SeverityError)
	assertHasRule(rep, lint.RuleBrokenParent, lint.SeverityError)
	assertHasRule(rep, lint.RuleInvalidLineageIndex, lint.SeverityError)
	assertHasRule(rep, lint.RuleMisplacedArtifact, lint.SeverityWarning)
	assertHasRule(rep, lint.RuleUnintendedOpenQuestions, lint.SeverityWarning)
	assertHasRule(rep, lint.RuleUnparseableOpenQuestions, lint.SeverityError)
	assertHasRule(rep, lint.RuleDirectiveWritePathsDrift, lint.SeverityWarning)

	// 2. Non-product-owner attempting `lint --fix` exits 4 without mutating disk.
	_, stderr, code := env.runCLI(t, "", nil,
		"lint", "--fix", "--project", env.lintProjName, "--token", qaTok)
	if code != 4 {
		t.Fatalf("qa lint --fix: expected exit 4, got %d; stderr: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(env.lintProjRoot, "lifecycle/ideas/misplaced-lin-2.md")); err != nil {
		t.Errorf("denied lint --fix unexpectedly moved misplaced file: %v", err)
	}

	// 3. product-owner running `lint --fix --json` applies safe fixes and leaves unsafe errors untouched.
	fixOut, fixErr, fixCode := env.runCLI(t, "", nil,
		"lint", "--fix", "--project", env.lintProjName, "--token", adminTok, "--json")
	// Unsafe ERROR findings (missing-frontmatter, broken-parent, invalid-lineage-index) remain → exit 1.
	if fixCode != 1 {
		t.Fatalf("lint --fix with remaining unsafe errors: expected exit 1, got %d; stderr: %s", fixCode, fixErr)
	}
	var after lint.Report
	if err := json.Unmarshal([]byte(fixOut), &after); err != nil {
		t.Fatalf("invalid lint --fix JSON: %v\n%s", err, fixOut)
	}

	// (a) Misplaced file relocated, inbound parent link rewritten, index updated.
	if _, err := os.Stat(filepath.Join(env.lintProjRoot, "lifecycle/ideas/misplaced-lin-2.md")); !os.IsNotExist(err) {
		t.Error("expected old misplaced file lifecycle/ideas/misplaced-lin-2.md to be removed")
	}
	if _, err := os.Stat(filepath.Join(env.lintProjRoot, "lifecycle/requirements/misplaced-lin-2.md")); err != nil {
		t.Errorf("expected relocated file at lifecycle/requirements/misplaced-lin-2.md: %v", err)
	}
	childRaw, err := os.ReadFile(filepath.Join(env.lintProjRoot, "lifecycle/backend-plans/misplaced-lin-3-be.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(childRaw), "parent: lifecycle/requirements/misplaced-lin-2.md") {
		t.Errorf("expected child inbound parent link rewritten, got:\n%s", string(childRaw))
	}
	if row, httpCode := env.httpGetArtifact(t, adminTok, env.lintProjName, "lifecycle/requirements/misplaced-lin-2.md"); httpCode != http.StatusOK || row == nil {
		t.Errorf("HTTP API did not index relocated artifact: code=%d", httpCode)
	}
	if _, oldCode := env.httpGetArtifact(t, adminTok, env.lintProjName, "lifecycle/ideas/misplaced-lin-2.md"); oldCode != http.StatusNotFound {
		t.Errorf("HTTP API still serves old relocated path: code=%d", oldCode)
	}

	// (b) Unparseable open questions normalised; surrounding intro/appendix intact.
	oqRaw, err := os.ReadFile(filepath.Join(env.lintProjRoot, "lifecycle/ideas/unparseable-oq.md"))
	if err != nil {
		t.Fatal(err)
	}
	oqStr := string(oqRaw)
	if !strings.Contains(oqStr, "Exact intro text   with preserved spacing.") ||
		!strings.Contains(oqStr, "Exact appendix text untouched.") {
		t.Errorf("surrounding body text altered by lint --fix:\n%s", oqStr)
	}
	qs, ok := artifact.ParseOpenQuestions(oqStr)
	if !ok || len(qs) != 2 {
		t.Errorf("reformatted open questions not parseable: ok=%v qs=%+v\n%s", ok, qs, oqStr)
	}

	// (c) Directive drift resolved (no remaining directive-write-paths-drift finding).
	for _, f := range after.Findings {
		if f.Rule == lint.RuleDirectiveWritePathsDrift ||
			f.Rule == lint.RuleMisplacedArtifact ||
			f.Rule == lint.RuleUnparseableOpenQuestions {
			t.Errorf("fixable finding %q still present after --fix: %+v", f.Rule, f)
		}
	}

	// (d) Unsafe errors remain untouched with remediation guidance.
	for _, unsafeRule := range []string{lint.RuleBrokenParent, lint.RuleMissingFrontmatter, lint.RuleInvalidLineageIndex} {
		found := false
		for _, f := range after.Findings {
			if f.Rule == unsafeRule {
				found = true
				if strings.TrimSpace(f.Remediation) == "" {
					t.Errorf("unsafe finding %q missing remediation text", unsafeRule)
				}
			}
		}
		if !found {
			t.Errorf("expected unsafe finding %q to remain after --fix", unsafeRule)
		}
	}
}

func TestCLI_Project_ListRegisterReload(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	// 1. project list (table + JSON).
	stdout, stderr, code := env.runCLI(t, "", nil, "project", "list", "--token", adminTok)
	if code != 0 {
		t.Fatalf("project list failed (%d): %s", code, stderr)
	}
	for _, want := range []string{"NAME", "PATH", "STATUS", env.projectName, "ready"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("project list table missing %q\nstdout:\n%s", want, stdout)
		}
	}

	stdout, stderr, code = env.runCLI(t, "", nil, "project", "list", "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("project list --json failed (%d): %s", code, stderr)
	}
	var projects []struct {
		Name   string `json:"name"`
		Path   string `json:"path"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(stdout), &projects); err != nil {
		t.Fatalf("invalid project list JSON: %v\n%s", err, stdout)
	}
	byName := make(map[string]string, len(projects))
	for _, p := range projects {
		byName[p.Name] = p.Status
	}
	if byName[env.lintProjName] != "ready" {
		t.Errorf("expected scaffolded project %s to have status ready, got %q (all: %+v)", env.lintProjName, byName[env.lintProjName], projects)
	}
	if byName[env.projectName] == "" {
		t.Errorf("expected %s in project list JSON, got: %+v", env.projectName, projects)
	}

	// 2. project register <bad-dir> (missing lifecycle/config.yaml) exits 1 without creating registry YAML.
	badDir := evalSymlinksOrClean(t.TempDir())
	_, stderr, code = env.runCLI(t, "", nil,
		"project", "register", badDir, "--name", "bad-dynamic", "--token", adminTok)
	if code != 1 {
		t.Fatalf("register bad dir: expected exit 1, got %d; stderr: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(env.projectsDir, "bad-dynamic.yaml")); !os.IsNotExist(err) {
		t.Error("register bad dir unexpectedly created registry YAML file")
	}

	// 3. project register <valid-dir> --name dynamic-proj works live without daemon restart.
	dynRoot := evalSymlinksOrClean(t.TempDir())
	for _, st := range []string{"ideas", "requirements"} {
		if err := os.MkdirAll(filepath.Join(dynRoot, "lifecycle", st), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, dynRoot, "lifecycle/config.yaml", fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
  - qa
stages:
  - {name: ideas,        dir: ideas}
  - {name: requirements, dir: requirements}
users:
  - email: %s
    roles: [product-owner]
  - email: %s
    roles: [qa]
agents:
  - name: analyst
    roles: [analyst]
    driver: shell-stub
`, env.adminEmail, env.qaEmail))
	writeTestFile(t, dynRoot, "lifecycle/ideas/dyn-first.md", `---
title: Dynamic First Idea
type: idea
status: draft
lineage: dyn-first
created: "2026-12-10T00:00:00Z"
---

# Dynamic First Idea
`)

	stdout, stderr, code = env.runCLI(t, "", nil,
		"project", "register", dynRoot, "--name", "dynamic-proj", "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("project register valid dir failed (%d): %s", code, stderr)
	}
	var regResp map[string]any
	if err := json.Unmarshal([]byte(stdout), &regResp); err != nil {
		t.Fatalf("project register --json emitted invalid JSON: %v\nstdout: %s", err, stdout)
	}

	// Immediately query artifacts on the same running daemon (no restart).
	stdout, stderr, code = env.runCLI(t, "", nil,
		"artifacts", "list", "--project", "dynamic-proj", "--type", "idea", "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("artifacts list on freshly registered dynamic-proj failed (%d): %s", code, stderr)
	}
	var dynItems []*index.ArtifactRow
	if err := json.Unmarshal([]byte(stdout), &dynItems); err != nil {
		t.Fatalf("invalid dynamic-proj artifacts JSON: %v", err)
	}
	if len(dynItems) != 1 || dynItems[0].Path != "lifecycle/ideas/dyn-first.md" {
		t.Fatalf("expected [dyn-first.md], got %+v", dynItems)
	}

	// Helper to fetch live agent names from the running daemon.
	liveAgentNames := func() map[string]bool {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, env.baseURL+"/api/p/dynamic-proj/agents", nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET dynamic-proj/agents: %v", err)
		}
		defer resp.Body.Close()
		var payload struct {
			Agents []struct {
				Name string `json:"name"`
			} `json:"agents"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatalf("decode agents: %v", err)
		}
		names := make(map[string]bool, len(payload.Agents))
		for _, a := range payload.Agents {
			names[a.Name] = true
		}
		return names
	}
	beforeAgents := liveAgentNames()
	if !beforeAgents["analyst"] || beforeAgents["backend-developer"] {
		t.Fatalf("before reload: expected analyst present and backend-developer absent, got %v", beforeAgents)
	}

	// 4. Modify lifecycle/config.yaml (add second agent) and drop a new artifact on disk,
	// verify unprivileged reload exits 4, then reload as product-owner and verify live update.
	writeTestFile(t, dynRoot, "lifecycle/config.yaml", fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
  - qa
stages:
  - {name: ideas,        dir: ideas}
  - {name: requirements, dir: requirements}
users:
  - email: %s
    roles: [product-owner]
  - email: %s
    roles: [qa]
agents:
  - name: analyst
    roles: [analyst]
    driver: shell-stub
  - name: backend-developer
    roles: [backend-developer]
    driver: shell-stub
`, env.adminEmail, env.qaEmail))
	writeTestFile(t, dynRoot, "lifecycle/ideas/dyn-second.md", `---
title: Dynamic Second Idea
type: idea
status: draft
lineage: dyn-second
created: "2026-12-11T00:00:00Z"
---

# Dynamic Second Idea
`)

	// Unprivileged user (qa) gets exit 4.
	_, stderr, code = env.runCLI(t, "", nil,
		"project", "reload", "dynamic-proj", "--token", qaTok)
	if code != 4 {
		t.Fatalf("qa project reload: expected exit 4, got %d; stderr: %s", code, stderr)
	}

	// Product-owner reloads successfully.
	stdout, stderr, code = env.runCLI(t, "", nil,
		"project", "reload", "dynamic-proj", "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("project reload failed (%d): %s", code, stderr)
	}
	var reloadResp struct {
		OK        bool   `json:"ok"`
		Project   string `json:"project"`
		Agents    int    `json:"agents"`
		Reindexed bool   `json:"reindexed"`
	}
	if err := json.Unmarshal([]byte(stdout), &reloadResp); err != nil {
		t.Fatalf("invalid reload JSON: %v\n%s", err, stdout)
	}
	if !reloadResp.OK || reloadResp.Project != "dynamic-proj" || reloadResp.Agents != len(beforeAgents)+1 || !reloadResp.Reindexed {
		t.Errorf("unexpected reload response: %+v (beforeAgents=%d)", reloadResp, len(beforeAgents))
	}
	afterAgents := liveAgentNames()
	if !afterAgents["analyst"] || !afterAgents["backend-developer"] {
		t.Errorf("after reload: expected both analyst and backend-developer served live, got %v", afterAgents)
	}

	// Confirm the newly dropped artifact is indexed immediately without restart.
	row, httpCode := env.httpGetArtifact(t, adminTok, "dynamic-proj", "lifecycle/ideas/dyn-second.md")
	if httpCode != http.StatusOK || row == nil || row.Title != "Dynamic Second Idea" {
		t.Errorf("expected dyn-second.md indexed after reload; code=%d row=%+v", httpCode, row)
	}
}

func TestCLI_Releases_Show(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)

	// Human text mode (case-insensitive release name KC-Release6).
	stdout, stderr, code := env.runCLI(t, "", nil,
		"releases", "show", "KC-Release6", "--project", env.projectName, "--token", adminTok)
	if code != 0 {
		t.Fatalf("releases show failed (%d): %s", code, stderr)
	}
	for _, want := range []string{
		"KC-Release6",
		"active",
		"10 days remaining",
		"Ship first-class CLI tools",
		"CLI commands for artifacts, questions, releases, defects, lint, and reports",
		"1/4 done (25.0%)",
		"lifecycle/ideas/blocked-questions.md",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("releases show text missing %q\nstdout:\n%s", want, stdout)
		}
	}

	// JSON mode.
	stdout, stderr, code = env.runCLI(t, "", nil,
		"releases", "show", "KC-Release6", "--project", env.projectName, "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("releases show --json failed (%d): %s", code, stderr)
	}
	var out struct {
		Release struct {
			Name        string `json:"name"`
			Status      string `json:"status"`
			Goal        string `json:"goal"`
			Description string `json:"description"`
		} `json:"release"`
		DaysRemaining     *int                 `json:"days_remaining"`
		TotalArtifacts    int                  `json:"total_artifacts"`
		DoneArtifacts     int                  `json:"done_artifacts"`
		CompletionPercent float64              `json:"completion_percent"`
		ByStatus          map[string]int       `json:"by_status"`
		Blockers          []*index.ArtifactRow `json:"blockers"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("invalid releases show JSON: %v\n%s", err, stdout)
	}
	if out.Release.Name != "KC-Release6" || out.Release.Status != "active" {
		t.Errorf("unexpected release metadata: %+v", out.Release)
	}
	if out.DaysRemaining == nil || *out.DaysRemaining != 10 {
		t.Errorf("days_remaining = %v, want 10", out.DaysRemaining)
	}
	if out.TotalArtifacts != 4 || out.DoneArtifacts != 1 || out.CompletionPercent != 25.0 {
		t.Errorf("progress = %d/%d (%.1f%%), want 1/4 (25.0%%)", out.DoneArtifacts, out.TotalArtifacts, out.CompletionPercent)
	}
	for _, st := range []string{"done", "in-development", "draft", "blocked"} {
		if out.ByStatus[st] != 1 {
			t.Errorf("by_status[%q] = %d, want 1", st, out.ByStatus[st])
		}
	}
	if len(out.Blockers) != 1 || out.Blockers[0].Path != "lifecycle/ideas/blocked-questions.md" {
		t.Errorf("expected 1 blocker (blocked-questions.md), got %+v", out.Blockers)
	}
}

func TestCLI_Defects_ListAndRaise(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)
	qaTok := env.tokenFor(t, env.qaEmail)

	// 1. defects list filtering by --status and --severity (table + JSON).
	stdout, stderr, code := env.runCLI(t, "", nil,
		"defects", "list", "--project", env.projectName, "--token", adminTok,
		"--status", "in-development", "--severity", "critical")
	if code != 0 {
		t.Fatalf("defects list failed (%d): %s", code, stderr)
	}
	if !strings.Contains(stdout, "Alpha Null Pointer Defect") || strings.Contains(stdout, "Beta Styling Glitch") {
		t.Errorf("defects list table filter mismatch:\n%s", stdout)
	}

	stdout, stderr, code = env.runCLI(t, "", nil,
		"defects", "list", "--project", env.projectName, "--token", adminTok,
		"--status", "draft", "--severity", "low", "--json")
	if code != 0 {
		t.Fatalf("defects list --json failed (%d): %s", code, stderr)
	}
	var defects []*index.ArtifactRow
	if err := json.Unmarshal([]byte(stdout), &defects); err != nil {
		t.Fatalf("invalid defects list JSON: %v\n%s", err, stdout)
	}
	if len(defects) != 1 || defects[0].Path != "lifecycle/defects/beta-minor-defect.md" {
		t.Fatalf("expected [beta-minor-defect.md], got %+v", defects)
	}

	// 2. Non-author role (qa is not in RolesArtifactAuthors) attempting defects raise exits 4.
	_, stderr, code = env.runCLI(t, "", nil,
		"defects", "raise", "--from-run", env.failedRunID,
		"--title", "Unauthorized Defect", "--severity", "high",
		"--project", env.projectName, "--token", qaTok)
	if code != 4 {
		t.Fatalf("qa defects raise: expected exit 4, got %d; stderr: %s", code, stderr)
	}

	// 3. Authorised role raises defect from failed run ID.
	stdout, stderr, code = env.runCLI(t, "", nil,
		"defects", "raise", "--from-run", env.failedRunID,
		"--title", "Test failure", "--severity", "high",
		"--project", env.projectName, "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("defects raise failed (%d): %s", code, stderr)
	}
	var created struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(stdout), &created); err != nil || created.Path == "" {
		t.Fatalf("invalid defects raise JSON: %v\n%s", err, stdout)
	}
	if !strings.HasPrefix(created.Path, "lifecycle/defects/") {
		t.Errorf("created defect path %q not under lifecycle/defects/", created.Path)
	}

	// Verify on disk: frontmatter + run ID + parent + NDJSON result error + log excerpt.
	diskRaw, err := os.ReadFile(filepath.Join(env.projectRoot, filepath.FromSlash(created.Path)))
	if err != nil {
		t.Fatalf("reading created defect on disk: %v", err)
	}
	diskStr := string(diskRaw)
	for _, want := range []string{
		"title: Test failure",
		"type: defect",
		"priority: high",
		"parent: lifecycle/backend-plans/alpha-feat-3-be.md",
		env.failedRunID,
		"integration assertion failed: expected 200 got 500",
		"FAIL TestHandler",
	} {
		if !strings.Contains(diskStr, want) {
			t.Errorf("created defect missing %q\ncontent:\n%s", want, diskStr)
		}
	}

	// Verify indexed in SQLite via follow-up HTTP API read.
	row, httpCode := env.httpGetArtifact(t, adminTok, env.projectName, created.Path)
	if httpCode != http.StatusOK || row == nil || row.Title != "Test failure" {
		t.Errorf("created defect not indexed in HTTP API: code=%d row=%+v", httpCode, row)
	}
}

func TestCLI_Reports_Usage(t *testing.T) {
	env := startCLIToolsEnv(t)
	adminTok := env.tokenFor(t, env.adminEmail)

	// 1. Default / --since 7d text output: $1.234 → $1.23, 123456 → 123,456, 3 runs (2 succeeded, 1 failed).
	stdout, stderr, code := env.runCLI(t, "", nil,
		"reports", "usage", "--since", "7d", "--project", env.projectName, "--token", adminTok)
	if code != 0 {
		t.Fatalf("reports usage failed (%d): %s", code, stderr)
	}
	for _, want := range []string{
		"Total Runs:        3 (succeeded: 2, failed: 1)",
		"$1.23",
		"123,456",
		"By Agent:",
		"backend-developer",
		"analyst",
		"By Model:",
		"claude-sonnet-4-6",
		"claude-opus-4-6",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("reports usage missing %q\nstdout:\n%s", want, stdout)
		}
	}

	// 2. --by-agent only hides By Model.
	agentOnly, stderr, code := env.runCLI(t, "", nil,
		"reports", "usage", "--since", "7d", "--by-agent", "--project", env.projectName, "--token", adminTok)
	if code != 0 {
		t.Fatalf("reports usage --by-agent failed (%d): %s", code, stderr)
	}
	if !strings.Contains(agentOnly, "By Agent:") || strings.Contains(agentOnly, "By Model:") {
		t.Errorf("--by-agent should show only By Agent table:\n%s", agentOnly)
	}

	// 3. --by-model only hides By Agent.
	modelOnly, stderr, code := env.runCLI(t, "", nil,
		"reports", "usage", "--since", "7d", "--by-model", "--project", env.projectName, "--token", adminTok)
	if code != 0 {
		t.Fatalf("reports usage --by-model failed (%d): %s", code, stderr)
	}
	if !strings.Contains(modelOnly, "By Model:") || strings.Contains(modelOnly, "By Agent:") {
		t.Errorf("--by-model should show only By Model table:\n%s", modelOnly)
	}

	// 4. --json returns structured report excluding the 30-day-old run.
	jsonOut, stderr, code := env.runCLI(t, "", nil,
		"reports", "usage", "--since", "7d", "--project", env.projectName, "--token", adminTok, "--json")
	if code != 0 {
		t.Fatalf("reports usage --json failed (%d): %s", code, stderr)
	}
	var rep struct {
		Summary struct {
			Overall struct {
				RunCount         int64   `json:"run_count"`
				SuccessCount     int64   `json:"success_count"`
				FailureCount     int64   `json:"failure_count"`
				TotalInputTokens int64   `json:"total_input_tokens"`
				TotalCostUSD     float64 `json:"total_cost_usd"`
			} `json:"overall"`
			PerAgent []map[string]any `json:"per_agent"`
			PerModel []map[string]any `json:"per_model"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("invalid reports usage JSON: %v\n%s", err, jsonOut)
	}
	if rep.Summary.Overall.RunCount != 3 || rep.Summary.Overall.SuccessCount != 2 || rep.Summary.Overall.FailureCount != 1 {
		t.Errorf("unexpected run counts in JSON: %+v", rep.Summary.Overall)
	}
	if rep.Summary.Overall.TotalInputTokens != 123456 {
		t.Errorf("total_input_tokens = %d, want 123456", rep.Summary.Overall.TotalInputTokens)
	}
	if len(rep.Summary.PerAgent) != 2 || len(rep.Summary.PerModel) != 2 {
		t.Errorf("expected 2 agents and 2 models, got %d / %d", len(rep.Summary.PerAgent), len(rep.Summary.PerModel))
	}
}

// ─── Milestone 5: Warm-Index Performance Target (NFR-2) ──────────────────────

func TestCLI_WarmIndexPerformance_2000Artifacts(t *testing.T) {
	const (
		adminEmail = "perf-admin@cli-tools.local"
		projName   = "perf-2000"
		numItems   = 2000
		budget     = 500 * time.Millisecond
	)

	port := freePort(t)
	cfgHome := evalSymlinksOrClean(t.TempDir())
	dataDir := evalSymlinksOrClean(t.TempDir())
	projectsDir := filepath.Join(cfgHome, "projects")
	projRoot := evalSymlinksOrClean(t.TempDir())

	for _, dir := range []string{
		projectsDir,
		filepath.Join(cfgHome, "kaos-control"),
		filepath.Join(projRoot, "lifecycle", "ideas"),
		filepath.Join(projRoot, "lifecycle", "releases"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", dir, err)
		}
	}

	writeTestFile(t, projRoot, "lifecycle/config.yaml", fmt.Sprintf(`git:
  default_branch: main
roles:
  - product-owner
stages:
  - {name: ideas,    dir: ideas}
  - {name: releases, dir: releases}
users:
  - email: %s
    roles: [product-owner]
`, adminEmail))

	nowUTC := time.Now().UTC()
	writeTestFile(t, projRoot, "lifecycle/releases/perf-release.md", fmt.Sprintf(`---
title: Perf-Release
type: release
status: active
goal: Performance benchmark release
end_date: "%s"
updated_at: "%s"
---

# Perf-Release
`, nowUTC.AddDate(0, 0, 14).Format("2006-01-02"), nowUTC.Format(time.RFC3339)))

	// Seed 2,000 valid markdown artifacts (50 associated with Perf-Release).
	for i := 0; i < numItems; i++ {
		relLine := ""
		status := "draft"
		if i < 50 {
			relLine = "release: Perf-Release\n"
			if i < 25 {
				status = "done"
			}
		}
		content := fmt.Sprintf("---\ntitle: Perf Artifact %04d\ntype: idea\nstatus: %s\nlineage: perfitem%04d\n%screated: \"2026-12-01T00:00:00Z\"\n---\n\n# Perf Artifact %04d\n",
			i, status, i, relLine, i)
		relPath := fmt.Sprintf("lifecycle/ideas/perfitem%04d.md", i)
		writeTestFile(t, projRoot, relPath, content)
	}

	writeTestFile(t, projectsDir, projName+".yaml", fmt.Sprintf("name: %s\npath: %q\n", projName, projRoot))
	appCfgPath := filepath.Join(cfgHome, "kaos-control", "config.yaml")
	writeTestFile(t, filepath.Join(cfgHome, "kaos-control"), "config.yaml",
		fmt.Sprintf("data_dir: %q\nprojects_dir: %q\nserver:\n  listen: \"127.0.0.1:%d\"\n", dataDir, projectsDir, port))

	store, err := auth.Open(filepath.Join(dataDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateUser(adminEmail, "Perf Admin", "pass", false); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, err := store.CreateToken(adminEmail, nil)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	cmd := newBinCmd(t, "serve", "--config", appCfgPath)
	var srvStderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &srvStderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting perf server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHealth(t, baseURL, &srvStderr)

	env := &cliToolsEnv{cfgHome: cfgHome}

	// Warm-up check: ensure the index has all 2,000 artifacts ready before timing.
	warmOut, warmErr, warmCode := env.runCLI(t, "", nil,
		"artifacts", "list", "--project", projName, "--token", tok, "--json")
	if warmCode != 0 {
		t.Fatalf("warm-up artifacts list failed (%d): %s", warmCode, warmErr)
	}
	var warmItems []json.RawMessage
	if err := json.Unmarshal([]byte(warmOut), &warmItems); err != nil {
		t.Fatalf("warm-up invalid JSON: %v", err)
	}
	if len(warmItems) < numItems {
		t.Fatalf("warm index has %d artifacts, want >= %d", len(warmItems), numItems)
	}

	// Benchmark 1: artifacts list --json (< 500ms)
	t.Run("ArtifactsList_Under500ms", func(t *testing.T) {
		start := time.Now()
		stdout, stderr, code := env.runCLI(t, "", nil,
			"artifacts", "list", "--project", projName, "--token", tok, "--json")
		elapsed := time.Since(start)
		if code != 0 {
			t.Fatalf("artifacts list failed (%d): %s", code, stderr)
		}
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(stdout), &items); err != nil || len(items) < numItems {
			t.Fatalf("expected >= %d items, got %d (err=%v)", numItems, len(items), err)
		}
		t.Logf("artifacts list --json (2,000 artifacts): %v", elapsed)
		if elapsed >= budget {
			t.Errorf("artifacts list took %v (budget < %v)", elapsed, budget)
		}
	})

	// Benchmark 2: doctor --json (< 500ms)
	t.Run("Doctor_Under500ms", func(t *testing.T) {
		start := time.Now()
		stdout, stderr, code := env.runCLI(t, "", nil,
			"doctor", "--project", projName, "--token", tok, "--json")
		elapsed := time.Since(start)
		if code != 0 {
			t.Fatalf("doctor failed (%d): %s\nstdout: %s", code, stderr, stdout)
		}
		var rep lint.Report
		if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
			t.Fatalf("invalid doctor JSON: %v", err)
		}
		if rep.FilesScanned < numItems {
			t.Errorf("FilesScanned = %d, want >= %d", rep.FilesScanned, numItems)
		}
		t.Logf("doctor --json (2,000 artifacts): %v", elapsed)
		if elapsed >= budget {
			t.Errorf("doctor took %v (budget < %v)", elapsed, budget)
		}
	})

	// Benchmark 3: releases show Perf-Release --json (< 500ms)
	t.Run("ReleasesShow_Under500ms", func(t *testing.T) {
		start := time.Now()
		stdout, stderr, code := env.runCLI(t, "", nil,
			"releases", "show", "Perf-Release", "--project", projName, "--token", tok, "--json")
		elapsed := time.Since(start)
		if code != 0 {
			t.Fatalf("releases show failed (%d): %s", code, stderr)
		}
		var out struct {
			TotalArtifacts int     `json:"total_artifacts"`
			DoneArtifacts  int     `json:"done_artifacts"`
			CompletionPct  float64 `json:"completion_percent"`
		}
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("invalid releases show JSON: %v", err)
		}
		if out.TotalArtifacts != 50 || out.DoneArtifacts != 25 || out.CompletionPct != 50.0 {
			t.Errorf("unexpected release summary: %+v", out)
		}
		t.Logf("releases show --json (2,000-artifact project): %v", elapsed)
		if elapsed >= budget {
			t.Errorf("releases show took %v (budget < %v)", elapsed, budget)
		}
	})
}
