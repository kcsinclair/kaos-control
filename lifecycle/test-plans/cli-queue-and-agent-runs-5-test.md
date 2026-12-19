---
title: CLI Commands for Queue Management and Agent Runs — Test Plan
type: plan-test
status: in-development
lineage: cli-queue-and-agent-runs
parent: lifecycle/requirements/cli-queue-and-agent-runs-2.md
created: "2026-12-18T23:05:00Z"
release: KC-Release6
---

# CLI Commands for Queue Management and Agent Runs — Test Plan

Covers all functional requirements (FR-1 through FR-15), non-functional requirements (NFR-1 through NFR-5), and acceptance criteria of [[cli-queue-and-agent-runs-2]], implemented by [[cli-queue-and-agent-runs-3-be]] (backend/CLI) and [[cli-queue-and-agent-runs-4-fe]] (frontend).

Tests follow the repository's established split:
1. **Go unit tests** (`make test-unit` / `go test ./... -short`) for additive server logic (`internal/queue`, `internal/git`, `internal/index`, `internal/http`), `internal/cliclient` extensions, and CLI subcommand packages (`cmd/kaos-control/queuecmd`, `cmd/kaos-control/agentscmd`) using `httptest.Server`.
2. **Build-tagged CLI integration tests** (`make test-integration` / `go test -tags integration ./tests/...`) invoking the compiled `kaos-control` binary (built once by `TestMain` in `tests/cli_init_test.go`) against a real daemon subprocess with isolated temp config/data/project directories, following the pattern in `tests/cli_devops_test.go` and [[cli-artifacts-and-project-tools-5-test]].
3. **Frontend regression checks** (`cd web && pnpm test`, `cd tests/web && pnpm test`).

Security & architecture invariants verified across milestones:
- Loopback-only local identity and strict role parity between HTTP API and CLI ([[adr-0001-no-header-based-client-ip-trust]], [[auth-role-checks-mutations]]).
- Zero direct SQLite (`queue.db` / `index.db`) access from CLI commands ([[index-is-a-cache]], NFR-3).
- Sandboxed path handling on artifact paths passed to `queue add` / `agents run` ([[filesystem-sandboxing]]).
- Bearer token and agent credential redaction across stdout, stderr, and API responses ([[secrets-handling]]).

---

## Milestone 1 — Unit Tests: Server Parity, Shared CLI Helpers, and Subcommand Packages

### Description

Verify all unit-level building blocks from [[cli-queue-and-agent-runs-3-be]] Milestones 1–4 in fast, deterministic tests before end-to-end integration coverage.

### Files to change

- **`internal/queue/store_test.go`** (verify/extend)
  - `ListJobs` returns active jobs (`running`, `pending` ordered by `position ASC`) ahead of terminal jobs, accurately applies `project`, `state`, and `limit` filters, and returns >10 terminal jobs when requested.
- **`internal/git/git_test.go`** (verify/extend)
  - `CommitsBetween` returns commits authored inside `[since, until]`, excludes earlier/later commits, and filters by `authorEmail` when specified.
- **`internal/http/queue_test.go`** & **`internal/http/agents_test.go`** (verify/extend)
  - `GET /api/queue/jobs` filters by `project`, `state`, `limit`, normalises empty result to `[]`, and returns `400` on invalid `state` or negative `limit`.
  - `POST /api/queue/pause` accepts optional `{"reason": "..."}` (defaulting to `"manual"` when empty), enforces `product-owner`/`devops` (`403` otherwise), and broadcasts `queue.paused` with both `reason` and `pause_reason`.
  - `POST /api/queue` (`handleEnqueue`) includes required roles in `403` message.
  - `GET /api/p/{project}/agents/runs` honours `target_path`, `status`, and `limit` simultaneously and returns `[]` rather than `null`.
  - `GET /api/p/{project}/agents/runs/{run_id}` returns additive `commits` array.
  - `POST /api/p/{project}/agents/runs/{run_id}/kill` enforces `product-owner` or the run's agent roles (`403` for unauthorised user, `404` for unknown `run_id`).
