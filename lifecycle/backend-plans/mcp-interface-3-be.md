---
title: Model Context Protocol (MCP) Interface for kaos-control — Backend Plan
type: plan-backend
status: in-development
lineage: mcp-interface
parent: lifecycle/requirements/mcp-interface-2.md
created: "2026-12-19T02:55:47Z"
release: KC-Release6
---

# Model Context Protocol (MCP) Interface for kaos-control — Backend Plan

Implements the built-in Model Context Protocol (MCP) server, dual HTTP/SSE and stdio transports, all 17 typed read/write/progress tools, the sandboxed `kaos-control://{project}/artifact/{path}` resource template, identity/role scoping, and audit logging specified in [[mcp-interface-2]].

Cross-linked plans:
- Requirement: [[mcp-interface-2]]
- Frontend plan: [[mcp-interface-4-fe]]
- Test plan: [[mcp-interface-5-test]]
- Related lineages: [[agent-definition-of-done]], [[cli-artifacts-and-project-tools]], [[cli-queue-and-agent-runs]], [[auth-role-checks-mutations]].

## Architecture Conformance

All work conforms to `lifecycle/architecture/architecture-summary.md`, `modular-monolith.md`, and `go-vue.md`:

- **Single self-contained binary** ([[adr-0003-pure-go-sqlite-index]], [[adr-0004-embedded-spa-single-binary]]): The MCP JSON-RPC 2.0 server (`internal/mcp/`) and stdio CLI bridge (`cmd/kaos-control/mcpcmd/`) are implemented in pure Go using only the Go standard library and existing module dependencies — zero cgo, zero external Node.js/Python bridges, and zero extra runtime processes.
- **Local filesystem is the source of truth; index is a cache** ([[index-is-a-cache]]): Every MCP write tool executes inside the running daemon, writes markdown artifacts atomically to disk first, updates the SQLite index synchronously, commits to git when configured, and broadcasts WebSocket events. The `kaos-control mcp` stdio subcommand communicates over loopback HTTP to the running daemon and never opens `index.db` or `queue.db` directly.
- **Sandboxed filesystem access** ([[filesystem-sandboxing]]): Every user- or agent-supplied path argument (`get_artifact`, `answer_question`, `set_status`, `queue_work`, `start_run`, `raise_defect`, and `resources/read`) resolves through `internal/sandbox.Resolve`, failing closed on `..` traversal, absolute-path escapes, and symlink escapes.
- **No header-based client IP trust & secrets hygiene** ([[adr-0001-no-header-based-client-ip-trust]], [[secrets-handling]]): External HTTP MCP endpoints require `Authorization: Bearer <token>`. Loopback `X-Kaos-Local-User` identity for stdio is strictly gated by `isLoopback(r.RemoteAddr)` on the raw TCP peer address. Per-run agent secrets and user bearer tokens are never logged, echoed, or written into audit payloads or API responses.
- **Mediated agent permission model** ([[adr-0006-mediated-agent-driver-permission-model]]): Active orchestrated agents authenticate with per-run credentials and receive a strictly narrowed FR-23 MCP caller context enforced at the tool-call boundary.

No architecture-breaking requirements or new ADRs are required.

---

## BE-1. Run Milestone Persistence, In-Run Agent Credentials, and Config Extensions (`internal/index`, `internal/config`, `internal/agent`)

### Description

Lay the domain foundation required by `list_runs` (FR-12), `get_run` (FR-13), `report_progress` (FR-21), and agent caller scoping (FR-23), staying schema-compatible with [[agent-definition-of-done]]:

1. **Additive `agent_runs` milestone schema (`internal/index/index.go`):**
   - In `ensureAgentRunsTable()`, add idempotent `ALTER TABLE agent_runs ADD COLUMN` migrations (matching the existing migration pattern) for:
     - `completion_status TEXT` (`complete`, `partial`, `exempt`)
     - `milestones_total INTEGER`
     - `milestones_completed TEXT` (JSON array of strings, e.g. `["BE-1","BE-2"]`)
     - `milestones_remaining TEXT` (JSON array of strings)
     - `milestone_reports_json TEXT` (JSON array of `MilestoneReport{Milestone, Next, Note, Timestamp}`)
   - Extend `AgentRunRow`, `scanAgentRun`, `scanAgentRunRow`, and `UpdateAgentRun` to read/write these nullable fields without breaking legacy rows.
   - Add `Index.RecordRunMilestone(runID, milestone, next, note string, total int, remaining []string) (*AgentRunRow, error)` which atomically appends `milestone` to `milestones_completed` (deduplicated, preserving order), updates `milestones_total` and `milestones_remaining`, appends a `MilestoneReport` entry with an RFC3339 UTC timestamp, and returns the updated row.
   - Add `Index.ListAgentRunsFiltered(agentName, status, targetPath string, limit int) ([]*AgentRunRow, error)` supporting optional `agent_name`, `status`, and `target_path` filtering with `ORDER BY started_at DESC` and non-nil empty slice return (`[]`).
2. **Per-agent MCP override config (`internal/config/config.go`):**
   - Add optional `MCPAllowedTools []string` (`yaml:"mcp_allowed_tools,omitempty"`) to `config.AgentConfig` so `lifecycle/config.yaml` can explicitly authorize an agent to invoke restricted MCP tools beyond the FR-23 default set.
   - Expose `mcp_allowed_tools` (non-secret) in `agentSummary` inside `internal/http/agents.go` (synchronised with [[mcp-interface-4-fe]] FE-1).
