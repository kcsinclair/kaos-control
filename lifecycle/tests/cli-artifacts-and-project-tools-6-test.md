---
title: "Tests — CLI Commands for Artifacts, Questions, Releases and Project Health"
type: test
status: approved
lineage: cli-artifacts-and-project-tools
parent: lifecycle/test-plans/cli-artifacts-and-project-tools-5-test.md
created: "2026-12-19T02:54:00Z"
release: KC-Release6
---

# Tests — CLI Commands for Artifacts, Questions, Releases and Project Health

Integration and unit test suite covering all functional requirements (FR-1 through FR-18), non-functional requirements (NFR-1 through NFR-5), and security/architecture checks from [[cli-artifacts-and-project-tools-2]] and [[cli-artifacts-and-project-tools-5-test]].

## Test files

| File | Kind | Milestone |
|------|------|-----------|
| `internal/cliclient/cliclient_test.go` | Go unit | 1 |
| `internal/lint/lint_test.go` | Go unit | 1 |
| `internal/http/lint_test.go` | Go unit | 1 |
| `internal/http/projects_test.go` | Go unit | 1 |
| `internal/http/reports_test.go` | Go unit | 1 |
| `internal/http/releases_test.go` | Go unit | 1 |
| `internal/releasescmd/show_test.go` | Go unit | 1 |
| `cmd/kaos-control/artifactscmd/artifactscmd_test.go` | Go unit | 1 |
| `cmd/kaos-control/questionscmd/questionscmd_test.go` | Go unit | 1 |
| `cmd/kaos-control/lintcmd/lintcmd_test.go` | Go unit | 1 |
| `cmd/kaos-control/projectcmd/projectcmd_test.go` | Go unit | 1 |
| `cmd/kaos-control/defectscmd/defectscmd_test.go` | Go unit | 1 |
| `cmd/kaos-control/reportscmd/reportscmd_test.go` | Go unit | 1 |
| `tests/cli_artifacts_project_tools_test.go` | Go integration (new) | 2, 3, 4, 5 |
| `tests/cli_releases_rehydrate_test.go` | Go integration (regression) | 4 |
| `tests/cli_devops_test.go` | Go integration (regression) | 4 |
| `tests/web/` & `web/` unit/type/lint suites | Frontend regression | 5 |

---

## Milestone 1 — Unit Tests (`internal/` and `cmd/kaos-control/`)

Run with: `make test-unit`

Verifies `internal/cliclient` (flag reordering, exit codes, identity precedence, token redaction, project inference, HTTP error mapping, currency/integer formatters), `internal/lint` (all 7 diagnostic rules, standing-path exemptions, safe auto-fixes, collision handling, sandbox path rejection), additive `internal/http` handlers (`/reload`, `require_initialised`, project `status`, `?since=`, transition aliases, case-insensitive release slugs, `/lint/fix` role gate), and CLI subcommand packages via `httptest.Server`.

---

## Milestone 2 — Help, Project Inference, Authentication & Exit Codes (`tests/cli_artifacts_project_tools_test.go`)

Run with: `go test -tags integration ./tests/ -run TestCLI -v`

Spawns a real compiled `kaos-control` daemon subprocess with isolated `XDG_CONFIG_HOME`, `data_dir`, `projects_dir`, `auth.db`, git repositories, releases, artifacts, and `agent_runs` rows.

### Scenarios covered

- **`TestCLI_HelpDiscovery`** — Top-level `--help` lists `artifacts`, `questions`, `doctor`, `lint`, `project`, `releases`, `defects`, `reports`; all 21 command/subcommand `--help` invocations exit `0`.
- **`TestCLI_ProjectInference`** (FR-16) — Nested subdirectory auto-detection; `.kaos-control.yaml` upward walk resolution; unregistered cwd exits `1` with `--project` guidance on stderr; ambiguous cwd matching multiple registered projects exits `1`.
- **`TestCLI_IdentityAndAuthPrecedence`** (FR-17, [[secrets-handling]], [[adr-0001-no-header-based-client-ip-trust]]) — `--token` and `KAOS_CONTROL_TOKEN` authenticate cleanly with bearer token redaction verified on both success and 403 errors; mapped `linux_user` authenticates over loopback without token; unmapped `linux_user` exits `3` without mutating disk; `--as <email>` asserts loopback identity while enforcing server-side role checks (`403` → exit `4`).
- **`TestCLI_ExitCodesAndOutputSeparation`** (FR-18, NFR-4) — Unknown flags and missing positional arguments exit `2` with empty stdout and diagnostic stderr; `--json` emits strict JSON with no ANSI escape codes or log output.

---

## Milestone 3 — `artifacts` and `questions` Commands (`tests/cli_artifacts_project_tools_test.go`)

### Scenarios covered

