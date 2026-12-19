---
title: Model Context Protocol (MCP) Interface for kaos-control — Test Plan
type: plan-test
status: in-development
lineage: mcp-interface
parent: lifecycle/requirements/mcp-interface-2.md
created: "2026-12-19T02:55:47Z"
release: KC-Release6
---

# Model Context Protocol (MCP) Interface for kaos-control — Test Plan

Validates all functional requirements (FR-1 through FR-24), non-functional requirements (NFR-1 through NFR-5), and acceptance criteria of [[mcp-interface-2]], implemented by [[mcp-interface-3-be]] (backend/CLI) and [[mcp-interface-4-fe]] (frontend).

Tests follow the repository's established layers:
1. **Go unit tests** (`make test-unit` / `go test ./... -short`) for `internal/mcp`, `internal/index`, `internal/agent`, `internal/http`, and `cmd/kaos-control/mcpcmd`.
2. **Build-tagged integration tests** (`make test-integration` / `go test -tags integration ./tests/...`) exercising the compiled `kaos-control` single binary against a live daemon subprocess with isolated temp config/data/project directories, real SQLite indexes, git repos, auth stores, WebSocket hubs, and both HTTP/SSE and stdio MCP transports.
3. **Frontend regression & live-UI specs** (`cd web && pnpm test`, `cd tests/web && pnpm test`).

Architecture and security invariants verified across milestones:
- Single binary with `CGO_ENABLED=0` and zero external bridges ([[adr-0003-pure-go-sqlite-index]], [[adr-0004-embedded-spa-single-binary]], NFR-1).
- Disk-first writes, synchronous re-index, and WebSocket broadcasts ([[index-is-a-cache]]).
- Fail-closed path sandboxing against `..` traversal and symlink escapes ([[filesystem-sandboxing]], NFR-4).
- No header-based client IP trust and strict Bearer authentication on HTTP MCP endpoints ([[adr-0001-no-header-based-client-ip-trust]], FR-1).
- Secret redaction across logs, audit trails, and API responses ([[secrets-handling]], FR-24).
- Mediated agent permission scoping ([[adr-0006-mediated-agent-driver-permission-model]], FR-23).

---

## TEST-1. Unit Tests: Protocol Framing, Schemas, Policy Matrix, Audit Redaction, and Milestone Persistence

### Description

Verify the pure-Go core packages from [[mcp-interface-3-be]] BE-1 through BE-5 in fast, deterministic unit tests.

### Files to change

