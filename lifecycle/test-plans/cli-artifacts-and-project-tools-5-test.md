---
title: CLI Commands for Artifacts, Questions, Releases and Project Health — Test Plan
type: plan-test
status: in-development
lineage: cli-artifacts-and-project-tools
parent: lifecycle/requirements/cli-artifacts-and-project-tools-2.md
created: "2026-12-18T08:45:00Z"
release: KC-Release6
---

# CLI Commands for Artifacts, Questions, Releases and Project Health — Test Plan

Covers all functional requirements (FR-1 through FR-18), non-functional requirements (NFR-1 through NFR-5), and acceptance criteria of [[cli-artifacts-and-project-tools-2]], implemented by [[cli-artifacts-and-project-tools-3-be]] (backend/CLI) and [[cli-artifacts-and-project-tools-4-fe]] (frontend).

Tests follow the repository's established split:
1. **Go unit tests** (`make test-unit` / `go test ./... -short`) for `internal/cliclient`, `internal/lint`, additive `internal/http` handlers, and CLI subcommand packages using `httptest.Server`.
2. **Build-tagged CLI integration tests** (`make test-integration` / `go test -tags integration ./tests/...`) invoking the compiled `kaos-control` binary (built once by `TestMain` in `tests/cli_init_test.go`) against a real server subprocess with isolated temp config/data/project directories, following the pattern in `tests/cli_devops_test.go` and `tests/cli_releases_rehydrate_test.go`.
3. **Frontend regression checks** (`cd web && pnpm test`, `cd tests/web && pnpm test`).

Security & architecture checks verified across milestones:
- Loopback-only local identity and strict role parity with HTTP API ([[adr-0001-no-header-based-client-ip-trust]], [[auth-role-checks-mutations]]).
- Sandboxed path traversal rejection on lint/fix and artifact commands ([[filesystem-sandboxing]]).
- Disk-first writes + synchronous index updates ([[index-is-a-cache]]).
- Bearer token redaction in stdout/stderr ([[secrets-handling]]).

---

## Milestone 1 — Unit Tests: Shared CLI Helpers, Lint Engine, and Additive HTTP Handlers

### Description

Verify the core backend building blocks from [[cli-artifacts-and-project-tools-3-be]] Milestones 1–3 in fast, deterministic unit tests.

### Files to change

- **`internal/cliclient/cliclient_test.go`** (verify/extend)
  - `ReorderArgs` handles flags before/after positional arguments and respects `--` terminator.
  - Flag parse errors return exit code `2` (`ExitUsage`); `--help` returns `0`.
  - Identity resolution honours precedence `--token` → `KAOS_CONTROL_TOKEN` → `--as` → `linux_user`, returns exit `3` when unresolved, and never leaks token strings to stderr/stdout.
  - Project inference resolves explicit `--project`, `.kaos-control.yaml` upward walk, local registry match, `GET /api/projects` fallback, and returns exit `1` on ambiguous or outside cwd.
  - HTTP status mapping: `401`→`3`, `403`→`4`, `409 gate_not_ready`→`4`, `404`/`500`→`1`.
  - Currency (`$0.00`, `$12.35`) and comma thousand-separator (`1,234,567`) formatters.
- **`internal/lint/lint_test.go`** (verify/extend)
  - Every rule triggers accurately: `missing-frontmatter`, `broken-parent`, `invalid-lineage-index` (`-1`, duplicate index, child ≤ parent), `misplaced-artifact`, `unintended-open-questions`, `unparseable-open-questions`, `directive-write-paths-drift`.
  - Standing paths (`lifecycle/architecture/**`, `lifecycle/features/**`) are exempt from `lineage` and stage-folder rules.
  - `Fix` relocates misplaced files (updating inbound links and index), skips relocation on filename collision, reformats unparseable open questions while preserving surrounding body byte-for-byte, syncs `allowed_write_paths` drift, and never mutates unsafe errors (`broken-parent`, `missing-frontmatter`, `invalid-lineage-index`).
  - Path traversal attempts in `parent:` or frontmatter are rejected via `sandbox.Resolve`.
