---
title: Model Context Protocol (MCP) Interface for kaos-control
type: requirement
status: blocked
lineage: mcp-interface
created: "2026-12-16T14:00:00Z"
priority: high
parent: lifecycle/ideas/mcp-interface.md
labels:
    - agent
    - tooling
    - security
    - go
    - mcp
release: KC-Release6
assignees:
    - role: product-owner
      who: agent
---

# Model Context Protocol (MCP) Interface for kaos-control

Parent: [[ideas/mcp-interface]].
Relates to: [[cli-artifacts-and-project-tools]], [[cli-queue-and-agent-runs]], [[agent-definition-of-done]], [[auth-role-checks-mutations]], [[adr-0001-no-header-based-client-ip-trust]], [[adr-0006-mediated-agent-driver-permission-model]], [[filesystem-sandboxing]].

## Problem

When coding agents (such as Claude Code) or remote AI assistants (such as Claude on mobile or web connectors) interact with a kaos-control project, they lack a standardized, structured, and permission-checked interface to inspect and modify project state.

In practice, agents running in the local workspace resort to unsanctioned workarounds:
1. **Direct SQLite Database Queries and Mutations:** Agents have executed raw `sqlite3` queries directly on internal database files (`~/.kaos-control/data/queue.db` or `index.db`) to inspect run statuses or forcibly insert jobs into the queue, bypassing the daemon's concurrency controls, validation logic, and event broadcasting.
2. **Log File Scraping:** Determining why an agent completed or stalled requires crawling and parsing unstructured execution logs (`runs/*.log`), which is slow, token-heavy, and fragile.
3. **Unchecked File Mutations:** Agents modify markdown frontmatter directly to change artifact statuses (e.g., setting `status: done` or `status: in-qa`), completely bypassing transition validation, required plan gates (`required_plans`), and role permissions.
4. **Disjoint Remote Access:** Human operators working away from their desktop cannot easily ask an AI assistant ("How is the backend implementation going?", "Queue QA for the login feature") without opening the web UI or executing complex `curl` requests with raw bearer tokens.
5. **Absence of Real-Time Structured Progress:** In-flight developer agents currently communicate milestone completions only via free-form text or terminal outputs (such as `KAOS-STATUS: complete`), making definition-of-done tracking dependent on post-hoc log parsing rather than structured, real-time telemetry.

Providing a first-class Model Context Protocol (MCP) server allows coding agents and remote Claude clients to consume kaos-control through typed, audited, and role-enforced tools and resources.

## Goals / Non-goals

### Goals

1. **Dual Transport MCP Server:** Implement an MCP (Model Context Protocol) server within the kaos-control daemon supporting both:
   - **Streamable HTTP / SSE:** Accessible over HTTP/TLS via the running server daemon for remote AI assistants and desktop/web connectors.
   - **stdio Subcommand:** Executable via `kaos-control mcp [--project P]` for local coding agents running in CLI or IDE environments.
2. **Comprehensive Read Tools:** Provide typed tools for inspecting projects, artifacts, lineages, open questions, release health, work queue state, and historical agent runs.
3. **Safe, Server-Mediated Write Tools:** Expose mutation tools (`create_idea`, `answer_question`, `set_status`, `queue_work`, `start_run`, `kill_run`, `raise_defect`) that strictly execute through the daemon's authoritative domain layer, enforcing workflow gates, status transition invariants, and role permissions.
4. **Structured In-Run Progress Reporting:** Supply a dedicated `report_progress` MCP tool that executing agents invoke during runs to report milestone completions, integrating directly with [[agent-definition-of-done]].
5. **MCP Resources:** Expose project artifacts as readable MCP resources via the `kaos-control://<project>/artifact/<path>` URI scheme.
6. **Server Instructions & Prompts:** Provide built-in MCP server instructions that teach connected LLM clients lifecycle naming conventions, monotonic index rules, frontmatter schemas, and question blockquote syntax.
7. **Robust Authentication & Auditing:** Re-use the existing identity resolution model (`linux_user` mapping for stdio, Bearer tokens for HTTP) and record all tool calls in an audit trail.

### Non-goals