- **`internal/index/index_agent_runs_test.go`** (verify/extend)
  - Idempotent migration adds `completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, and `milestone_reports_json` without disturbing existing rows.
  - `RecordRunMilestone` appends milestones deduplicated in order, updates remaining milestones, persists timestamped reports, and survives DB close/reopen.
  - `ListAgentRunsFiltered` combines `agent_name`, `status`, `target_path`, and `limit` cleanly.
- **`internal/agent/agent_test.go`** (verify/extend)
  - `ValidateActiveRunSecret` succeeds only for an active run with the exact secret, fails on wrong secret, and fails once the run terminates.
  - `Manager.ReportProgress` persists milestones and emits an `agent.milestone_update` event on the project hub.
- **`internal/mcp/server_test.go`**, **`internal/mcp/tools_read_test.go`**, **`internal/mcp/tools_write_test.go`**, **`internal/mcp/transport_http_test.go`** (verify/extend)
  - JSON-RPC 2.0 protocol conformance (NFR-2): valid `initialize`, `notifications/initialized`, `ping`, `tools/list`, `tools/call`, `resources/templates/list`, `resources/read`, plus error codes `-32700`, `-32600`, `-32601`, `-32602`.
  - `initialize` returns `serverInfo.name == "kaos-control"`, version, and `instructions` mentioning lifecycle stages, lineage naming, required frontmatter, and open-question syntax (FR-4).
  - `tools/list` returns all 17 defined tool names with valid JSON Schema objects.
  - FR-23 agent scoping matrix: active agent caller allowed all 9 read tools + `report_progress` + `raise_defect`; denied `set_status(done)`, `set_status(approved)`, `kill_run`, `start_run`, and `queue_work` for third-party agents; allowed when explicitly configured in `mcp_allowed_tools`.
  - FR-24 audit redaction: arguments containing `token`, `secret`, `password`, or `api_key` are replaced with `"[REDACTED]"` before writing to slog or project events.
  - HTTP Streamable & SSE transport: `Mcp-Session-Id` lifecycle, `GET /mcp/sse` `event: endpoint` handshake, response delivery over SSE, `DELETE /mcp` cleanup, and request body limit enforcement.
- **`internal/http/mcp_test.go`** & **`cmd/kaos-control/mcpcmd/mcpcmd_test.go`** (verify/extend)
  - HTTP `401 Unauthorized` for missing credentials and for session-cookie-only requests on `/mcp`, `/mcp/sse`, and `/api/p/{project}/mcp`.
  - Non-loopback requests sending `X-Forwarded-For: 127.0.0.1` + `X-Kaos-Local-User` are rejected with `401` ([[adr-0001-no-header-based-client-ip-trust]]).
  - stdio bridge unit tests covering `--help`, daemon-offline diagnostic error, cwd project detection, `linux_user` → `KAOS_CONTROL_TOKEN` fallback, and malformed JSON `-32700` output.

### Acceptance criteria

- [ ] All unit tests pass cleanly under `make test-unit` (`go test ./... -short`).
- [ ] `make lint` (`go vet` + `staticcheck`) passes with zero warnings.

---

## TEST-2. Integration Tests: HTTP Streamable & SSE Transports and Authentication (`tests/mcp_http_test.go`)

### Description

Exercise FR-1, FR-3, FR-4, FR-22, and NFR-2/NFR-4 end-to-end against a real `kaos-control` daemon subprocess (compiled once via `TestMain`, following `tests/cli_artifacts_project_tools_test.go` and `tests/cli_devops_test.go`):

1. **Test harness (`tests/mcp_http_test.go`, build tag `integration`):**
   - Spins up an isolated temp config/data/project directory with a real git repository, `auth.db`, seeded users (`po@test.local` with `product-owner,approver,analyst,devops` + `admin: true`; `analyst@test.local` with `analyst`; `qa@test.local` with `qa`; `viewer@test.local` with no roles), Bearer API tokens via `authStore.CreateToken`, registered project, stages, releases, and sample artifacts.
2. **Authentication & transport security:**
   - `POST /mcp`, `GET /mcp/sse`, and `POST /api/p/{project}/mcp` without an `Authorization` header all return HTTP `401 Unauthorized`.
   - `POST /mcp` with an invalid or expired Bearer token returns HTTP `401 Unauthorized`.
   - `POST /mcp` authenticated only with a browser session cookie (no Bearer token) returns HTTP `401 Unauthorized` (FR-1).
   - `POST /mcp` with a valid Bearer token returns HTTP `200 OK` and valid JSON-RPC 2.0 `initialize` response containing `serverInfo.name == "kaos-control"` and non-empty `instructions`.
3. **Streamable HTTP & SSE streaming:**
   - `POST /mcp` returns `Mcp-Session-Id` on `initialize`; subsequent `tools/list` returns all 17 expected tools.
   - `GET /mcp/sse` with Bearer token responds with `200 OK`, `Content-Type: text/event-stream`, and an initial `event: endpoint` line containing a valid session URL; posting a JSON-RPC `tools/list` request to that endpoint delivers the matching `event: message` JSON-RPC response over the SSE stream.
   - `DELETE /mcp` with `Mcp-Session-Id` returns `204 No Content`.
4. **Multi-tenant project scoping & MCP resources (FR-1, FR-22):**
   - `POST /api/p/{project}/mcp` executes `list_artifacts` without requiring a `project` tool parameter.
   - `POST /mcp` executes `list_artifacts` with explicit `project` argument, and returns an MCP error when `project` is omitted on an unbound session.
   - `resources/templates/list` includes `kaos-control://{project}/artifact/{path}` (`mimeType: "text/markdown"`).
   - `resources/read` for `kaos-control://<project>/artifact/lifecycle/ideas/<slug>.md` returns the exact byte-for-byte content from disk.
   - `resources/read` with `kaos-control://<project>/artifact/../../etc/passwd` and with a symlink pointing outside the project root are both rejected with a path security error ([[filesystem-sandboxing]]).

### Files to change

- **New** `tests/mcp_http_test.go` — Build-tagged (`//go:build integration`) HTTP/SSE MCP integration test suite and reusable MCP JSON-RPC test client helper.

### Acceptance criteria

- [ ] All HTTP auth, 401 enforcement, Streamable HTTP, SSE streaming, multi-tenant project scoping, and MCP resource retrieval/sandboxing tests pass under `go test -tags integration ./tests/... -run TestMCPHTTP`.

---

## TEST-3. Integration Tests: stdio Subcommand `kaos-control mcp` (`tests/mcp_stdio_test.go`)

### Description

Verify FR-2, FR-3, FR-4, and NFR-1 for the local `kaos-control mcp` stdio subcommand using the compiled binary:

1. **CLI help & offline daemon diagnostics:**
   - `kaos-control mcp --help` exits `0` and prints usage instructions to stdout.
   - `kaos-control mcp` pointed at an unreachable `KAOS_CONTROL_SERVER` (no daemon running) exits non-zero with a clear diagnostic message on stderr advising the user to start `kaos-control daemon`.
