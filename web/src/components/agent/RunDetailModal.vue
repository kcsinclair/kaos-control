<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

<script setup lang="ts">
import { ref, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import * as agentsApi from '@/api/agents'
import type { AgentRunRow, AgentMilestoneReport, RunResult } from '@/types/api'
import RunSummaryCard from './RunSummaryCard.vue'
import RunDenialSummary from './RunDenialSummary.vue'
import RunFailureBanner from './RunFailureBanner.vue'
import RawLogModal from './RawLogModal.vue'
import TestRunSummaryCard from './TestRunSummaryCard.vue'
import MilestoneProgress from './MilestoneProgress.vue'
import { useAgentsStore } from '@/stores/agents'
import { useProviderSwitchStore } from '@/stores/providerSwitch'
import { useQueueStore } from '@/stores/queue'
import { useUiStore } from '@/stores/ui'
import { parseLogTurns } from '@/lib/logParser'
import { buildResumePrompt } from '@/lib/milestones'
import type { RunTurn } from '@/types/api'

const props = defineProps<{
  project: string
  runId: string
}>()

const emit = defineEmits<{ close: [] }>()

const run = ref<AgentRunRow | null>(null)
const loading = ref(true)
const error = ref<string | null>(null)

const runResult = ref<RunResult | null>(null)
const resultLoading = ref(false)

const parsedTurns = ref<RunTurn[]>([])
const expandedTurns = ref<Set<number>>(new Set())
const expandedToolArgs = ref<Set<string>>(new Set())
const expandedToolResults = ref<Set<string>>(new Set())

function toggleTurn(turnNum: number) {
  if (expandedTurns.value.has(turnNum)) {
    expandedTurns.value.delete(turnNum)
  } else {
    expandedTurns.value.add(turnNum)
  }
}

function toggleToolArg(id: string) {
  if (expandedToolArgs.value.has(id)) {
    expandedToolArgs.value.delete(id)
  } else {
    expandedToolArgs.value.add(id)
  }
}

function toggleToolRes(id: string) {
  if (expandedToolResults.value.has(id)) {
    expandedToolResults.value.delete(id)
  } else {
    expandedToolResults.value.add(id)
  }
}

const TERMINAL_RUN_STATUSES = new Set(['done', 'failed', 'killed', 'killed-timeout'])
const showRawLog = ref(false)
const resuming = ref(false)
const agentsStore = useAgentsStore()
const providerSwitchStore = useProviderSwitchStore()
const queueStore = useQueueStore()
const ui = useUiStore()

// FR-7.3: this run was interrupted with a suspected partial commit and is
// held pending an operator decision — no auto-rerun or auto-rollback.
const isAwaitingOperatorDecision = computed(() => {
  const agent = providerSwitchStore.status.agents.find((a) => a.agent === run.value?.agent_name)
  return !!agent?.awaiting_decision && agent.awaiting_decision_job_id === props.runId
})

// Files under lifecycle/ are artifacts and link to the editor; other produced
// files (code, config) are shown as plain paths.
function isLifecycleArtifact(path: string): boolean {
  return path.startsWith('lifecycle/') && path.endsWith('.md')
}
function artifactLink(path: string): string {
  return `/p/${encodeURIComponent(props.project)}/artifacts/${path}`
}

// When a run finishes while the modal is open, pick up the result from the store.
watch(
  () => agentsStore.runResults.get(props.runId),
  (newResult) => {
    if (newResult && !runResult.value) {
      runResult.value = newResult
      resultLoading.value = false
    }
  },
)

// Keep `run` synchronized with live WS updates in agentsStore.runs (e.g. when
// a run finishes or emits DoD milestone updates while the modal is open).
watch(
  () => agentsStore.runs.find((r) => r.run_id === props.runId),
  (live) => {
    if (!live || !run.value) return
    run.value = {
      ...run.value,
      status: live.status,
      finished_at: live.finished_at ?? run.value.finished_at,
      artifacts_produced: live.artifacts_produced?.length ? live.artifacts_produced : run.value.artifacts_produced,
      failure_reason: live.failure_reason !== undefined ? live.failure_reason : run.value.failure_reason,
      error_details: live.error_details !== undefined ? live.error_details : run.value.error_details,
      completion_status: live.completion_status !== undefined ? live.completion_status : run.value.completion_status,
      milestones_total: live.milestones_total !== undefined ? live.milestones_total : run.value.milestones_total,
      milestones_completed: live.milestones_completed !== undefined ? live.milestones_completed : run.value.milestones_completed,
      milestones_remaining: live.milestones_remaining !== undefined ? live.milestones_remaining : run.value.milestones_remaining,
      milestones_manual: live.milestones_manual !== undefined ? live.milestones_manual : run.value.milestones_manual,
      auto_continue_count: live.auto_continue_count !== undefined ? live.auto_continue_count : run.value.auto_continue_count,
      milestone_reports: live.milestone_reports !== undefined ? live.milestone_reports : run.value.milestone_reports,
    }
  },
  { deep: true },
)

// Focus management: save element that had focus before the modal opened.
let previousFocus: HTMLElement | null = null

onMounted(async () => {
  previousFocus = document.activeElement as HTMLElement | null
  if (!providerSwitchStore.status.agents.length) {
    void providerSwitchStore.fetchStatus(props.project)
  }
  try {
    const data = await agentsApi.getRun(props.project, props.runId)
    run.value = data.run
    if (data.run && TERMINAL_RUN_STATUSES.has(data.run.status)) {
      // Check store cache first (populated by WS events) before calling API.
      const cached = agentsStore.getRunResult(props.runId)
      if (cached) {
        runResult.value = cached
      } else {
        resultLoading.value = true
        const { result } = await agentsApi.getRunResult(props.project, props.runId)
        runResult.value = result
        resultLoading.value = false
      }
    }

    try {
      const log = await agentsApi.getRunLog(props.project, props.runId)
      if (log) {
        parsedTurns.value = parseLogTurns(log)
        // Auto-expand last 3 turns
        parsedTurns.value.slice(-3).forEach((t) => expandedTurns.value.add(t.turn_number))
      }
    } catch {
      // Non-fatal if log file is not yet created or unreadable
    }
  } catch (e: unknown) {
    error.value = e instanceof Error ? e.message : 'Failed to load run'
  } finally {
    loading.value = false
  }
})

onBeforeUnmount(() => {
  previousFocus?.focus()
})

function formatDatetime(iso: string | undefined): string {
  if (!iso) return '—'
  return new Date(iso).toLocaleString()
}

// Driver id recorded on the run itself (immutable, set at run-start) takes
// precedence over the agent's current config, which may have since changed.
function runDriverId(r: AgentRunRow): string | undefined {
  return r.driver || agentsStore.agents.find((agent) => agent.name === r.agent_name)?.driver
}

function driverLabel(driver: string): string {
  if (driver === 'ollama') return 'Ollama'
  if (driver === 'claude-code-cli') return 'Claude Code'
  if (driver === 'claude-mediated') return 'Claude Mediated'
  if (driver === 'codex-cli') return 'Codex'
  if (driver === 'gemini') return 'Gemini'
  if (driver === 'gemini-cli') return 'Gemini CLI'
  if (driver === 'openai-compatible') return 'OpenAI Compatible'
  return driver
}

function runDriverDisplay(r: AgentRunRow): string {
  const driver = runDriverId(r)
  return driver ? driverLabel(driver) : '—'
}

function agentHasTokenMetrics(r: AgentRunRow): boolean {
  const driver = runDriverId(r)
  if (!driver) return true
  return driver === 'claude-code-cli' || driver === 'claude-mediated' || driver === 'openai-compatible'
}

// Recorded run.provider (immutable) takes precedence over the agent's
// current config, which may have since switched providers.
function providerNameFor(r: AgentRunRow): string | undefined {
  return r.provider || agentsStore.agents.find((agent) => agent.name === r.agent_name)?.provider
}

// Warmup state lives only on the agentsStore's live (WS-updated) copy of the
// run, never on the snapshot this modal fetched once via GET /runs/:id.
const liveWarmup = computed(() => agentsStore.runs.find((r) => r.run_id === props.runId)?.warmup_state ?? null)
const isWarmingUp = computed(() =>
  run.value?.status === 'running' && (liveWarmup.value === 'model_loading' || liveWarmup.value === 'warming_up'),
)
const warmupDetail = computed(() => agentsStore.runs.find((r) => r.run_id === props.runId)?.warmup_message ?? null)

// Live merged milestone progress from WS updates (agentsStore) and the fetched run snapshot.
const milestoneState = computed(() => {
  const liveSnap = agentsStore.milestonesForRun(props.runId)
  const liveRun = agentsStore.runs.find((r) => r.run_id === props.runId)
  const liveReports = agentsStore.milestoneReportsByRun.get(props.runId) ?? []
  const snapshot = run.value

  const completionStatus =
    liveSnap?.completion_status ??
    liveRun?.completion_status ??
    snapshot?.completion_status ??
    null

  const isAuthoritativeDoD = Boolean(liveSnap?.completion_status)
  const completedSeen = new Set<string>()
  const completed: string[] = []
  const completedSources = isAuthoritativeDoD
    ? [liveSnap?.milestones_completed]
    : [snapshot?.milestones_completed, liveRun?.milestones_completed, liveSnap?.milestones_completed]
  for (const list of completedSources) {
    if (!list) continue
    for (const id of list) {
      if (id && !completedSeen.has(id)) {
        completedSeen.add(id)
        completed.push(id)
      }
    }
  }

  const rawRemaining =
    liveSnap?.milestones_remaining ??
    liveRun?.milestones_remaining ??
    snapshot?.milestones_remaining ??
    []
  const remainingSeen = new Set<string>()
  const remaining: string[] = []
  for (const id of rawRemaining) {
    if (id && !completedSeen.has(id) && !remainingSeen.has(id)) {
      remainingSeen.add(id)
      remaining.push(id)
    }
  }

  const rawManual =
    liveSnap?.milestones_manual ??
    liveRun?.milestones_manual ??
    snapshot?.milestones_manual ??
    []
  const manualSeen = new Set<string>()
  const manual: string[] = []
  for (const id of rawManual) {
    if (id && !manualSeen.has(id)) {
      manualSeen.add(id)
      manual.push(id)
    }
  }

  const total =
    (typeof liveSnap?.milestones_total === 'number' && liveSnap.milestones_total > 0
      ? liveSnap.milestones_total
      : undefined) ??
    (typeof liveRun?.milestones_total === 'number' && liveRun.milestones_total > 0
      ? liveRun.milestones_total
      : undefined) ??
    (typeof snapshot?.milestones_total === 'number' && snapshot.milestones_total > 0
      ? snapshot.milestones_total
      : 0)

  const autoContinueCount =
    liveSnap?.auto_continue_count ??
    liveRun?.auto_continue_count ??
    snapshot?.auto_continue_count ??
    0

  const markerMismatch = Boolean(
    liveSnap?.marker_mismatch ||
      liveRun?.error_details?.marker_mismatch ||
      snapshot?.error_details?.marker_mismatch,
  )

  const reports: AgentMilestoneReport[] = []
  const reportIndex = new Map<string, number>()
  for (const list of [
    snapshot?.milestone_reports,
    liveRun?.milestone_reports,
    liveReports,
  ]) {
    if (!list) continue
    for (const entry of list) {
      if (!entry?.milestone) continue
      const existingIdx = reportIndex.get(entry.milestone)
      if (existingIdx !== undefined) {
        reports[existingIdx] = entry
      } else {
        reportIndex.set(entry.milestone, reports.length)
        reports.push(entry)
      }
    }
  }

  const hasData =
    completed.length > 0 ||
    remaining.length > 0 ||
    manual.length > 0 ||
    reports.length > 0 ||
    Boolean(completionStatus)
  const reportedCount = completed.length || reports.length
  const summaryText =
    total > 0
      ? `${completed.length} / ${total} milestones completed`
      : reportedCount > 0
        ? `${reportedCount} milestone${reportedCount === 1 ? '' : 's'} reported`
        : ''

  return {
    completionStatus,
    completed,
    remaining,
    manual,
    total,
    autoContinueCount,
    markerMismatch,
    reports,
    hasData,
    summaryText,
  }
})

const canResumeRun = computed(() =>
  Boolean(
    run.value?.target_path &&
      milestoneState.value.completionStatus === 'partial' &&
      run.value.status !== 'running',
  ),
)

const isAlreadyQueued = computed(() => {
  const path = run.value?.target_path
  if (!path) return false
  const snap = queueStore.snapshot
  if (snap.running?.project === props.project && snap.running.artifact_path === path) return true
  return snap.pending.some((j) => j.project === props.project && j.artifact_path === path)
})

async function handleResumeRun() {
  if (!run.value?.target_path || resuming.value || isAlreadyQueued.value) return
  resuming.value = true
  try {
    const resumePrompt = buildResumePrompt(
      milestoneState.value.completed,
      milestoneState.value.remaining,
    )
    await queueStore.enqueue({
      project: props.project,
      artifact_path: run.value.target_path,
      agent: run.value.agent_name,
      resume_prompt: resumePrompt,
    })
    const nextMs = milestoneState.value.remaining[0]
    ui.success(nextMs ? `Queued resume run starting at ${nextMs}` : 'Queued resume run')
  } catch (e: unknown) {
    ui.error(e instanceof Error ? e.message : 'Failed to enqueue resume run')
  } finally {
    resuming.value = false
  }
}

// Human labels for the known error_details keys (ClassifyRunError /
// recordPreflightFailure); anything else falls back to its raw key so a
// future backend field still renders instead of being silently dropped.
const DETAIL_LABELS: Record<string, string> = {
  message: 'Error message',
  stderr_excerpt: 'Stderr excerpt',
  observed_permission_mode: 'Observed permission mode',
  provider: 'Provider',
  model: 'Model',
  base_url: 'Endpoint',
  status_code: 'HTTP status',
  marker_mismatch: 'Completion marker mismatch',
  dod_reason: 'Definition of Done detail',
}

function detailLabel(key: string): string {
  return DETAIL_LABELS[key] ?? key
}

function diagnosticEntries(details: Record<string, unknown> | null | undefined): Array<[string, string]> {
  if (!details) return []
  return Object.entries(details)
    .filter(([, v]) => v !== null && v !== undefined && v !== '')
    .map(([k, v]) => [detailLabel(k), typeof v === 'string' ? v : JSON.stringify(v)])
}

function handleKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    emit('close')
    return
  }
  // Focus trap: keep Tab/Shift+Tab inside the modal panel.
  if (e.key === 'Tab') {
    const panel = (e.currentTarget as HTMLElement).querySelector<HTMLElement>('.rdm-panel')
    if (!panel) return
    const focusable = Array.from(
      panel.querySelectorAll<HTMLElement>(
        'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])',
      ),
    ).filter((el) => !el.hasAttribute('disabled'))
    if (!focusable.length) { e.preventDefault(); return }
    const first = focusable[0]
    const last = focusable[focusable.length - 1]
    if (e.shiftKey) {
      if (document.activeElement === first) { e.preventDefault(); last.focus() }
    } else {
      if (document.activeElement === last) { e.preventDefault(); first.focus() }
    }
  }
}

