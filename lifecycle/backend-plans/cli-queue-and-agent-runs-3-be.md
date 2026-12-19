---
title: CLI Commands for Queue Management and Agent Runs — Backend Plan
type: plan-backend
status: in-development
lineage: cli-queue-and-agent-runs
parent: lifecycle/requirements/cli-queue-and-agent-runs-2.md
created: "2026-12-18T23:05:00Z"
release: KC-Release6
---

# CLI Commands for Queue Management and Agent Runs — Backend Plan

Implements the server-side API parity enhancements, shared CLI WebSocket/formatting utilities, and the `kaos-control queue` and `kaos-control agents` CLI subcommand groups specified in [[cli-queue-and-agent-runs-2]].

Cross-linked plans:
- Frontend plan: [[cli-queue-and-agent-runs-4-fe]]
- Test plan: [[cli-queue-and-agent-runs-5-test]]
- Related lineages: [[kaos-control-devops-cli]], [[cli-artifacts-and-project-tools]], [[project-queue-view]], [[agent-rate-limit-queue]], [[agent-switchover-and-failover]], [[auth-role-checks-mutations]].

## Architecture Conformance

All work conforms to `lifecycle/architecture/architecture-summary.md`, `modular-monolith.md`, and `go-vue.md`:

- **Single self-contained binary** ([[adr-0003-pure-go-sqlite-index]], [[adr-0004-embedded-spa-single-binary]]): The new `queuecmd` and `agentscmd` packages compile directly into `cmd/kaos-control` using only stdlib and existing module dependencies (`github.com/coder/websocket`, pure-Go SQLite) with zero cgo or external binaries.
- **Disk is authoritative; index is a cache** ([[index-is-a-cache]]): Every queue mutation, agent run trigger, and kill request routes through the running daemon's HTTP/WebSocket API over loopback. The CLI never opens `queue.db` or `index.db` directly.
- **Sandboxed filesystem access** ([[filesystem-sandboxing]]): Artifact paths passed to `queue add` and `agents run` are validated and resolved server-side through `internal/sandbox.Resolve`, preserving fail-closed path confinement.
- **Mediated agent security & trusted loopback identity** ([[adr-0001-no-header-based-client-ip-trust]], [[adr-0006-mediated-agent-driver-permission-model]], [[secrets-handling]]): CLI requests authenticate via `Authorization: Bearer <token>` or loopback-only `X-Kaos-Local-User: <email>`. Bearer tokens and agent credentials are never logged, echoed, or included in API/CLI responses. Server handlers enforce identical role checks, lineage locking, concurrency limits, and duplicate-active guards for CLI and web UI callers alike.

No architecture-breaking requirements or new ADRs are required.

---

## Milestone 1 — Additive Server-Side Queue & Agent API Parity (`internal/queue`, `internal/git`, `internal/index`, `internal/http`)

### Description

Close the small server-side gaps between the existing HTTP handlers and the CLI requirements (FR-2, FR-3, FR-5, FR-9, FR-10, FR-12) in a strictly backwards-compatible manner so existing web UI callers continue working unchanged (synchronised with [[cli-queue-and-agent-runs-4-fe]] Milestone 1):

1. **Filtered queue job listing (FR-2):**
   - Add `Store.ListJobs(project string, state JobState, limit int) ([]*Job, error)` in `internal/queue/store.go` and `Dispatcher.ListJobs(...)` in `internal/queue/dispatcher.go`. When `state == ""`, return jobs ordered with active jobs first (`running`, then `pending` by `position ASC`) followed by terminal jobs (`COALESCE(finished_at, enqueued_at) DESC`). Apply optional `project` equality filter, optional `state` filter, and optional `limit` (`> 0`).
   - Add `GET /api/queue/jobs` (`handleListQueueJobs`) in `internal/http/queue.go` accepting optional `?project=`, `?state=`, and `?limit=`. Validate `state` against the six `queue.JobState` constants (`pending`, `running`, `completed`, `failed`, `skipped`, `cancelled`) and `limit >= 0`, returning `400 Bad Request` on invalid input. Return `200 OK` with `{"jobs": jobs}` (normalising nil slices to `[]`). Leave `GET /api/queue` (`StateSnapshot`) untouched for existing SPA callers.
