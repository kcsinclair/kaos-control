---
title: CLI Commands for Queue Management and Agent Runs — Frontend Plan
type: plan-frontend
status: in-development
lineage: cli-queue-and-agent-runs
parent: lifecycle/requirements/cli-queue-and-agent-runs-2.md
created: "2026-12-18T23:05:00Z"
release: KC-Release6
---

# CLI Commands for Queue Management and Agent Runs — Frontend Plan

The feature in [[cli-queue-and-agent-runs-2]] is delivered primarily by the Go backend and CLI ([[cli-queue-and-agent-runs-3-be]]): the new surface consists of terminal subcommands (`kaos-control queue ...` and `kaos-control agents ...`). Per the requirement's Goals and Non-goals, **no new web view, CLI console, or interactive terminal UI** is added to the Vue SPA.

The frontend scope is therefore focused on keeping TypeScript API contracts and real-time queue/agent UI reactivity strictly aligned with the additive backend enhancements and CLI-initiated mutations (following the same lightweight sync pattern used in [[cli-artifacts-and-project-tools-4-fe]] and [[kaos-control-devops-cli-4-fe]]).

Cross-linked plans:
- Backend plan: [[cli-queue-and-agent-runs-3-be]]
- Test plan: [[cli-queue-and-agent-runs-5-test]]

## Architecture Conformance

Conforms to `lifecycle/architecture/go-vue.md`, [[adr-0004-embedded-spa-single-binary]], and [[secrets-handling]]:
- The built SPA (`web/dist/`) remains embedded in the single Go binary; `pnpm build` must succeed cleanly with zero regressions.
- No secret material (bearer tokens, credentials) is added to frontend types, stores, or API calls.

---

## Milestone 1 — Synchronise Queue and Agent TypeScript API Contracts

### Description

Update the SPA's TypeScript interfaces and API client helpers to reflect the additive, backwards-compatible backend changes introduced in [[cli-queue-and-agent-runs-3-be]] Milestone 1:

1. **Custom pause reasons & filtered queue jobs (`web/src/api/queue.ts`):**
   - Widen `QueueSnapshot.pause_reason` from `'rate_limit' | 'insufficient_credits' | 'manual' | null` to `string | null` so custom pause reasons supplied via `kaos-control queue pause --reason "..."` match the TypeScript contract cleanly without unsafe casts.
   - Update `pauseQueue(reason?: string)` to optionally send `{ reason }` when provided (continuing to send `null` when omitted so existing UI buttons behave identically).
   - Export `listQueueJobs(params?: { project?: string; state?: QueueJob['state']; limit?: number })` calling `GET /queue/jobs` with encoded query params so the frontend API module mirrors the complete backend queue surface.
2. **Agent run commits & combined filter params (`web/src/types/api.ts`, `web/src/api/agents.ts`):**
   - Export `CommitInfo` (`{ sha: string; message: string; author: string; when: string }`) in `web/src/types/api.ts` matching Go's `git.CommitInfo`.
   - Update `getRun(project, runId)` in `web/src/api/agents.ts` to return `{ run: AgentRunRow; commits?: CommitInfo[] }`.
   - Allow optional `targetPath` parameter on `listRuns(project, status?, limit = 50, targetPath?)` so callers can combine `status`, `target_path`, and `limit` in one request matching `handleListAgentRuns`.

### Files to change

- **`web/src/types/api.ts`** — Export `CommitInfo`.
- **`web/src/api/queue.ts`** — Widen `QueueSnapshot.pause_reason` to `string | null`; accept optional `reason?: string` in `pauseQueue`; export `listQueueJobs`.
- **`web/src/api/agents.ts`** — Update `getRun` return type to include optional `commits?: CommitInfo[]`; accept optional `targetPath?: string` in `listRuns`.

### Acceptance criteria

