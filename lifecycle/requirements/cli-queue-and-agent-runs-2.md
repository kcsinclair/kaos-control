---
title: CLI Commands for Queue Management and Agent Runs
type: requirement
status: blocked
lineage: cli-queue-and-agent-runs
created: "2026-12-16T14:30:00Z"
priority: normal
parent: lifecycle/ideas/cli-queue-and-agent-runs.md
labels:
    - queue
    - agent
    - tooling
    - go
    - cli
release: KC-Release6
assignees:
    - role: product-owner
      who: agent
---

# CLI Commands for Queue Management and Agent Runs

Parent: [[cli-queue-and-agent-runs]].
Relates to: [[kaos-control-devops-cli]], [[cli-artifacts-and-project-tools]], [[project-queue-view]], [[agent-rate-limit-queue]], [[agent-switchover-and-failover]], [[auth-role-checks-mutations]].

## Problem

When developers, operators, or mediated AI coding agents (such as Claude Code) work within a kaos-control project terminal, there is no sanctioned command-line interface to inspect or manipulate the work queue, nor to trigger, inspect, or manage agent runs. Currently, initiating or monitoring agent execution requires either:
1. Opening the web UI to click the "Queue Work" button or trigger agent runs from the Agents modal;
2. Directly issuing HTTP API requests with manual Bearer tokens or loopback identity headers using `curl`; or
3. Bypassing server validation completely by reading and writing raw SQLite rows in `~/.kaos-control/data/queue.db` or inspecting log files on disk.

Directly mutating SQLite bypasses role checks, state validation, duplicate-active job guards, and WebSocket broadcast events. Furthermore, inspecting whether an agent has finished or why a job failed requires manual database queries and parsing log streams. A dedicated CLI subcommand group within the single `kaos-control` binary is needed so that terminal users and autonomous agents can manage queue jobs and agent executions safely through the running daemon's validated API.

## Goals / Non-goals

### Goals

1. **Queue Management CLI Subcommands (`kaos-control queue ...`):**
   - Inspect queue status (whether paused, auto-resume deadlines, and currently running job).
   - List queue jobs with optional filters (by project and state), displaying position, agent, artifact, state, reason, and timestamps.
   - Enqueue new work (`queue add`), automatically resolving the default agent for the artifact type or accepting an explicit agent override.
   - Cancel pending jobs (`queue cancel`).
   - Pause (`queue pause`) and resume (`queue resume`) queue dispatching.
2. **Agent Execution CLI Subcommands (`kaos-control agents ...`):**
   - List configured agents for a project, showing their roles, driver, provider, model, and ready artifact counts (`agents list`).
   - Start an immediate agent run on an approved artifact, bypassing the queue (`agents run`).
   - List recent agent runs with status, execution duration, and token cost (`agents runs`).
   - View detailed metadata and outputs of a specific run (`agents show`).
   - Stream or inspect run logs in human-readable plain text without raw NDJSON clutter (`agents log [--follow]`).
   - Terminate an active agent run gracefully via SIGTERM/SIGKILL (`agents kill`).
3. **Loopback Server Mediation & Strict Parity:** Route all commands through the daemon's HTTP API over loopback (`/api/queue`, `/api/p/:project/agents/...`), guaranteeing that role-based permissions, workflow gates, duplicate suppression, and WebSocket notifications match the web UI exactly.
4. **Unified Identity Resolution:** Support the same authentication resolution hierarchy proven in [[kaos-control-devops-cli]] and [[cli-artifacts-and-project-tools]]: explicit `--token` / `KAOS_CONTROL_TOKEN`, loopback `X-Kaos-Local-User` mapped from the OS user (`os/user.Current()`) via `linux_user` bindings in `config.yaml`, or explicit `--as <email>`.
5. **Human and Machine Readability:** Default to clean, formatted terminal tables for humans, with a `--json` flag on all commands for scripts, CI pipelines, and agent tool execution.
6. **Project Context Inference:** Auto-detect the target project from the current working directory or accept an explicit `--project <name>` flag.

### Non-goals

- **Artifact Frontmatter & Question Tools:** Querying artifacts, status transitions, open questions, linting, and release inspection are owned by [[cli-artifacts-and-project-tools]].
- **DevOps Pipeline Automation:** Triggering pipeline definitions and viewing CI logs is owned by [[kaos-control-devops-cli]].
- **Direct Database Manipulation:** The CLI must not connect directly to `queue.db` or `index.db` to read or write state while the daemon is running.
- **Interactive Terminal UI:** Fullscreen TUI/ncurses interfaces are out of scope; commands follow standard UNIX CLI conventions.