</script>

<template>
  <Teleport to="body">
    <div
      class="rdm-overlay"
      role="dialog"
      aria-modal="true"
      aria-label="Run details"
      tabindex="-1"
      @keydown="handleKeydown"
    >
      <div class="rdm-panel">
        <div class="rdm-header">
          <h3 class="rdm-title">Run Details</h3>
          <button class="rdm-close" aria-label="Close" @click="emit('close')">✕</button>
        </div>

        <div v-if="loading" class="rdm-state">Loading…</div>
        <div v-else-if="error" class="rdm-state rdm-state--error">{{ error }}</div>

        <div v-else-if="run" class="rdm-body">
          <!-- Run ID -->
          <div class="rdm-field">
            <div class="rdm-field-label">Run ID</div>
            <div class="rdm-field-value rdm-mono">{{ run.run_id }}</div>
          </div>

          <!-- Agent / Role -->
          <div class="rdm-row">
            <div class="rdm-field">
              <div class="rdm-field-label">Agent</div>
              <div class="rdm-field-value">{{ run.agent_name }}</div>
            </div>
            <div class="rdm-field">
              <div class="rdm-field-label">Role</div>
              <div class="rdm-field-value">{{ run.role || '—' }}</div>
            </div>
          </div>

          <!-- Driver / Provider -->
          <div class="rdm-row">
            <div class="rdm-field">
              <div class="rdm-field-label">Driver</div>
              <div class="rdm-field-value">{{ runDriverDisplay(run) }}</div>
            </div>
            <div class="rdm-field">
              <div class="rdm-field-label">Provider</div>
              <div class="rdm-field-value">{{ run.provider || '—' }}</div>
            </div>
          </div>

          <!-- Target path -->
          <div class="rdm-field">
            <div class="rdm-field-label">Target path</div>
            <div class="rdm-field-value rdm-mono">{{ run.target_path }}</div>
          </div>

          <!-- Timestamps & TTFT -->
          <div class="rdm-row">
            <div class="rdm-field">
              <div class="rdm-field-label">Started at</div>
              <div class="rdm-field-value">{{ formatDatetime(run.started_at) }}</div>
            </div>
            <div class="rdm-field">
              <div class="rdm-field-label">Finished at</div>
              <div class="rdm-field-value">{{ formatDatetime(run.finished_at) }}</div>
            </div>
          </div>

          <!-- Status / Exit code / TTFT -->
          <div class="rdm-row">
            <div class="rdm-field">
              <div class="rdm-field-label">Status</div>
              <div class="rdm-field-value">
                <span class="status-chip" :data-status="run.status" :aria-label="`Status: ${run.status}`">
                  {{ run.status }}
                </span>
              </div>
            </div>
            <div class="rdm-field">
              <div class="rdm-field-label">Exit code</div>
              <div class="rdm-field-value">{{ run.exit_code != null ? run.exit_code : '—' }}</div>
            </div>
          </div>

          <div v-if="run.ttft_ms != null" class="rdm-field">
            <div class="rdm-field-label">Time To First Token (TTFT)</div>
            <div class="rdm-field-value">{{ run.ttft_ms }} ms</div>
          </div>

          <!-- FR-7.3: suspected partial commit, awaiting operator decision -->
          <div v-if="isAwaitingOperatorDecision" class="rdm-awaiting-decision" role="alert">
            <strong class="rdm-awaiting-decision-heading">Awaiting operator decision</strong>
            <p class="rdm-awaiting-decision-body">
              This run was interrupted while {{ run.agent_name }} may have been mid-write, so a
              partial commit is suspected. kaos-control will not automatically re-run or roll
              back this job — review the files this run may have touched before deciding whether
              to re-run {{ run.agent_name }}.
            </p>
          </div>

          <!-- Failure banner with structured diagnostics and remediation -->
          <RunFailureBanner
            v-if="run.status === 'failed' && run.failure_reason"
            :failure-reason="run.failure_reason"
            :observed-mode="run.observed_permission_mode"
            :remediation="run.remediation"
            :error-details="run.error_details"
            :provider-name="providerNameFor(run)"
          />
          <!-- Collapsible diagnostic info: whatever error_details the backend sent -->
          <details v-if="diagnosticEntries(run.error_details).length" class="rdm-field rdm-diagnostics">
            <summary class="rdm-diagnostics-summary">Diagnostic Info</summary>
            <dl class="rdm-diagnostics-list">
              <template v-for="[label, value] in diagnosticEntries(run.error_details)" :key="label">
                <dt class="rdm-diagnostics-key">{{ label }}</dt>
                <dd class="rdm-diagnostics-value">{{ value }}</dd>
              </template>
            </dl>
          </details>
          <!-- Denial notice for done runs with denials (on_denial: continue) -->
          <RunFailureBanner
            v-if="run.status === 'done' && run.denied_tool_calls?.length"
            :denial-count="run.denied_tool_calls.length"
          />
          <!-- Denied-calls summary -->
          <RunDenialSummary
            v-if="run.denied_tool_calls?.length"
            :denials="run.denied_tool_calls"
            :observe-only="agentsStore.agents.find(a => a.name === run.agent_name)?.observe_only"
          />

          <!-- Milestone Progress (Definition of Done FR-6.3 & MCP FR-21) -->
          <div v-if="milestoneState.hasData" class="rdm-field rdm-milestones">
            <div class="rdm-milestones-header">
              <div class="rdm-field-label">Milestone Progress</div>
              <span
                v-if="milestoneState.summaryText"
                class="rdm-milestones-summary"
                role="status"
                aria-live="polite"
              >
                {{ milestoneState.summaryText }}
              </span>
            </div>

            <MilestoneProgress
              mode="detailed"
              :completion-status="milestoneState.completionStatus"
              :total="milestoneState.total || null"
              :completed="milestoneState.completed"
              :remaining="milestoneState.remaining"
              :manual="milestoneState.manual"
              :auto-continue-count="milestoneState.autoContinueCount"
              :marker-mismatch="milestoneState.markerMismatch"
            />

            <ol
              v-if="milestoneState.reports.length"
              class="rdm-milestone-reports"
              role="list"
              aria-label="Milestone reports"
            >
              <li
                v-for="rep in milestoneState.reports"
                :key="`${rep.milestone}-${rep.timestamp}`"
                class="rdm-milestone-report-row"
              >
                <span class="rdm-milestone-report-id">{{ rep.milestone }}</span>
                <span v-if="rep.next" class="rdm-milestone-report-next">→ {{ rep.next }}</span>
                <span v-if="rep.note" class="rdm-milestone-report-note">{{ rep.note }}</span>
                <time class="rdm-milestone-report-time" :datetime="rep.timestamp">
                  {{ new Date(rep.timestamp).toLocaleTimeString() }}
                </time>
              </li>
            </ol>
          </div>

          <!-- Run summary card (terminal runs only) -->
          <div v-if="TERMINAL_RUN_STATUSES.has(run.status)">
            <div v-if="resultLoading" class="rdm-state">Loading summary…</div>
            <RunSummaryCard
              v-else
              :result="runResult"
              :driver-available="agentHasTokenMetrics(run)"
            />
          </div>

          <!-- Test-runner run summary -->
          <TestRunSummaryCard
            v-if="run.run_summary"
            :summary="run.run_summary"
          />

          <!-- Warmup indicator — shown before any turn has streamed a token -->
          <div v-if="isWarmingUp" class="rdm-warmup" role="status" aria-live="polite">
            <span class="rdm-warmup-dot" aria-hidden="true"></span>
            <span>Warming up model weights in memory...<template v-if="warmupDetail"> {{ warmupDetail }}</template></span>
          </div>

          <!-- Multi-turn timeline -->
          <div v-if="parsedTurns.length" class="rdm-field">
            <div class="rdm-field-label">Turn Timeline ({{ parsedTurns.length }} turn{{ parsedTurns.length === 1 ? '' : 's' }})</div>
            <div class="rdm-turns-timeline">
              <div
                v-for="turn in parsedTurns"
                :key="turn.turn_number"
                class="rdm-turn-card"
                :class="{ 'rdm-turn-card--recovered': turn.is_recovered }"
              >
                <div class="rdm-turn-header" @click="toggleTurn(turn.turn_number)">
                  <span class="rdm-turn-badge" :data-role="turn.role">
                    {{ turn.role === 'system' ? 'System Prompt' : turn.role === 'user' ? 'User Prompt' : `Turn ${turn.turn_number}` }}
                  </span>
                  <span v-if="turn.is_recovered" class="rdm-recovery-badge" title="Recovered native tool-call (FR-5a)">
                    ⚡ Recovered Call
                  </span>
                  <span v-if="turn.tool_calls?.length" class="rdm-turn-tool-count">
                    {{ turn.tool_calls.length }} tool call{{ turn.tool_calls.length === 1 ? '' : 's' }}
                  </span>
                  <span class="rdm-turn-toggle">{{ expandedTurns.has(turn.turn_number) ? '▲' : '▼' }}</span>
                </div>

                <div v-if="expandedTurns.has(turn.turn_number)" class="rdm-turn-body">
                  <!-- Assistant reasoning or text -->
                  <div v-if="turn.content" class="rdm-turn-content">
                    <pre class="rdm-turn-text">{{ turn.content }}</pre>
                  </div>

                  <!-- Tool calls in this turn -->
                  <div v-if="turn.tool_calls?.length" class="rdm-tool-calls-list">
                    <div
                      v-for="tc in turn.tool_calls"
                      :key="tc.id"
                      class="rdm-tool-card"
                    >
                      <div class="rdm-tool-header">
                        <span class="rdm-tool-name">{{ tc.name }}</span>
                        <span class="rdm-tool-id">{{ tc.id }}</span>
                        <span v-if="tc.is_recovered" class="rdm-tool-rec-tag" title="Recovered native format (FR-5a)">FR-5a</span>
                      </div>

                      <!-- Arguments -->
                      <div v-if="tc.arguments" class="rdm-tool-block">
                        <div class="rdm-tool-block-header" @click="toggleToolArg(tc.id)">
                          <span>Arguments</span>
                          <span class="rdm-tool-toggle">{{ expandedToolArgs.has(tc.id) ? '▲' : '▼' }}</span>
                        </div>
                        <pre v-if="expandedToolArgs.has(tc.id)" class="rdm-code-block">{{ tc.arguments }}</pre>
                      </div>

                      <!-- Result -->
                      <div v-if="tc.result" class="rdm-tool-block">
                        <div class="rdm-tool-block-header" @click="toggleToolRes(tc.id)">
                          <span>Output</span>
                          <span class="rdm-tool-toggle">{{ expandedToolResults.has(tc.id) ? '▲' : '▼' }}</span>
                        </div>
                        <pre v-if="expandedToolResults.has(tc.id)" class="rdm-code-block rdm-code-block--res">{{ tc.result }}</pre>
                      </div>
                    </div>
                  </div>
                </div>
              </div>
            </div>
          </div>

          <!-- Permission events -->
          <div v-if="agentsStore.permissionEvents.get(props.runId)?.length" class="rdm-field">
            <div class="rdm-field-label">Permission Events</div>
            <div class="rdm-perm-list">
              <div
                v-for="(ev, idx) in agentsStore.permissionEvents.get(props.runId)"
                :key="idx"
                class="rdm-perm-row"
              >
                <span class="rdm-perm-chip" :data-decision="ev.decision">{{ ev.decision }}</span>
                <span class="rdm-perm-tool">{{ ev.tool_name }}</span>
                <span class="rdm-perm-target">{{ ev.target_path ?? ev.command ?? '' }}</span>
                <span class="rdm-perm-reason">{{ ev.reason }}</span>
                <span class="rdm-perm-time">{{ new Date(ev.timestamp).toLocaleTimeString() }}</span>
              </div>
            </div>
          </div>

          <!-- Stderr tail -->
          <div class="rdm-field" v-if="run.stderr_tail">
            <div class="rdm-field-label">Stderr tail</div>
            <pre class="rdm-log rdm-log--err">{{ run.stderr_tail }}</pre>
          </div>

          <!-- Files created / modified -->
          <div class="rdm-field" v-if="run.artifacts_produced?.length">
            <div class="rdm-field-label">Files created / modified</div>
            <ul class="rdm-artifacts">
              <li v-for="p in run.artifacts_produced" :key="p" class="rdm-artifact-path rdm-mono">
                <router-link
                  v-if="isLifecycleArtifact(p)"
                  :to="artifactLink(p)"
                  class="rdm-artifact-link"
                  @click="emit('close')"
                >{{ p }}</router-link>
                <span v-else>{{ p }}</span>
              </li>
            </ul>
          </div>

          <div
            v-if="!run.stderr_tail && !run.artifacts_produced?.length"
            class="rdm-state"
          >No output recorded.</div>

          <!-- Action bar: Resume Agent Run (on partial runs) & View Full Log -->
          <div class="rdm-log-action">
            <button
              v-if="canResumeRun"
              type="button"
              class="rdm-btn-resume"
              :disabled="resuming || isAlreadyQueued"
              :title="isAlreadyQueued ? 'A job for this artifact is already queued or running' : (milestoneState.remaining[0] ? `Resume ${run.agent_name} at ${milestoneState.remaining[0]}` : `Resume ${run.agent_name}`)"
              @click="handleResumeRun"
            >{{ isAlreadyQueued ? 'Resume Queued' : resuming ? 'Queueing…' : 'Resume Agent Run' }}</button>
            <button
              type="button"
              class="rdm-btn-log"
              :disabled="run.status === 'running'"
              :title="run.status === 'running' ? 'Log not yet available while run is in progress' : 'View the full raw log'"
              @click="showRawLog = true"
            >View Full Log</button>
          </div>
        </div>
      </div>
    </div>
  </Teleport>

  <!-- Raw log modal — uses its own Teleport internally -->
  <RawLogModal
    v-if="showRawLog"
    :project="project"
    :run-id="runId"
    @close="showRawLog = false"
  />