3. **Universal per-run secrets & in-run progress reporting (`internal/agent/agent.go`):**
   - Generate and store a per-run cryptographic secret (`GenerateRunSecret()` + `StoreRunSecret(runID, secret)`) for **every** active run in `Manager.StartRun` (not only `claude-mediated`), and clean it up in `cleanupRunState(runID)` when the run finishes.
   - Inject `KAOS_CONTROL_RUN_ID`, `KAOS_CONTROL_RUN_SECRET`, `KAOS_CONTROL_PROJECT`, and `KAOS_CONTROL_SERVER` (loopback URL derived from `hookServerAddr`) into the spawned agent process environment across drivers so an agent invoking `kaos-control mcp` automatically authenticates as that active run. Never log `KAOS_CONTROL_RUN_SECRET` anywhere ([[secrets-handling]]).
   - Export `Manager.ValidateActiveRunSecret(runID, secret string) (*index.AgentRunRow, *config.AgentConfig, bool)` which verifies (a) the run is currently active (`m.activeRuns`), (b) `subtle.ConstantTimeCompare` matches the stored per-run secret, and returns the live run row and agent config.
   - Add `Manager.ReportProgress(runID, milestone, next, note string) (*MilestoneUpdate, error)`:
     - Verifies the run is active in `m.activeRuns`.
     - Reads the target plan artifact (via `sandbox.Resolve(m.root, targetPath)`) when present to parse milestone headings (`### (BE-\d+|FE-\d+|TEST-\d+|M\d+)\.?\s+` or `## (BE-\d+|FE-\d+|TEST-\d+|M\d+)\.?\s+`) and compute `milestones_total` and `milestones_remaining` (excluding completed milestones).
     - Calls `m.idx.RecordRunMilestone(...)`.
     - Broadcasts an `agent.milestone_update` event on `m.hub` with payload `{run_id, agent, target_path, milestone, next, note, milestones_total, milestones_completed, milestones_remaining, timestamp}` (consumed by [[mcp-interface-4-fe]] FE-2).
   - Add `Manager.ListRunsFiltered(agentName, status, targetPath string, limit int)` wrapper.

### Files to change

- **`internal/index/index.go`** — Add `MilestoneReport` type, extend `AgentRunRow`, add idempotent `ALTER TABLE` columns, update scanners/queries, add `RecordRunMilestone` and `ListAgentRunsFiltered`.
- **`internal/index/index_agent_runs_test.go`** — Unit tests for milestone migration, `RecordRunMilestone` idempotency, and `ListAgentRunsFiltered`.
- **`internal/config/config.go`** — Add `MCPAllowedTools []string` (`yaml:"mcp_allowed_tools,omitempty"`) to `AgentConfig`.
- **`internal/agent/agent.go`** — Universal per-run secret lifecycle, run env propagation (secret-safe), `ValidateActiveRunSecret`, `ReportProgress`, `ListRunsFiltered`, and plan milestone heading parser helper.
- **`internal/agent/agent_test.go`** — Unit tests for `ValidateActiveRunSecret`, `ReportProgress` persistence + `agent.milestone_update` WS broadcast, and secret cleanup on finish.
- **`internal/http/agents.go`** — Expose additive `mcp_allowed_tools` on `agentSummary`.

### Acceptance criteria

- [ ] Existing `index.db` files migrate cleanly on open with zero data loss and all milestone columns default to NULL.
- [ ] `RecordRunMilestone` persists completed milestones, remaining milestones, and timestamped reports idempotently across server restarts.
- [ ] `ValidateActiveRunSecret` returns `true` only while the run is active with the matching per-run secret, and returns `false` once the run finishes or is killed.
- [ ] `Manager.ReportProgress` persists the milestone on `agent_runs` and broadcasts `agent.milestone_update` on the project `hub.Hub`.
- [ ] `KAOS_CONTROL_RUN_SECRET` never appears in run logs, slog output, or HTTP responses.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/index/... ./internal/config/... ./internal/agent/...` pass.

---

## BE-2. Core MCP Protocol Engine, Server Instructions, Caller Policy, Audit Logger, and Resources (`internal/mcp`)

### Description

Build the pure-Go Model Context Protocol core in a dedicated `internal/mcp` package with zero external protocol dependencies, decoupled from `internal/http` via a clean `Backend` interface (modular monolith boundary):

1. **JSON-RPC 2.0 & MCP protocol types (`internal/mcp/protocol.go`):**
   - Implement `Request`, `Response`, `RPCError`, `InitializeParams`, `InitializeResult`, `ServerInfo`, `ToolDefinition`, `ToolCallParams`, `ToolCallResult`, `ContentBlock`, `Resource`, `ResourceTemplate`, `ResourceContents`.
   - Enforce standard JSON-RPC 2.0 error codes (`-32700` ParseError, `-32600` InvalidRequest, `-32601` MethodNotFound, `-32602` InvalidParams, `-32603` InternalError).
   - Negotiate MCP protocol version (`2025-03-26`, accepting `2024-11-05` for backwards compatibility with older clients).
   - Report `serverInfo: {name: "kaos-control", version: <binary version>}` (FR-4).
2. **Built-in server instructions (`internal/mcp/instructions.go`):**
   - Provide comprehensive `ServerInstructions()` returned in `InitializeResult.Instructions` (FR-4), covering:
     - Artifact lifecycle stages and valid transition order (`raw` → `draft` → `clarifying` → `planning` → `in-development` → `in-qa` → `approved` → `done`, plus `blocked`, `rejected`, `abandoned`).
     - Lineage slug and monotonic index naming rules (`login.md`, `login-2.md`, `login-3-be.md`, never reusing indices, architecture standing-artifact slug exception).
     - Required frontmatter schema (`title`, `type`, `status`, `lineage`, `parent`, `created`).
     - Open question formatting (numbered list under `## Open Questions`, blockquote `> ...` answers, renaming to `## Resolved Questions` to auto-unblock from `blocked` to `draft`).