- **Third-Party Agent Orchestration Frameworks:** This requirement does not replace the internal agent runner or mediated driver (`internal/agent/`); it provides an MCP interface *to* kaos-control.
- **Direct Database Manipulation Tools:** No MCP tools will expose arbitrary SQL execution against `index.db` or `queue.db`.
- **Replacing the Embedded Web SPA:** The web UI remains the primary visual dashboard; MCP serves programmatic AI and agent interactions.
- **Interactive TUI inside MCP:** Output from MCP tools adheres strictly to JSON-RPC 2.0 payloads conforming to the Model Context Protocol specification.

## Detailed Requirements

### Architecture-Breaking Requirements

None.

The requirements strictly align with the architecture baseline defined in `lifecycle/architecture/architecture-summary.md` and related ADRs:
1. **Single Self-Contained Binary:** The MCP server is implemented in Go within `internal/mcp/` and `cmd/kaos-control/` using pure-Go dependencies (no cgo, no external process supervisors). Preserves [[adr-0004-embedded-spa-single-binary]] and [[adr-0003-pure-go-sqlite-index]].
2. **Local Filesystem as Source of Truth & Index as Cache:** MCP write tools invoke existing internal operations that write markdown files to `lifecycle/` using path-traversal-safe sandboxing (`internal/sandbox/`, [[filesystem-sandboxing]]), update SQLite index caches synchronously, and broadcast WebSocket notifications per [[index-is-a-cache]].
3. **No Header-Based Client IP Trust:** Remote HTTP MCP endpoints require valid Bearer token authentication. Local stdio MCP invocations derive user identity from the local operating system account (`os/user.Current()`) matched against `linux_user` bindings in project configuration, respecting [[adr-0001-no-header-based-client-ip-trust]].
4. **Mediated Tool Enforcement:** Calls made by agents running inside kaos-control are evaluated against the agent's configured role permissions, write paths, and policy boundaries per [[adr-0006-mediated-agent-driver-permission-model]].

### Functional Requirements

#### 1. Server Architecture & Transports

- **FR-1 (HTTP Transport):**
  - The kaos-control daemon MUST serve an MCP endpoint over HTTP (`POST /mcp` and `GET /mcp/sse` for server-sent events).
  - All requests over HTTP MUST be authenticated via HTTP Bearer tokens (`Authorization: Bearer <token>`).
  - The endpoint MUST support multi-tenant project scoping: requests specify the target project either via the URL path (`/api/p/:project/mcp`) or as a parameter in tool invocations.
- **FR-2 (stdio Transport):**
  - The CLI MUST provide a subcommand: `kaos-control mcp [--project <project-name>]`.
  - When launched, the command communicates via standard input / standard output using JSON-RPC 2.0 framed according to the Model Context Protocol specification.
  - If a daemon is running, the stdio process connects to the daemon's internal loopback socket or HTTP API. If no daemon is running, it returns a diagnostic error advising the user to start `kaos-control daemon`.
  - Default project resolution:
    - If `--project` is passed, the session binds to that project.
    - If omitted, the process detects the active project by inspecting current working directory ancestry for a registered project root.
- **FR-3 (Identity & Authentication):**
  - **HTTP:** Maps the Bearer token to the corresponding user account and role set.
  - **stdio:** Resolves the local OS username (`os/user.Current()`) against `linux_user` fields in the project's `lifecycle/config.yaml`. If unmatched, it falls back to checking `KAOS_CONTROL_TOKEN` or exits with an authentication error.
  - Every tool execution context is tagged with `user_id`, `role`, and `is_agent: bool`.
- **FR-4 (MCP Server Information & Instructions):**
  - The MCP server initialization response (`serverInfo`) MUST report `name: "kaos-control"` and the current binary version.
  - The server MUST provide `instructions` detailing:
    - Artifact lifecycle stages and transition order (`raw` -> `draft` -> `clarifying` -> `planning` -> `in-development` -> `in-qa` -> `approved` -> `done`).
    - Lineage slug and monotonic index naming rules (e.g., `login.md`, `login-2.md`, `login-3-be.md`).
    - Frontmatter requirements (`title`, `type`, `status`, `lineage`, `parent`, `created`).
    - Open question formatting (numbered list under `## Open Questions`, blockquote answers `> ...`, renaming to `## Resolved Questions` to unblock).

#### 2. Read Tools

- **FR-5 (`list_projects`):**
  - Input: None.
  - Returns: Array of registered projects with `name`, `path`, and `health_status`.
- **FR-6 (`list_artifacts`):**
  - Input: `project` (string, required if not bound to session), `type` (string, optional), `status` (string, optional), `release` (string, optional), `lineage` (string, optional).
  - Returns: Array of artifact summaries including `path`, `title`, `type`, `status`, `lineage`, `priority`, `release`, and `assignees`.