## Detailed Requirements

### Architecture-Breaking Requirements

None.

The architecture summary and existing ADRs mandate:
1. **Single self-contained binary:** The new subcommands are compiled directly into `cmd/kaos-control/` as `queuecmd` and `agentcmd` (or combined), maintaining [[adr-0004-embedded-spa-single-binary]] and [[adr-0003-pure-go-sqlite-index]] without external binaries or cgo.
2. **Local filesystem is source of truth & Index is a cache:** All run results and artifact status transitions initiated by the CLI pass through daemon handlers that update markdown artifacts on disk first, synchronize the SQLite cache, and broadcast WebSocket notifications per [[index-is-a-cache]].
3. **Mediated security and trusted identity:** CLI actions execute via HTTP loopback calls passing either a bearer token or `X-Kaos-Local-User` (validated via loopback origin checks per [[adr-0001-no-header-based-client-ip-trust]] and [[adr-0006-mediated-agent-driver-permission-model]]).
4. **Queue & Dispatcher Integrity:** Enqueueing, pausing, and cancelling jobs via the daemon API ensures atomic duplicate suppression (`ErrDuplicateActive`), concurrency bounds, and lineage locking.

### Functional Requirements

#### 1. Queue Subcommand Group (`kaos-control queue`)

- **FR-1 (Queue Status):** `kaos-control queue status [--project P] [--json]`
  - Queries `GET /api/queue`.
  - In table mode, displays:
    - Queue dispatch state: `Active` or `Paused`.
    - If paused: pause reason and auto-resume time (`paused_until`), if scheduled.
    - Currently running job (if any): Job ID, project, agent, artifact path, started time, and elapsed duration.
    - Counts of pending jobs (overall and scoped to the active project if `--project` is resolved).
  - In `--json` mode, outputs the raw JSON state snapshot object.