2. **Custom pause reason & WS event parity (FR-5):**
   - Update `handlePauseQueue` (`POST /api/queue/pause` in `internal/http/queue.go`) to optionally decode JSON `{"reason": "..."}`. When the body is empty, `null`, or `strings.TrimSpace(reason) == ""`, default to `"manual"` (preserving existing web UI behaviour). Pass the resolved reason to `s.queue.Pause(reason)`.
   - In `Dispatcher.Pause(reason)` (`internal/queue/dispatcher.go`), broadcast `map[string]any{"reason": reason, "pause_reason": reason, "manual": true}` on `queue.paused` so both existing Go tests inspecting `"reason"` and the Vue SPA reading `"pause_reason"` observe custom CLI pause reasons immediately.
3. **Thread-safe project lookup & required-role reporting in `handleEnqueue` (FR-3):**
   - Replace `s.projects[req.Project]` with `s.GetProject(req.Project)` in `internal/http/queue.go` to match the mutex-protected server accessor.
   - Format the `403 Forbidden` message using `"role required: " + strings.Join(allowed, ",")` (matching `requireRole` in `internal/http/permissions.go`) so `kaos-control queue add` outputs the required role on permission failure.
4. **Combined filter support in `handleListAgentRuns` (FR-9):**
   - Add `Index.ListAgentRunsFiltered(status, targetPath string, limit int) ([]*AgentRunRow, error)` in `internal/index/index.go` and `Manager.ListRunsFiltered(status, targetPath string, limit int)` in `internal/agent/agent.go` so `GET /api/p/{project}/agents/runs` applies `status`, `target_path`, and `limit` together rather than dropping `status`/`limit` when `target_path` is set.
   - Normalise nil `runs` slices to `[]*index.AgentRunRow{}` so JSON always encodes `[]`.
5. **Associated Git commits in `handleGetAgentRun` (FR-10):**
   - Add `Repo.CommitsBetween(since, until time.Time, authorEmail string) ([]*CommitInfo, error)` in `internal/git/git.go`: walks commits from `HEAD` whose author timestamp falls within `[since, until]` (with a small 1-second boundary tolerance for filesystem/commit clock rounding), optionally filtering by case-insensitive `c.Author.Email == authorEmail` when `authorEmail != ""`.
   - In `handleGetAgentRun` (`GET /api/p/{project}/agents/runs/{run_id}`), compute `commits` when `p.Git != nil`: use `run.StartedAt` to `finishedAt` (or `time.Now()` if still running) and look up `agentCfg.GitIdentity.Email` (if configured). Include `"commits": commits` (always `[]` when empty or non-git) alongside `"run": run` in the JSON response.
6. **Role enforcement & graceful termination in `handleKillAgentRun` (FR-12):**
   - Update `handleKillAgentRun` (`POST /api/p/{project}/agents/runs/{run_id}/kill` in `internal/http/agents.go`) to fetch `run` via `p.Agents.GetRun(runID)` (returning `404` if not found), derive `allowed := []string{RoleProductOwner}` plus the configured roles of `run.AgentName` (mirroring `handleStartAgentRun`), and enforce `requireRole(w, r, p, allowed...)` before invoking `p.Agents.Kill(runID)`.
   - Verify `Manager.Kill(runID)` (`internal/agent/agent.go`) triggers `m.killer.Kill(ar.proc)` (SIGTERM → 2s grace → SIGKILL) and marks the run as user-killed (`status = "killed"`) cleanly without racing `ar.cancel()` straight into SIGKILL before SIGTERM has a chance to run.

### Files to change

