---
title: Model Context Protocol (MCP) Interface for kaos-control — Frontend Plan
type: plan-frontend
status: in-development
lineage: mcp-interface
parent: lifecycle/requirements/mcp-interface-2.md
created: "2026-12-19T02:55:47Z"
release: KC-Release6
---

# Model Context Protocol (MCP) Interface for kaos-control — Frontend Plan

Per the Goals and Non-goals of [[mcp-interface-2]], the embedded Vue 3 SPA remains the primary visual dashboard and no standalone MCP terminal or configuration view is introduced. The frontend scope focuses on the two live UI touchpoints explicitly required by the backend MCP surface in [[mcp-interface-3-be]]:

1. **Live in-run milestone progress (FR-21):** Consuming `agent.milestone_update` WebSocket events emitted when executing agents invoke `report_progress`, and displaying milestone completions live in `RunDetailModal` and `AgentsRunsView`.
2. **MCP write-tool audit visibility (FR-24):** Rendering `mcp_tool_call` project audit events cleanly in the Activity Feed (`ProjectFeedView` / `FeedEntry` / `FeedFilterBar`), alongside TypeScript API contract parity for additive run and agent fields.

Cross-linked plans:
- Requirement: [[mcp-interface-2]]
- Backend plan: [[mcp-interface-3-be]]
- Test plan: [[mcp-interface-5-test]]
- Related lineage: [[agent-definition-of-done]].

## Architecture Conformance

All work conforms to `lifecycle/architecture/go-vue.md`, [[adr-0004-embedded-spa-single-binary]], and [[secrets-handling]]:
- The compiled SPA (`web/dist/`) remains embedded in the single Go binary; `pnpm build` must succeed cleanly.
- No bearer tokens, per-run secrets, or credentials ever appear in TypeScript state, WebSocket payloads, or rendered UI components.
- Table sorting and list-view layout conventions in `AgentsRunsView` and `ProjectFeedView` are preserved without regression.

---

## FE-1. TypeScript API Contracts and WebSocket Event Routing (`web/src/types/api.ts`, `web/src/views/project/WorkspaceView.vue`)

### Description

Synchronise the frontend TypeScript types and project WebSocket dispatcher with the additive backend contracts introduced in [[mcp-interface-3-be]] BE-1, BE-2, and BE-4:

1. **Milestone & MCP types (`web/src/types/api.ts`):**
   - Export `AgentMilestoneReport`:
     ```ts
     export interface AgentMilestoneReport {
       milestone: string
       next?: string
       note?: string
       timestamp: string
     }
     ```
   - Export `AgentMilestoneUpdatePayload` mirroring the backend `agent.milestone_update` wire shape verbatim:
     ```ts
     export interface AgentMilestoneUpdatePayload {
       run_id: string
       agent: string
       target_path?: string
       milestone: string
       next?: string
       note?: string
       milestones_total?: number
       milestones_completed: string[]
       milestones_remaining?: string[]
       timestamp: string
     }
     ```
   - Add `'agent.milestone_update'` to the `WsEventType` union.
   - Extend `AgentRunRow` with optional additive fields matching [[mcp-interface-3-be]] BE-1 (and compatible with [[agent-definition-of-done]]):
     - `completion_status?: 'complete' | 'partial' | 'exempt' | null`
     - `milestones_total?: number | null`
     - `milestones_completed?: string[] | null`
     - `milestones_remaining?: string[] | null`
     - `milestone_reports?: AgentMilestoneReport[] | null`
   - Add optional `mcp_allowed_tools?: string[]` to `AgentSummary`.
2. **Project WebSocket routing (`web/src/views/project/WorkspaceView.vue`):**
   - Add `'agent.milestone_update'` to `AGENT_EVENTS` so incoming milestone updates on `/api/p/:project/ws` are forwarded directly to `agentsStore.onWsEvent`.

### Files to change

- **`web/src/types/api.ts`** — Add `AgentMilestoneReport`, `AgentMilestoneUpdatePayload`, `'agent.milestone_update'` in `WsEventType`, additive milestone fields on `AgentRunRow`, and optional `mcp_allowed_tools` on `AgentSummary`.
- **`web/src/views/project/WorkspaceView.vue`** — Include `'agent.milestone_update'` in `AGENT_EVENTS`.

### Acceptance criteria

- [ ] All additive TypeScript fields are optional so existing mocks, fixtures, and legacy run records compile and render with zero breaking changes.
- [ ] `WorkspaceView.vue` routes `agent.milestone_update` WebSocket events to `agentsStore.onWsEvent`.
- [ ] `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm build` pass cleanly.

---

## FE-2. Live Milestone State and Real-Time UI Display (`web/src/stores/agents.ts`, `web/src/components/agent/RunDetailModal.vue`, `web/src/views/project/AgentsRunsView.vue`)

### Description

Surface real-time milestone progress reported via MCP `report_progress` (FR-21) across the agent store, run detail modal, and runs table:

1. **Store reactivity (`web/src/stores/agents.ts`):**
   - Handle `type === 'agent.milestone_update'` in `onWsEvent`:
     - Extract `payload as unknown as AgentMilestoneUpdatePayload`.
     - If a matching run exists in `runs.value`, update its `milestones_total`, `milestones_completed`, `milestones_remaining`, and append a deduplicated `AgentMilestoneReport` entry to `milestone_reports`.
     - Also store the latest milestone snapshot in a reactive `milestoneProgressByRun` map (`Map<string, AgentMilestoneUpdatePayload>`) keyed by `run_id`, so a modal opened for a run not yet in `runs.value` still reflects live updates immediately.
     - Append a concise formatted line to `progressLines` for `run_id` (e.g. `✓ milestone BE-3 completed (next: BE-4) — <note>`) respecting the existing 200-line ring cap so live log drawers show progress checkpoints alongside stdout.
   - Preserve milestone fields on `agent.finished` / `agent.failed` if the terminal payload includes them (falling back to existing values on the run row rather than overwriting them with `undefined`).
   - Expose `milestoneProgressByRun` and `milestonesForRun(runId)` from `useAgentsStore`.
