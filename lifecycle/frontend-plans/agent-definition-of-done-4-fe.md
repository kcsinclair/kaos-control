---
title: "Frontend Plan: Agent Definition of Done"
type: plan-frontend
status: in-development
lineage: agent-definition-of-done
parent: lifecycle/requirements/agent-definition-of-done-2.md
created: "2026-12-19T03:05:00Z"
release: KC-Release6
---

# Frontend Plan: Agent Definition of Done

Implements milestone progress visibility, live WebSocket updates, partial-progress indicators on Kanban cards and artifact views, one-click "Resume Agent Run" actions, manual milestone approver check-off UI, DoD configuration controls in the agent editor, and partial-run rate analytics in reports as specified in [[agent-definition-of-done-2]].

Cross-linked plans:
- Requirement: [[agent-definition-of-done-2]]
- Backend plan: [[agent-definition-of-done-3-be]] (provides API fields, endpoints, and WebSocket events consumed here)
- Test plan: [[agent-definition-of-done-5-test]] (verifies all components and store interactions)
- Related lineages: [[agent-completion-status-detail]], [[agent-rate-limit-queue]], [[agent-run-summary-panel]].

## Architecture Conformance

All work conforms to `lifecycle/architecture/architecture-summary.md`, `modular-monolith.md`, and `go-vue.md`:

- **Embedded Vue 3 SPA** ([[adr-0004-embedded-spa-single-binary]]): All UI changes live under `web/src/` using Vue 3 `<script setup lang="ts">`, Pinia stores, existing CSS design tokens (`web/src/styles/tokens.css`), and `lucide-vue-next` icons — zero new third-party runtime dependencies, compiled into `web/dist/` and embedded into the single Go binary.
- **Same-origin API & WebSocket integration**: Consumes the additive REST fields and `agent.milestone_update` / `agent.finished` / `agent.auto_continue_*` WebSocket events delivered by [[agent-definition-of-done-3-be]].
- **Secrets hygiene** ([[secrets-handling]]): Only non-secret `definition_of_done` configuration and milestone diagnostics are handled by the UI.
- **Usability & table conventions**: All new/extended tables (`PerModelTable.vue`, `PerAgentTable.vue`, `AgentsRunsView.vue`) preserve clickable column sorting with `aria-sort`, tabular numerals, and accessible ARIA labels.

No architecture-breaking requirements or new ADRs are required.

---

### FE-1. TypeScript API Types, REST Clients, and WebSocket Store Handlers (`web/src/types`, `web/src/api`, `web/src/stores`)

#### Description

Extend frontend types, API clients, and the Pinia agents store to consume the DoD fields, resume parameters, manual-milestone approval endpoint, and live WebSocket events delivered by [[agent-definition-of-done-3-be]] BE-1, BE-3, BE-4, BE-5, BE-6, and BE-7:

1. **Types (`web/src/types/api.ts`):**
   - Add `CompletionStatus = 'complete' | 'partial' | 'exempt'`.
   - Add `DefinitionOfDoneConfig`:
     ```ts
     export interface DefinitionOfDoneConfig {
       milestones?: boolean
       completion_marker?: boolean
       max_auto_continues?: number
     }
     ```
   - Add `MilestoneProgressSummary`:
     ```ts
     export interface MilestoneProgressSummary {
       last_run_id: string
       agent_name: string
       completion_status: CompletionStatus
       milestones_total: number
       milestones_completed: string[]
       milestones_remaining: string[]
       milestones_manual?: string[]
       auto_continue_count: number
     }
     ```
   - Extend `AgentRunRow` with:
     - `completion_status?: CompletionStatus | null`
     - `milestones_total?: number | null`
     - `milestones_completed?: string[] | null`
     - `milestones_remaining?: string[] | null`
     - `milestones_manual?: string[] | null`
     - `auto_continue_count?: number`
   - Extend `ArtifactFrontmatter` with `manual_milestones?: string[]` and `manual_milestones_approved?: string[]`.
   - Extend `ArtifactRow` with `milestone_progress?: MilestoneProgressSummary | null`.
   - Extend `AgentSummary` and `AgentConfig` with `definition_of_done?: DefinitionOfDoneConfig`.
   - Extend `AgentUsageGroupSummary` with `partial_count?: number`, `partial_rate?: number`, `auto_continued_count?: number`, and `AgentUsageBucketPoint` with `partial_count?: number`.
   - Extend `WsEventType` with `'agent.milestone_update' | 'agent.auto_continue_queued' | 'agent.auto_continue_stalled' | 'agent.auto_continue_exhausted'`.
