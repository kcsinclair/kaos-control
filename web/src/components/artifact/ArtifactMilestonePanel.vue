<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

<script setup lang="ts">
import { computed, ref } from 'vue'
import { Check, UserCheck } from 'lucide-vue-next'
import * as artifactsApi from '@/api/artifacts'
import { useAuthStore } from '@/stores/auth'
import { useUiStore } from '@/stores/ui'
import MilestoneProgress from '@/components/agent/MilestoneProgress.vue'
import ResumeAgentButton from './ResumeAgentButton.vue'
import type { ArtifactDetail, ArtifactRow } from '@/types/api'

const props = defineProps<{
  artifact: ArtifactDetail
  project: string
}>()

const emit = defineEmits<{
  'manual-approved': [payload: { artifact: ArtifactRow; approved: string[] }]
}>()

const authStore = useAuthStore()
const ui = useUiStore()
const approvingId = ref<string | null>(null)

const progress = computed(() => props.artifact.milestone_progress ?? null)

const approvedList = computed(() => props.artifact.frontmatter?.manual_milestones_approved ?? [])

const approvedSet = computed(() => {
  const set = new Set<string>()
  for (const id of approvedList.value) {
    const norm = id.trim().toUpperCase()
    if (norm) set.add(norm)
  }
  return set
})

// Union of manual milestones declared in frontmatter and those reported by
// the latest milestone progress summary, preserving order without duplicates.
const manualMilestones = computed(() => {
  const seen = new Set<string>()
  const out: string[] = []
  for (const list of [
    props.artifact.frontmatter?.manual_milestones,
    progress.value?.milestones_manual,
  ]) {
    if (!list) continue
    for (const raw of list) {
      const id = raw.trim()
      const norm = id.toUpperCase()
      if (id && !seen.has(norm)) {
        seen.add(norm)
        out.push(id)
      }
    }
  }
  return out
})

const canApproveManual = computed(() => {
  const roles = authStore.rolesForProject(props.project)
  return roles.includes('approver') || roles.includes('product-owner')
})

const showBanner = computed(() => Boolean(progress.value) || manualMilestones.value.length > 0)

function isApproved(id: string): boolean {
  return approvedSet.value.has(id.trim().toUpperCase())
}

async function approve(milestoneId: string) {
  if (!canApproveManual.value || approvingId.value) return
  approvingId.value = milestoneId
  try {
    const res = await artifactsApi.approveManualMilestone(
      props.project,
      props.artifact.path,
      milestoneId,
    )
    emit('manual-approved', {
      artifact: res.artifact,
      approved: res.manual_milestones_approved ?? [],
    })
    ui.success(`Approved manual milestone ${milestoneId}`)
  } catch (e: unknown) {
    ui.error(e instanceof Error ? e.message : `Failed to approve ${milestoneId}`)
  } finally {
    approvingId.value = null
  }
}
</script>

<template>
  <section v-if="showBanner" class="amp-panel" aria-label="Milestone progress and manual tasks">
    <div v-if="progress" class="amp-progress-row">
      <div class="amp-progress-main">
        <MilestoneProgress
          mode="compact"
          :completion-status="progress.completion_status"
          :total="progress.milestones_total"
          :completed="progress.milestones_completed"
          :remaining="progress.milestones_remaining"
          :manual="manualMilestones"
          :approved-manual="approvedList"
          :auto-continue-count="progress.auto_continue_count"
        />
      </div>
      <div class="amp-progress-actions">
        <ResumeAgentButton :artifact="artifact" :project="project" />
      </div>
    </div>

    <div v-if="manualMilestones.length > 0" class="amp-manual-section">
      <div class="amp-manual-heading">
        <UserCheck :size="13" aria-hidden="true" />
        <span>Manual / Human Tasks</span>
      </div>
      <ul class="amp-manual-list" role="list">
        <li
          v-for="id in manualMilestones"
          :key="id"
          class="amp-manual-item"
          :data-manual-milestone="id"
        >
          <span class="amp-manual-id">{{ id }}</span>
          <span
            v-if="isApproved(id)"
            class="amp-manual-status amp-manual-status--approved"
          >
            <Check :size="12" aria-hidden="true" />
            Approved
          </span>
          <span
            v-else
            class="amp-manual-status amp-manual-status--pending"
          >
            Pending approver sign-off
          </span>
          <button
            v-if="!isApproved(id) && canApproveManual"
            type="button"
            class="amp-btn-approve"
            :disabled="approvingId !== null"
            @click="approve(id)"
          >
            {{ approvingId === id ? 'Approving…' : 'Check Off / Approve' }}
          </button>
        </li>
      </ul>
    </div>
  </section>
</template>

<style scoped>
.amp-panel {
  display: flex;
  flex-direction: column;
  gap: var(--space-3);
  padding: var(--space-3) var(--space-4);
  margin-bottom: var(--space-4);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-md);
  background: var(--color-surface);
}
.amp-progress-row {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--space-3);
  flex-wrap: wrap;
}
.amp-progress-main {
  flex: 1;
  min-width: 220px;
}
.amp-progress-actions {
  display: flex;
  align-items: center;
  flex-shrink: 0;
}
.amp-manual-section {
  display: flex;
  flex-direction: column;
  gap: var(--space-2);
  padding-top: var(--space-2);
  border-top: 1px solid var(--color-border);
}
.amp-panel > .amp-manual-section:first-child {
  padding-top: 0;
  border-top: none;
}
.amp-manual-heading {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  font-size: 11px;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: var(--color-text-muted);
}
.amp-manual-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: var(--space-1);
}
.amp-manual-item {
  display: flex;
  align-items: center;
  gap: var(--space-2);
  flex-wrap: wrap;
  padding: 4px 8px;
  border-radius: var(--radius-sm);
  background: var(--color-bg);
  border: 1px solid var(--color-border);
  font-size: var(--text-xs);
}
.amp-manual-id {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-weight: 600;
  color: var(--color-text);
}
.amp-manual-status {
  display: inline-flex;
  align-items: center;
  gap: 3px;
  padding: 1px 7px;
  border-radius: var(--radius-full);
  font-size: 0.7rem;
  font-weight: 600;
}
.amp-manual-status--approved {
  background: var(--badge-done-bg);
  color: var(--badge-done-text);
}
.amp-manual-status--pending {
  background: var(--badge-raw-bg);
  color: var(--badge-raw-text);
}
.amp-btn-approve {
  margin-left: auto;
  padding: 2px 10px;
  border-radius: var(--radius-sm);
  border: 1px solid var(--badge-done-text);
  background: var(--badge-done-bg);
  color: var(--badge-done-text);
  font-size: var(--text-xs);
  font-weight: 600;
  cursor: pointer;
}
.amp-btn-approve:hover:not(:disabled) {
  filter: brightness(0.95);
}
.amp-btn-approve:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}
</style>