- **`internal/queue/store.go`** — Add `ListJobs(project string, state JobState, limit int) ([]*Job, error)`.
- **`internal/queue/dispatcher.go`** — Add `ListJobs(...)` wrapper; emit both `"reason"` and `"pause_reason"` in `Pause`'s `queue.paused` broadcast.
- **`internal/git/git.go`** — Add `CommitsBetween(since, until time.Time, authorEmail string) ([]*CommitInfo, error)`.
- **`internal/index/index.go`** — Add `ListAgentRunsFiltered(status, targetPath string, limit int) ([]*AgentRunRow, error)`.
- **`internal/agent/agent.go`** — Add `ListRunsFiltered` wrapper; ensure `Kill(runID)` signals graceful SIGTERM with 2s SIGKILL escalation and records `status = "killed"`.
- **`internal/http/queue.go`** — Add `handleListQueueJobs`, parse optional `{"reason"}` in `handlePauseQueue`, switch `handleEnqueue` to `s.GetProject` and include required roles in `403`.
- **`internal/http/agents.go`** — Use `ListRunsFiltered` + non-nil slice in `handleListAgentRuns`; add additive `"commits"` array in `handleGetAgentRun`; enforce `requireRole` in `handleKillAgentRun`.
- **`internal/http/server.go`** — Register `r.Get("/queue/jobs", s.handleListQueueJobs)` alongside existing `/queue` routes.
- **`internal/queue/store_test.go`**, **`internal/git/git_test.go`**, **`internal/http/queue_test.go`** (new or extend), **`internal/http/agents_test.go`** — Unit tests for all additive behaviours and role gates.

### Acceptance criteria

- [ ] `GET /api/queue/jobs` filters accurately by `project`, `state`, and `limit` (including >10 terminal jobs) and returns `400` on invalid `state` or negative `limit`.
- [ ] `GET /api/queue` response shape is unchanged for existing callers.
- [ ] `POST /api/queue/pause` stores and broadcasts custom `reason` (both `reason` and `pause_reason` keys) and defaults to `"manual"` when body is empty.
- [ ] `GET /api/p/{project}/agents/runs` combines `status`, `target_path`, and `limit` filters cleanly and never returns `null` for `runs`.
- [ ] `GET /api/p/{project}/agents/runs/{run_id}` returns additive `commits` matching commits authored during the run window (empty `[]` when none or non-git).
- [ ] `POST /api/p/{project}/agents/runs/{run_id}/kill` returns `403` with required roles when caller lacks `product-owner` and the agent's roles, `404` for unknown `run_id`, and `200` + `killed` status for authorised callers.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/queue/... ./internal/git/... ./internal/index/... ./internal/agent/... ./internal/http/...` pass.

---

## Milestone 2 — Shared CLI WebSocket Dialer, Optional Project Inference, and Formatters (`internal/cliclient`)

### Description

Extend the shared `internal/cliclient` package (introduced in [[cli-artifacts-and-project-tools-3-be]]) with the small reusable primitives needed by `queue` and `agents` subcommands:

1. **Authenticated WebSocket dialer (`internal/cliclient/ws.go`):**
   - Add `Client.DialWS(ctx context.Context, path string) (*websocket.Conn, *http.Response, error)` using `github.com/coder/websocket`.
   - Convert `http://` → `ws://` and `https://` → `wss://` on `c.baseURL + path`.
   - Attach `Authorization: Bearer <token>` or `X-Kaos-Local-User: <email>` via `websocket.DialOptions{HTTPHeader: ...}` (never logging token values per [[secrets-handling]]), and set `Origin` to `c.baseURL` so loopback connections satisfy `Server.allowedWSOrigins()`.
2. **Structured API error inspection (`internal/cliclient/client.go`):**
   - Export `DecodeAPIError(data []byte) (code, msg string)` and `Client.DoSilent(method, path string, body any) (Response, int)` (or a `Do` variant that returns status/body without prematurely printing generic errors) so subcommands can emit tailored, actionable hints for specific conflicts — e.g., `queue add` HTTP 409 duplicate warning, `queue cancel` HTTP 409 suggesting `kaos-control agents kill <run-id>`, `agents run` HTTP 503 suggesting `kaos-control queue add`, and `agents log` tolerating `404 no_log` when starting `--follow` — while keeping identical exit code mapping (`401`→`3`, `403`→`4`, other non-2xx→`1`).