2. **API clients (`web/src/api/agents.ts`, `web/src/api/queue.ts`, `web/src/api/artifacts.ts`):**
   - Update `agentsApi.startRun(project, agentName, targetPath?, role?, resumePrompt?)` to send `resume_prompt` in the request body when provided.
   - Update `QueueJob` and `queueApi.enqueue` in `web/src/api/queue.ts` to include optional `resume_prompt?: string` and `auto_continue_count?: number`.
   - Add `approveManualMilestone(project: string, relPath: string, milestoneId: string)` in `web/src/api/artifacts.ts` calling `POST /api/p/${project}/artifacts/${relPath}/manual-milestones/${encodeURIComponent(milestoneId)}/approve`.
3. **Pinia store live updates (`web/src/stores/agents.ts`, `web/src/stores/queue.ts`):**
   - In `useAgentsStore.onWsEvent`:
     - Handle `agent.milestone_update`: update the matching run row's `completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, `milestones_manual`, and `auto_continue_count` reactively (and trigger `_refreshArtifactRuns()` when `target_path === artifactRunsPath.value`).
     - In `agent.finished`: merge `completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, `milestones_manual`, and `auto_continue_count` from the payload onto the run row.
     - Handle `agent.auto_continue_stalled` and `agent.auto_continue_exhausted` by surfacing an operator toast notification via `useUiStore()` (or exposing reactive alert state for the view to display).
   - Update `useAgentsStore.startRun` to forward optional `resumePrompt`.

#### Files to change

- **`web/src/types/api.ts`** — Add DoD, milestone progress, partial-analytics, and WS event types.
- **`web/src/api/agents.ts`** — Add optional `resumePrompt` argument to `startRun`.
- **`web/src/api/queue.ts`** — Add `resume_prompt` and `auto_continue_count` to `QueueJob` and `enqueue`.
- **`web/src/api/artifacts.ts`** — Add `approveManualMilestone`.
- **`web/src/stores/agents.ts`** — Handle `agent.milestone_update`, enrich `agent.finished` merge, forward `resumePrompt` in `startRun`.
- **`web/src/stores/queue.ts`** — Forward optional `resume_prompt` in `enqueue`.

#### Acceptance criteria

- [ ] All TypeScript types match the JSON wire shapes defined in [[agent-definition-of-done-3-be]].
- [ ] Receiving `agent.milestone_update` or an enriched `agent.finished` WebSocket event updates `agentsStore.runs` reactively without requiring a manual page reload.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` pass from `web/`.

---

### FE-2. Milestone Formatting Helpers and Reusable `MilestoneProgress` Component (`web/src/lib/milestones.ts`, `web/src/components/agent/MilestoneProgress.vue`)

#### Description

Create pure formatting utilities and a dedicated `MilestoneProgress.vue` component shared by `AgentsRunsView`, `RunDetailModal`, `ArtifactEditorView`, and `ArtifactModal` (FR-6.3):

1. **Pure milestone helpers (`web/src/lib/milestones.ts` — new file):**
   - `formatMilestoneRange(ids: string[]): string` — collapses consecutive IDs sharing a prefix into readable ranges (e.g. `['BE-1','BE-2','BE-3','BE-4','BE-5','BE-6']` → `'BE-1..BE-6'`; non-consecutive `['BE-1','BE-3','BE-4']` → `'BE-1, BE-3..BE-4'`).
   - `formatMilestoneSummary(completed: string[], remaining: string[], manual?: string[]): string` — builds compact summary text (e.g. `done: BE-1..BE-6; remaining: BE-7..BE-14`).
   - `buildResumePrompt(completed: string[], remaining: string[]): string` — generates the canonical FR-4.2 resume preamble:
     `RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-6]. Resume implementation at milestone BE-7. Remaining milestones: [BE-7..BE-14].`