2. **Live stdio JSON-RPC 2.0 session:**
   - Spawn `kaos-control mcp --project <proj>` with pipes on stdin/stdout/stderr against the running test daemon.
   - Send `initialize`, `notifications/initialized`, `tools/list`, and `resources/read` over stdin; verify every response line on stdout is strict JSON-RPC 2.0 with zero stray logs or ANSI codes, `serverInfo.name == "kaos-control"`, and all 17 tools are listed.
   - Closing stdin causes `kaos-control mcp` to exit cleanly with status `0`.
3. **Default project detection from cwd (FR-2):**
   - Spawn `kaos-control mcp` (omitting `--project`) with `cmd.Dir` set to a nested subdirectory inside the registered project; verify `list_artifacts` succeeds without passing a `project` argument.
4. **Identity resolution precedence (FR-3):**
   - With `linux_user` mapped to `os/user.Current().Username` in `lifecycle/config.yaml` and no `KAOS_CONTROL_TOKEN`, verify stdio session authenticates cleanly over loopback.
   - With `linux_user` unmapped and valid `KAOS_CONTROL_TOKEN` set, verify fallback Bearer auth succeeds and the token value never appears in stdout or stderr ([[secrets-handling]]).
   - With `linux_user` unmapped and no `KAOS_CONTROL_TOKEN`, verify `kaos-control mcp` exits with code `3` and an authentication error on stderr.

### Files to change

- **New** `tests/mcp_stdio_test.go` — Build-tagged (`//go:build integration`) stdio MCP integration tests.

### Acceptance criteria

- [ ] `kaos-control mcp --help`, daemon-offline diagnostic, stdio framing, cwd project detection, and `linux_user` / `KAOS_CONTROL_TOKEN` / unresolved-auth tests all pass under `go test -tags integration ./tests/... -run TestMCPStdio`.

---

## TEST-4. Integration Tests: All 17 Tools, Workflow Gates, Role Scoping, `report_progress`, Audit Trail, and Concurrency (`tests/mcp_tools_test.go`)

### Description

Exercise FR-5 through FR-24 and NFR-4/NFR-5 end-to-end against the live daemon:

1. **Read tools (FR-5 through FR-13):**
   - `list_projects` returns registered project with `health_status: "ready"`.
   - `list_artifacts` filters accurately by `type`, `status`, `release`, and `lineage`.
   - `get_artifact` returns parsed frontmatter, raw frontmatter, and markdown body; rejects `../../etc/passwd` and symlink escapes with a path security error.
   - `get_lineage` returns all lineage files ordered chronologically by monotonic index.
   - `list_questions` returns `blocked` artifacts with assignees, 1-based question numbers, text, and partial answers.
   - `release_status` returns release metadata and exact `total`, `done`, `in_progress`, `blocked`, and `completion_percent` counts.
   - `queue_status` returns `paused`, `pause_reason`, `running`, `pending_count`, and `next_job`.
   - `list_runs` respects `limit` and `agent` filters and returns expected fields (`run_id`, `agent`, `target_artifact`, `status`, `duration_seconds`, `cost_usd`).
   - `get_run` returns `result_text`, `milestones_completed`, `milestones_remaining`, `artifacts_produced`, `commits`, and `denied_tool_calls`.
2. **Write tools & workflow/role gates (FR-14 through FR-20):**
   - `create_idea`: creates `lifecycle/ideas/<slug>.md` with valid frontmatter, verifies file on disk AND indexed via `get_artifact`; calling again with the same title avoids slug collision (`<slug>-2.md`); unprivileged user is rejected.
   - `answer_question`: on a `blocked` artifact with 2 open questions:
     - Answering `question_number: 1` writes a `> <answer>` blockquote under question 1 and keeps `## Open Questions` and `status: blocked`.
     - Answering `question_number: 2` writes the second blockquote, renames `## Open Questions` to `## Resolved Questions`, and automatically transitions the artifact from `blocked` to `draft` on disk and in SQLite.
     - Non-`product-owner` caller is rejected without mutating disk.
   - `set_status`:
     - Valid role transition updates disk frontmatter, SQLite index, and git commit.
     - Attempting `planning` → `in-development` on a requirement missing required plans (`plan-backend`, `plan-frontend`, `plan-test`) as an `analyst` returns an MCP tool error describing the gate violation and naming missing plan types, leaving disk untouched.
     - Disallowed role transition is rejected cleanly.
   - `queue_work`: infers agent from artifact `type` when omitted, enqueues job visible in `queue_status`, rejects duplicate active enqueue, and enforces role checks.
   - `start_run`: rejects `analyst`/`qa` callers (FR-18 restricts to `approver`, `product-owner`, or `admin`), succeeds for `product-owner`/`approver` using a `shell-stub` agent, and returns `run_id`.
   - `kill_run`: cancels a long-running `shell-stub` agent run (`status: killed`) for an authorised caller; rejects unprivileged callers.
   - `raise_defect`: creates a linked defect artifact in `lifecycle/defects/` referencing `from_run_id` and `related_artifact` with `severity`, visible on disk and in `list_artifacts`.
