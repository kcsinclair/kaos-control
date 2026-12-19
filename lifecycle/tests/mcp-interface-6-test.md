---
title: "Model Context Protocol (MCP) Interface — Integration and Unit Test Suite"
type: test
status: approved
lineage: mcp-interface
parent: lifecycle/test-plans/mcp-interface-5-test.md
created: "2026-12-19T08:35:00Z"
release: KC-Release6
---

# Model Context Protocol (MCP) Interface — Integration and Unit Test Suite

Integration and unit test suite validating all functional requirements (FR-1 through FR-24), non-functional requirements (NFR-1 through NFR-5), and architecture/security invariants from [[mcp-interface-2]], [[mcp-interface-3-be]], [[mcp-interface-4-fe]], and [[mcp-interface-5-test]].

## Test files

| File | Kind | Milestone |
|------|------|-----------|
| `internal/index/index_agent_runs_test.go` | Go unit | TEST-1 |
| `internal/agent/agent_test.go` | Go unit | TEST-1 |
| `internal/mcp/server_test.go` | Go unit | TEST-1 |
| `internal/mcp/tools_read_test.go` | Go unit | TEST-1 |
| `internal/mcp/tools_write_test.go` | Go unit | TEST-1 |
| `internal/mcp/transport_http_test.go` | Go unit | TEST-1 |
| `internal/http/mcp_test.go` | Go unit | TEST-1 |
| `cmd/kaos-control/mcpcmd/mcpcmd_test.go` | Go unit | TEST-1 |
| `tests/mcp_http_test.go` | Go integration (new) | TEST-2 |
| `tests/mcp_stdio_test.go` | Go integration (new) | TEST-3 |
| `tests/mcp_tools_test.go` | Go integration (new) | TEST-4, TEST-5 |
| `web/src/components/agent/__tests__/RunDetailModal.milestone.spec.ts` | Frontend unit (Vitest) | TEST-5 |
| `web/src/components/feed/__tests__/FeedEntry.mcp.spec.ts` | Frontend unit (Vitest) | TEST-5 |
| `web/src/stores/__tests__/agents.spec.ts` | Frontend unit (Vitest) | TEST-5 |

---

## TEST-1 — Core Unit Tests (`internal/` and `cmd/kaos-control/mcpcmd/`)

Run with: `make test-unit`

Verifies pure-Go JSON-RPC 2.0 framing and error codes (`-32700`, `-32600`, `-32601`, `-32602`), `initialize` server metadata and workflow instructions (FR-4), all 17 tool schemas, FR-23 in-run agent scoping matrix, FR-24 recursive secret redaction, Streamable HTTP and SSE transport lifecycle, `401` enforcement against unauthenticated, cookie-only, and spoofed `X-Forwarded-For` + `X-Kaos-Local-User` requests ([[adr-0001-no-header-based-client-ip-trust]]), SQLite milestone persistence (`agent_runs`), active run secret validation (`ValidateActiveRunSecret`), and stdio bridge CLI logic.

---

## TEST-2 — HTTP Streamable, SSE, Authentication & Resources (`tests/mcp_http_test.go`)

Run with: `go test -tags integration ./tests/... -run TestMCPHTTP -v`

Exercises the compiled single-binary `kaos-control` daemon subprocess with isolated temp config/data/project directories, real git repos, SQLite index, and `auth.db`:

- **`TestMCPHTTP_AuthAndTransportSecurity`** (FR-1, FR-3, FR-4, [[adr-0001-no-header-based-client-ip-trust]]):
  - Asserts HTTP `401 Unauthorized` without `Authorization` on `POST /mcp`, `GET /mcp/sse`, and `POST /api/p/{project}/mcp`.
  - Asserts HTTP `401 Unauthorized` for invalid Bearer tokens, expired Bearer tokens, and browser session-cookie-only (`kc_session`) requests on `/mcp`.
  - Asserts valid Bearer token returns HTTP `200`, `Mcp-Session-Id`, `serverInfo.name == "kaos-control"`, and non-empty `instructions`.