3. **Caller context & FR-23 policy enforcement (`internal/mcp/context.go`, `internal/mcp/policy.go`):**
   - Define `CallerContext`: `UserID` (email or agent ID), `Email`, `LinuxUser`, `Roles` (resolved per project), `IsAdmin`, `IsAgent`, `AgentName`, `RunID`, `BoundProject`, `Transport` (`"http"` | `"stdio"`), `MCPAllowedTools`.
   - Implement `ResolveProject(caller CallerContext, argProject string) (string, error)` using `argProject` if non-empty, else `caller.BoundProject`, returning `-32602` invalid params if neither is set.
   - Implement `AuthorizeTool(caller CallerContext, toolName string, args map[string]any) error`:
     - When `caller.IsAgent == true`:
       - Always allow the 9 read tools, `report_progress`, and `raise_defect`.
       - Allow `set_status` ONLY when target status is NOT `approved` and NOT `done` (unless `"set_status:approved"` / `"set_status:done"` / `"set_status"` is explicitly present in `caller.MCPAllowedTools`).
       - Deny `kill_run`, `start_run`, `answer_question`, `create_idea`, and `queue_work` for another agent unless explicitly listed in `caller.MCPAllowedTools`.
     - When `caller.IsAgent == false`:
       - Defer per-tool role validation to the authoritative project role checks (using `p.Config().RolesFor(caller.Email)` and `caller.IsAdmin`), returning clear permission error messages on denial.
4. **Secret-safe audit logger (`internal/mcp/audit.go`, FR-24):**
   - Provide `RedactArgs(args map[string]any) map[string]any` recursively masking any key containing `token`, `secret`, `password`, `api_key`, `auth_token`, or `authorization` with `"[REDACTED]"` ([[secrets-handling]]).
   - On every write tool invocation (and `report_progress`), record:
     - `timestamp` (RFC3339 UTC)
     - `transport` (`http` or `stdio`)
     - `caller` (`email`, `linux_user`, or `agent:<agent_name>`)
     - `tool` (tool name)
     - `arguments` (redacted map)
     - `outcome` (`success`, `rejected`, or `error`)
   - Emit both a structured `slog.Info("mcp.audit", ...)` line and a project audit event (`event_type: "mcp_tool_call"`) persisted to the project's SQLite `events` table and broadcast as `feed.new` (surfaced in [[mcp-interface-4-fe]] FE-3).
5. **MCP Resources (`internal/mcp/resources.go`, FR-22):**
   - Register resource template `kaos-control://{project}/artifact/{path}` (`name: "Project Artifact"`, `mimeType: "text/markdown"`).
   - Handle `resources/templates/list`, `resources/list` (bounded list of artifacts for `caller.BoundProject`, or empty list when unbound), and `resources/read`:
     - Parse URI strictly: scheme must be `kaos-control`, host is `{project}`, path must begin with `/artifact/` followed by non-empty relative `{path}` (URL-decoded).
     - Validate `{path}` through `internal/sandbox.Resolve` inside the backend, rejecting traversal (`..`) and symlink escapes with a clear security error.
     - Return current exact on-disk markdown content (`mimeType: "text/markdown"`).
6. **Dispatcher (`internal/mcp/server.go`):**
   - Route `initialize`, `notifications/initialized`, `ping`, `tools/list`, `tools/call`, `resources/list`, `resources/templates/list`, and `resources/read`.
   - For domain/validation/authorization errors inside `tools/call`, return a valid JSON-RPC result with `isError: true` and human-readable error text per the MCP specification (while protocol-level errors such as unknown tool name or malformed JSON-RPC return JSON-RPC error objects).

### Files to change

- **New** `internal/mcp/protocol.go` — JSON-RPC 2.0 & MCP types and error constructors.
- **New** `internal/mcp/instructions.go` — Built-in lifecycle/naming/frontmatter/questions instructions string.
- **New** `internal/mcp/context.go` — `CallerContext`, `Backend` interface, project resolution helper.
- **New** `internal/mcp/policy.go` — FR-23 agent & caller scoping policy evaluator.
- **New** `internal/mcp/audit.go` — Secret redaction and structured audit logging (slog + project event feed).
- **New** `internal/mcp/resources.go` — `kaos-control://{project}/artifact/{path}` URI parser and resource handlers.
- **New** `internal/mcp/server.go` — MCP `Server`, tool registry, and JSON-RPC method dispatcher.
- **New** `internal/mcp/server_test.go` — Unit tests for JSON-RPC framing, `initialize`/`instructions`, `tools/list`, `resources/templates/list`, `resources/read` traversal rejection, FR-23 policy matrix, and FR-24 audit secret redaction.

### Acceptance criteria