- **`internal/http/lint_test.go`**, **`internal/http/projects_test.go`** (or extend `create_project_test.go`), **`internal/http/reports_test.go`**, **`internal/http/releases_test.go`**
  - `POST /api/p/{project}/reload` returns `200` for `product-owner`/`devops`, `403` for `qa`/unprivileged role, reloads config and re-scans index.
  - `POST /api/projects` with `require_initialised: true` returns `400` when `lifecycle/config.yaml` is missing or invalid YAML, and `201` when valid without modifying existing files.
  - `GET /api/projects` includes `status` (`ready` | `uninitialised` | `degraded`).
  - `GET /api/p/{project}/reports/agent-usage?since=7d` filters correctly and returns `400` on invalid `since`.
  - `POST /api/p/{project}/artifacts/*path/transition` accepts both `{to, comment}` and `{target_status, note}`.
  - `GET /api/p/{project}/releases/KC-Release6` resolves case-insensitive release names/slugs.
  - `POST /api/p/{project}/lint/fix` returns `403` for non-`product-owner` users.

### Acceptance criteria

- [ ] All unit test cases pass under `make test-unit`.
- [ ] `make lint` (`go vet` + `staticcheck`) passes with zero warnings.

---

## Milestone 2 — CLI Integration Tests: Help, Project Inference, Authentication, and Exit Codes

### Description

Create the integration test suite `tests/cli_artifacts_project_tools_test.go` (build tag `integration`, package `cli_test`) spawning a real `kaos-control` daemon subprocess with isolated temp directories and seeded users (an admin/`product-owner` user, a `qa`-only user, and an unmapped user) to verify common CLI behaviour (FR-16, FR-17, FR-18, NFR-3, NFR-4).

### Files to change

- **New** `tests/cli_artifacts_project_tools_test.go`
  - Shared isolated test harness helper (reusing `freePort` and binary path from `cli_init_test.go`/`cli_devops_test.go`, seeding `auth.db`, project registry, stage directories, git repo, releases, artifacts, and agent run rows).
  - **Help discovery:** `kaos-control --help` includes `artifacts`, `questions`, `doctor`, `lint`, `project`, `releases`, `defects`, and `reports`; each subcommand's `--help` exits `0`.
  - **Project inference (FR-16):**
    - Running `artifacts list` from a nested subdirectory inside a registered project auto-detects the project.
    - Running from a directory containing `.kaos-control.yaml` resolves the project.
    - Running outside any registered project (and without `--project`) exits `1` with guidance to stderr.
    - Running when cwd matches multiple registered projects exits `1` (ambiguous).
  - **Identity & auth precedence (FR-17):**
    - `--token` and `KAOS_CONTROL_TOKEN` authenticate cleanly; token value never appears in stdout or stderr.
    - Mapped OS user (`linux_user` bound to `os/user.Current().Username`) authenticates over loopback without a token.
    - Unmapped OS user with no token exits `3` without performing any server mutation.
    - `--as <email>` asserts identity over loopback and is still subject to server-side role checks.
  - **Exit codes & stdout/stderr separation (FR-18, NFR-4):**
    - Unknown flag or missing required positional arg exits `2` with message on stderr and empty stdout.
    - `--json` output on stdout parses cleanly as strict JSON with no ANSI escape codes or log lines mixed in.

### Acceptance criteria

- [ ] All help, project inference, identity precedence, token redaction, and exit-code (`0`/`1`/`2`/`3`/`4`) tests pass under `go test -tags integration ./tests/... -run TestCLI`.

---

## Milestone 3 — CLI Integration Tests: `artifacts` and `questions` Commands

### Description

Exercise FR-1 through FR-6 end-to-end against the live daemon, verifying table output, JSON contracts, workflow gates, role enforcement, and automatic unblocking.

### Files to change