</template>

<style scoped>
.rdm-overlay {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.55);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 300;
  padding: var(--space-6);
}
.rdm-panel {
  position: relative;
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-lg);
  width: 100%;
  max-width: 900px;
  max-height: 85vh;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
.rdm-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: var(--space-5) var(--space-6) var(--space-3);
  border-bottom: 1px solid var(--color-border);
  flex-shrink: 0;
}
.rdm-title {
  font-size: var(--text-lg);
  font-weight: 600;
  margin: 0;
  color: var(--color-text);
}
.rdm-close {
  background: none;
  border: none;
  font-size: var(--text-lg);
  color: var(--color-text-muted);
  cursor: pointer;
  line-height: 1;
  padding: var(--space-1);
}
.rdm-close:hover { color: var(--color-text); }
.rdm-body {
  flex: 1;
  overflow-y: auto;
  padding: var(--space-5) var(--space-6);
  display: flex;
  flex-direction: column;
  gap: var(--space-4);
}
.rdm-state {
  padding: var(--space-6);
  font-size: var(--text-sm);
  color: var(--color-text-muted);
}
.rdm-state--error { color: #dc2626; }
.rdm-row {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: var(--space-4);
}
.rdm-field {
  display: flex;
  flex-direction: column;
  gap: var(--space-1);
}
.rdm-field-label {
  font-size: 11px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: var(--color-text-muted);
}
.rdm-field-value {
  font-size: var(--text-sm);
  color: var(--color-text);
}
.rdm-mono {
  font-family: monospace;
  font-size: 12px;
  word-break: break-all;
}
.rdm-log {
  font-family: monospace;
  font-size: 12px;
  background: #0f172a;
  color: #e2e8f0;
  padding: var(--space-3);
  border-radius: var(--radius-sm);
  overflow-x: auto;
  max-height: 200px;
  overflow-y: auto;
  white-space: pre-wrap;
  word-break: break-all;
  margin: 0;
}
.rdm-log--err { color: #fca5a5; }
.rdm-artifacts {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: var(--space-1);
}
.rdm-artifact-path {
  font-size: 12px;
  color: var(--color-text);
}
.rdm-artifact-link {
  color: var(--color-accent);
  text-decoration: none;
}
.rdm-artifact-link:hover {
  text-decoration: underline;
}

.rdm-warmup {
  display: flex;
  align-items: center;
  gap: var(--space-2);
  font-size: var(--text-sm);
  font-weight: 500;
  color: #92400e;
  background: #fef3c7;
  border: 1px solid #f59e0b;
  border-radius: var(--radius-sm);
  padding: var(--space-2) var(--space-3);
}
@media (prefers-color-scheme: dark) {
  .rdm-warmup {
    color: #fde68a;
    background: rgba(245, 158, 11, 0.15);
    border-color: #d97706;
  }
}
.rdm-warmup-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: #22d3ee;
  flex-shrink: 0;
  animation: rdm-warmup-pulse 1.4s ease-in-out infinite;
}
@keyframes rdm-warmup-pulse {
  0%, 100% { opacity: 1; transform: scale(1); }
  50%       { opacity: 0.5; transform: scale(0.7); }
}

.rdm-awaiting-decision {
  border: 1px solid var(--color-error);
  background: var(--badge-blocked-bg);
  color: var(--badge-blocked-text);
  border-radius: var(--radius-md);
  padding: var(--space-3) var(--space-4);
}
.rdm-awaiting-decision-heading {
  font-size: var(--text-sm);
  font-weight: 600;
}
.rdm-awaiting-decision-body {
  font-size: var(--text-sm);
  line-height: 1.5;
  margin: var(--space-1) 0 0 0;
}

.rdm-diagnostics {
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  padding: var(--space-2) var(--space-3);
}
.rdm-diagnostics-summary {
  font-size: var(--text-sm);
  font-weight: 500;
  cursor: pointer;
  color: var(--color-text);
}
.rdm-diagnostics-list {
  margin: var(--space-2) 0 0 0;
  display: grid;
  grid-template-columns: max-content 1fr;
  gap: var(--space-1) var(--space-3);
}
.rdm-diagnostics-key {
  font-size: 11px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: var(--color-text-muted);
}
.rdm-diagnostics-value {
  font-size: 12px;
  font-family: monospace;
  color: var(--color-text);
  word-break: break-word;
  margin: 0;
}

/* Status chip — matches AgentsRunsView */
.status-chip {
  display: inline-block;
  padding: 1px 8px;
  border-radius: 99px;
  font-size: 11px;
  font-weight: 500;
  background: var(--color-border);
  color: var(--color-text);
}
.status-chip[data-status="running"]        { background: var(--badge-approved-bg);     color: var(--badge-approved-text); }
.status-chip[data-status="done"]           { background: var(--badge-done-bg);          color: var(--badge-done-text); }
.status-chip[data-status="failed"]         { background: var(--badge-blocked-bg);       color: var(--badge-blocked-text); }
.status-chip[data-status="killed"]         { background: var(--badge-blocked-bg);       color: var(--badge-blocked-text); }
.status-chip[data-status="killed-timeout"] { background: var(--badge-in-progress-bg);  color: var(--badge-in-progress-text); }

/* Permission events */
.rdm-perm-list {
  display: flex;
  flex-direction: column;
  gap: var(--space-1);
}
.rdm-perm-row {
  display: flex;
  align-items: baseline;
  gap: var(--space-2);
  font-size: 12px;
}
.rdm-perm-chip {
  display: inline-block;
  padding: 1px 6px;
  border-radius: 99px;
  font-size: 10px;
  font-weight: 600;
  flex-shrink: 0;
}
.rdm-perm-chip[data-decision="allow"] { background: var(--badge-done-bg); color: var(--badge-done-text); }
.rdm-perm-chip[data-decision="deny"]  { background: var(--badge-blocked-bg); color: var(--badge-blocked-text); }
.rdm-perm-tool { font-family: monospace; font-weight: 600; color: var(--color-text); flex-shrink: 0; }
.rdm-perm-target { font-family: monospace; color: var(--color-text-muted); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 280px; }
.rdm-perm-reason { color: var(--color-text-muted); flex: 1; }
.rdm-perm-time { color: var(--color-text-muted); flex-shrink: 0; font-size: 11px; }

.rdm-log-action {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-2);
  padding-top: var(--space-2);
}
.rdm-btn-resume {
  font-size: var(--text-sm);
  font-weight: 600;
  padding: var(--space-1) var(--space-3);
  border-radius: var(--radius-sm);
  border: 1px solid var(--color-warning);
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
  cursor: pointer;
}
.rdm-btn-resume:hover:not(:disabled) {
  filter: brightness(0.95);
}
.rdm-btn-resume:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.rdm-btn-log {
  font-size: var(--text-sm);
  font-weight: 500;
  padding: var(--space-1) var(--space-3);
  border-radius: var(--radius-sm);
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-text);
  cursor: pointer;
}
.rdm-btn-log:hover:not(:disabled) {
  background: var(--color-border);
}
.rdm-btn-log:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}