- **`TestCLI_Artifacts_ListShowLineageStatus`** (FR-1..FR-4, [[index-is-a-cache]]):
  - `artifacts list`: table header asserts all 7 columns (`PATH`, `TYPE`, `STATUS`, `LINEAGE`, `PRIORITY`, `RELEASE`, `TITLE`); `--type`, `--status`, `--release`, and `--lineage` filters verified in table and `--json` modes.
  - `artifacts show <path>`: verifies frontmatter metadata, parent link, 3 immediate children, seeded `agent_runs` summary, and git commit history in text and `--json` modes.
  - `artifacts lineage <slug>`: verifies chronological index ordering (`0`, `2`, `3`, `4`, `5`, `6`, `7`) across idea → requirement → plans → test → defect; unknown slug exits `1`.
  - `artifacts status <path> <target-status>`: disallowed role (`qa`) exits `4` leaving disk untouched; authorised transition with `--note` exits `0`, updates disk frontmatter and SQLite index (verified via follow-up HTTP API read), and records `--note` in git commit history; non-PO `approver` transitioning `planning → in-development` while required plans (`plan-frontend`, `plan-test`) are unapproved exits `4` listing missing plans on stderr, matching direct HTTP `409 Conflict` parity.
- **`TestCLI_Questions_ListAndAnswer`** (FR-5..FR-6, [[index-is-a-cache]]):
  - `questions list`: displays blocked artifact path, assignee (`product-owner:human`), total count (`2`), and 1-based numbered questions `1.` and `2.` in text and `--json` modes.
  - `questions answer`: non-`product-owner` exits `4` without mutating disk; non-numeric index exits `2`; out-of-range index exits `1`; answering Q1 writes `> <answer>` blockquote while preserving `## Open Questions` and `status: blocked` on disk and in the index; answering final Q2 writes `> <answer>`, renames heading to `## Resolved Questions`, and triggers server-side auto-unblock to `status: draft` verified on disk and via HTTP API.

---

## Milestone 4 — `doctor`/`lint`, `project`, `releases show`, `defects`, and `reports usage` (`tests/cli_artifacts_project_tools_test.go`)

### Scenarios covered

- **`TestCLI_DoctorAndLint`** (FR-7..FR-8, [[filesystem-sandboxing]]):
  - Seeds all 7 lint rule triggers in a scaffolded project with promoted `go-vue.md` stack (`missing-frontmatter`, `broken-parent`, `invalid-lineage-index`, `misplaced-artifact`, `unintended-open-questions`, `unparseable-open-questions`, `directive-write-paths-drift`).
  - Verifies both `doctor` and `lint --json` report every rule with expected `ERROR`/`WARNING` severities and exit `1` while errors remain.
  - Verifies `lint --fix` by `qa` exits `4` without disk changes.
  - Verifies `lint --fix` by `product-owner` relocates misplaced requirement from `lifecycle/ideas/` to `lifecycle/requirements/` (updating child `parent:` link and SQLite index via HTTP API), normalises unparseable open questions while keeping intro/appendix intact, repairs `allowed_write_paths` drift, and leaves unsafe issues untouched with remediation guidance.
- **`TestCLI_Project_ListRegisterReload`** (FR-9..FR-11):
  - `project list` (table + `--json`) reports registered project names, paths, and runtime health status (`ready` / `degraded`).
  - `project register <bad-dir>` exits `1` without creating registry YAML files.
  - `project register <valid-dir> --name dynamic-proj` succeeds (`0`) and immediately serves `artifacts list --project dynamic-proj` on the same live daemon without restart.
  - Modifying `lifecycle/config.yaml` (adding an agent) and adding a new markdown artifact on disk: `qa` `project reload` exits `4`; `product-owner` `project reload dynamic-proj --json` exits `0`, serves the added agent live via `GET /api/p/dynamic-proj/agents`, and indexes the new artifact immediately without restart.
- **`TestCLI_Releases_Show`** (FR-12):
  - Verifies `releases show KC-Release6` (text + `--json`) outputs release metadata, 10 days remaining, status, goal, description, grouped status counts (`done`, `in-development`, `draft`, `blocked`), open blockers, total count (`4`), and completion percentage (`25.0%`).
- **`TestCLI_Defects_ListAndRaise`** (FR-13..FR-14):
  - `defects list` filters accurately by `--status` and `--severity` in table and `--json` modes.
  - `defects raise --from-run <run-id>`: non-author (`qa`) exits `4`; authorised caller creates a defect under `lifecycle/defects/` indexed in SQLite (verified via HTTP API) referencing the run ID, target `parent:`, severity, NDJSON error result, and log excerpt.
- **`TestCLI_Reports_Usage`** (FR-15):
  - Seeds `agent_runs` rows across two agents and two models (plus an older 30-day run excluded by `--since 7d`) and verifies `reports usage --since 7d`, `--by-agent`, `--by-model`, and `--json` produce accurate counts, two-decimal USD formatting (`$1.23`), and comma thousand-separators (`123,456`).

---

## Milestone 5 — Warm-Index Performance Target (`tests/cli_artifacts_project_tools_test.go`)

- **`TestCLI_WarmIndexPerformance_2000Artifacts`** (NFR-2):
  - Seeds 2,000 valid markdown artifacts (50 linked to `Perf-Release`), waits for startup scan completion, and verifies each of `artifacts list --json`, `doctor --json`, and `releases show Perf-Release --json` completes in `< 500ms` end-to-end through the compiled CLI binary.