3. **Optional project inference (`internal/cliclient/project.go`):**
   - Add `SelectProjectOptional(flags CommonFlags, appCfg *config.App) (*config.ProjectEntry, *config.Project, int)` for app-level queue commands (`queue status`, `queue list`, `queue cancel`, `queue pause`, `queue resume`).
   - If `flags.Project != ""`, delegates to `SelectProject` (strict: exits `1` if unknown).
   - If `flags.Project == ""`, attempts cwd / `.kaos-control.yaml` resolution silently; if cwd is outside any registered project or ambiguous, returns `(nil, nil, ExitOK)` so app-level queue commands still succeed outside a project directory.
4. **Time, duration, and cost formatters (`internal/cliclient/format.go`):**
   - `FormatLocalTime(t time.Time) string` — returns `t.Local().Format("2006-01-02 15:04:05")`, or `"-"` when `t.IsZero()`.
   - `FormatDuration(d time.Duration) string` — returns compact human-readable durations (`0s`, `42s`, `1m 24s`, `1h 2m`).
   - `FormatCostUSD(amount float64) string` — formats USD cost matching FR-9 (`$0.00` when zero, 3 decimals such as `$0.042` when `0 < |amount| < 1.0`, and 2 decimals such as `$1.25` when `|amount| >= 1.0`).
   - `EscapeArtifactPath(relPath string) string` — URL-escapes each `/` segment individually (preserving `/` separators) for `/api/p/{project}/artifacts/*path`.

### Files to change

- **New** `internal/cliclient/ws.go` — `Client.DialWS` helper.
- **`internal/cliclient/client.go`** — Export `DecodeAPIError` and `DoSilent` (with shared error-mapping logic).
- **`internal/cliclient/project.go`** — Add `SelectProjectOptional`.
- **`internal/cliclient/format.go`** — Add `FormatLocalTime`, `FormatDuration`, `FormatCostUSD`, `EscapeArtifactPath`.
- **`internal/cliclient/cliclient_test.go`** — Unit tests for `DialWS` (with `httptest.Server` WS echo), `SelectProjectOptional`, `DecodeAPIError`/`DoSilent`, and all new formatters.

### Acceptance criteria