/* Turn Timeline */
.rdm-turns-timeline {
  display: flex;
  flex-direction: column;
  gap: var(--space-2);
}
.rdm-turn-card {
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  background: var(--color-surface);
  overflow: hidden;
}
.rdm-turn-card--recovered {
  border-color: #f59e0b;
}
.rdm-turn-header {
  display: flex;
  align-items: center;
  gap: var(--space-2);
  padding: var(--space-2) var(--space-3);
  cursor: pointer;
  user-select: none;
  font-size: 12px;
}
.rdm-turn-header:hover {
  background: var(--color-bg);
}
.rdm-turn-badge {
  font-weight: 600;
  padding: 1px 6px;
  border-radius: 99px;
  font-size: 11px;
  background: var(--color-border);
  color: var(--color-text);
}
.rdm-turn-badge[data-role="system"] {
  background: #e0e7ff;
  color: #4338ca;
}
.rdm-turn-badge[data-role="user"] {
  background: #fef3c7;
  color: #92400e;
}
.rdm-turn-badge[data-role="assistant"] {
  background: #dbeafe;
  color: #1d4ed8;
}
.rdm-recovery-badge {
  font-size: 10px;
  font-weight: 600;
  padding: 1px 6px;
  border-radius: 99px;
  background: #fef3c7;
  color: #b45309;
  border: 1px solid #fde68a;
}
.rdm-turn-tool-count {
  color: var(--color-text-muted);
  font-size: 11px;
}
.rdm-turn-toggle {
  margin-left: auto;
  color: var(--color-text-muted);
  font-size: 10px;
}
.rdm-turn-body {
  padding: var(--space-3);
  border-top: 1px solid var(--color-border);
  display: flex;
  flex-direction: column;
  gap: var(--space-2);
  background: var(--color-bg);
}
.rdm-turn-content {
  font-size: 12px;
}
.rdm-turn-text {
  font-family: inherit;
  white-space: pre-wrap;
  word-break: break-word;
  margin: 0;
  color: var(--color-text);
}
.rdm-tool-calls-list {
  display: flex;
  flex-direction: column;
  gap: var(--space-2);
}
.rdm-tool-card {
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  background: var(--color-surface);
  padding: var(--space-2);
  display: flex;
  flex-direction: column;
  gap: var(--space-1);
}
.rdm-tool-header {
  display: flex;
  align-items: center;
  gap: var(--space-2);
  font-size: 12px;
}
.rdm-tool-name {
  font-family: monospace;
  font-weight: 600;
  color: var(--color-accent);
}
.rdm-tool-id {
  font-family: monospace;
  font-size: 10px;
  color: var(--color-text-muted);
}
.rdm-tool-rec-tag {
  font-size: 9px;
  font-weight: 700;
  padding: 0 4px;
  border-radius: 4px;
  background: #fef3c7;
  color: #b45309;
}
.rdm-tool-block {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.rdm-tool-block-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 11px;
  font-weight: 500;
  color: var(--color-text-muted);
  cursor: pointer;
  padding: 2px 4px;
  border-radius: var(--radius-sm);
}
.rdm-tool-block-header:hover {
  background: var(--color-bg);
  color: var(--color-text);
}
.rdm-tool-toggle {
  font-size: 9px;
}
.rdm-code-block {
  font-family: monospace;
  font-size: 11px;
  background: #0f172a;
  color: #e2e8f0;
  padding: var(--space-2);
  border-radius: var(--radius-sm);
  margin: 0;
  max-height: 160px;
  overflow-y: auto;
  white-space: pre-wrap;
  word-break: break-all;
}
.rdm-code-block--res {
  color: #86efac;
}