- [ ] `initialize` returns `serverInfo.name == "kaos-control"`, binary version, `tools` and `resources` capabilities, and non-empty `instructions` covering all 4 FR-4 topics.
- [ ] `resources/templates/list` advertises `kaos-control://{project}/artifact/{path}` with MIME type `text/markdown`.
- [ ] `resources/read` rejects traversal URIs (`kaos-control://proj/artifact/../../etc/passwd`) and returns exact disk bytes for valid artifacts.
- [ ] `AuthorizeTool` enforces every FR-23 allow/deny rule for in-run agents and respects explicit `mcp_allowed_tools` overrides.
- [ ] `RedactArgs` strips all token/secret/password fields before writing audit entries to slog or project events.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/mcp/...` pass.

---

## BE-3. Read Tools Implementation (`internal/mcp/tools_read.go`)

### Description

Implement and register all 9 typed MCP read tools (FR-5 through FR-13) with full JSON Schema input definitions so MCP clients receive self-documenting parameter schemas from `tools/list`:

1. **`list_projects` (FR-5):**
   - Input: `{}` (no required args).
   - Output: JSON array of `{name, path, health_status}` where `health_status` is `"ready"`, `"uninitialised"`, or `"degraded"` (matching `GET /api/projects`).
2. **`list_artifacts` (FR-6):**
   - Input: `project` (string, optional if bound), `type` (optional), `status` (optional), `release` (optional), `lineage` (optional).
   - Output: JSON array of `{path, title, type, status, lineage, priority, release, assignees}`.
3. **`get_artifact` (FR-7):**
   - Input: `project` (optional if bound), `path` (required, relative to project root).
   - Validates `path` via `internal/sandbox.Resolve`, reads exact current file from disk, splits raw YAML frontmatter vs markdown body, and returns `{path, frontmatter, raw_frontmatter, body, file_sha}`.
   - Traversal/symlink escape returns an MCP tool error citing path security violation.
4. **`get_lineage` (FR-8):**
   - Input: `project` (optional if bound), `slug` (required).
   - Queries all artifacts with `lineage == slug`, sorts chronologically (`index ASC, path ASC`), and returns `{slug, artifacts: [{path, title, type, stage, index, status, parent}]}`.
5. **`list_questions` (FR-9):**
   - Input: `project` (optional if bound).
   - Queries `blocked` artifacts awaiting answers, parses each file's `## Open Questions` via `artifact.ParseOpenQuestions`, and returns `[{path, title, assignees, questions: [{number (1-based), text, answer}]}]`.
6. **`release_status` (FR-10):**
   - Input: `project` (optional if bound), `release` (required, accepts slug, name such as `KC-Release6`, or numeric ID).
   - Returns `{release: {id, slug, title, status, start_date, end_date, days_remaining, goal, description}, counts: {total, done, in_progress, blocked, by_status, completion_percent}}`.
7. **`queue_status` (FR-11):**
   - Input: `{}` (no required args).
   - Returns `{paused, pause_reason, paused_until, running, pending_count, next_job, pending}` directly from `s.queue.StateSnapshot()`.
8. **`list_runs` (FR-12):**
   - Input: `project` (optional if bound), `limit` (integer, optional, default `20`, capped at `200`), `agent` (string, optional).
   - Returns JSON array of `{run_id, agent, target_artifact, status, run_status, completion_status, started_at, finished_at, duration_seconds, cost_usd}`, mapping `status` cleanly (`running`, `complete`, `partial`, `failed`, `killed`) alongside raw `run_status` and `completion_status`.
9. **`get_run` (FR-13):**
   - Input: `run_id` (required), `project` (optional — searches bound project or across all registered projects when omitted).
   - Returns `{run_id, project, agent, role, target_artifact, status, run_status, completion_status, result_text, milestones_total, milestones_completed, milestones_remaining, milestone_reports, artifacts_produced, commits, denied_tool_calls, started_at, finished_at, duration_seconds, cost_usd, failure_reason}`.
   - Parses `result_text` from the run log via `agent.ParseRunResult` and retrieves git commits authored during `[started_at, finished_at]` (or `now` if still running) when `p.Git != nil`.

Performance guarantee (NFR-3): all list/query tools query the indexed SQLite cache (`p.Idx`, `s.queue`) without walking the filesystem, keeping warm-index read latency well under 200 ms on 2,000-artifact projects.

### Files to change

- **New** `internal/mcp/tools_read.go` — Registration, JSON Schemas, and handlers for all 9 read tools.
- **New** `internal/mcp/tools_read_test.go` — Unit tests with a mock/in-memory `Backend` covering every read tool, optional session-bound project defaulting, filtering, ordering, and path security errors.

### Acceptance criteria