- [ ] `DialWS` connects over `ws://` with Bearer or `X-Kaos-Local-User` headers, passes origin checks, and never leaks tokens in error strings.
- [ ] `SelectProjectOptional` returns `(nil, nil, ExitOK)` outside registered projects when `--project` is omitted, and exits `1` when an explicit `--project` is unknown.
- [ ] `FormatLocalTime`, `FormatDuration`, `FormatCostUSD`, and `EscapeArtifactPath` handle zero, small, large, and special-character inputs deterministically.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/cliclient/...` pass.

---

## Milestone 3 — `kaos-control queue` Subcommand Group (`cmd/kaos-control/queuecmd/`)

### Description

Implement the `queue` subcommand group (FR-1 through FR-6) reusing `internal/cliclient` for flags, argument reordering (trailing flags like `queue add path --agent foo --json`), identity resolution, project inference, exit codes (`0`/`1`/`2`/`3`/`4`), and stdout/stderr separation:

1. **Dispatcher & Help (`queuecmd.go`):**
   - Supports `status`, `list`, `add`, `cancel`, `pause`, `resume`, and `--help`/`-h` (exiting `0`).
   - Unknown subcommand or flag syntax error prints usage to stderr and exits `2` (`cliclient.ExitUsage`).
2. **`queue status [--project P] [--json]` (FR-1):**
   - Resolves optional project via `SelectProjectOptional` and identity via `ResolveIdentity` (if project resolved) else `ResolveAppIdentity`.
   - Calls `GET /api/queue`.
   - In `--json` mode: writes the raw JSON state snapshot object to stdout.
   - In table/human mode: displays Dispatch State (`Active` or `Paused`), pause reason and formatted `paused_until` (if paused), currently running job (`ID`, `Project`, `Agent`, `Artifact`, `Started`, `Elapsed`), and pending job counts (overall, plus scoped count for the resolved project when available).
3. **`queue list [--project P] [--state S] [--limit N] [--json]` (FR-2):**
   - Validates `--state` (if non-empty, must be one of `pending`, `running`, `failed`, `completed`, `skipped`, `cancelled`; else exit `2`) and `--limit` (`>= 0`; else exit `2`).
   - Note: `--project` acts as an optional filter; when omitted, lists jobs across all projects (resolving identity via `ResolveAppIdentity`).
   - Calls `GET /api/queue/jobs` with query params `project`, `state`, `limit`.
   - In table mode: renders columns `ID`, `Pos`, `Project`, `Agent`, `Artifact`, `State`, `Reason`, `Enqueued`, `Started`, `Finished` with local timestamps (`2006-01-02 15:04:05`).
   - In `--json` mode: outputs the JSON array of matching job objects (`[]` when empty).
4. **`queue add [--project P] <artifact-path> [--agent <name>] [--json]` (FR-3):**
   - Requires exactly 1 positional `<artifact-path>` argument (exit `2` if missing or extra).
   - Resolves project strictly via `cliclient.SelectProject` (FR-13) and identity via `cliclient.ResolveIdentity` (FR-14).
   - When `--agent` is omitted, calls `GET /api/p/{project}/artifacts/{escaped-path}` to read frontmatter `type` and `assignees`, then maps:
     - `idea` → `requirements-analyst`
     - `ticket`, `requirement` → `planning-analyst`
     - `plan-backend` → `backend-developer`
     - `plan-frontend` → `frontend-developer`
     - `plan-test` → `test-developer`
     - `test` → `qa`
     - `doc` → `tech-writer`
     - `defect` → fetches `GET /api/p/{project}/agents`, takes the first assignee's `role`, and selects the first configured agent whose `roles` contains that role.
     - If no mapping resolves, writes a clear error to stderr prompting `--agent <name>` and exits `1`.
   - Calls `POST /api/queue` with `{"project": project, "artifact_path": artifactPath, "agent": agentName}`.
   - `201`: prints assigned job ID and queue position (or raw JSON under `--json`), exits `0`.
   - `409`: prints clear message stating an active job already exists for the artifact and exits `1`.
   - `403`: outputs required role from server error to stderr and exits `4`.
5. **`queue cancel <job-id> [--json]` (FR-4):**
   - Requires exactly 1 positional `<job-id>` (exit `2` if missing).
   - Calls `DELETE /api/queue/{id}`.
   - `204`: prints confirmation (`Cancelled queue job <job-id>`) or JSON `{"id": "<job-id>", "cancelled": true}`, exits `0`.
   - `409`: reports that running jobs cannot be cancelled and suggests `kaos-control agents kill <run-id>`, exits `1`.
   - `404`: prints not-found error, exits `1`.
   - `403`: prints permission error, exits `4`.
6. **`queue pause [--reason "text"] [--json]` (FR-5):**
   - Calls `POST /api/queue/pause` with `{"reason": reason}` (or `{}` when omitted).
   - `204`: prints confirmation (including reason if supplied) or JSON `{"paused": true, "reason": effectiveReason}`, exits `0`.
   - `403`: prints required role (`product-owner,devops`) to stderr, exits `4`.
7. **`queue resume [--json]` (FR-6):**
   - Calls `POST /api/queue/resume`.
   - `204`: prints confirmation or JSON `{"paused": false, "resumed": true}`, exits `0`.
   - `403`: prints required role to stderr, exits `4`.

### Files to change

- **New** `cmd/kaos-control/queuecmd/queuecmd.go` — Subcommand dispatch and usage text.
- **New** `cmd/kaos-control/queuecmd/status.go` — `queue status` implementation.
- **New** `cmd/kaos-control/queuecmd/list.go` — `queue list` implementation.
- **New** `cmd/kaos-control/queuecmd/add.go` — `queue add` implementation + canonical type-to-agent resolver.
- **New** `cmd/kaos-control/queuecmd/cancel.go` — `queue cancel` implementation.
- **New** `cmd/kaos-control/queuecmd/pause.go` — `queue pause` implementation.
- **New** `cmd/kaos-control/queuecmd/resume.go` — `queue resume` implementation.
- **New** `cmd/kaos-control/queuecmd/queuecmd_test.go` — Unit tests against `httptest.Server` covering every subcommand, type-to-agent mapping (including `defect`), `--json`, and exit codes `0`/`1`/`2`/`3`/`4`.

### Acceptance criteria

- [ ] `queue --help` and `<subcmd> --help` exit `0` and display documented flags.
- [ ] All 6 `queue` subcommands conform to FR-1 through FR-6, FR-13 through FR-15, and NFR-4.
- [ ] `queue add` resolves every canonical type plus `defect` assignee-role lookup, and exits `1` prompting `--agent` when unmapped.
- [ ] `queue cancel` on HTTP 409 suggests `kaos-control agents kill <run-id>` and exits `1`.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./cmd/kaos-control/queuecmd/...` pass.