/* Milestone progress (FR-21) */
.rdm-milestones {
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  padding: var(--space-3);
  background: var(--color-surface);
  gap: var(--space-2);
}
.rdm-milestones-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-2);
  flex-wrap: wrap;
}
.rdm-milestones-summary {
  font-size: 12px;
  font-weight: 500;
  color: var(--color-text);
}
.rdm-milestone-pills {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-wrap: wrap;
  gap: var(--space-1);
}
.rdm-milestone-pill {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 2px 8px;
  border-radius: 99px;
  font-size: 11px;
  font-weight: 600;
  font-family: monospace;
}
.rdm-milestone-pill[data-milestone-state="completed"] {
  background: var(--badge-done-bg, #dcfce7);
  color: var(--badge-done-text, #166534);
}
.rdm-milestone-pill[data-milestone-state="remaining"] {
  background: var(--badge-in-progress-bg, #fef3c7);
  color: var(--badge-in-progress-text, #92400e);
}
.rdm-milestone-reports {
  list-style: none;
  margin: 0;
  padding: var(--space-2) 0 0 0;
  border-top: 1px solid var(--color-border);
  display: flex;
  flex-direction: column;
  gap: var(--space-1);
}
.rdm-milestone-report-row {
  display: flex;
  align-items: baseline;
  gap: var(--space-2);
  font-size: 12px;
}
.rdm-milestone-report-id {
  font-family: monospace;
  font-weight: 600;
  color: var(--color-text);
  flex-shrink: 0;
}
.rdm-milestone-report-next {
  font-family: monospace;
  font-size: 11px;
  color: var(--color-text-muted);
  flex-shrink: 0;
}
.rdm-milestone-report-note {
  color: var(--color-text);
  flex: 1;
  min-width: 0;
  word-break: break-word;
}
.rdm-milestone-report-time {
  margin-left: auto;
  color: var(--color-text-muted);
  font-size: 11px;
  flex-shrink: 0;
}
</style>