- **FR-2 (Queue Listing):** `kaos-control queue list [--project P] [--state pending|running|failed|completed|skipped|cancelled] [--limit N] [--json]`
  - Queries `GET /api/queue` (or filtered queue endpoint).
  - Filters by `--project` (matching the job's `project` attribute) and `--state` if specified.
  - In table mode, prints columns: `ID`, `Pos`, `Project`, `Agent`, `Artifact`, `State`, `Reason`, `Enqueued`, `Started`, `Finished`.
  - Timestamps are formatted in local human-readable time (e.g. `2026-12-16 08:35:10`).
  - In `--json` mode, outputs an array of matching job objects.
- **FR-3 (Queue Add):** `kaos-control queue add [--project P] <artifact-path> [--agent <name>] [--json]`
  - Resolves the project from `--project` or working directory.
  - If `--agent` is omitted:
    - Reads the artifact frontmatter `type` (and `assignees` if type is `defect`) via `GET /api/p/:project/artifacts/*path`.
    - Applies canonical type-to-agent mapping:
      - `idea` → `requirements-analyst`
      - `ticket` / `requirement` → `planning-analyst`
      - `plan-backend` → `backend-developer`
      - `plan-frontend` → `frontend-developer`
      - `plan-test` → `test-developer`
      - `test` → `qa`
      - `doc` → `tech-writer`
      - `defect` → matches first assignee role against configured agents' roles.
    - If no mapping exists, exits with code `1` and prompts the user to specify `--agent <name>`.
  - Calls `POST /api/queue` with `{"project": "<project>", "artifact_path": "<artifact-path>", "agent": "<agent>"}`.
  - On success (HTTP 201), prints the assigned job ID and queue position.
  - On conflict (HTTP 409 / duplicate active job), prints a helpful error message stating an active job already exists and exits with code `1`.
  - On permission failure (HTTP 403), outputs the required role and exits with code `4`.
- **FR-4 (Queue Cancel):** `kaos-control queue cancel <job-id> [--json]`
  - Calls `DELETE /api/queue/{id}`.
  - Enforces permissions: caller must be the user who enqueued the job or hold the `product-owner` role.
  - On success (HTTP 204), prints confirmation that job `<job-id>` was cancelled.
  - If the job is already running (HTTP 409), reports that running jobs cannot be cancelled (suggesting `kaos-control agents kill <run-id>`) and exits with code `1`.
  - If not found (HTTP 404), prints error and exits with code `1`.
- **FR-5 (Queue Pause):** `kaos-control queue pause [--reason "text"] [--json]`
  - Calls `POST /api/queue/pause` with optional reason payload.
  - Requires `product-owner` or `devops` role; fails with code `4` if unauthorized.
  - Prints confirmation that the queue has been paused.
- **FR-6 (Queue Resume):** `kaos-control queue resume [--json]`
  - Calls `POST /api/queue/resume`.
  - Requires `product-owner` or `devops` role; fails with code `4` if unauthorized.
  - Clears both manual and rate-limit pauses, and prints confirmation that dispatching has resumed.

#### 2. Agents Subcommand Group (`kaos-control agents`)

- **FR-7 (Agents Listing):** `kaos-control agents list [--project P] [--json]`
  - Calls `GET /api/p/:project/agents`.
  - In table mode, prints columns: `Name`, `Roles`, `Driver`, `Provider`, `Model`, `Ready Count`, `Active Status`.
  - If an agent is currently failed over, indicates `(failover)` next to the provider/model.
  - In `--json` mode, outputs the JSON array of agent summaries.
- **FR-8 (Agent Immediate Run):** `kaos-control agents run [--project P] <agent> <artifact-path> [--role <role>] [--json]`
  - Starts an agent run immediately without queueing, calling `POST /api/p/:project/agents/:name/run` with payload `{"target_path": "<artifact-path>", "role": "<role>"}`.
  - Requires the caller to hold `product-owner` or one of the agent's configured roles.
  - On success (HTTP 202), outputs the generated `run_id`.
  - If agent concurrency limit is reached (HTTP 503 / `busy`), notifies the user and suggests queueing via `kaos-control queue add`.
  - If target lineage is locked (HTTP 409 / conflict), reports the conflicting lock holder.
- **FR-9 (Agent Runs Listing):** `kaos-control agents runs [--project P] [--status running|done|failed|killed] [--target <path>] [--limit N] [--json]`
  - Calls `GET /api/p/:project/agents/runs` with optional query parameters (`?status=`, `?target_path=`, `?limit=`, defaulting to limit 20).
  - In table mode, prints: `Run ID`, `Agent`, `Target Artifact`, `Status`, `Duration`, `Cost ($)`, `Model`, `Started`.
  - Duration is formatted in seconds/minutes (e.g. `1m 24s`).
  - Cost is formatted in USD with standard decimal notation (e.g. `$0.042`).
  - In `--json` mode, outputs the array of run records.
- **FR-10 (Agent Run Show):** `kaos-control agents show [--project P] <run-id> [--json]`
  - Calls `GET /api/p/:project/agents/runs/{run_id}` and `GET /api/p/:project/agents/runs/{run_id}/result`.
  - Displays:
    - Run metadata: Run ID, agent name, role, target path, status, exit code, failure reason, started/finished timestamps, duration.
    - Model & Token usage: Primary model, total cost (USD), input tokens, cache read/write tokens, output tokens, TTFT (ms).
    - Produced artifacts: List of lifecycle artifacts created or updated during the run.
    - Associated Git commits: Commit hashes and commit messages made by the run.
    - Tool denials: Summary of any denied tool calls (command, path, rule).
    - Result summary: The parsed result text or terminal error message from the driver result line.
- **FR-11 (Agent Run Log):** `kaos-control agents log [--project P] <run-id> [--follow] [--raw] [--json]`
  - Fetches the run log from `GET /api/p/:project/agents/runs/{run_id}/log`.
  - By default, formats the log stream for human readability:
    - Formats assistant text and tool use cleanly.
    - Strips noisy raw NDJSON wrapper syntax (`{"type":"assistant",...}`).
  - If `--raw` is specified, prints the raw log file verbatim.
  - If `--follow` (or `-f`) is specified on an active run (`status: running`):
    - Subscribes to the daemon's WebSocket feed (`GET /api/p/:project/ws`) filtering on `run_id` and streams incoming `agent.progress` lines until the run emits `agent.finished` or `agent.failed`.
- **FR-12 (Agent Run Kill):** `kaos-control agents kill [--project P] <run-id> [--json]`
  - Calls `POST /api/p/:project/agents/runs/{run_id}/kill`.
  - Sends SIGTERM (and subsequent SIGKILL) to the running agent process and marks the run status as `killed`.
  - Requires `product-owner` or an authorized agent role; fails with code `4` if unauthorized.
  - Prints confirmation on success.

#### 3. Common CLI Identity, Configuration & Output Handling

- **FR-13 (Project Auto-Detection):** If `--project` is omitted:
  1. Inspects working directory (`os.Getwd()`).
  2. Traverses parent directories to locate `.kaos-control.yaml` or matches against root paths returned by `GET /api/projects`.
  3. If exactly one registered project matches, uses it.
  4. If cwd is outside any registered project or ambiguous, prints an error and exits with code `1`.
- **FR-14 (Authentication Resolution Precedence):**
  1. Explicit `--token <token>` or environment variable `KAOS_CONTROL_TOKEN`.
  2. Explicit `--as <email>` (for privileged loopback calls).
  3. OS username (`os/user.Current()`) matched against `linux_user:` bindings in the target project's `config.yaml`, sent via `X-Kaos-Local-User` header.
  4. If unauthenticated, exits with code `3` (`exitIdentityUnresolved`).
- **FR-15 (Exit Codes & Stderr Separation):**
  - Data output (tables or JSON) is emitted strictly to `stdout`.
  - Errors and log progress are emitted strictly to `stderr`.
  - Conventional exit codes:
    - `0`: Success.
    - `1`: Operation error (not found, network failure, duplicate job, invalid argument).
    - `2`: CLI flag or syntax error.
    - `3`: Identity unresolved (unauthenticated / unmapped Linux user).
    - `4`: Forbidden (caller lacks the required role or gate check failed).

### Non-Functional Requirements

- **NFR-1 (Single Binary Footprint):** Implemented in Go and compiled directly into `cmd/kaos-control` alongside `devops` and existing server commands.
- **NFR-2 (Performance):** CLI commands executing queries (`queue list`, `queue status`, `agents list`, `agents runs`) must respond in under 300ms on loopback.
- **NFR-3 (Strict Security Parity):** Mutations must not bypass server-side role checks, rate-limit safeguards, or lineage locking. Direct writes to `queue.db` are prohibited.
- **NFR-4 (Scriptability):** `--json` output must always be valid, parseable JSON on `stdout` without decorative ANSI escapes or logging wrappers, ensuring reliable integration into shell scripts and agent loops.
- **NFR-5 (Testability):** All subcommands must include unit tests for argument parsing and formatting, plus integration tests against a test HTTP server verifying headers, query parameters, payload encoding, and exit codes.

## Acceptance Criteria

- [ ] `kaos-control queue --help` and `kaos-control agents --help` display available subcommands and flags.
- [ ] `kaos-control queue status` reports dispatch state (active/paused), reason, auto-resume time, and active running job details.
- [ ] `kaos-control queue list` displays queued jobs with position, project, agent, artifact path, state, reason, and timestamps; supports `--state` and `--project` filtering.
- [ ] `kaos-control queue add <path>` infers default agent from artifact type and adds the job with position; handles explicit `--agent` override.
- [ ] `kaos-control queue add` returns exit code `1` with a duplicate warning when an active job for the artifact already exists.
- [ ] `kaos-control queue cancel <id>` cancels a pending job and returns exit code `1` when attempting to cancel a running job.
- [ ] `kaos-control queue pause` and `kaos-control queue resume` pause and unpause queue dispatching, returning exit code `4` if caller lacks `product-owner` or `devops` role.
- [ ] `kaos-control agents list` displays agent roster, roles, driver, active model/provider, failover state, and ready counts.
- [ ] `kaos-control agents run <agent> <path>` starts an immediate run, returning `run_id` on success, exit code `1` on lineage lock conflict, and exit code `4` on insufficient role.
- [ ] `kaos-control agents runs` displays recent runs with duration, cost, model, and status; supports `--limit`, `--status`, and `--target` filters.
- [ ] `kaos-control agents show <run-id>` shows run metadata, cost, token metrics, artifacts produced, Git commits, tool denials, and parsed result text.
- [ ] `kaos-control agents log <run-id>` displays readable formatted log text; `--raw` outputs verbatim NDJSON.
- [ ] `kaos-control agents log <run-id> --follow` streams live progress updates via WebSocket for running agents until terminal status.
- [ ] `kaos-control agents kill <run-id>` terminates an active agent run and marks it killed.
- [ ] Auto-detection of `--project` resolves correctly from current working directory or errors when ambiguous.
- [ ] Authentication resolves `--token`, `KAOS_CONTROL_TOKEN`, `--as`, and OS user mapping (`linux_user`), exiting with code `3` when unresolved.
- [ ] All subcommands support `--json` emitting clean, parseable JSON to `stdout`.
- [ ] Exit codes `0`, `1`, `2`, `3`, `4` conform to specification.
- [ ] `make lint` and `make test-unit` pass cleanly.

## Open Questions

None. All interfaces and requirements align with the existing daemon API and CLI architecture.