- **`internal/cliclient/cliclient_test.go`** (verify/extend)
  - `DialWS` connects over `ws://`, sends `Authorization: Bearer` or `X-Kaos-Local-User`, passes origin validation, and never leaks tokens in errors.
  - `SelectProjectOptional` returns `(nil, nil, ExitOK)` outside registered projects when `--project` is omitted, and exits `1` when explicit `--project` is unknown.
  - `FormatDuration`, `FormatLocalTime`, `FormatCostUSD`, and `EscapeArtifactPath` cover edge cases (zero, small cost `$0.042`, large cost `$1.25`, paths with spaces).
- **`cmd/kaos-control/queuecmd/queuecmd_test.go`** & **`cmd/kaos-control/agentscmd/agentscmd_test.go`** (verify/extend)
  - Argument parsing, trailing flags, invalid flags/args → exit `2`, `--help` → exit `0`.
  - `queue add` type-to-agent mapping across all 8 canonical types including `defect` assignee-role resolution, plus unknown type exit `1`.
  - `agents log` human formatter strips NDJSON wrappers for Claude stream-json, Gemini CLI (`agy`), Codex CLI, and OpenAI-compatible logs while preserving readable assistant text and tool call summaries; `--raw` outputs verbatim; mock WS test verifies `--follow` streams `agent.progress` and stops on `agent.finished`/`agent.failed`.

### Acceptance criteria

- [ ] All unit tests pass under `make test-unit` (`go test ./... -short`).
- [ ] `make lint` (`go vet` + `staticcheck`) passes with zero warnings.

---

## Milestone 2 — CLI Integration Tests: Help, Project Inference, Authentication, and Exit Codes

### Description

Create the build-tagged integration test file `tests/cli_queue_agents_test.go` (`//go:build integration`, package `cli_test`) launching a real `kaos-control` daemon subprocess with isolated temp config/data/project directories, a real local git repository, deterministic `shell-stub` agents (one fast-completing stub and one long-running/streaming stub), and seeded users (`product-owner` + `devops` user, `analyst`-only user, `qa`-only user, and an unmapped OS user) to verify FR-13, FR-14, FR-15, NFR-3, and NFR-4.

### Files to change

- **New** `tests/cli_queue_agents_test.go`
  - Shared isolated daemon harness helper (reusing `freePort` and binary path from `tests/cli_init_test.go`/`tests/cli_devops_test.go`).
  - **Help discovery:** `kaos-control --help` lists `queue` and `agents`; `kaos-control queue --help`, `kaos-control agents --help`, and every subcommand's `--help` exit `0`.
  - **Project auto-detection (FR-13):**
    - Running `agents list` from a nested subdirectory of a registered project resolves the project automatically.
    - Running from a directory containing `.kaos-control.yaml` resolves the project.
    - Running `agents list` or `queue add` outside any registered project without `--project` exits `1` with actionable error on stderr.
    - Running when cwd matches multiple registered projects exits `1` (ambiguous).
  - **Authentication precedence & token hygiene (FR-14):**
    - `--token` and `KAOS_CONTROL_TOKEN` authenticate cleanly; the literal token string never appears in stdout or stderr.
    - `--as <email>` authenticates over loopback and remains subject to server-side role enforcement.
    - Mapped OS user (`linux_user` bound to `os/user.Current().Username`) authenticates over loopback without a token.
    - Unmapped OS user with no token/`--as` exits `3` (`ExitIdentityUnresolved`) without mutating server state.
  - **Exit codes & stdout/stderr separation (FR-15, NFR-4):**
    - Unknown flag or missing positional arg exits `2` with usage on stderr and empty stdout.
    - Every subcommand's `--json` output parses strictly with `json.Unmarshal` on stdout with zero ANSI escape sequences or diagnostic prose mixed in.

### Acceptance criteria

- [ ] All help, project detection, authentication precedence, token redaction, and exit-code (`0`/`1`/`2`/`3`/`4`) tests pass under `go test -tags integration ./tests/... -run TestCLIQueueAgents`.

---

## Milestone 3 — CLI Integration Tests: `queue` Subcommands (FR-1 through FR-6)

### Description

Exercise every `kaos-control queue` subcommand end-to-end against the live daemon, verifying table formatting, JSON contracts, duplicate suppression, role enforcement, and pause/resume behaviour.

### Files to change