2. **Run detail modal (`web/src/components/agent/RunDetailModal.vue`):**
   - Compute live merged milestone state from `agentsStore.milestonesForRun(props.runId)` and the fetched `run.value` snapshot (`completed`, `remaining`, `total`, `reports`).
   - Render a **Milestone Progress** section whenever at least one completed milestone, remaining milestone, or milestone report exists:
     - Summary counter (e.g. `3 / 6 milestones completed` when `total > 0`, or `3 milestones reported`).
     - Accessible pill list showing completed milestones (green badge, `data-milestone-state="completed"`) and remaining milestones (amber badge, `data-milestone-state="remaining"`).
     - Compact chronological list of reported milestone entries showing milestone ID, optional `next` target, optional `note`, and local timestamp.
   - Ensure the section stays hidden when no milestone data exists so non-milestone runs (ideas, requirements, legacy runs) look completely unchanged.
3. **Runs table live indicator (`web/src/views/project/AgentsRunsView.vue`):**
   - When a run row has reported milestones (`milestones_completed?.length`), display a compact inline milestone pill alongside the run status (e.g. `BE-3 (3/6)` or `3 milestones`) that updates reactively as `agent.milestone_update` events arrive, without disrupting table sorting or column widths.

### Files to change

- **`web/src/stores/agents.ts`** — Handle `agent.milestone_update` in `onWsEvent`, preserve milestone fields on terminal events, add `milestoneProgressByRun` and `milestonesForRun`.
- **`web/src/components/agent/RunDetailModal.vue`** — Add live Milestone Progress section with completed/remaining badges and report timeline.
- **`web/src/views/project/AgentsRunsView.vue`** — Render compact live milestone progress pill on runs with reported milestones.

### Acceptance criteria

- [ ] Receiving an `agent.milestone_update` WS event immediately updates the run in `useAgentsStore`, appends a formatted milestone line to `progressLines`, and re-renders `RunDetailModal` and `AgentsRunsView` without page reload.
- [ ] `RunDetailModal` shows completed milestones, remaining milestones, and notes/timestamps for milestone-reporting runs, and omits the section cleanly for runs with no milestone data.
- [ ] Existing `RunDetailModal` keyboard focus trap, failure banner, denial summary, and raw log modal work with zero regressions.
- [ ] `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm build` pass cleanly.

---

## FE-3. Activity Feed Rendering for MCP Audit Events and Frontend Unit Tests (`web/src/components/feed/`, Vitest specs)

### Description

Ensure FR-24 audit events (`event_type: "mcp_tool_call"`) persisted by [[mcp-interface-3-be]] BE-2/BE-4 render clearly in the project Activity Feed, and add focused Vitest coverage for all frontend changes (verified further in [[mcp-interface-5-test]] TEST-5):

1. **Feed entry & filter chip (`web/src/components/feed/FeedEntry.vue`, `web/src/components/feed/FeedFilterBar.vue`):**
   - Map `mcp_tool_call` to the `Wrench` icon from `lucide-vue-next` in `FeedEntry.vue` `iconForType`.
   - Add `{ type: 'mcp_tool_call', label: 'MCP', icon: Wrench }` to `CHIPS` in `FeedFilterBar.vue` so operators can filter the Activity Feed specifically for MCP write-tool audit entries.
   - Verify `FeedEntry.vue` handles MCP audit events with or without `artifact_path` / `run_id` safely (no broken router links).
2. **Vitest unit specs:**
   - Extend `web/src/stores/__tests__/agents.spec.ts` to verify `agent.milestone_update` updates `runs`, `milestoneProgressByRun`, and `progressLines`, deduplicates repeated milestone IDs, and preserves milestone state when `agent.finished` arrives.
   - Add `web/src/components/agent/__tests__/RunDetailModal.milestone.spec.ts` verifying Milestone Progress renders completed/remaining badges and updates live when `agentsStore.onWsEvent('agent.milestone_update', ...)` fires while the modal is open, and stays hidden when no milestone data exists.
   - Add `web/src/components/feed/__tests__/FeedEntry.mcp.spec.ts` verifying `mcp_tool_call` feed events render actor, summary, icon, and safe link targets.

### Files to change

- **`web/src/components/feed/FeedEntry.vue`** — Map `mcp_tool_call` icon (`Wrench`).
- **`web/src/components/feed/FeedFilterBar.vue`** — Add `MCP` filter chip for `mcp_tool_call`.
- **`web/src/stores/__tests__/agents.spec.ts`** — Add unit tests for `agent.milestone_update` store handling.
- **New** `web/src/components/agent/__tests__/RunDetailModal.milestone.spec.ts` — Component tests for live milestone rendering in `RunDetailModal`.
- **New** `web/src/components/feed/__tests__/FeedEntry.mcp.spec.ts` — Component tests for `mcp_tool_call` audit entries.

### Acceptance criteria

- [ ] `mcp_tool_call` events appear in `ProjectFeedView` with the `Wrench` icon and can be filtered via the `MCP` chip in `FeedFilterBar`.
- [ ] All new and existing Vitest specs pass under `cd web && pnpm test` and `cd tests/web && pnpm test`.
- [ ] No unsolicited MCP console views or secret fields are added to the SPA.
- [ ] `cd web && pnpm run lint && pnpm exec vue-tsc --noEmit && pnpm build` succeed cleanly.
