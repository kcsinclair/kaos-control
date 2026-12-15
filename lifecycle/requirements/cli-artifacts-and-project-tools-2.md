---
title: CLI Commands for Artifacts, Questions, Releases and Project Health
type: requirement
status: blocked
lineage: cli-artifacts-and-project-tools
created: "2026-12-16T12:00:00Z"
priority: normal
parent: lifecycle/ideas/cli-artifacts-and-project-tools.md
labels:
    - tooling
    - artefacts
    - go
    - backend
    - cli
release: KC-Release6
assignees:
    - role: product-owner
      who: agent
---

# CLI Commands for Artifacts, Questions, Releases and Project Health

Parent: [[cli-artifacts-and-project-tools]].
Relates to: [[kaos-control-devops-cli]], [[cli-queue-and-agent-runs]], [[open-questions-gui]], [[artifact-reindex-command]], [[agent-usage-analytics-report]], [[mcp-interface]].

## Problem

When developers, operators, or mediated AI coding agents (such as Claude Code) work within a kaos-control project, many common day-to-day lifecycle tasks lack first-class CLI commands. As observed during live operations (e.g., setting up the kaos-pipe project on 15–16 Dec 2026), users and agents repeatedly fall back to manual, error-prone filesystem or database mutations:
1. Scanning and filtering artifacts by running ad-hoc shell loops (`grep`/`awk`) over markdown YAML frontmatter.
2. Manually editing artifact YAML frontmatter (`status: ...`) in a text editor to force transitions, bypassing transition rules, plan gates, and role-based authorization checks enforced by the daemon.
3. Hand-formatting open question answers, often misplacing blockquote prefixes or forgetting to rename `## Open Questions` to `## Resolved Questions`, causing files to either be silently re-blocked or leave questions unparseable by the server.
4. Accidentally introducing raw `## Open Questions` headings in descriptive documentation, which triggers unexpected auto-blocking.
5. Inadvertently appending custom `allowed_write_paths` directly to `lifecycle/config.yaml` only to have them purged when `--refresh-directives` or wizard scaffolding executes.
6. Being unable to register a new project or force a running daemon to reload a modified project configuration without terminating and restarting the entire server process.
7. Having to open a browser UI or issue curl calls with raw bearer tokens just to inspect release health, list open questions, check defect backlogs, or view agent token usage.

These manual workarounds circumvent server-enforced validation, degrade auditability, and create friction for autonomous coding agents and terminal-centric operators.

## Goals / Non-goals

### Goals

1. **First-Class CLI Subcommands:** Provide ergonomic command-line interfaces for:
   - Artifact querying, inspection, lineage visualization, and server-gated status transitions (`kaos-control artifacts ...`).
   - Viewing blocked artifacts with unanswered questions and recording formatted answers (`kaos-control questions ...`).
   - Project validation and diagnostic linting (`kaos-control doctor` / `kaos-control lint`) to identify schema, lineage, and directive inconsistencies before they cause runtime failures.
   - Dynamic project lifecycle management (`kaos-control project list|register|reload`).
   - Release health and progress visualization (`kaos-control releases show <id>`).
   - Defect listing and raising defects from completed agent runs (`kaos-control defects ...`).
   - Aggregated agent usage, cost, and token reporting (`kaos-control reports usage ...`).
2. **Strict Server-Mediated Governance:** Ensure that all commands mutating state (such as changing an artifact status or submitting question answers) invoke the running server's HTTP API over loopback rather than directly writing to SQLite or modifying markdown files without validation.
3. **Unified Identity & Role-Based Authorization:** Reuse the proven identity resolution model from [[kaos-control-devops-cli]]: map the local Linux user (`os/user`) via project configuration (`linux_user` map), allow explicit `--token` / `KAOS_CONTROL_TOKEN` for automation/CI, and enforce identical role permissions and workflow gates as the web UI and API.
4. **Dual Output Modality:** Format output as readable tables/text by default for interactive human use, and provide strict, parseable JSON via `--json` for scripts, CI pipelines, and agent tool execution.
5. **Project Context Resolution:** Automatically detect the active project from the current working directory (walking up to find a registered project root) or accept an explicit `--project <name>` flag.

### Non-goals

- **Queue and Agent Execution Management:** Managing the queue (`kaos-control queue ...`) and triggering/streaming agent runs (`kaos-control agents ...`) is owned specifically by [[cli-queue-and-agent-runs]].
- **DevOps Pipeline Automation:** Running pipeline tasks and streaming build/test logs remains owned by [[kaos-control-devops-cli]] and [[devops-pipelines]].
- **User and Credential Administration:** Managing user passwords, admin creation, and generating API tokens is owned by [[cli-auth-user-management]].
- **Interactive Full-Screen TUI:** Commands produce standard terminal output (plain text/tables/JSON); a rich ncurses/terminal graphical UI is out of scope.
- **Direct SQLite Writing:** Commands must not directly open or write to `index.db` or `queue.db` while the daemon is running, except for existing standalone offline tools like `releases rehydrate`.