- **`tests/cli_queue_agents_test.go`** (extend)
  - **`queue pause` & `queue resume` (FR-5, FR-6):**
    - Unauthorised caller (`analyst`-only user) running `queue pause` or `queue resume` exits `4` with required role on stderr.
    - Authorised caller (`product-owner` or `devops`) pauses with `--reason "maintenance window"` (exit `0`), verifies `queue status` and `queue status --json` report `Paused` and `"maintenance window"`, then runs `queue resume` (exit `0`) and verifies `queue status` reports `Active`.
  - **`queue add` (FR-3):**
    - Keep queue paused during enqueue assertions so jobs stay deterministic in `pending` state.
    - Test default agent resolution for each canonical artifact type: `idea` → `requirements-analyst`, `requirement` → `planning-analyst`, `plan-backend` → `backend-developer`, `plan-frontend` → `frontend-developer`, `plan-test` → `test-developer`, `test` → `qa`, `doc` → `tech-writer`, and `defect` (assigned to `frontend-developer` role) → `frontend-developer`.
    - Test explicit `--agent <name>` override succeeds (exit `0`) and returns job ID + position (table + `--json`).
    - Test unmapped artifact type (e.g. `prototype` with no `--agent`) exits `1` prompting `--agent`.
    - Test duplicate enqueue on an artifact that already has an active job exits `1` with duplicate warning on stderr.
    - Test unauthorised role (`qa`-only user trying to enqueue `backend-developer`) exits `4` with required role on stderr.
  - **`queue list` (FR-2):**
    - Verify table output contains all required columns (`ID`, `Pos`, `Project`, `Agent`, `Artifact`, `State`, `Reason`, `Enqueued`, `Started`, `Finished`) with local timestamps.
    - Verify `--project`, `--state pending`, `--state cancelled`, and `--limit` filters in both table and `--json` modes (including >10 terminal jobs to verify `GET /api/queue/jobs` does not truncate at 10).
    - Verify invalid `--state bogus` exits `2`.
  - **`queue status` (FR-1):**
    - Verify table output reports Active/Paused state, pause reason/auto-resume time, running job details (when a `shell-stub` job is executing), and overall + project-scoped pending counts.
    - Verify `--json` outputs the raw queue snapshot object.
  - **`queue cancel` (FR-4):**
    - Non-enqueuer without `product-owner` role attempting to cancel another user's pending job exits `4`.
    - Enqueuer or `product-owner` cancelling a pending job exits `0` and transitions job to `cancelled`.
    - Cancelling a currently running job exits `1` and stderr suggests `kaos-control agents kill`.
    - Cancelling an unknown job ID exits `1`.

### Acceptance criteria

- [ ] All `queue status`, `list`, `add`, `cancel`, `pause`, and `resume` integration scenarios pass under `go test -tags integration ./tests/...`.
- [ ] Every mutation is reflected in subsequent HTTP API queries (`GET /api/queue`, `GET /api/queue/jobs`) without touching `queue.db` directly from the CLI.

---

## Milestone 4 — CLI Integration Tests: `agents` Subcommands & Live Log Streaming (FR-7 through FR-12)

### Description

Exercise every `kaos-control agents` subcommand end-to-end against the live daemon, including live WebSocket log streaming (`--follow`) and process termination (`kill`).

### Files to change