---

## Milestone 4 — `kaos-control agents` Subcommand Group & Log Formatter (`cmd/kaos-control/agentscmd/`)

### Description

Implement the `agents` subcommand group (FR-7 through FR-12) using `internal/cliclient`:

1. **Dispatcher & Help (`agentscmd.go`):**
   - Supports `list`, `run`, `runs`, `show`, `log`, `kill`, and `--help`/`-h` (exiting `0`).
   - Unknown subcommand or flag syntax error prints usage to stderr and exits `2`.
2. **`agents list [--project P] [--json]` (FR-7):**
   - Resolves project (`SelectProject`) and identity (`ResolveIdentity`).
   - Calls `GET /api/p/{project}/agents`.
   - Table columns: `Name`, `Roles` (comma-joined), `Driver`, `Provider`, `Model`, `Ready Count`, `Active Status`. When `is_failover == true`, appends ` (failover)` to the provider/model display.
   - `--json`: outputs the JSON array of agent summaries (`[]` when empty).
3. **`agents run [--project P] <agent> <artifact-path> [--role <role>] [--json]` (FR-8):**
   - Requires 2 positional arguments: `<agent>` and `<artifact-path>` (exit `2` otherwise).
   - Calls `POST /api/p/{project}/agents/{agent}/run` with `{"target_path": artifactPath, "role": role}` (omitting `role` if empty).
   - `202`: prints generated `run_id` (or raw JSON `{"run_id": "..."}` under `--json`), exits `0`.
   - `503` (`busy`): notifies caller concurrency limit is reached and suggests `kaos-control queue add <artifact-path> --agent <agent>`, exits `1`.
   - `409`: reports lineage lock holder / conflict details from server error, exits `1`.
   - `403`: outputs required role to stderr, exits `4`.
4. **`agents runs [--project P] [--status running|done|failed|killed] [--target <path>] [--limit N] [--json]` (FR-9):**
   - Defaults `--limit` to `20`. Validates `--status` (if non-empty, must be `running`, `done`, `failed`, `killed`, or `killed-timeout`; else exit `2`) and `--limit >= 0` (else exit `2`).
   - Calls `GET /api/p/{project}/agents/runs` forwarding `status`, `target_path`, and `limit` query params.
   - Table columns: `Run ID`, `Agent`, `Target Artifact`, `Status`, `Duration` (`FormatDuration`, computing `time.Since(started_at)` for running runs), `Cost ($)` (`FormatCostUSD` or `-` when unset), `Model` (or `-`), `Started` (`FormatLocalTime`).
   - `--json`: outputs the JSON array of run records (`[]` when empty).
