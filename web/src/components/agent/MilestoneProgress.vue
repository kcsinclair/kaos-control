<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

<script setup lang="ts">
import { computed } from 'vue'
import { AlertTriangle, Check, RotateCw, UserCheck } from 'lucide-vue-next'
import type { CompletionStatus } from '@/types/api'
import { formatMilestoneSummary } from '@/lib/milestones'

const props = withDefaults(defineProps<{
  completionStatus?: CompletionStatus | null
  total?: number | null
  completed?: string[] | null
  remaining?: string[] | null
  manual?: string[] | null
  approvedManual?: string[] | null
  autoContinueCount?: number
  markerMismatch?: boolean
  mode?: 'compact' | 'detailed'
}>(), {
  completionStatus: null,
  total: null,
  completed: null,
  remaining: null,
  manual: null,
  approvedManual: null,
  autoContinueCount: 0,
  markerMismatch: false,
  mode: 'detailed',
})

const completedList = computed(() => props.completed ?? [])
const remainingList = computed(() => props.remaining ?? [])
const manualList = computed(() => props.manual ?? [])

const approvedManualSet = computed(() => {
  const set = new Set<string>()
  for (const id of props.approvedManual ?? []) {
    const norm = id.trim().toUpperCase()
    if (norm) set.add(norm)
  }
  return set
})

function isManualApproved(id: string): boolean {
  return approvedManualSet.value.has(id.trim().toUpperCase())
}

const effectiveTotal = computed(() => {
  if (typeof props.total === 'number' && props.total > 0) return props.total
  const inferred = completedList.value.length + remainingList.value.length
  return inferred > 0 ? inferred : 0
})

const progressLabel = computed(() => {
  if (effectiveTotal.value > 0) {
    return `${completedList.value.length}/${effectiveTotal.value} milestones`
  }
  if (completedList.value.length > 0) {
    return `${completedList.value.length} milestones completed`
  }
  return ''
})

const progressAriaLabel = computed(() => {
  if (effectiveTotal.value > 0) {
    return `Milestone progress: ${completedList.value.length} of ${effectiveTotal.value} completed`
  }
  return 'Milestone progress'
})

const statusLabel = computed(() => {
  if (props.completionStatus === 'complete') return 'Complete'
  if (props.completionStatus === 'partial') return 'Partial'
  if (props.completionStatus === 'exempt') return 'Exempt'
  return null
})

const summaryText = computed(() =>
  formatMilestoneSummary(completedList.value, remainingList.value, manualList.value),
)

const progressTone = computed(() => {
  if (props.completionStatus === 'partial') return 'partial'
  if (props.completionStatus === 'complete') return 'complete'
  if (effectiveTotal.value > 0 && completedList.value.length >= effectiveTotal.value) return 'complete'
  return 'active'
})
</script>

<template>
  <div class="mp-root" :class="`mp-mode-${mode}`">
    <div class="mp-header">
      <div class="mp-header-left">
        <span v-if="progressLabel" class="mp-count">{{ progressLabel }}</span>
        <span
          v-if="statusLabel"
          class="mp-status-pill"
          :class="`mp-status-${completionStatus}`"
          data-testid="milestone-completion-status"
        >
          {{ statusLabel }}
        </span>
        <span
          v-if="autoContinueCount && autoContinueCount > 0"
          class="mp-autocontinue-pill"
          :title="`Auto-continue attempt ${autoContinueCount}`"
        >
          <RotateCw :size="11" aria-hidden="true" />
          Auto-continue #{{ autoContinueCount }}
        </span>
      </div>

      <div v-if="mode === 'compact'" class="mp-compact-chips">
        <span
          v-if="completedList.length > 0"
          class="mp-chip mp-chip-completed"
          :title="`Completed: ${completedList.join(', ')}`"
        >
          {{ completedList.length }} done
        </span>
        <span
          v-if="remainingList.length > 0"
          class="mp-chip mp-chip-remaining"
          :title="`Remaining: ${remainingList.join(', ')}`"
        >
          {{ remainingList.length }} left
        </span>
        <span
          v-if="manualList.length > 0"
          class="mp-chip mp-chip-manual"
          :title="`Manual / human tasks: ${manualList.join(', ')}`"
        >
          {{ manualList.length }} manual
        </span>
      </div>
    </div>

    <progress
      v-if="effectiveTotal > 0"
      class="mp-bar"
      :class="`mp-bar-${progressTone}`"
      role="progressbar"
      :value="Math.min(completedList.length, effectiveTotal)"
      :max="effectiveTotal"
      :aria-valuenow="Math.min(completedList.length, effectiveTotal)"
      :aria-valuemax="effectiveTotal"
      :aria-label="progressAriaLabel"
    />

    <p v-if="summaryText" class="mp-summary">{{ summaryText }}</p>

    <template v-if="mode === 'detailed'">
      <div
        v-if="completedList.length > 0 || remainingList.length > 0"
        class="mp-badges"
      >
        <span
          v-for="ms in completedList"
          :key="`done-${ms}`"
          class="mp-badge mp-badge-completed"
          data-milestone-state="completed"
        >✓ {{ ms }}</span>
        <span
          v-for="ms in remainingList"
          :key="`rem-${ms}`"
          class="mp-badge mp-badge-remaining"
          data-milestone-state="remaining"
        >{{ ms }}</span>
      </div>

      <div v-if="manualList.length > 0" class="mp-manual-group">
        <span class="mp-manual-label">
          <UserCheck :size="12" aria-hidden="true" />
          Left for human execution
        </span>
        <div class="mp-badges">
          <span
            v-for="ms in manualList"
            :key="`manual-${ms}`"
            class="mp-badge mp-badge-manual"
            :class="{ 'mp-badge-manual-approved': isManualApproved(ms) }"
            data-milestone-state="manual"
            :title="isManualApproved(ms) ? `${ms} — approved` : `${ms} — pending approver sign-off`"
          >
            <Check v-if="isManualApproved(ms)" :size="11" aria-hidden="true" />
            {{ ms }}
          </span>
        </div>
      </div>

      <div v-if="markerMismatch" class="mp-mismatch-warning" role="alert">
        <AlertTriangle :size="14" class="mp-mismatch-icon" aria-hidden="true" />
        <span>
          Agent reported <code>KAOS-STATUS: complete</code>, but system verification found
          uncommitted milestones and overrode status to partial.
        </span>
      </div>
    </template>
  </div>