## Detailed Requirements

### Architecture-Breaking Requirements

None.

The architecture summary and existing ADRs mandate:
1. **Single self-contained binary:** All new subcommands are compiled directly into `cmd/kaos-control` without external runtime dependencies or cgo requirements, preserving [[adr-0004-embedded-spa-single-binary]] and [[adr-0003-pure-go-sqlite-index]].
2. **Local filesystem is source of truth & Index is a rebuildable cache:** Mutations driven by the CLI call the daemon's existing write APIs (`PUT /api/p/:project/artifacts/*path`, `POST .../transition`, etc.), which write markdown to disk first, update the SQLite index synchronously, and broadcast WebSocket notifications per [[index-is-a-cache]].
3. **Mediated security and trusted identity:** CLI actions execute via HTTP loopback calls passing either a bearer token or `X-Kaos-Local-User` (validated via loopback origin checks per [[adr-0001-no-header-based-client-ip-trust]] and [[kaos-control-devops-cli]]), preventing authorization bypass.

### Functional Requirements

#### 1. Artifacts Subcommand Group (`kaos-control artifacts`)

- **FR-1 (Artifacts Listing):** `kaos-control artifacts list [--project P] [--type T] [--status S] [--release R] [--lineage L] [--json]`
  - Queries the project index via `GET /api/p/:project/artifacts` with corresponding query parameters.
  - In table mode, prints columns: `Path`, `Type`, `Status`, `Lineage`, `Priority`, `Release`, `Title`.
  - In `--json` mode, outputs the raw JSON array of artifact objects.
- **FR-2 (Artifact Show):** `kaos-control artifacts show [--project P] <path> [--json]`
  - Queries `GET /api/p/:project/artifacts/*path`.
  - Displays parsed frontmatter fields (title, type, status, lineage, parent, priority, release, assignees, labels), links to parent and immediate children in the index, and a summary of recent agent runs on this artifact (`GET /api/p/:project/artifacts/*path/history`).
  - Supports `--json` to output the combined artifact and run history payload.
- **FR-3 (Artifact Lineage):** `kaos-control artifacts lineage [--project P] <slug> [--json]`
  - Queries the lineage hierarchy from the index (`GET /api/p/:project/lineages` or filtering artifacts by lineage).
  - Renders the chronological chain from originating idea to requirement, plans, tests, defects, and release, displaying relative paths, types, and current workflow statuses.
- **FR-4 (Artifact Status Transition):** `kaos-control artifacts status [--project P] <path> <target-status> [--note "text"] [--json]`
  - Issues `POST /api/p/:project/artifacts/*path/transition` with payload `{"target_status": "<target-status>", "note": "<note>"}`.
  - Enforces all server-side transition prerequisites: valid state machine transitions, required plan gating (`required_plans`), and role permissions for the caller.
  - Rejects invalid transitions with exit code `4` (Forbidden) or `1` (Bad Request/Invalid Transition) and outputs the specific gating violation returned by the server.

#### 2. Open Questions Subcommand Group (`kaos-control questions`)

- **FR-5 (Questions Listing):** `kaos-control questions list [--project P] [--json]`
  - Filters artifacts with `status: blocked` and an active `## Open Questions` section.
  - Calls `GET /api/p/:project/artifacts/*path/open-questions` for blocked artifacts.
  - Displays an overview of blocked artifacts, the assignee, the number of open questions, and the text of each question numbered 1 to N.
- **FR-6 (Question Answering):** `kaos-control questions answer [--project P] <path> <question-index> "<answer-text>" [--json]`
  - Accepts a 1-based question index and answer text.
  - Formats the answer in the project's standard blockquote format (`> <answer-text>`) beneath the target question.
  - When all open questions on the artifact have been answered, renames `## Open Questions` to `## Resolved Questions`, triggering the server's existing automatic unblock transition from `blocked` to `draft` (per [[open-questions-gui]]).
  - Uses the server's preview and update endpoints (`POST /api/p/:project/artifacts/*path/open-questions/preview` and `PUT /api/p/:project/artifacts/*path`) or dedicated question mutation handler, ensuring all write and role checks apply.

#### 3. Diagnostic & Linting Command (`kaos-control doctor` / `kaos-control lint`)

