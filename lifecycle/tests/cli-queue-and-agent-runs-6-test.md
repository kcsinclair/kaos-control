---
title: "Tests — CLI Commands for Queue Management and Agent Runs"
type: test
status: approved
lineage: cli-queue-and-agent-runs
parent: lifecycle/test-plans/cli-queue-and-agent-runs-5-test.md
created: "2026-12-19T05:45:00Z"
release: KC-Release6
---

# Tests — CLI Commands for Queue Management and Agent Runs

Integration and unit test suite covering all functional requirements (FR-1 through FR-15), non-functional requirements (NFR-1 through NFR-5), and security/architecture invariants from [[cli-queue-and-agent-runs-2]] and [[cli-queue-and-agent-runs-5-test]].

## Test files

| File | Kind | Milestone |
|------|------|-----------|
| `internal/queue/store_test.go` | Go unit | 1 |
| `internal/git/git_test.go` | Go unit | 1 |
| `internal/http/queue_test.go` | Go unit | 1 |
| `internal/http/agents_test.go` | Go unit | 1 |
| `internal/cliclient/cliclient_test.go` | Go unit | 1 |
| `cmd/kaos-control/queuecmd/queuecmd_test.go` | Go unit | 1 |
| `cmd/kaos-control/agentscmd/agentscmd_test.go` | Go unit | 1 |
| `tests/cli_queue_agents_test.go` | Go integration (new) | 2, 3, 4, 5 |
| `tests/cli_devops_test.go` | Go integration (regression) | 5 |
| `tests/cli_releases_rehydrate_test.go` | Go integration (regression) | 5 |
| `tests/cli_artifacts_project_tools_test.go` | Go integration (regression) | 5 |
| `web/src/components/queue/__tests__/QueuePauseBanner.spec.ts` & `web/` / `tests/web/` suites | Frontend regression | 5 |

---

## Milestone 1 — Unit Tests (`internal/` and `cmd/kaos-control/`)

Run with: `make test-unit`

Verifies:
- `internal/queue/store_test.go`: `ListJobs` ordering (active jobs ahead of terminal jobs), `project`/`state`/`limit` filters, and returning >10 terminal jobs.
- `internal/git/git_test.go`: `CommitsBetween` timestamp window and optional `authorEmail` filtering.
- `internal/http/queue_test.go` & `internal/http/agents_test.go`: `GET /api/queue/jobs` filtering/validation and non-nil `[]`; `POST /api/queue/pause` custom reason + `"manual"` default + `queue.paused` broadcast (`reason` and `pause_reason`); `POST /api/queue` required-role `403`; `GET /api/p/{project}/agents/runs` combined `status`/`target_path`/`limit` filters; `GET /api/p/{project}/agents/runs/{run_id}` additive `commits` array; `POST /api/p/{project}/agents/runs/{run_id}/kill` role enforcement (`403`) and `404` handling.
- `internal/cliclient/cliclient_test.go`: `DialWS` WebSocket auth headers/origin/token redaction, `SelectProjectOptional`, `DoSilent`/`DecodeAPIError`, and `FormatDuration`/`FormatLocalTime`/`FormatCostUSD`/`EscapeArtifactPath`.
- `cmd/kaos-control/queuecmd/queuecmd_test.go` & `cmd/kaos-control/agentscmd/agentscmd_test.go`: flag parsing, exit codes, canonical type-to-agent mappings (including `defect`), multi-driver NDJSON log formatting (Claude, Gemini CLI `agy`, Codex, OpenAI-compatible), `--raw`, and mock WebSocket `--follow` streaming.

---

## Milestone 2 — Help, Project Inference, Authentication & Exit Codes (`tests/cli_queue_agents_test.go`)

Run with: `go test -tags integration ./tests/ -run TestCLIQueueAgents -v`

Launches a real compiled `kaos-control` daemon subprocess with isolated `XDG_CONFIG_HOME`, `data_dir`, `projects_dir`, `auth.db`, a local Git repository, deterministic `shell-stub` agents (fast, streaming, and long-running `exec sleep 30`), and seeded users (`product-owner`+`devops` with `linux_user`, `analyst`-only, `qa`-only, developer, and an unmapped-user project).

### Scenarios covered

- **`TestCLIQueueAgents_HelpDiscovery`** — Top-level `--help` lists `queue` and `agents`; all 14 `queue` and `agents` help invocations exit `0`.
- **`TestCLIQueueAgents_ProjectInference`** (FR-13) — Nested subdirectory auto-detection; `.kaos-control.yaml` upward walk resolution; running `agents list` or `queue add` outside any registered project exits `1` suggesting `--project`; ambiguous cwd matching multiple registered projects exits `1`.
- **`TestCLIQueueAgents_IdentityAndAuthPrecedence`** (FR-14, [[secrets-handling]], [[adr-0001-no-header-based-client-ip-trust]]) — `--token` and `KAOS_CONTROL_TOKEN` authenticate cleanly with zero token leakage on both success and `403` error; `--as <email>` asserts loopback identity while enforcing server-side role checks (`403` → exit `4`); mapped `linux_user` authenticates without a token; unmapped OS user exits `3` (`ExitIdentityUnresolved`) without mutating queue state.
- **`TestCLIQueueAgents_ExitCodesAndOutputSeparation`** (FR-15, NFR-4) — Unknown subcommands, unknown flags, invalid `--state`/`--status`, and missing positional args exit `2` with empty stdout and usage on stderr; `--json` outputs across `queue` and `agents` subcommands parse strictly with `json.Unmarshal` and contain zero ANSI escapes.