- [ ] `tools/list` exposes all 9 read tools with accurate names, descriptions, and JSON Schemas.
- [ ] `get_artifact` returns parsed frontmatter, raw frontmatter, and markdown body, and rejects `../../etc/passwd` traversal attempts.
- [ ] `get_lineage` returns artifacts ordered monotonically by lineage index.
- [ ] `list_questions` returns 1-based question numbers and any partially recorded blockquote answers for `blocked` artifacts.
- [ ] `release_status` computes `total`, `done`, `in_progress`, `blocked`, and `completion_percent` accurately (including `0%` for empty releases).
- [ ] `get_run` includes `result_text`, `milestones_completed`, `milestones_remaining`, `artifacts_produced`, `commits`, and `denied_tool_calls`.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/mcp/...` pass.

---

## BE-4. Write Tools and In-Run `report_progress` Tool Implementation (`internal/mcp/tools_write.go`)

### Description

Implement and register all 7 server-mediated write tools (FR-14 through FR-20) and `report_progress` (FR-21). Every tool passes through FR-23 policy evaluation, project role enforcement, `internal/sandbox.Resolve`, concurrency locking (NFR-5), disk-first persistence + synchronous re-index + WebSocket broadcast ([[index-is-a-cache]]), and FR-24 audit logging on every outcome (`success`, `rejected`, `error`):

1. **`create_idea` (FR-14):**
   - Input: `project` (optional if bound), `title` (required), `body` (required), `labels` (`[]string`, optional), `priority` (string, optional), `status` (`"raw"` | `"draft"`, optional, default `"draft"`).
   - Authorization: `RolesArtifactAuthors` (`product-owner`, `analyst`, `backend-developer`, `frontend-developer`, `test-developer`). Denied for in-run agents by default.
   - Slugifies `title` into lowercase `[a-z0-9-]+`, checks disk and `p.Idx.NextIndexForLineage(slug)` to avoid slug collisions (appending `-2`, `-3`, ... to the slug until unused), validates `lifecycle/ideas/<slug>.md` through `sandbox.Resolve`, writes frontmatter (`title`, `type: idea`, `status`, `lineage: <slug>`, `created: RFC3339`, optional `labels`/`priority`) + body atomically under a project create lock, synchronously calls `p.Idx.IndexFile`, commits to git if enabled, broadcasts `artifact.indexed` + `feed.new`, and returns `{path, slug, status, artifact}`.
2. **`answer_question` (FR-15):**
   - Input: `project` (optional if bound), `path` (required), `question_number` (integer, 1-based, required), `answer` (string, required).
   - Authorization: `product-owner` role. Denied for in-run agents by default.
   - Resolves `path` via `sandbox.Resolve`, acquires the per-path transition/write lock (`transitionLockFor`), reads current disk file, parses questions via `artifact.ParseOpenQuestions`, validates `1 <= question_number <= len(questions)`, converts to 0-based index `question_number - 1`, sets `complete = true` iff every question now has a non-empty answer, applies answers via `artifact.ApplyAnswers(body, answers, cfg.OpenQuestions.EffectiveFormat(), complete)`, writes atomically, synchronously calls `p.Idx.IndexFile(absPath)` (which invokes `autoblock` to transition `blocked` → `draft` when `## Open Questions` becomes `## Resolved Questions`), commits to git, and returns `{path, question_number, resolved: complete, status: updated.Status}`.
3. **`set_status` (FR-16):**
   - Input: `project` (optional if bound), `path` (required), `status` (required), `note` (string, optional).
   - Authorization: enforces FR-23 agent restriction (rejecting `approved`/`done` for in-run agents unless explicitly configured), then validates `p.Workflow.CanTransition(row.Status, targetStatus, userRoles, row.Type)` and the required-plans gate (`workflow.GateReady` when `planning` → `in-development` for non-PO callers, returning a clear MCP tool error naming the missing required plan types).
   - Executes shared `applyTransition` (per-path mutex, `sandbox.Resolve`, disk write, sync re-index, git commit, `artifact.indexed` + `feed.new`), and returns `{path, from, to, artifact}`.