- **FR-7 (Project Linting):** `kaos-control doctor [--project P]` and alias `kaos-control lint [--project P] [--fix] [--json]`
  - Performs comprehensive health checks on the project's markdown artifacts, configuration, and directives:
    1. **Frontmatter Integrity:** Detects missing mandatory frontmatter fields (`title`, `type`, `status`, `lineage`, `created`).
    2. **Lineage & Filename Rules:** Flags broken `parent:` references (pointing to non-existent files), lineage indices that violate the monotonic index rule (§3.3 and §4.4 of spec), or files located outside their designated folder (e.g. `type: requirement` not under `lifecycle/requirements/`).
    3. **Unintended Auto-blocks:** Identifies non-standard or explanatory documents that contain an `## Open Questions` heading which triggers unintended auto-blocking.
    4. **Unparseable Questions:** Flags questions under `## Open Questions` that do not follow standard Markdown numbered or bulleted list syntax required by the question parser.
    5. **Directive Configuration Drift:** Flags manual edits in `lifecycle/config.yaml` to `allowed_write_paths` that differ from the canonical role templates generated by the wizard or directives manager (`--refresh-directives`).
  - Reports each issue categorized by severity: `ERROR` (blocks execution/indexing) or `WARNING` (style or convention drift).
- **FR-8 (Lint Auto-fix):** When `--fix` is passed:
  - Automatically corrects safely resolvable issues:
    - Renames misfiled artifacts to their convention-compliant folder if the index allows safe relocation.
    - Re-formats question list items into canonical list format.
    - Synchronizes drift in `allowed_write_paths` using the directives generator rules.
  - Unsafe issues (such as broken parents or missing mandatory titles) are reported with clear remedial instructions rather than auto-mutated.

#### 4. Dynamic Project Management (`kaos-control project`)

- **FR-9 (Project Listing):** `kaos-control project list [--json]`
  - Queries `GET /api/projects` and outputs all registered projects, showing `Name`, `Path`, and current runtime health status.
- **FR-10 (Project Registration):** `kaos-control project register <path> [--name <id>] [--json]`
  - Calls `POST /api/projects` with the target repository path.
  - Validates that the directory exists, contains a valid `lifecycle/config.yaml`, registers the project in the app's registry directory, and initializes runtime index watching without restarting the daemon.
- **FR-11 (Project Reload):** `kaos-control project reload <name> [--json]`
  - Calls `POST /api/p/:project/reload` (or the runtime project refresh endpoint) to trigger the running server to reload `lifecycle/config.yaml`, re-read agent definitions, and re-scan index caches without terminating active agent jobs or restarting the daemon process.

#### 5. Releases Inspection (`kaos-control releases show`)

- **FR-12 (Release Detail View):** `kaos-control releases show [--project P] <release-id> [--json]`
  - Calls `GET /api/p/:project/releases/{releaseID}` and `GET /api/p/:project/releases/{releaseID}/artifacts`.
  - Prints release metadata: title, target date, days remaining, status, goal, and description.
  - Groups associated artifacts by status (e.g., `done`, `in-development`, `planning`, `draft`, `blocked`).
  - Highlights open blocking items, total artifact count, and completion percentage.

#### 6. Defect Management (`kaos-control defects`)

- **FR-13 (Defects Listing):** `kaos-control defects list [--project P] [--status S] [--severity Sev] [--json]`
  - Calls `GET /api/p/:project/artifacts?type=defect` with optional status filters.
  - Prints defect path, title, status, priority, and assigned role.
- **FR-14 (Raise Defect from Agent Run):** `kaos-control defects raise [--project P] --from-run <run-id> [--title <title>] [--severity <sev>] [--json]`
  - Fetches the run result and logs from `GET /api/p/:project/agents/runs/{run_id}/result`.
  - Generates a defect artifact under `lifecycle/defects/` linking the failing run ID, target artifact, agent error output, and logs.
  - Submits the artifact through `POST /api/p/:project/artifacts`, ensuring proper lineage and index registration.

#### 7. Analytics & Usage Reporting (`kaos-control reports usage`)

- **FR-15 (Agent Usage Report):** `kaos-control reports usage [--project P] [--since <duration>] [--by-agent] [--by-model] [--json]`
  - Queries `GET /api/p/:project/reports/agent-usage?since=<duration>` (defaulting to `7d`).
  - Summarizes total runs, successful runs, failed/rate-limited runs, total cost ($ USD), prompt tokens, and completion tokens grouped by agent and model.
  - Formats monetary values with standard two-decimal currency formatting and token counts with comma thousand-separators.

#### 8. Common CLI Architecture & Behavior

- **FR-16 (Project Inference):** All subcommands infer the `--project` context if omitted:
  1. The CLI inspects the current working directory (`os.Getwd()`).
  2. Traverses upward looking for `.kaos-control.yaml` or matching against paths returned by `GET /api/projects`.
  3. If exactly one registered project matches or contains the cwd, that project is selected.
  4. If cwd is ambiguous or outside any registered project, the CLI exits with code `1` and prompts the user to specify `--project <name>`.