- **FR-7 (`get_artifact`):**
  - Input: `project` (string), `path` (string, relative to project root, e.g. `lifecycle/requirements/auth-2.md`).
  - Returns: Full artifact object including parsed frontmatter, raw frontmatter, and markdown body. Path must be checked against `internal/sandbox`.
- **FR-8 (`get_lineage`):**
  - Input: `project` (string), `slug` (string).
  - Returns: Ordered list of all artifacts sharing the lineage slug, showing stage progression, file paths, monotonic indices, and statuses.
- **FR-9 (`list_questions`):**
  - Input: `project` (string).
  - Returns: List of currently `blocked` artifacts containing open questions, including the assignee, question numbers, question text, and any partially recorded answers.
- **FR-10 (`release_status`):**
  - Input: `project` (string), `release` (string, e.g. `KC-Release6`).
  - Returns: Release metadata (target date, status, goals) and aggregated artifact status counts (total, done, in-progress, blocked, percentage complete).
- **FR-11 (`queue_status`):**
  - Input: None.
  - Returns: Queue state (`paused: bool`, `pause_reason`), currently running jobs, pending jobs count, and next job up.
- **FR-12 (`list_runs`):**
  - Input: `project` (string), `limit` (integer, optional, default 20), `agent` (string, optional).
  - Returns: Recent agent runs with `run_id`, `agent`, `target_artifact`, `status` (`running`, `complete`, `partial`, `failed`), `started_at`, `finished_at`, `duration_seconds`, and `cost_usd`.
- **FR-13 (`get_run`):**
  - Input: `run_id` (string).
  - Returns: Comprehensive run record including final status, result text, milestones completed vs remaining (per [[agent-definition-of-done]]), artifacts produced, git commits created, and denied tool calls (if any).

#### 3. Write Tools & Lifecycle Mutations

- **FR-14 (`create_idea`):**
  - Input: `project` (string), `title` (string), `body` (string), `labels` (array of strings, optional), `priority` (string, optional).
  - Creates a new idea artifact in `lifecycle/ideas/<slug>.md` with initial status `raw` or `draft`.
  - Enforces slug collision avoidance and valid frontmatter generation.
- **FR-15 (`answer_question`):**
  - Input: `project` (string), `path` (string), `question_number` (integer), `answer` (string).
  - Formats answer as a blockquote beneath question `question_number`.
  - When all open questions in the file are answered, renames `## Open Questions` to `## Resolved Questions` and automatically triggers transition from `blocked` to `draft`.
- **FR-16 (`set_status`):**
  - Input: `project` (string), `path` (string), `status` (string), `note` (string, optional).
  - Validates requested transition against the workflow state machine and verifies plan gates (e.g., blocking `in-development` if required plans are missing).
  - Verifies caller has role authorization for the target transition.
  - Mutates artifact file, updates SQLite cache, and emits WebSocket event.
- **FR-17 (`queue_work`):**
  - Input: `project` (string), `path` (string), `agent` (string, optional).
  - Validates artifact readiness, infers agent from artifact type if unspecified, and inserts the job into the active queue.
- **FR-18 (`start_run`):**
  - Input: `project` (string), `agent` (string), `path` (string).
  - Dispatches an agent run immediately without enqueuing.
  - Restricted to users/callers possessing `approver`, `product-owner`, or `admin` roles.
- **FR-19 (`kill_run`):**
  - Input: `run_id` (string), `reason` (string, optional).
  - Sends cancellation signal to the running agent driver process and updates run state to `killed`.
- **FR-20 (`raise_defect`):**
  - Input: `project` (string), `title` (string), `description` (string), `from_run_id` (string, optional), `related_artifact` (string, optional), `severity` (string, optional).
  - Creates a defect artifact under `lifecycle/defects/` linking to the related run and artifact.

#### 4. Agent In-Run Progress Reporting

- **FR-21 (`report_progress`):**
  - Input: `milestone` (string, e.g. `BE-3`), `next` (string, optional, e.g. `BE-4`), `note` (string, optional).
  - Designed specifically for agents executing inside a run session.
  - Updates the active run record in the database with the completed milestone in real-time.
  - Emits an `agent.milestone_update` WebSocket event so the UI displays milestone progress live.
  - Provides structured ground-truth for the definition-of-done validator at run conclusion ([[agent-definition-of-done]]).