- **`TestMCPHTTP_StreamableAndSSE`** (FR-1, NFR-2):
  - Verifies Streamable HTTP `initialize` → `notifications/initialized` (`202`) → `tools/list` (all 17 tools with valid object JSON Schemas) → `DELETE /mcp` (`204 No Content`).
  - Verifies `GET /mcp/sse` returns `200 OK`, `Content-Type: text/event-stream`, and initial `event: endpoint` with `?sessionId=...`; posting `tools/list` to that endpoint returns `202 Accepted` and delivers the matching `event: message` JSON-RPC 2.0 response over SSE.
- **`TestMCPHTTP_ProjectScopingAndResources`** (FR-1, FR-22, [[filesystem-sandboxing]]):
  - Verifies `POST /api/p/{project}/mcp` executes `list_artifacts` without a `project` argument, while unbound `POST /mcp` succeeds with explicit `project` and returns JSON-RPC `-32602` when omitted.
  - Verifies `resources/templates/list` advertises `kaos-control://{project}/artifact/{path}` (`text/markdown`), `resources/read` returns exact byte-for-byte disk content, and both `../../etc/passwd` traversal and an out-of-root symlink (`lifecycle/ideas/escape-link.md`) are rejected with path security errors without leaking outside content.

---

## TEST-3 — stdio Subcommand `kaos-control mcp` (`tests/mcp_stdio_test.go`)

Run with: `go test -tags integration ./tests/... -run TestMCPStdio -v`

- **`TestMCPStdio_HelpAndDaemonOffline`** (FR-2, NFR-1):
  - `kaos-control mcp --help` exits `0` with usage text on stdout.
  - Unreachable `KAOS_CONTROL_SERVER` exits non-zero with empty stdout and stderr advising the user to start `kaos-control daemon`.
- **`TestMCPStdio_LiveSessionCWDAndIdentity`** (FR-2, FR-3, FR-4, [[secrets-handling]]):
  - Live stdio JSON-RPC 2.0 session executes `initialize`, `notifications/initialized`, `tools/list` (all 17 tools), and `resources/read` (exact disk bytes); verifies strict single-line JSON-RPC 2.0 stdout with zero ANSI codes or stray logs, and clean exit `0` on stdin EOF.
  - Nested working directory (`nested/deep/pkg`) auto-detects the registered project without `--project`.
  - Identity precedence: mapped `linux_user` authenticates over loopback without `KAOS_CONTROL_TOKEN`; unmapped `linux_user` (`--project mcp-unmapped`) falls back to `KAOS_CONTROL_TOKEN` without leaking the token to stdout/stderr; unmapped `linux_user` with no token exits with code `3` and an authentication error on stderr.

---

## TEST-4 — All 17 Tools, Workflow Gates, `report_progress`, Audit & Concurrency (`tests/mcp_tools_test.go`)

Run with: `go test -tags integration ./tests/... -run TestMCPTools -v`

- **`TestMCPTools_ReadTools`** (FR-5 through FR-13, [[filesystem-sandboxing]]):
  - `list_projects` (`health_status: "ready"`), `list_artifacts` (`type`, `status`, `release`, `lineage`, combined filters), `get_artifact` (frontmatter, raw frontmatter, body, SHA, plus `..` traversal and symlink escape rejection), `get_lineage` (monotonic index order), `list_questions` (assignees + 1-based numbered questions), `release_status` (exact `total=4`, `done=1`, `in_progress=1`, `blocked=1`, `completion_percent=25`), `queue_status` (paused state and counts), `list_runs` (`limit` and `agent` filters), and `get_run` (`result_text`, `milestones_completed`, `milestones_remaining`, `artifacts_produced`, git `commits`, and `denied_tool_calls`).