- **`tests/cli_artifacts_project_tools_test.go`** (extend)
  - **`artifacts list` (FR-1):** Seed multiple artifacts across types, statuses, releases, and lineages; assert `--type`, `--status`, `--release`, and `--lineage` filters match accurately in both table mode (all 7 columns present) and `--json` mode (valid JSON array).
  - **`artifacts show <path>` (FR-2):** Seed a parent idea, child requirement, grandchild plan, git commits, and an `agent_runs` record targeting the requirement; assert `artifacts show <req-path>` displays frontmatter fields, parent link, immediate children, and recent agent run summary (text + `--json`).
  - **`artifacts lineage <slug>` (FR-3):** Assert chronological ordering from index `0` (originating idea) through requirement, plans, tests, and defect with relative paths, types, and statuses (text + `--json`); unknown slug exits `1`.
  - **`artifacts status <path> <target-status>` (FR-4):**
    - Valid transition by authorised role succeeds (exit `0`), updates on-disk frontmatter and SQLite index, and records `--note`.
    - Caller lacking required role receives exit `4` and server's role error on stderr; on-disk file is untouched.
    - Requirement transitioning `planning → in-development` by non-PO analyst while required plans (`plan-backend`, `plan-frontend`, `plan-test`) are not all approved exits `4` and reports the missing plan types on stderr (verifying HTTP/CLI parity).
  - **`questions list` (FR-5):** Seed a `blocked` artifact with two open questions under `## Open Questions`; assert `questions list` displays the artifact path, assignee, count (`2`), and 1-based numbered questions `1.` and `2.` (text + `--json`).
  - **`questions answer` (FR-6):**
    - Answering question `1` writes a `> <answer>` blockquote under question 1 while keeping `## Open Questions` and `status: blocked`.
    - Answering question `2` (the final unanswered question) writes `> <answer>`, renames `## Open Questions` → `## Resolved Questions`, and triggers server-side auto-unblock to `status: draft` on disk and in the index.
    - Non-`product-owner` caller attempting `questions answer` exits `4` with no file mutation.
    - Out-of-range index exits `1`; non-numeric index exits `2`.

### Acceptance criteria

- [ ] All `artifacts` and `questions` integration scenarios pass under `go test -tags integration ./tests/...`.
- [ ] Every mutation is verified on disk AND via a follow-up HTTP API read (confirming [[index-is-a-cache]]).

---

## Milestone 4 — CLI Integration Tests: `doctor`/`lint`, `project`, `releases show`, `defects`, and `reports usage`

### Description

Exercise FR-7 through FR-15 end-to-end against the live daemon, including live project registration/reload without restarting the server subprocess.

### Files to change