#### 5. MCP Resources

- **FR-22 (Artifact Resources):**
  - The server MUST register an MCP resource template: `kaos-control://{project}/artifact/{path}`.
  - Supported MIME type: `text/markdown`.
  - Read queries resolve through the sandboxed filesystem reader (`internal/sandbox`) ensuring no access outside the project's root.
  - Reading a resource returns the complete, current markdown content from disk.

#### 6. Authorization, Role Scoping, and Auditability

- **FR-23 (Role & Caller Scoping):**
  - Active agents running *inside* an orchestrated kaos-control job get a restricted caller context:
    - CAN invoke: all read tools, `report_progress`, and `raise_defect`.
    - CANNOT invoke: `set_status` to `approved` or `done`, `kill_run`, or queue work for arbitrary third-party agents unless explicitly authorized in `lifecycle/config.yaml`.
  - Human and external LLM callers get permissions matching their bound user role (e.g. `analyst`, `developer`, `product-owner`).
- **FR-24 (Audit Logging):**
  - Every write tool call MUST be logged to the project audit log and server log with:
    - Timestamp (RFC3339).
    - Transport (`http` or `stdio`).
    - Caller identity (`email`, `linux_user`, or `agent_name`).
    - Tool name and arguments (excluding secret values).
    - Outcome (`success`, `rejected`, or `error`).

### Non-Functional Requirements

- **NFR-1 (Single Binary Footprint):** All MCP functionality is compiled directly into the `kaos-control` binary. No external Node.js runtime, Python bridge, or secondary daemon is required.
- **NFR-2 (Protocol Conformance):** The MCP implementation MUST adhere strictly to the Model Context Protocol specification (JSON-RPC 2.0 messages, standard error codes, standard tool schemas).
- **NFR-3 (Response Latency):** Local stdio tool invocations and HTTP read queries (`list_artifacts`, `get_artifact`, `queue_status`) must return responses within 200ms on a project with up to 2,000 artifacts.
- **NFR-4 (Security & Sandboxing):** All path arguments to tools and resources (`get_artifact`, `answer_question`, `set_status`, resources) must be resolved and validated using `internal/sandbox` to reject `..` traversal and symlink escapes.
- **NFR-5 (Resilience & Concurrency):** Concurrent tool calls from multiple MCP clients must not cause file corruption or SQLite locking errors; mutations must use standard project-level write locking.

## Acceptance Criteria

- [ ] `kaos-control mcp --help` displays usage instructions for the stdio MCP server.
- [ ] Running `kaos-control mcp` establishes a functional stdio JSON-RPC session responding to standard MCP `initialize` and `tools/list` requests.
- [ ] The HTTP server exposes an MCP endpoint (`/mcp`) supporting both direct POST requests and SSE streaming, gated by Bearer token authentication.
- [ ] An unauthenticated HTTP request to `/mcp` returns HTTP 401 Unauthorized.
- [ ] `tools/list` returns all defined read tools (`list_projects`, `list_artifacts`, `get_artifact`, `get_lineage`, `list_questions`, `release_status`, `queue_status`, `list_runs`, `get_run`), write tools (`create_idea`, `answer_question`, `set_status`, `queue_work`, `start_run`, `kill_run`, `raise_defect`), and in-run tool (`report_progress`).
- [ ] Calling `get_artifact` with a path attempting traversal (`../../etc/passwd`) is rejected with a path security error per [[filesystem-sandboxing]].
- [ ] Calling `set_status` respects workflow gates (e.g. attempting to move a requirement to `in-development` without required plans returns an MCP tool error describing the gate violation).
- [ ] An agent invoking `report_progress` during a run records the milestone on the run record and broadcasts `agent.milestone_update` via the WebSocket hub.
- [ ] Resolving `kaos-control://<project>/artifact/<path>` as an MCP resource returns the exact file content from disk.
- [ ] When all questions on a blocked artifact are answered via `answer_question`, the section header renames to `## Resolved Questions` and the artifact status unblocks to `draft`.
- [ ] Writing tools log an audit entry containing caller identity, tool name, arguments, and outcome.
- [ ] Integration test suite covers stdio framing, tool validation, role enforcement, and resource retrieval.

## Open Questions

None. The scope builds directly on existing CLI, API, sandboxing, and workflow mechanics.