- **`tests/cli_queue_agents_test.go`** (extend)
  - **`agents list` (FR-7):**
    - Seed approved artifacts so `ready_count > 0`, and mark one agent as failed over (via provider switch or test config).
    - Verify `agents list` prints `Name`, `Roles`, `Driver`, `Provider`, `Model`, `Ready Count`, `Active Status`, displays `(failover)` on the failed-over agent, and `--json` returns the agent summary array with zero secret fields (`auth_token` absent).
  - **`agents run` (FR-8):**
    - Authorised caller starts an immediate `shell-stub` run on an approved artifact; exits `0` and outputs `run_id` (text + `--json`).
    - Unauthorised role exits `4`.
    - Lineage lock conflict (second run on same lineage while first is running, or held lock via `/api/p/:project/locks`) exits `1` reporting the lock holder.
    - Concurrency limit reached (`max_concurrent_agents: 1` while a long-running stub is active) exits `1` and suggests `kaos-control queue add`.
  - **`agents runs` (FR-9):**
    - Seed completed, failed, and killed run records (with cost, model, tokens) across two target paths.
    - Verify `agents runs` prints `Run ID`, `Agent`, `Target Artifact`, `Status`, `Duration`, `Cost ($)` (e.g. `$0.042`), `Model`, and `Started`.
    - Verify `--status`, `--target`, `--limit`, and combined `--target` + `--status` + `--limit` filters in table and `--json` modes.
  - **`agents show` (FR-10):**
    - Seed/run a finished agent that has: token/cost metrics + TTFT, `artifacts_produced`, a git commit authored during the run window in the project repo, a `denied_tool_calls` entry (`tool_name`, `command`, `path`, `rule`), and a log file with a structured result line.
    - Verify `agents show <run-id>` displays all six required sections (metadata, model/token usage, produced artifacts, git commits with SHA + message, tool denials, and parsed result summary), and `--json` emits structured `{run, result, commits}`.
  - **`agents log` (FR-11):**
    - For a completed run whose log contains Claude-style NDJSON (`{"type":"assistant",...}`, `{"type":"result",...}`): verify default `agents log <run-id>` outputs clean readable assistant text/tool usage without raw JSON wrapper clutter; `--raw` outputs the verbatim NDJSON lines; `--json` outputs valid JSON.
    - For a live `shell-stub` run that emits several lines spaced ~100ms apart and then exits: start `kaos-control agents log <run-id> --follow` (and `-f`) while status is `running`, verify streamed output arrives live over WebSocket and the command exits `0` automatically once `agent.finished` is emitted.
  - **`agents kill` (FR-12):**
    - Start a long-running `shell-stub` agent (e.g. `sleep 30`).
    - Verify an unauthorised user (`qa`-only) running `agents kill <run-id>` exits `4` and the run remains `running`.
    - Verify an authorised user (`product-owner` or the agent's role) running `agents kill <run-id>` exits `0`, terminates the process promptly, and follow-up `agents show <run-id> --json` reports `status: "killed"`.

### Acceptance criteria

- [ ] All `agents list`, `run`, `runs`, `show`, `log` (default, `--raw`, `--json`, `--follow`/`-f`), and `kill` integration scenarios pass deterministically with no flakiness or zombie processes.

---

## Milestone 5 — Performance Target (NFR-2), Companion Test Artifact, and Full Verification

### Description

Verify the `< 300ms` loopback query latency target (NFR-2), run all Go and frontend verification suites, and author the companion `lifecycle/tests/` artifact documenting what the test suite covers.

### Files to change

- **`tests/cli_queue_agents_test.go`** (extend)
  - Add `TestCLIQueueAgents_LoopbackLatency`: against a warm daemon with populated queue jobs and agent runs, assert that `queue status --json`, `queue list --json`, `agents list --json`, and `agents runs --json` each complete in `< 300ms` on loopback (NFR-2).
- **New** `lifecycle/tests/cli-queue-and-agent-runs-6-test.md` (authored by `test-developer` upon completing implementation)
  - Required frontmatter (`title`, `type: test`, `status: draft`, `lineage: cli-queue-and-agent-runs`, `parent: lifecycle/test-plans/cli-queue-and-agent-runs-5-test.md`, `created: <RFC3339>`), summarising all covered scenarios and linking to `tests/cli_queue_agents_test.go`, `cmd/kaos-control/queuecmd/queuecmd_test.go`, `cmd/kaos-control/agentscmd/agentscmd_test.go`, and frontend specs.

### Acceptance criteria

- [ ] `queue status`, `queue list`, `agents list`, and `agents runs` each complete in `< 300ms` on loopback (NFR-2).
- [ ] `make lint` passes with zero warnings.
- [ ] `make test-unit` passes cleanly.
- [ ] `make test-integration` passes cleanly (including existing `tests/cli_devops_test.go` and `tests/cli_releases_rehydrate_test.go`).
- [ ] `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm test && pnpm build` and `cd tests/web && pnpm test` pass cleanly (verifying [[cli-queue-and-agent-runs-4-fe]]).
- [ ] Companion `type: test` artifact `lifecycle/tests/cli-queue-and-agent-runs-6-test.md` exists and links to all new test files.