- **`TestMCPTools_WriteToolsAndGates`** (FR-14 through FR-20, [[index-is-a-cache]]):
  - `create_idea`: role check rejects unprivileged viewer without disk writes; creates file on disk + SQLite index; duplicate title avoids slug collision (`-2.md`).
  - `answer_question`: rejects non-`product-owner` without disk mutation; Q1 writes blockquote and keeps `## Open Questions` + `status: blocked` (partial answer visible in `list_questions`); Q2 renames to `## Resolved Questions` and auto-unblocks to `status: draft` on disk and in SQLite.
  - `set_status`: valid transition updates disk frontmatter, SQLite index, and git commit; non-PO `approver` attempting `planning → in-development` on a requirement missing approved plans returns a gate violation naming missing plan types (`plan-frontend`, `plan-test`) without mutating disk; disallowed role transitions are rejected cleanly.
  - `queue_work`: enforces role gate, infers `requirements-analyst` when `agent` is omitted, reflects pending job in `queue_status`, and rejects duplicate active enqueue.
  - `start_run` & `kill_run`: enforces FR-18 (`approver`/`product-owner`/`admin` only), starts a live `shell-stub` run, rejects unprivileged `kill_run`, kills a long-running `frontend-developer` run, and confirms `status == "killed"` via `get_run`.
  - `raise_defect`: creates a linked defect under `lifecycle/defects/` referencing `from_run_id`, `related_artifact`, and `severity` on disk and in `list_artifacts(type=defect)`.
- **`TestMCPTools_ReportProgressAndAgentScoping`** (FR-21, FR-23, [[adr-0006-mediated-agent-driver-permission-model]]):
  - Rejects human caller invoking `report_progress` outside an active run.
  - Starts a gated `backend-developer` run, subscribes a real WebSocket client to `/api/p/{project}/ws`, captures `KAOS_CONTROL_RUN_SECRET`, and opens a `kaos-control mcp` stdio session using `KAOS_CONTROL_RUN_ID` + `KAOS_CONTROL_RUN_SECRET`.
  - Verifies active agent can call read tools, `report_progress(milestone: "BE-1", next: "BE-2", note: "schema done")`, and `raise_defect`; verifies `agent_runs` persistence via `get_run` AND `agent.milestone_update` broadcast over WebSocket within 1s.
  - Verifies active agent is denied `set_status(done)`, `set_status(approved)`, `kill_run`, `start_run`, and `queue_work` for a third-party agent.
  - Verifies per-run secret returns HTTP `401` once the run finishes and never leaks to stdio output.
- **`TestMCPTools_AuditTrailAndConcurrency`** (FR-24, NFR-5, [[secrets-handling]]):
  - Verifies `/api/p/{project}/feed?types=mcp_tool_call` and structured daemon `mcp.audit` logs record RFC3339 timestamps, `transport` (`http` and `stdio`), caller identity, tool name, `[REDACTED]` sensitive keys (`token`, `api_key`, `password`, `secret`), and outcomes (`success`, `rejected`), with zero secret sentinels leaked.
  - Runs 12 concurrent goroutines invoking `create_idea`, `set_status`, and `list_artifacts` simultaneously, verifying zero `SQLITE_BUSY` errors, zero corrupted files, and full disk-vs-index consistency.

---

## TEST-5 — Latency Benchmark (NFR-3) & Full Suite Verification (`tests/mcp_tools_test.go`)

- **`TestMCP_Latency_2000Artifacts`** (NFR-3):
  - Seeds 2,000 valid markdown artifacts in an isolated project, waits for warm index completion, and measures `list_artifacts`, `get_artifact`, and `queue_status` over both HTTP (`POST /mcp`) and stdio (`kaos-control mcp`).
  - Verified latency well below the `< 200ms` target (measured ~23–39 ms HTTP, ~0.45–16 ms stdio).
- **Verification commands run:**
  - `make test-unit` — passed (all packages).
  - `go test -tags integration ./tests/... -run TestMCP -v` — passed (all MCP HTTP, stdio, tools, and 2,000-artifact latency tests).
  - `CGO_ENABLED=0 go build -o /dev/null ./cmd/kaos-control` — passed (NFR-1).
  - `go vet ./...`, `go vet -tags integration ./tests/...`, `staticcheck ./...`, `gosec`, `gitleaks`, `make lint-frontend` — passed with zero warnings. *(Note: `make lint` stops at pre-existing upstream `govulncheck` advisories `GO-2026-7037/7039/7049/7051/7052` against Go `1.26.11` / `golang.org/x/net@v0.60.0`, which also causes pre-existing `TestMakeLint_CleanBaseline` and `TestDevopsLintPipeline_ExecutesAgainstRealRepo` in `make test-integration` to fail; all other packages including `tests/integration` and all MCP suites passed.)*
  - `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm test && pnpm build` and `cd tests/web && pnpm test` — passed (63/63 web spec files, 108/108 `tests/web` spec files, 1,623/1,623 tests).