5. **`agents show [--project P] <run-id> [--json]` (FR-10):**
   - Requires 1 positional `<run-id>` (exit `2` if missing).
   - Calls `GET /api/p/{project}/agents/runs/{run_id}` (decoding `run` and `commits`) and, when `run.Status != "running"`, calls `GET /api/p/{project}/agents/runs/{run_id}/result` (treating `409 run_in_progress` or `result: null` gracefully).
   - Human output renders all six sections cleanly:
     - **Run Metadata:** Run ID, agent name, role, target path, status, exit code, failure reason (plus remediation if present), started/finished timestamps, duration.
     - **Model & Token Usage:** Primary model, total cost (USD), input tokens, cache read/write tokens, output tokens, TTFT (ms) (formatted with comma thousand-separators).
     - **Produced Artifacts:** List of `artifacts_produced` (or `None`).
     - **Associated Git Commits:** Short SHA + first-line commit message for each commit in `commits` (or `None`).
     - **Tool Denials:** Summary of each entry in `denied_tool_calls` showing tool name, command, path, and rule (or `None`).
     - **Result Summary:** Parsed `result.result` text (or `stderr_tail` / failure detail if no structured result exists).
   - `--json`: emits a single JSON object `{"run": ..., "result": ..., "commits": [...]}`.
6. **`agents log [--project P] <run-id> [--follow|-f] [--raw] [--json]` (FR-11):**
   - Requires 1 positional `<run-id>` (exit `2` if missing). Registers both `--follow` and `-f` boolean flags.
   - **Human-readable log formatter (`logformat.go`):** Parses driver log formats without raw NDJSON clutter:
     - Claude stream-json (`{"type":"assistant",...}`, `{"type":"user",...}`, `{"type":"result",...}`): prints assistant `text` blocks, concise `[tool: <name>] <key-arg>` lines for `tool_use`, error snippets from `tool_result`, and final result text; omits system/init/raw JSON envelopes.
     - Gemini CLI (`agy`) stream-json (`{"event":"step_update",...}`, `{"event":"result",...}`): prints `step_update.text_delta`, tool call summaries, and `result.response`; omits init/heartbeat envelopes.
     - Codex CLI / OpenAI-compatible logs (`# turn N`, `# executing tool ...`, `{"choices":...}`): prints turn headings, tool call summaries, and streamed delta content.
     - Plain text and non-JSON lines: passes through readable lines cleanly; strips noisy `# header` boilerplate only when formatting structured streams (or displays cleanly).
   - **Non-follow mode:** Fetches `GET /api/p/{project}/agents/runs/{run_id}/log`.
     - `--raw`: writes log content verbatim to stdout.
     - `--json`: writes structured JSON `{"run_id": runID, "lines": [...]}` (or parsed event objects when lines are valid JSON) to stdout.
     - Default: writes formatted human-readable output to stdout.
   - **Follow mode (`--follow` / `-f`):**
     - Installs `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)` so Ctrl-C exits cleanly (`0`).
     - Establishes the WebSocket subscription to `/api/p/{project}/ws` via `client.DialWS` **before** checking run status and fetching the initial log snapshot (preventing the race where a run finishes between the REST fetch and WS connect).
     - Calls `GET /api/p/{project}/agents/runs/{run_id}` (returning `404` → exit `1`) and best-effort `GET /api/p/{project}/agents/runs/{run_id}/log` (ignoring `404 no_log` for a freshly started run), writing existing log lines immediately.
     - If `run.Status != "running"`, closes the WS and exits `0`.
     - Otherwise reads `{type, payload}` WS messages, ignoring events for other `run_id`s:
       - On `agent.progress`: extracts `payload.raw` (falling back to `payload.line`), formats via `formatLogLine` (or emits raw under `--raw`, or JSON event under `--json`), writes immediately to stdout.
       - On `agent.finished` or `agent.failed` for `run_id`: prints terminal status notice to stderr (omitted in `--raw`), closes WS cleanly, and exits `0`.