2. **`MilestoneProgress.vue` (`web/src/components/agent/MilestoneProgress.vue` — new SFC):**
   - **Props**:
     - `completionStatus?: CompletionStatus | null`
     - `total?: number | null`
     - `completed?: string[] | null`
     - `remaining?: string[] | null`
     - `manual?: string[] | null`
     - `approvedManual?: string[] | null` (optional, for artifact views showing which manual milestones an approver has checked off)
     - `autoContinueCount?: number`
     - `markerMismatch?: boolean`
     - `mode?: 'compact' | 'detailed'` (default `'detailed'`)
   - **Visual layout**:
     - Header line with progress count (`6/14 milestones`), completion status pill (`Complete` green, `Partial` amber, `Exempt` neutral), and optional `Auto-continue #N` pill.
     - Accessible progress bar (`role="progressbar"`, `aria-valuenow`, `aria-valuemax`, `aria-label`).
     - In `compact` mode: single-line summary (`done: BE-1..BE-6; remaining: BE-7..BE-14`) with colour-coded count chips.
     - In `detailed` mode:
       - Distinct visual badges per milestone:
         - **Green** badge (`--badge-done-bg`) for completed automated milestones.
         - **Amber** badge (`--badge-in-progress-bg` / amber accent) for remaining automated milestones.
         - **Grey** badge (`--color-surface` + muted border) for manual milestones, grouped/labelled `"Left for human execution"` (with a checkmark if present in `approvedManual`).
       - Warning callout when `markerMismatch` is true: `"Agent reported KAOS-STATUS: complete, but system verification found uncommitted milestones and overrode status to partial."`

#### Files to change

- **`web/src/lib/milestones.ts`** — New utility module for range compression, summary strings, and canonical resume prompts.
- **`web/src/components/agent/MilestoneProgress.vue`** — New reusable component.

#### Acceptance criteria

- [ ] `formatMilestoneRange` compresses contiguous milestone sequences (`BE-1..BE-6`) and preserves gaps cleanly.
- [ ] `buildResumePrompt` outputs the exact FR-4.2 resume instruction format.
- [ ] `MilestoneProgress` renders green badges for completed, amber badges for remaining, and grey badges labelled `"Left for human execution"` for manual milestones.
- [ ] Marker mismatch warning renders when `markerMismatch` is true.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` pass.

---

### FE-3. `AgentsRunsView` and `RunDetailModal` Milestone Progress Integration (`web/src/views/project/AgentsRunsView.vue`, `web/src/components/agent/RunDetailModal.vue`)

#### Description

Surface DoD completion status and milestone breakdowns in both the runs table and the run detail modal (FR-6.3):

1. **`AgentsRunsView.vue`:**
   - In the runs table status cell: when `run.completion_status === 'partial'`, render an amber `Partial` badge alongside a compact milestone pill (e.g., `6/14`) so partial runs are immediately distinguishable from fully completed runs at a glance.
   - When `run.auto_continue_count && run.auto_continue_count > 0`, show a subtle `↻ #N` badge with tooltip `"Auto-continue attempt N"`.
   - In the expanded run detail row: render `<MilestoneProgress mode="compact" ... />` when `run.milestones_total` is present or `run.completion_status` is set.
2. **`RunDetailModal.vue`:**
   - Keep `run` reactive to live WS updates from `agentsStore.runs` (so `completion_status` and milestones appear immediately if the run finishes while the modal is open).
   - Render `<MilestoneProgress mode="detailed" ... />` between the status/metadata grid and `RunSummaryCard` whenever the run has milestone data or `completion_status` is set.
   - Pass `markerMismatch` derived from `Boolean(run.error_details?.marker_mismatch)`.
   - Add human-readable `DETAIL_LABELS` entries for `marker_mismatch` (`"Completion marker mismatch"`) and `dod_reason` (`"Definition of Done detail"`).
   - When `run.completion_status === 'partial'` and `run.target_path` is present, show a **"Resume Agent Run"** button in the modal action bar that enqueues the agent with `buildResumePrompt(run.milestones_completed, run.milestones_remaining)` (reusing the resume action from FE-4 or calling `queueStore.enqueue`).

#### Files to change

- **`web/src/views/project/AgentsRunsView.vue`** — Render partial status pill, milestone count badge, auto-continue indicator, and compact `MilestoneProgress` in expanded rows.
- **`web/src/components/agent/RunDetailModal.vue`** — Render detailed `MilestoneProgress`, live WS sync, diagnostic labels, and resume action on partial runs.

#### Acceptance criteria