---

## Milestone 3 — `queue` Subcommands (`tests/cli_queue_agents_test.go`)

### Scenarios covered

- **`TestCLIQueueAgents_QueueSubcommands/PauseAndResume`** (FR-5, FR-6, NFR-3) — Unauthorised `analyst` exits `4` with required role on stderr; authorised `product-owner`/`devops` pauses with `--reason "maintenance window"`, verified via `queue status` (table + `--json`) and direct `GET /api/queue` HTTP parity; `queue resume` restores `Active`.
- **`TestCLIQueueAgents_QueueSubcommands/AddTypeMappingsAndErrors`** (FR-3, [[filesystem-sandboxing]]) — With queue paused, verifies default agent resolution across all 8 canonical types (`idea` → `requirements-analyst`, `requirement` → `planning-analyst`, `plan-backend` → `backend-developer`, `plan-frontend` → `frontend-developer`, `plan-test` → `test-developer`, `test` → `qa`, `doc` → `tech-writer`, and `defect` assigned to `frontend-developer` → `frontend-developer`) via HTTP `GET /api/queue/jobs` parity; verifies `--agent` override, unmapped `prototype` exiting `1` prompting `--agent`, duplicate active job exiting `1`, unauthorised `qa` role exiting `4` with required roles, and path-traversal (`../../etc/passwd`) rejection.
- **`TestCLIQueueAgents_QueueSubcommands/ListColumnsFiltersAndOverTenTerminal`** (FR-2) — Verifies all 10 table columns (`ID`, `Pos`, `Project`, `Agent`, `Artifact`, `State`, `Reason`, `Enqueued`, `Started`, `Finished`), `--project`, `--state pending`, `--state cancelled` returning >10 terminal jobs without 10-row truncation, `--limit 3`, invalid `--state bogus` exiting `2`, and project-scoped pending counts in `queue status`.
- **`TestCLIQueueAgents_QueueSubcommands/CancelPermissionsRunningAndStatusRunningJob`** (FR-1, FR-4) — Non-enqueuer without `product-owner` exits `4`; enqueuer cancels pending job cleanly (`0`); unknown job ID exits `1`; active running `slow-stub` job appears in `queue status` and rejects `queue cancel` with exit `1` suggesting `kaos-control agents kill`, followed by clean termination via `agents kill`.

---

## Milestone 4 — `agents` Subcommands & Live Log Streaming (`tests/cli_queue_agents_test.go`)

### Scenarios covered

- **`TestCLIQueueAgents_AgentsSubcommands/ListFailoverReadyCountAndSecretHygiene`** (FR-7, [[secrets-handling]]) — Verifies all 7 table columns (`Name`, `Roles`, `Driver`, `Provider`, `Model`, `Ready Count`, `Active Status`), `ready_count > 0` for approved artifacts, `(failover)` indicator and `is_failover: true` on the failed-over agent, and zero `auth_token` secret leakage in both table and `--json` output.
- **`TestCLIQueueAgents_AgentsSubcommands/RunImmediateUnauthLockConflictConcurrencyAndSandbox`** (FR-8, [[filesystem-sandboxing]]) — Unauthorised `qa` exits `4`; path traversal (`../../etc/passwd`) exits `1`; authorised immediate `shell-stub` run exits `0` returning `run_id`; held lineage lock via `/api/p/:project/locks` exits `1` reporting the lock holder; concurrency ceiling (`max_concurrent_agents: 1`) while `slow-stub` runs exits `1` suggesting `kaos-control queue add`.
- **`TestCLIQueueAgents_AgentsSubcommands/RunsFiltersAndFormatting`** (FR-9) — Verifies all 8 table columns, duration (`1m 24s`) and USD cost (`$0.042`, `$1.25`) formatting, `--status`, `--target`, and combined `--target` + `--status` + `--limit` filters.
- **`TestCLIQueueAgents_AgentsSubcommands/ShowAllSixSectionsAndJSON`** (FR-10) — Verifies all 6 human output sections (Run Metadata, Model & Token Usage with comma-formatted tokens and TTFT, Produced Artifacts, Associated Git Commits with short SHA + commit message, Tool Denials, and parsed Result Summary) plus structured `{run, result, commits}` `--json` output.
- **`TestCLIQueueAgents_AgentsSubcommands/LogFormattedRawJSONAndFollowWS`** (FR-11) — Verifies default human formatter renders assistant text and `[tool: Read]` while stripping Claude NDJSON wrappers (`system`/`assistant` envelopes), `--raw` preserves verbatim NDJSON, `--json` emits valid JSON, and both `--follow` and `-f` stream live `agent.progress` lines from `stream-stub` over WebSocket and exit `0` cleanly upon `agent.finished`.
- **`TestCLIQueueAgents_AgentsSubcommands/KillUnauthAndAuthorised`** (FR-12) — Unauthorised `qa` running `agents kill` exits `4` leaving the run `running`; authorised `product-owner` terminates `slow-stub` promptly (`0`) and follow-up `agents show <run-id> --json` reports `status: "killed"`.

---

## Milestone 5 — Loopback Query Latency Target (`tests/cli_queue_agents_test.go`)

- **`TestCLIQueueAgents_LoopbackLatency`** (NFR-2) — Against a warm daemon with populated queue jobs and agent runs, asserts `queue status --json`, `queue list --json`, `agents list --json`, and `agents runs --json` each complete well under the `300ms` loopback budget (~42–44ms observed).