- **FR-17 (Authentication & Identity Precedence):** Identity is resolved following [[kaos-control-devops-cli]]:
  1. Explicit `--token <token>` or environment variable `KAOS_CONTROL_TOKEN` (Bearer token authentication).
  2. Explicit `--as <email>` (allowed for privileged loopback calls).
  3. OS username (`os/user.Current()`) matched against `linux_user:` mappings in the target project's `config.yaml`.
  4. If no identity is resolved, the CLI exits with code `3` (`exitIdentityUnresolved`) without making unauthenticated mutation attempts.
- **FR-18 (Standard Output and Exit Codes):**
  - Standard output is reserved strictly for requested data (tables or JSON).
  - Diagnostic messages, warnings, and errors are written exclusively to `os.Stderr`.
  - Conventional exit codes:
    - `0`: Success.
    - `1`: Operation failed (validation error, network failure, missing project).
    - `2`: CLI flag/usage error.
    - `3`: Identity unresolved (unmapped user, missing token).
    - `4`: Forbidden (caller lacks the required role or violates workflow gate).

### Non-Functional Requirements

- **NFR-1 (Single Binary Footprint):** CLI subcommands share the existing `kaos-control` binary and codebase (`cmd/kaos-control/`), avoiding independent helper binaries or native external tools.
- **NFR-2 (Performance):** CLI read queries (`artifacts list`, `doctor`, `releases show`) must complete in under 500ms on a warm daemon index containing up to 2,000 artifacts.
- **NFR-3 (Parity & Security):** Every mutation executed through the CLI must pass through identical authorization handlers (`auth-role-checks-mutations`) and state machine validation as the web UI; direct unvalidated writes to disk or SQLite are prohibited.
- **NFR-4 (Scriptability):** All `--json` outputs must adhere to valid JSON schemas, emit unadorned JSON to stdout, and return non-zero exit codes upon any error so they integrate reliably into shell pipelines and automated agent workflows.
- **NFR-5 (Testability):** All new subcommands must have comprehensive CLI unit tests and integration tests in `tests/`, asserting exit codes, flag handling, table rendering, JSON contracts, and permission denial paths.

## Acceptance Criteria

- [ ] `kaos-control --help` lists new subcommand families: `artifacts`, `questions`, `doctor` (and `lint`), `project`, `defects`, and `reports`.
- [ ] `kaos-control artifacts list` filters correctly by `--type`, `--status`, `--release`, and `--lineage`, printing aligned tables by default and valid JSON when `--json` is supplied.
- [ ] `kaos-control artifacts show <path>` outputs frontmatter, parent/children relationships, and run history for the specified artifact.
- [ ] `kaos-control artifacts lineage <slug>` displays the end-to-end artifact chain with correct monotonic indices and status progression.
- [ ] `kaos-control artifacts status <path> <target-status>` successfully advances artifact state when workflow gates and caller roles permit, and fails with exit code `4` when forbidden or blocked by missing plans.
- [ ] `kaos-control questions list` lists all blocked artifacts with open questions and numbered indices.
- [ ] `kaos-control questions answer <path> <index> "<text>"` writes formatted blockquote answers; once all questions are answered, the heading renames to `## Resolved Questions` and the artifact unblocks to `draft`.
- [ ] `kaos-control doctor` (or `lint`) detects missing required frontmatter, broken parents, invalid lineage indices, misplaced files, and unintended `## Open Questions` headings.
- [ ] `kaos-control lint --fix` automatically repairs safe formatting and directory placement violations without corrupting artifact bodies.
- [ ] `kaos-control project list`, `project register <path>`, and `project reload <name>` allow dynamic management and config reloading on a running daemon without restarting the server.
- [ ] `kaos-control releases show <release-id>` provides release metadata, grouped artifact statuses, open blockers, and completion percentages.
- [ ] `kaos-control defects list` and `defects raise --from-run <run-id>` allow inspecting defects and generating defect artifacts directly from failed test or QA runs.
- [ ] `kaos-control reports usage` outputs run counts, failure counts, costs, and token consumption by agent and model.
- [ ] Auto-detection of `--project` resolves the project from the current working directory, and rejects ambiguous or invalid paths gracefully.
- [ ] Authentication and identity resolution match [[kaos-control-devops-cli]], properly supporting `--token`, `KAOS_CONTROL_TOKEN`, and `linux_user` configuration mappings.
- [ ] All commands return code `0` on success, `1` on operation error, `2` on syntax error, `3` on identity failure, and `4` on role/workflow forbidden.
- [ ] `make lint` and `make test-unit` pass cleanly across all backend packages.

## Open Questions

None. All scope and interaction patterns are concrete and consistent with the established CLI and HTTP API architectures.