- [ ] `AgentsRunsView` visually distinguishes `partial` runs from `complete` runs and shows `completed/total` milestone counts.
- [ ] `RunDetailModal` displays completed vs. remaining vs. manual milestones (e.g., `done: BE-1..BE-6; remaining: BE-7..BE-14`) and flags marker mismatches.
- [ ] Runs without milestone data (legacy runs or non-milestone artifacts) render identically to before with no visual clutter.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` pass.

---

### FE-4. Artifact Views: Partial Progress Pill, One-Click Resume Button, and Manual Milestone Sign-Off (`web/src/components/artifact`, `web/src/views/project`)

#### Description

Eliminate manual status-editing and prompt-writing friction when a plan ends partially (FR-6.3) and provide an in-UI approver sign-off flow for manual milestones (Resolved Question 2):

1. **`KanbanCard.vue` (`web/src/components/artifact/KanbanCard.vue`):**
   - When `artifact.status === 'in-development'` and `artifact.milestone_progress?.completion_status === 'partial'`, render a distinct amber **"Partial Progress"** pill showing `${completed.length}/${total} milestones` (e.g., `6/14 milestones`), with a `title` tooltip listing remaining milestones (`Remaining: BE-7..BE-14`).
2. **`ResumeAgentButton.vue` (`web/src/components/artifact/ResumeAgentButton.vue` — new SFC):**
   - **Props**: `artifact: ArtifactDetail`, `project: string`.
   - Visible when `artifact.status === 'in-development'` and `artifact.milestone_progress?.completion_status === 'partial'` with at least one remaining automated milestone.
   - Resolves the target agent via `agentForArtifact(artifact, agentsStore.agents)` (falling back to `artifact.milestone_progress.agent_name`), checks role permission (`product-owner` or matching agent role) and whether a job for this artifact is already queued/running (mirroring `QueueWorkButton.vue`).
   - Clicking **"Resume Agent Run"** calls `queueStore.enqueue({ project, artifact_path: artifact.path, agent, resume_prompt: buildResumePrompt(completed, remaining) })` and shows a confirmation toast (`"Queued resume run starting at BE-7"`).
   - Displays a tooltip previewing the next milestone (`"Resume <agent> at BE-7 (8 milestones remaining)"`).
3. **`ArtifactEditorView.vue` and `ArtifactModal.vue`:**
   - In the topbar actions of `ArtifactEditorView.vue` (beside `QueueWorkButton`): render `<ResumeAgentButton :artifact="artifact" :project="project" />`.
   - In both `ArtifactEditorView.vue` (non-editing view) and `ArtifactModal.vue`:
     - When `artifact.milestone_progress` is present on a plan artifact, render a compact milestone progress banner with `<MilestoneProgress>` and `<ResumeAgentButton>`.
     - When manual milestones exist (`artifact.frontmatter.manual_milestones?.length` or `artifact.milestone_progress?.milestones_manual?.length`), render a **"Manual / Human Tasks"** list showing each manual milestone's status (`Pending approver sign-off` vs `Approved`). For users holding `approver` or `product-owner` roles, render a **"Check Off / Approve"** button per pending manual milestone calling `artifactsApi.approveManualMilestone(project, artifact.path, id)` and refreshing the artifact.
4. **`ArtifactRunHistory.vue` (`web/src/components/artifact/ArtifactRunHistory.vue`):**
   - Show the compact `Partial (6/14)` badge on historical run rows that ended with `completion_status === 'partial'`.

#### Files to change

- **`web/src/components/artifact/KanbanCard.vue`** — Add amber partial-progress milestone pill for `in-development` plans with partial runs.
- **`web/src/components/artifact/ResumeAgentButton.vue`** — New one-click resume component pre-configured with the generated resume prompt.
- **`web/src/views/project/ArtifactEditorView.vue`** — Integrate `ResumeAgentButton`, milestone progress banner, and manual milestone approver check-off UI.
- **`web/src/components/artifact/ArtifactModal.vue`** — Integrate milestone progress summary, `ResumeAgentButton`, and manual milestone check-off list.
- **`web/src/components/artifact/ArtifactRunHistory.vue`** — Show compact partial/milestone badge per run row.

#### Acceptance criteria

- [ ] Kanban cards for `in-development` plans with a partial run display `"6/14 milestones"` in an amber pill.
- [ ] Artifact detail/editor views show completed vs. remaining milestones and a one-click **"Resume Agent Run"** button that enqueues the agent with the exact `RESUME INSTRUCTION:` preamble.
- [ ] Manual milestones appear as `"Manual / Human Task"` with an approver-only check-off button that calls `POST .../manual-milestones/{id}/approve` and updates the UI immediately.
- [ ] Non-approvers see manual milestone status in read-only mode without an active approve button.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` pass.

---