- **`tests/cli_artifacts_project_tools_test.go`** (extend)
  - **`doctor` / `lint` (FR-7, FR-8):**
    - Seed a project with: (a) an artifact missing `title`/`lineage`, (b) an artifact with a broken `parent:`, (c) a lineage violating monotonic indices, (d) a `type: requirement` file misplaced under `lifecycle/ideas/`, (e) a `type: doc` file containing `## Open Questions`, (f) an artifact with unparseable plain-text lines under `## Open Questions`, and (g) drifted `allowed_write_paths` in `lifecycle/config.yaml` (with a promoted stack).
    - Assert both `kaos-control doctor` and `kaos-control lint --json` report all expected findings with accurate `ERROR`/`WARNING` severities and return exit `1` while errors remain.
    - Assert `kaos-control lint --fix` by non-`product-owner` exits `4`.
    - Assert `kaos-control lint --fix` by `product-owner` relocates the misplaced file to `lifecycle/requirements/` (updating inbound links), normalises the open questions into list syntax without corrupting body text outside the section, repairs `allowed_write_paths` drift, and leaves unsafe issues (`broken-parent`, missing `title`) untouched with remediation text.
  - **`project list|register|reload` (FR-9, FR-10, FR-11):**
    - `project list` (and `--json`) lists registered projects with `Name`, `Path`, and `Status`.
    - `project register <bad-dir>` (missing `lifecycle/config.yaml`) exits `1` without creating registry files.
    - `project register <valid-dir> --name dynamic-proj` succeeds (exit `0`), and immediately afterward `artifacts list --project dynamic-proj` works against the **same running daemon** without restarting it.
    - Modify `lifecycle/config.yaml` and drop a new artifact on disk in `dynamic-proj`, run `project reload dynamic-proj`, and verify the server serves the reloaded config/agents and newly indexed artifact immediately without restart; verify unprivileged caller exits `4`.
  - **`releases show` (FR-12):**
    - Seed release `KC-Release6` with `end_date` 10 days from now and artifacts in `done`, `in-development`, `draft`, and `blocked` statuses.
    - Assert `kaos-control releases show KC-Release6` (and `--json`) outputs title, target date, days remaining, status, goal, description, grouped artifact statuses, open blockers, total count, and completion percentage (`25%`).
    - Confirm existing `tests/cli_releases_rehydrate_test.go` continues to pass unchanged.
  - **`defects list` & `defects raise --from-run` (FR-13, FR-14):**
    - Seed defect artifacts with different statuses and priorities; assert `defects list --status ... --severity ...` filters accurately in table and `--json` modes.
    - Seed a completed/failed `agent_runs` record with a log file containing an NDJSON result error; run `defects raise --from-run <run-id> --title "Test failure" --severity high --json`.
    - Assert a new markdown defect exists under `lifecycle/defects/`, is indexed in SQLite, references the run ID and target artifact `parent:`, and includes error/log excerpt. Assert non-author role exits `4`.
  - **`reports usage` (FR-15):**
    - Seed `agent_runs` rows across two agents and two models with known costs and token counts (e.g. `123456` input tokens, `$1.234`).
    - Assert `reports usage --since 7d`, `--by-agent`, `--by-model`, and `--json` output expected run/success/failure counts, two-decimal USD formatting (`$1.23`), and comma thousand-separators (`123,456`).

### Acceptance criteria

- [ ] All `doctor`/`lint`, `project`, `releases show`, `defects`, and `reports usage` integration tests pass under `go test -tags integration ./tests/...`.
- [ ] `tests/cli_releases_rehydrate_test.go` and `tests/cli_devops_test.go` pass with zero regressions.

---

## Milestone 5 — Performance Target (NFR-2), Companion Test Artifact, and Full Suite Verification

### Description

Validate the 500ms warm-index performance requirement (NFR-2), run all Go and frontend verification suites, and author the companion `lifecycle/tests/` artifact documenting test coverage.

### Files to change

- **`tests/cli_artifacts_project_tools_test.go`** (extend)
  - Add `TestCLI_WarmIndexPerformance_2000Artifacts`: seed 2,000 valid markdown artifacts in an isolated project, wait for server startup scan to complete (warm index), and assert that `artifacts list --json`, `doctor --json`, and `releases show <id> --json` each complete in `< 500ms` (NFR-2).
- **New** `lifecycle/tests/cli-artifacts-and-project-tools-6-test.md` (written by `test-developer` upon completing implementation)
  - Required frontmatter (`type: test`, `status: draft`, `lineage: cli-artifacts-and-project-tools`, `parent: lifecycle/test-plans/cli-artifacts-and-project-tools-5-test.md`, `created: <RFC3339>`), summarising covered scenarios and pointing to exact test files.

### Acceptance criteria

- [ ] `artifacts list`, `doctor`, and `releases show` each complete in `< 500ms` on a warm 2,000-artifact index (NFR-2).
- [ ] `make lint` passes cleanly.
- [ ] `make test-unit` passes cleanly.
- [ ] `make test-integration` passes cleanly.
- [ ] `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm test && pnpm build` and `cd tests/web && pnpm test` pass cleanly (verifying [[cli-artifacts-and-project-tools-4-fe]]).
- [ ] Companion `type: test` artifact exists under `lifecycle/tests/` and links to all new test files.