7. **`agents kill [--project P] <run-id> [--json]` (FR-12):**
   - Requires 1 positional `<run-id>` (exit `2` if missing).
   - Calls `POST /api/p/{project}/agents/runs/{run_id}/kill`.
   - `200`: prints confirmation (`Killed agent run <run-id>`) or raw JSON `{"ok": true, "run_id": "<run-id>"}` under `--json`, exits `0`.
   - `403`: outputs required role to stderr, exits `4`.
   - `404`/`409`: outputs server error to stderr, exits `1`.

### Files to change

- **New** `cmd/kaos-control/agentscmd/agentscmd.go` — Subcommand dispatch and usage text.
- **New** `cmd/kaos-control/agentscmd/list.go` — `agents list` implementation.
- **New** `cmd/kaos-control/agentscmd/run.go` — `agents run` implementation.
- **New** `cmd/kaos-control/agentscmd/runs.go` — `agents runs` implementation.
- **New** `cmd/kaos-control/agentscmd/show.go` — `agents show` implementation.
- **New** `cmd/kaos-control/agentscmd/logformat.go` — Multi-driver NDJSON / plain-text log formatter.
- **New** `cmd/kaos-control/agentscmd/log.go` — `agents log` snapshot + WebSocket `--follow`/`-f` streaming implementation.
- **New** `cmd/kaos-control/agentscmd/kill.go` — `agents kill` implementation.
- **New** `cmd/kaos-control/agentscmd/agentscmd_test.go` — Unit tests against `httptest.Server` (including WS mock server for `--follow`) covering all subcommands, log formatting across drivers, failover badge, and exit codes `0`/`1`/`2`/`3`/`4`.

### Acceptance criteria

- [ ] `agents --help` and `<subcmd> --help` exit `0` and display documented flags.
- [ ] All 6 `agents` subcommands conform to FR-7 through FR-12, FR-13 through FR-15, and NFR-4.
- [ ] `agents log` strips NDJSON wrapper clutter for Claude, Gemini CLI (`agy`), Codex, and OpenAI-compatible logs; `--raw` emits verbatim output; `--follow`/`-f` streams live WS events until terminal status without hanging on already-finished runs.
- [ ] `agents run` handles `503 busy` (suggesting `queue add`), `409` lock conflict, and `403` (exit `4`).
- [ ] `agents show` displays all six required sections (metadata, model/token usage, produced artifacts, git commits, tool denials, result summary).
- [ ] `go build ./...`, `go vet ./...`, and `go test ./cmd/kaos-control/agentscmd/...` pass.

---

## Milestone 5 — Root CLI Wiring and Build/Lint Verification (`cmd/kaos-control/main.go`)

### Description

Register the `queue` and `agents` subcommand groups in the single `kaos-control` binary entrypoint and update top-level CLI usage documentation.

### Files to change

- **`cmd/kaos-control/main.go`**
  - Import `github.com/kaos-control/kaos-control/cmd/kaos-control/queuecmd` and `github.com/kaos-control/kaos-control/cmd/kaos-control/agentscmd`.
  - Add `case "queue": os.Exit(queuecmd.Run(os.Args[2:]))` and `case "agents": os.Exit(agentscmd.Run(os.Args[2:]))` to the root command switch.
  - Add concise descriptions for `queue` and `agents` to the `usage` constant.

### Acceptance criteria

- [ ] `kaos-control --help` lists `queue` and `agents`.
- [ ] `kaos-control queue --help` and `kaos-control agents --help` exit `0` and show all subcommands.
- [ ] `make lint` (`go vet` + `staticcheck`) passes with zero warnings.
- [ ] `make test-unit` (`go test ./... -short`) passes cleanly.
- [ ] `go build ./cmd/kaos-control` produces a single self-contained binary with `CGO_ENABLED=0` (NFR-1).