### FE-5. Agent Configuration Form Support for `definition_of_done` (`web/src/components/agent/AgentConfigForm.vue`, `web/src/views/project/AgentsRunsView.vue`)

#### Description

Allow operators to inspect and configure per-agent Definition of Done settings in the UI without hand-editing YAML, while preserving existing config-merge safety:

1. **`AgentConfigForm.vue`:**
   - Extend `AgentFormData` with optional `definition_of_done?: DefinitionOfDoneConfig`.
   - Initialise form controls from `agent?.definition_of_done` when editing:
     - Checkbox: **Verify plan milestones against git commits** (`milestones`, default true when DoD enabled)
     - Checkbox: **Require `KAOS-STATUS:` completion marker** (`completion_marker`, default true when DoD enabled)
     - Number input: **Max auto-continues** (`max_auto_continues`, min `0`, max `10`, default `0` = disabled) with helper text explaining the zero-progress loop guard.
   - Keep the section collapsible (collapsed by default unless `definition_of_done` is set on the agent) to keep the form uncluttered.
2. **`AgentsRunsView.vue` (`handleAgentFormSubmit`):**
   - Merge `data.definition_of_done` into `entry.definition_of_done` when configured (or delete key when left at unset/empty), preserving all unrelated agent config keys untouched.

#### Files to change

- **`web/src/components/agent/AgentConfigForm.vue`** — Add Definition of Done form controls and `AgentFormData` field.
- **`web/src/views/project/AgentsRunsView.vue`** — Merge `definition_of_done` in `handleAgentFormSubmit`.

#### Acceptance criteria

- [ ] Editing an agent with `definition_of_done` loads its `milestones`, `completion_marker`, and `max_auto_continues` values accurately.
- [ ] Saving updates `lifecycle/config.yaml` cleanly without dropping unrelated keys (`active_status`, `done_on_success`, `bash_allowlist`, etc.).
- [ ] Negative `max_auto_continues` values are prevented by form validation.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` pass.

---

### FE-6. Analytics Reports: Partial Run Rates per Agent and Model (`web/src/components/reports`, `web/src/views/project/ReportsView.vue`)

#### Description

Surface partial-run metrics in the Reports view so operators can see how often runs stop early and compare models and agents (FR-6.3):

1. **`SummaryTiles.vue` (`web/src/components/reports/SummaryTiles.vue`):**
   - Add a **"Partial run rate"** tile displaying `((summary.overall.partial_count / summary.overall.run_count) * 100).toFixed(1) + '%'` (or `'—'` when `run_count === 0`), with subtitle showing `${partial_count} partial` (and auto-continued count if > 0).
2. **`PerModelTable.vue` (`web/src/components/reports/PerModelTable.vue`):**
   - Add two sortable columns after `Success %`:
     - `partial_count` (`"Partial runs"`)
     - `partial_rate` (`"Partial %"`, formatted to 1 decimal place, e.g. `25.0%`)
   - Include both columns in `exportCsv()`.
3. **`PerAgentTable.vue` (`web/src/components/reports/PerAgentTable.vue` — new SFC) & `ReportsView.vue`:**
   - Create `PerAgentTable.vue` mirroring `PerModelTable.vue` styling, sortable columns (`aria-sort`), and CSV export (`agent-usage-per-agent.csv`), rendering `summary.per_agent` with columns: `Agent`, `Runs`, `Success %`, `Partial runs`, `Partial %`, `Auto-continued`, `Total cost`, `Mean cost/run`, `Mean TTFT`, `Cache hit %`.
   - Render `<PerAgentTable :rows="reportsStore.report.summary.per_agent" />` in `ReportsView.vue` below `<PerModelTable />`.

#### Files to change

- **`web/src/components/reports/SummaryTiles.vue`** — Add "Partial run rate" tile.
- **`web/src/components/reports/PerModelTable.vue`** — Add sortable `Partial runs` and `Partial %` columns and CSV export fields.
- **`web/src/components/reports/PerAgentTable.vue`** — New per-agent usage & partial-run breakdown table.
- **`web/src/views/project/ReportsView.vue`** — Render `PerAgentTable`.

#### Acceptance criteria

- [ ] `SummaryTiles` displays overall partial run rate (and `'—'` when zero runs).
- [ ] `PerModelTable` and `PerAgentTable` display sortable `Partial runs` and `Partial %` columns and include them in CSV exports.
- [ ] Models and agents with zero partial runs render `0` / `0.0%` cleanly without `NaN`.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` pass.