</template>

<style scoped>
.mp-root {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.mp-mode-compact {
  gap: 5px;
}

.mp-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}

.mp-header-left {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.mp-count {
  font-size: var(--text-xs);
  font-weight: 600;
  color: var(--color-text);
  font-variant-numeric: tabular-nums;
}

.mp-status-pill {
  display: inline-flex;
  align-items: center;
  padding: 1px 8px;
  border-radius: var(--radius-full);
  font-size: 0.7rem;
  font-weight: 600;
  line-height: 1.4;
}

.mp-status-complete {
  background: var(--badge-done-bg);
  color: var(--badge-done-text);
}

.mp-status-partial {
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
}

.mp-status-exempt {
  background: var(--badge-raw-bg);
  color: var(--badge-raw-text);
}

.mp-autocontinue-pill {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 1px 7px;
  border-radius: var(--radius-full);
  font-size: 0.7rem;
  font-weight: 600;
  background: var(--color-accent-subtle);
  color: var(--color-accent);
  font-variant-numeric: tabular-nums;
}

.mp-compact-chips {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  flex-wrap: wrap;
}

.mp-chip {
  display: inline-flex;
  align-items: center;
  padding: 1px 6px;
  border-radius: var(--radius-full);
  font-size: 0.68rem;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}

.mp-chip-completed {
  background: var(--badge-done-bg);
  color: var(--badge-done-text);
}

.mp-chip-remaining {
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
}

.mp-chip-manual {
  background: var(--color-surface);
  color: var(--color-text-muted);
  border: 1px solid var(--color-border);
}

/* Native <progress> custom styling (per Modern Web Guidance) */
.mp-bar {
  appearance: none;
  display: block;
  inline-size: 100%;
  block-size: 6px;
  border: 0 solid;
  border-radius: var(--radius-full);
  overflow: clip;
  background: var(--color-border);
  --mp-bar-fill: var(--color-accent);
}

.mp-bar-complete {
  --mp-bar-fill: var(--color-success);
}

.mp-bar-partial {
  --mp-bar-fill: var(--color-warning);
}

.mp-bar::-webkit-progress-bar {
  background: transparent;
}

.mp-bar::-webkit-progress-value {
  background: var(--mp-bar-fill);
  border-radius: var(--radius-full);
  transition: inline-size 0.25s ease;
}

.mp-bar::-moz-progress-bar {
  background: var(--mp-bar-fill);
  border-radius: var(--radius-full);
  transition: inline-size 0.25s ease;
}

.mp-summary {
  margin: 0;
  font-size: var(--text-xs);
  color: var(--color-text-muted);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  line-height: 1.4;
}

.mp-badges {
  display: flex;
  flex-wrap: wrap;
  gap: 5px;
}

.mp-badge {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 2px 8px;
  border-radius: var(--radius-full);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.72rem;
  font-weight: 600;
}

.mp-badge-completed {
  background: var(--badge-done-bg);
  color: var(--badge-done-text);
}

.mp-badge-remaining {
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
}

.mp-badge-manual {
  background: var(--color-surface);
  color: var(--color-text-muted);
  border: 1px solid var(--color-border-dark);
}

.mp-badge-manual-approved {
  color: var(--badge-done-text);
  border-color: var(--badge-done-text);
}

.mp-manual-group {
  display: flex;
  flex-direction: column;
  gap: 5px;
  padding-top: 2px;
}

.mp-manual-label {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: 0.7rem;
  font-weight: 600;
  color: var(--color-text-muted);
  text-transform: uppercase;
  letter-spacing: 0.04em;
}

.mp-mismatch-warning {
  display: flex;
  align-items: flex-start;
  gap: 7px;
  padding: 8px 10px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--color-warning);
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
  font-size: var(--text-xs);
  line-height: 1.45;
}

.mp-mismatch-icon {
  flex-shrink: 0;
  margin-top: 1px;
}

.mp-mismatch-warning code {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.72rem;
}
</style>