3. **In-run `report_progress` & FR-23 agent scoping (FR-21, FR-23):**
   - Start an active `shell-stub` run (which pauses briefly so the run stays active), subscribe a WebSocket client to `/api/p/{project}/ws`, and authenticate an MCP session using the active run's per-run credentials (`KAOS_CONTROL_RUN_ID` + `KAOS_CONTROL_RUN_SECRET` via stdio or HTTP).
   - Verify the active agent caller CAN invoke read tools, `report_progress(milestone: "BE-1", next: "BE-2", note: "schema done")`, and `raise_defect`.
   - Verify `report_progress` updates the `agent_runs` row (verified via `get_run`) AND broadcasts `agent.milestone_update` over the project WebSocket hub within 1s.
   - Verify the active agent caller is DENIED `set_status(..., status: "done")`, `set_status(..., status: "approved")`, `kill_run`, `start_run`, and `queue_work` for a third-party agent.
   - Verify calling `report_progress` as a human caller (outside an active run) returns an MCP tool error.
4. **Audit trail & concurrency (FR-24, NFR-5):**
   - Query `GET /api/p/{project}/feed?types=mcp_tool_call` (and check server stderr/stdout log buffer) to assert every write tool call logged RFC3339 timestamp, `transport` (`http` or `stdio`), caller identity, tool name, redacted arguments, and outcome (`success`, `rejected`, `error`).
   - Run 12 concurrent goroutines invoking `create_idea`, `set_status`, and `list_artifacts` simultaneously; verify zero corrupted markdown files, zero `SQLITE_BUSY` errors, and consistent index-vs-disk state.

### Files to change

- **New** `tests/mcp_tools_test.go` — Build-tagged (`//go:build integration`) comprehensive tool, workflow gate, role/agent scoping, `report_progress` WS, audit, and concurrency test suite.

### Acceptance criteria

- [ ] Every tool (FR-5 through FR-21), agent scoping rule (FR-23), audit requirement (FR-24), and concurrency invariant (NFR-5) passes under `go test -tags integration ./tests/... -run TestMCPTools`.
- [ ] Every mutating test verifies both on-disk markdown content and index/API state ([[index-is-a-cache]]).

---

## TEST-5. Latency Benchmark (NFR-3), Frontend Verification, Companion Test Artifact, and Full Suite Run

### Description

Validate the 200 ms latency target on a 2,000-artifact project (NFR-3), verify all frontend unit and live-UI tests from [[mcp-interface-4-fe]], run all repository verification suites, and author the companion `type: test` artifact documenting coverage.

### Files to change

- **`tests/mcp_tools_test.go`** (extend)
  - Add `TestMCP_Latency_2000Artifacts`: seed 2,000 valid markdown artifacts in an isolated project, wait for startup scan to complete (warm index), and measure `list_artifacts`, `get_artifact`, and `queue_status` over both HTTP (`POST /mcp`) and stdio (`kaos-control mcp`); assert each call completes in `< 200ms` (NFR-3).
- **New** `lifecycle/tests/mcp-interface-6-test.md` (authored by `test-developer` upon completing implementation)
  - Required frontmatter:
    - `title`: `Model Context Protocol (MCP) Interface — Integration and Unit Test Suite`
    - `type: test`
    - `status: draft`
    - `lineage: mcp-interface`
    - `parent: lifecycle/test-plans/mcp-interface-5-test.md`
    - `created: <RFC3339>`
  - Body summarising all verified scenarios, transport/auth/security coverage, and exact file paths under `tests/`, `internal/mcp/`, and `web/src/`.

### Acceptance criteria

- [ ] `list_artifacts`, `get_artifact`, and `queue_status` each respond in `< 200ms` on a warm 2,000-artifact project over both HTTP and stdio (NFR-3).
- [ ] `make lint` passes with zero warnings.
- [ ] `make test-unit` passes cleanly.
- [ ] `make test-integration` passes cleanly.
- [ ] `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm test && pnpm build` and `cd tests/web && pnpm test` pass cleanly (verifying [[mcp-interface-4-fe]]).
- [ ] Companion `type: test` artifact exists at `lifecycle/tests/mcp-interface-6-test.md` linking all test files.