- [ ] `QueueSnapshot.pause_reason` accepts both well-known codes (`rate_limit`, `insufficient_credits`, `manual`) and arbitrary CLI pause reasons (`string | null`) under strict TypeScript checking.
- [ ] `pauseQueue()` with no argument continues sending `null`; `pauseQueue('maintenance')` sends `{"reason": "maintenance"}`.
- [ ] `listQueueJobs` and `listRuns` encode optional query parameters cleanly without breaking any existing caller.
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, and `pnpm build` succeed cleanly from `web/`.

---

## Milestone 2 — Surface Custom CLI Pause Reasons & Verify Real-Time WebSocket Reactivity

### Description

Because `kaos-control queue` and `kaos-control agents` route all mutations through the daemon's HTTP API, the server broadcasts live WebSocket events (`queue.added`, `queue.cancelled`, `queue.paused`, `queue.resumed`, `agent.started`, `agent.progress`, `agent.finished`, `agent.failed`) to open browser sessions. Ensure the SPA handles CLI-triggered events cleanly:

1. **Queue store WS handler (`web/src/stores/queue.ts`):**
   - In the `queue.paused` WebSocket case, resolve `pause_reason` as `(p.pause_reason ?? p.reason) as string | null ?? null` so manual pauses triggered by CLI (`kaos-control queue pause --reason "..."`) update the store's `pause_reason` immediately on arrival (previously `Dispatcher.Pause` sent `"reason"` while the store only checked `p.pause_reason`).
   - Update `pause(reason?: string)` action (if exposed) to pass optional `reason` through to `queueApi.pauseQueue(reason)`.
2. **Queue pause banner (`web/src/components/queue/QueuePauseBanner.vue`):**
   - Keep existing labels for `'rate_limit'` (`'Rate limit reached'`), `'insufficient_credits'` (`'Provider account out of credit'`), `'manual'` (`'Manually paused'`), and empty/null (`'Paused'`).
   - When `pause_reason` is a custom non-empty string (e.g. from `kaos-control queue pause --reason "Deploying DB migration"`), display `` `Manually paused: ${r}` `` so operators in the web UI immediately see the reason provided via CLI, while keeping the provider-switch button hidden (`isProviderPause` remains strictly `'rate_limit' | 'insufficient_credits'`).
3. **Vitest coverage:**
   - Extend `web/src/components/queue/__tests__/QueuePauseBanner.spec.ts` to verify custom CLI pause reasons render clearly and do not show the `"Switch Provider & Resume"` button.
   - Add `web/src/stores/__tests__/queue.spec.ts` (or extend existing store specs) verifying `queue.paused` WS events carrying `pause_reason` or `reason`, `queue.resumed` clearing `pause_reason`, and `queueApi.pauseQueue(reason)` / `queueApi.listQueueJobs` request encoding.

### Files to change

- **`web/src/stores/queue.ts`** — Handle both `p.pause_reason` and `p.reason` in `queue.paused` WS handler; accept optional `reason?: string` on `pause`.
- **`web/src/components/queue/QueuePauseBanner.vue`** — Render custom non-empty `pause_reason` strings cleanly in `pauseReasonLabel`.
- **`web/src/components/queue/__tests__/QueuePauseBanner.spec.ts`** — Add test for custom CLI pause reason display and absence of provider-switch CTA.
- **New** `web/src/stores/__tests__/queue.spec.ts` — Unit tests for `queue.paused` / `queue.resumed` WS handling and `pauseQueue` / `listQueueJobs` API helpers.

### Acceptance criteria

- [ ] `QueuePauseBanner.vue` preserves all existing labels for `rate_limit`, `insufficient_credits`, `manual`, and null, and surfaces custom pause reason strings clearly without rendering the provider-switch button.
- [ ] `useQueueStore` updates `snapshot.pause_reason` from `queue.paused` WS events containing either `pause_reason` or `reason`, and clears it on `queue.resumed`.
- [ ] No unsolicited UI views, modals, or terminal widgets are added (respects Non-goals).
- [ ] `pnpm run lint`, `pnpm exec vue-tsc --noEmit`, `pnpm test`, and `pnpm build` pass cleanly from `web/`, and `cd tests/web && pnpm test` passes with zero regressions.
