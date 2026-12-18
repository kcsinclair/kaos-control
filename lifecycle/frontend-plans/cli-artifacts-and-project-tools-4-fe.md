---
title: CLI Commands for Artifacts, Questions, Releases and Project Health — Frontend Plan
type: plan-frontend
status: in-development
lineage: cli-artifacts-and-project-tools
parent: lifecycle/requirements/cli-artifacts-and-project-tools-2.md
created: "2026-12-18T08:45:00Z"
release: KC-Release6
---

# CLI Commands for Artifacts, Questions, Releases and Project Health — Frontend Plan

The feature in [[cli-artifacts-and-project-tools-2]] is delivered primarily by the Go backend and CLI ([[cli-artifacts-and-project-tools-3-be]]): the new surface consists of terminal subcommands (`artifacts`, `questions`, `doctor`/`lint`, `project`, `releases show`, `defects`, `reports usage`). Per the requirement's Goals and Non-goals, **no new web view, CLI console, or full-screen terminal UI** is added to the Vue SPA.

The frontend footprint is therefore intentionally small and focused on keeping TypeScript API contracts and real-time UI reactivity aligned with the additive backend endpoints and CLI-driven state mutations (mirroring the pattern established in [[kaos-control-devops-cli-4-fe]]).

Cross-linked plans:
- Backend plan: [[cli-artifacts-and-project-tools-3-be]]
- Test plan: [[cli-artifacts-and-project-tools-5-test]]

## Architecture Conformance

Conforms to `lifecycle/architecture/go-vue.md`, [[adr-0004-embedded-spa-single-binary]], and [[secrets-handling]]:
- Built SPA (`web/dist/`) remains embedded in the single Go binary; `pnpm build` must stay clean after changes.
- No secret material (bearer tokens, credentials) is surfaced in frontend types or state.

---

## Milestone 1 — Synchronise TypeScript API Types and Client Helpers

### Description

Update the SPA's TypeScript interfaces and API client helpers to reflect the additive fields and endpoints introduced in [[cli-artifacts-and-project-tools-3-be]] Milestones 2–3, ensuring strict end-to-end type parity with the Go HTTP responses without altering existing UI flows.

Specifically:
1. `ProjectSummary` gains optional `status?: 'ready' | 'uninitialised' | 'degraded'` returned by `GET /api/projects` (backend Milestone 2).
2. `CreateProjectPayload` gains optional `require_initialised?: boolean` (used by CLI `project register`; web UI continues omitting it).
3. `AgentUsageFilter` gains optional `since?: string`, and `getAgentUsageReport` forwards `since` when present (preserving existing `from`/`to` behaviour).
4. Add lightweight TypeScript interfaces and API helper functions for `POST /api/p/:project/reload` (`ProjectReloadResult`) and `GET /api/p/:project/lint` / `POST /api/p/:project/lint/fix` (`LintFinding`, `LintReport`) so the frontend API module stays a complete typed mirror of the backend surface.

### Files to change

- **`web/src/types/api.ts`**
  - Add optional `status?: 'ready' | 'uninitialised' | 'degraded'` to `ProjectSummary`.
  - Add optional `require_initialised?: boolean` to `CreateProjectPayload`.
  - Add optional `since?: string` to `AgentUsageFilter`.
  - Export `ProjectReloadResult`, `LintSeverity`, `LintFinding`, `LintFixAction`, and `LintReport` matching the Go JSON tags in [[cli-artifacts-and-project-tools-3-be]] Milestones 2–3.
- **`web/src/api/projects.ts`**
  - Export `reloadProject(name: string): Promise<ProjectReloadResult>` calling `POST /p/${encodeURIComponent(name)}/reload`.
- **`web/src/api/reports.ts`**
  - In `getAgentUsageReport`, append `since` query parameter when `filter.since` is provided.
- **New** `web/src/api/lint.ts` (optional thin wrapper)
  - Export `getProjectLint(project: string): Promise<LintReport>` and `fixProjectLint(project: string): Promise<LintReport>`.

### Acceptance criteria

- [ ] `ProjectSummary`, `CreateProjectPayload`, and `AgentUsageFilter` accept the additive backend fields with full TypeScript strictness and zero breaking changes to existing callers.
- [ ] `getAgentUsageReport` serialises `since` when provided and continues sending `from`/`to` unchanged when omitted.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` succeed cleanly.

---

## Milestone 2 — Verify Real-Time WebSocket & UI Compatibility for CLI-Driven Mutations

### Description

CLI commands in [[cli-artifacts-and-project-tools-3-be]] mutate project state through the running daemon's HTTP API, emitting the existing WebSocket events (`artifact.indexed`, `feed.new`, `config.reloaded`). Verify and cover with focused Vitest unit tests that existing SPA stores and components handle these payloads cleanly with no regressions or console errors:

1. **Project store (`web/src/stores/project.ts`):** Tolerates the new `status` field on `ProjectSummary` responses from `GET /api/projects` (and renders cleanly if `status` is omitted in older mocks).
2. **Reports API (`web/src/api/reports.ts`):** Unit-test `since` query-param forwarding alongside existing `from`/`to`/`bucket`/`agent`/`status` params.
3. **CLI-triggered mutations observed in the SPA:** Confirm no frontend code assumes transitions, open-question resolutions, defect creations, or config reloads can only originate from browser UI actions (check `web/src/views/project/ArtifactEditorView.vue`, `web/src/composables/useKanbanBoard.ts`, and `web/src/stores/providerSwitch.ts` event handlers for `artifact.indexed` and `config.reloaded`). Make only minimal defensive fixes if any handler assumes a UI-only payload field.

### Files to change

- **`web/src/stores/__tests__/project.spec.ts`** — Add test case verifying `ProjectSummary` entries carrying `status: 'ready' | 'uninitialised' | 'degraded'` populate `projects` cleanly.
- **New or extend** `web/src/api/__tests__/reports.spec.ts` — Unit test confirming `getAgentUsageReport` forwards `since` when specified and preserves existing `from`/`to` query encoding.
- **New or extend** `web/src/api/__tests__/projects.spec.ts` — Unit test confirming `reloadProject` posts to `/p/<encoded-project>/reload`.
- **`web/src/views/project/ArtifactEditorView.vue`** / **`web/src/composables/useKanbanBoard.ts`** (read-only audit; modify only if a defensive guard is needed for CLI-originated `artifact.indexed` events).

### Acceptance criteria

- [ ] New Vitest specs pass under `cd web && pnpm test`.
- [ ] Existing `cd web && pnpm test` and `cd tests/web && pnpm test` suites pass with zero regressions.
- [ ] No unsolicited UI pages, modals, or terminal widgets are added (respects Non-goals).
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` all pass cleanly from `web/`.