4. **`queue_work` (FR-17):**
   - Input: `project` (optional if bound), `path` (required), `agent` (string, optional).
   - Validates `path` via `sandbox.Resolve` and confirms the artifact exists in `p.Idx`.
   - When `agent` is omitted, infers agent name from artifact `type` (`idea`→`requirements-analyst`, `requirement`/`ticket`→`planning-analyst`, `plan-backend`→`backend-developer`, `plan-frontend`→`frontend-developer`, `plan-test`→`test-developer`, `test`→`qa`, `doc`→`tech-writer`; for `defect`, selects the first configured agent whose `roles` matches the defect's first assignee role).
   - Enforces FR-23 agent restriction (in-run agents cannot queue third-party agents unless explicitly configured) and role authorization (`product-owner` or the target agent's configured roles).
   - Enqueues via `s.queue.Enqueue` (handling `queue.ErrDuplicateActive` with a clear MCP tool error) and returns `{id, position, project, path, agent}`.
5. **`start_run` (FR-18):**
   - Input: `project` (optional if bound), `agent` (required), `path` (required).
   - Authorization: strictly restricted to callers possessing `approver`, `product-owner`, or `admin` (`caller.IsAdmin`); always denied for in-run agents unless explicitly overridden.
   - Validates `path` via `sandbox.Resolve`, invokes `p.Agents.StartRun(ctx, agent, path, "", user)`, maps `ErrNotFound`/`ErrBusy`/lock conflict to descriptive MCP tool errors, and returns `{run_id, project, agent, path}`.
6. **`kill_run` (FR-19):**
   - Input: `run_id` (required), `reason` (string, optional), `project` (optional — resolves owning project across registered projects when omitted).
   - Authorization: denied for in-run agents (FR-23); human callers require `product-owner`, `devops`, `admin`, or the run's agent roles.
   - Invokes `p.Agents.Kill(runID)` ensuring run state transitions to `killed`, records optional `reason` in the audit/feed event, and returns `{ok: true, run_id, status: "killed", reason}`.
7. **`raise_defect` (FR-20):**
   - Input: `project` (optional if bound), `title` (required), `description` (required), `from_run_id` (string, optional), `related_artifact` (string, optional), `severity` (string, optional).
   - Authorization: allowed for `RolesArtifactEditors` AND for active in-run agents (`caller.IsAgent == true`, per FR-23).
   - Validates `related_artifact` via `sandbox.Resolve` when provided. If `from_run_id` is provided, fetches the run record (and best-effort capped log tail) to link `parent` and inherit lineage when `related_artifact` is unset.
   - Generates unique/monotonic defect path under `lifecycle/defects/` via `sandbox.Resolve`, writes structured defect markdown (`type: defect`, `status: draft`, `labels: [defect]`, `priority: severity`, `parent`, `created`), synchronously re-indexes, git-commits, broadcasts `artifact.indexed` + `feed.new`, and returns `{path, artifact}`.
8. **`report_progress` (FR-21):**
   - Input: `milestone` (required, e.g. `BE-3`), `next` (string, optional, e.g. `BE-4`), `note` (string, optional).
   - Authorization: requires an active in-run agent caller (`caller.IsAgent == true` and non-empty `caller.RunID`). Returns a clear MCP tool error if invoked outside an active run session.
   - Calls `p.Agents.ReportProgress(caller.RunID, milestone, next, note)` to update `agent_runs` and broadcast `agent.milestone_update` over WebSocket. Returns `{run_id, milestone, next, milestones_completed, milestones_remaining}`.

### Files to change

- **New** `internal/mcp/tools_write.go` — Registration, JSON Schemas, and handlers for all 7 write tools plus `report_progress`.
- **New** `internal/mcp/tools_write_test.go` — Unit tests covering all 8 tools, gate violations, role denials, in-run agent restrictions, auto-unblock on last question, slug collision avoidance, and audit log emission for `success`/`rejected`/`error` outcomes.

### Acceptance criteria

- [ ] `tools/list` returns all 17 defined tools (9 read + 7 write + `report_progress`).
- [ ] `create_idea` generates valid frontmatter, avoids slug collisions, and rejects unprivileged callers.
- [ ] `answer_question` appends blockquote answers and, when all questions are answered, renames `## Open Questions` to `## Resolved Questions` and transitions the artifact from `blocked` to `draft`.
- [ ] `set_status` rejects disallowed role transitions and missing required-plan gates with descriptive MCP tool errors.
- [ ] `start_run` allows only `approver`, `product-owner`, or `admin` callers.
- [ ] `kill_run` is rejected for in-run agents and cancels active runs for authorised callers.
- [ ] `report_progress` updates `agent_runs` and triggers `agent.milestone_update` broadcast, and fails cleanly when called without an active agent run context.
- [ ] Every write tool invocation writes a secret-redacted FR-24 audit record.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/mcp/...` pass.

---

## BE-5. HTTP Streamable & SSE Transport, Server Adapter, and Auth Hardening (`internal/mcp/transport_http.go`, `internal/http/mcp.go`, `internal/http/auth.go`, `internal/http/server.go`)

### Description

Expose the MCP server over HTTP/TLS on the kaos-control daemon with both Streamable HTTP (`POST /mcp`, `GET /mcp`, `DELETE /mcp`) and SSE (`GET /mcp/sse`), supporting both root and project-scoped paths (`/api/p/{project}/mcp`, `/api/p/{project}/mcp/sse`), with strict authentication:

1. **Streamable HTTP & SSE transport (`internal/mcp/transport_http.go`):**
   - Manage active MCP sessions (`Mcp-Session-Id`, cryptographically random hex IDs) in a concurrency-safe session store with SSE subscriber channels and automatic cleanup on `DELETE` or disconnect.
   - `HandlePost(w, r, caller)`:
     - Enforces request body size limit (e.g., 4 MiB) and JSON-RPC 2.0 decoding.
     - Assigns `Mcp-Session-Id` response header on `initialize`.
     - Dispatches through `mcp.Server.HandleMessage(ctx, caller, rawMsg)`.
     - If a `?sessionId=<id>` query param targets an active SSE stream, pushes the JSON-RPC response onto that SSE stream and returns `202 Accepted`; otherwise writes `200 OK` with `Content-Type: application/json` (or `202 Accepted` for JSON-RPC notifications).
   - `HandleSSE(w, r, caller)`:
     - Clears Go's `http.Server.WriteTimeout` for the long-lived SSE connection using `http.NewResponseController(w).SetWriteDeadline(time.Time{})` so streams do not drop at 60s.
     - Sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`, `Connection: keep-alive`, and `X-Accel-Buffering: no`.
     - Allocates a session ID and immediately flushes `event: endpoint\ndata: <postPath>?sessionId=<id>\n\n`.
     - Streams queued JSON-RPC responses (`event: message\ndata: <json>\n\n`) and periodic keepalive comments (`: keepalive\n\n`) until `r.Context().Done()`.
   - `HandleDelete(w, r, caller)`: closes and removes the session named in `Mcp-Session-Id`, returning `204 No Content`.
2. **Concrete backend adapter (`internal/http/mcp.go`):**
   - Implement `httpMCPBackend` satisfying `internal/mcp.Backend`, delegating directly to `Server`'s mutex-protected `GetProject`, `ProjectNames`, `s.queue`, `p.Idx`, `p.Agents`, `p.Workflow`, `p.Git`, `p.Hub`, `sandbox.Resolve`, and shared `applyTransition` / write helpers inside `internal/http` (with a per-project creation mutex so concurrent `create_idea` / `raise_defect` slug checks never race, satisfying NFR-5).
   - Construct `CallerContext` from the authenticated HTTP request:
     - **Bearer user token** (`isBearerAuth(ctx)`): `Email = user.Email`, `IsAdmin = user.Admin`, `IsAgent = false`, `Transport = "http"` (upgraded to `"stdio"` ONLY when `isLoopback(r.RemoteAddr)` and `r.Header.Get("X-Kaos-MCP-Transport") == "stdio"`).
     - **In-run agent secret** (`Authorization: Bearer <run-secret>` + `X-Kaos-Run-Id: <runID>` validated via `ValidateActiveRunSecret`): `IsAgent = true`, `AgentName`, `RunID`, `BoundProject` (the run's project), `Roles = agentCfg.Roles`, `MCPAllowedTools = agentCfg.MCPAllowedTools`, `Transport = "stdio"` (if loopback+header) or `"http"`.
     - **Loopback local user** (`isLocalIdentity(ctx)`): allowed ONLY when `isLoopback(r.RemoteAddr)` ([[adr-0001-no-header-based-client-ip-trust]]), `Transport = "stdio"`.
     - **Anything else (unauthenticated or session-cookie-only):** immediately returns HTTP `401 Unauthorized` (`{"error":"unauthorized"}`) per FR-1.
3. **Router & auth middleware wiring (`internal/http/auth.go`, `internal/http/server.go`):**
   - In `internal/http/auth.go` `sessionMiddleware`: preserve Bearer and loopback local-identity checks; additionally recognise `X-Kaos-Run-Id` + Bearer run-secret for MCP routes (marking context with `mcpAgentContextKey` so `csrfMiddleware` and `requireAuth` handle it cleanly without exposing run secrets to non-MCP routes).
   - In `internal/http/auth.go` `requireAuth`: enforce authentication on `/mcp` and `/mcp/...` paths (do NOT let them fall through the `!strings.HasPrefix(path, "/api/")` SPA exemption), returning HTTP `401 Unauthorized` when unauthenticated.
   - In `internal/http/server.go`:
     - Initialise `s.mcpServer` in `New(...)` with `Version` and `httpMCPBackend`.
     - Register `POST /mcp`, `GET /mcp`, `DELETE /mcp`, `GET /mcp/sse` BEFORE `r.Get("/*", s.handleFrontend)`.
     - Inside `/api/p/{project}`, register `POST /mcp`, `GET /mcp`, `DELETE /mcp`, `GET /mcp/sse` binding `CallerContext.BoundProject = p.Entry.Name`.

### Files to change

- **New** `internal/mcp/transport_http.go` — Streamable HTTP (`POST`/`GET`/`DELETE`) and SSE (`GET /mcp/sse`) transport and session manager.
- **New** `internal/mcp/transport_http_test.go` — Unit tests for Streamable HTTP, SSE endpoint handshake + response streaming, session cleanup, and body limits.
- **New** `internal/http/mcp.go` — `httpMCPBackend`, MCP auth/context builder, and HTTP handlers for root and `/api/p/{project}` MCP endpoints.
- **New** `internal/http/mcp_test.go` — Unit tests covering 401 on unauthenticated and cookie-only requests, Bearer auth, per-run agent auth, loopback local-user auth, non-loopback header spoofing rejection ([[adr-0001-no-header-based-client-ip-trust]]), and `/api/p/{project}/mcp` scoping.
- **`internal/http/auth.go`** — Enforce auth on `/mcp` and `/mcp/*` in `requireAuth`; support per-run agent context on MCP routes in `sessionMiddleware`/`csrfMiddleware`.
- **`internal/http/server.go`** — Wire `mcpServer` field and register `/mcp`, `/mcp/sse`, `/api/p/{project}/mcp`, and `/api/p/{project}/mcp/sse` routes.

### Acceptance criteria

- [ ] Unauthenticated `POST /mcp`, `GET /mcp/sse`, and `POST /api/p/{project}/mcp` all return HTTP `401 Unauthorized`.
- [ ] Cookie-only requests to `/mcp` return HTTP `401 Unauthorized` (Bearer token required per FR-1).
- [ ] `POST /mcp` with a valid Bearer token serves JSON-RPC 2.0 `initialize`, `tools/list`, `tools/call`, and `resources/read`.
- [ ] `GET /mcp/sse` establishes a valid SSE stream (`Content-Type: text/event-stream`), emits `event: endpoint`, and streams responses without hitting the 60s `WriteTimeout`.
- [ ] `/api/p/{project}/mcp` automatically binds the target project for all tool invocations in that request/session.
- [ ] Spoofed `X-Forwarded-For` / `X-Kaos-Local-User` headers from non-loopback peers are rejected with `401` ([[adr-0001-no-header-based-client-ip-trust]]).
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/mcp/... ./internal/http/...` pass.

---

## BE-6. stdio Subcommand `kaos-control mcp` and Root CLI Wiring (`cmd/kaos-control/mcpcmd`, `cmd/kaos-control/main.go`)

### Description

Implement the local stdio MCP transport subcommand `kaos-control mcp [--project <project-name>]` (FR-2, FR-3) as a thin, zero-overhead JSON-RPC 2.0 stdio bridge to the running kaos-control daemon:

1. **CLI flags & usage (`cmd/kaos-control/mcpcmd/mcpcmd.go`):**
   - Command: `kaos-control mcp [--project <project-name>] [--token <token>] [--as <email>] [--help|-h]`.
   - `--help` / `-h` prints clear usage instructions (including Claude Code / IDE MCP configuration examples) to `os.Stdout` and exits `0`.
   - Unknown flags print usage to `os.Stderr` and exit `2` (`cliclient.ExitUsage`).
2. **Project resolution (FR-2):**
   - Load app config via `cliclient.LoadAppConfig()`.
   - If `--project` is supplied, resolve strictly via `cliclient.SelectProject` (exiting `1` if unknown).
   - If `--project` is omitted, inspect cwd ancestry via `cliclient.SelectProjectOptional` (walking upward for `.kaos-control.yaml` or registered project root); if matched, bind to that project (`/api/p/{project}/mcp`), else connect unbound to `/mcp` so `list_projects` and `queue_status` remain usable.
3. **Identity resolution (FR-3):**
   - Priority order tailored to FR-3 and in-run agent support:
     1. **In-run agent env:** If both `KAOS_CONTROL_RUN_ID` and `KAOS_CONTROL_RUN_SECRET` are non-empty, authenticate using `Authorization: Bearer <run-secret>` + `X-Kaos-Run-Id: <runID>` (and bind `KAOS_CONTROL_PROJECT` if `--project` was omitted).
     2. **Explicit CLI flag:** `--token <tok>` → Bearer token; `--as <email>` → loopback `X-Kaos-Local-User`.
     3. **Local OS username (`linux_user`):** Resolve `os/user.Current().Username` against `linux_user` in the bound project's `lifecycle/config.yaml` (or unambiguous match across registered projects when unbound) → loopback `X-Kaos-Local-User: <email>`.
     4. **Fallback token env:** If `linux_user` is unmatched, check `KAOS_CONTROL_TOKEN` → Bearer token.
     5. **Unresolved:** Print a clear diagnostic error to `os.Stderr` and exit `3` (`cliclient.ExitIdentityUnresolved`) without printing any secret material.
4. **Daemon connectivity check (FR-2):**
   - Probe `GET /api/health` on the resolved daemon URL (default loopback `appCfg.Server.Listen`, overridable via `KAOS_CONTROL_SERVER`) with a short timeout (3s).
   - If unreachable, print a diagnostic error to `os.Stderr`: `"kaos-control daemon is not running at <url>; start it with 'kaos-control daemon' (or 'kaos-control -d' / 'kaos-control serve')"` and exit `1`.
5. **stdio JSON-RPC 2.0 framing loop (`cmd/kaos-control/mcpcmd/stdio.go`):**
   - Read newline-delimited JSON-RPC 2.0 messages from `os.Stdin` using `bufio.Scanner` with an expanded buffer (64 KiB initial, 10 MiB max token) so large artifact bodies never hit Go's default 64 KiB scanner limit.
   - Skip blank lines; if a non-blank line fails JSON syntax validation, immediately emit a valid JSON-RPC `-32700` Parse Error response line on `os.Stdout`.
   - Forward each valid message via `POST <baseURL><mcpPath>` with `Content-Type: application/json`, `X-Kaos-MCP-Transport: stdio`, auth header(s), and `Mcp-Session-Id` (captured from the `initialize` response and reused on subsequent calls).
   - Write each non-empty JSON-RPC response body as a single newline-terminated line to `os.Stdout` (strictly keeping all logs/diagnostics on `os.Stderr` so stdout remains 100% pure JSON-RPC 2.0).
   - Handle `202 Accepted` (notifications) without emitting extraneous stdout output.
   - On `os.Stdin` EOF or `SIGINT`/`SIGTERM`, send a best-effort `DELETE` to terminate the MCP session and exit `0`.
6. **Root CLI wiring (`cmd/kaos-control/main.go`):**
   - Import `github.com/kaos-control/kaos-control/cmd/kaos-control/mcpcmd`.
   - Add `case "mcp": os.Exit(mcpcmd.Run(os.Args[2:]))` to the root command switch and document `mcp` in the top-level `usage` constant.

### Files to change

- **New** `cmd/kaos-control/mcpcmd/mcpcmd.go` — Flag parsing, `--help`, project detection, FR-3 identity resolution, and daemon health probe.
- **New** `cmd/kaos-control/mcpcmd/stdio.go` — Newline-delimited JSON-RPC 2.0 stdin/stdout bridge with `Mcp-Session-Id` propagation and clean shutdown.
- **New** `cmd/kaos-control/mcpcmd/mcpcmd_test.go` — Unit tests with `httptest.Server` covering `--help`, daemon-offline diagnostic error, cwd project detection, `linux_user` → `KAOS_CONTROL_TOKEN` fallback, in-run agent env propagation, large-payload framing, malformed JSON `-32700` error, and stdout cleanliness.
- **`cmd/kaos-control/main.go`** — Register `mcp` subcommand and update top-level `usage`.

### Acceptance criteria

- [ ] `kaos-control mcp --help` prints usage instructions and exits `0`.
- [ ] Running `kaos-control mcp` when no daemon is reachable prints a clear diagnostic error on stderr advising the user to start the daemon and exits non-zero.
- [ ] Running `kaos-control mcp [--project P]` against a running daemon responds to `initialize` and `tools/list` over stdio JSON-RPC 2.0 with zero non-JSON noise on stdout.
- [ ] `linux_user` resolution binds local OS users cleanly, falls back to `KAOS_CONTROL_TOKEN` when unmapped, and exits `3` when unresolved.
- [ ] `make lint` (`go vet` + `staticcheck`), `make test-unit`, and `CGO_ENABLED=0 go build ./cmd/kaos-control` all pass cleanly (NFR-1).
