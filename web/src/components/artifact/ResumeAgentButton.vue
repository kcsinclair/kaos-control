<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

<script setup lang="ts">
import { computed, ref } from 'vue'
import { Play } from 'lucide-vue-next'
import { useQueueStore } from '@/stores/queue'
import { useAgentsStore } from '@/stores/agents'
import { useAuthStore } from '@/stores/auth'
import { useUiStore } from '@/stores/ui'
import { agentForArtifact } from '@/composables/useAgentForArtifact'
import { buildResumePrompt } from '@/lib/milestones'
import type { ArtifactDetail } from '@/types/api'

const props = defineProps<{
  artifact: ArtifactDetail
  project: string
}>()

const queueStore = useQueueStore()
const agentsStore = useAgentsStore()
const authStore = useAuthStore()
const ui = useUiStore()
const submitting = ref(false)

const progress = computed(() => props.artifact?.milestone_progress ?? null)
const completed = computed(() => progress.value?.milestones_completed ?? [])
const remaining = computed(() => progress.value?.milestones_remaining ?? [])
const nextMilestone = computed(() => remaining.value[0] ?? '')

// Visible when the artifact is in-development and the latest run ended
// partially with at least one remaining automated milestone.
const visible = computed(() =>
  props.artifact?.status === 'in-development' &&
  progress.value?.completion_status === 'partial' &&
  remaining.value.length > 0,
)

// Resolve target agent via artifact type/role config, falling back to the
// agent recorded on the partial milestone progress summary.
const agentName = computed(() =>
  agentForArtifact(props.artifact, agentsStore.agents) ||
  progress.value?.agent_name ||
  null,
)

// Check whether a job for this artifact is already queued or running.
const queuedJob = computed(() => {
  const { running, pending } = queueStore.snapshot
  if (
    running &&
    running.project === props.project &&
    running.artifact_path === props.artifact.path
  ) {
    return running
  }
  return (
    pending.find(
      (j) =>
        j.project === props.project && j.artifact_path === props.artifact.path,
    ) ?? null
  )
})

// Mirror QueueWorkButton role enforcement: product-owner or matching agent role.
const userCanEnqueue = computed(() => {
  if (!agentName.value) return false
  const userRoles = authStore.rolesForProject(props.project)
  if (userRoles.includes('product-owner')) return true
  const agent = agentsStore.agents.find((a) => a.name === agentName.value)
  if (!agent) return false
  return agent.roles.some((r) => userRoles.includes(r))
})

const tooltip = computed(() => {
  if (!agentName.value) return 'No agent configured for this artifact'
  if (!userCanEnqueue.value) return 'You do not have the required role to resume this agent'
  const count = remaining.value.length
  return `Resume ${agentName.value} at ${nextMilestone.value} (${count} milestone${count === 1 ? '' : 's'} remaining)`
})

async function handleResume() {
  if (!agentName.value || !userCanEnqueue.value || queuedJob.value || submitting.value) return
  submitting.value = true
  try {
    const resumePrompt = buildResumePrompt(completed.value, remaining.value)
    await queueStore.enqueue({
      project: props.project,
      artifact_path: props.artifact.path,
      agent: agentName.value,
      resume_prompt: resumePrompt,
    })
    ui.success(`Queued resume run starting at ${nextMilestone.value}`)
  } catch (e: unknown) {
    ui.error(e instanceof Error ? e.message : 'Failed to queue resume run')
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <template v-if="visible">
    <span v-if="queuedJob" class="resume-queued-badge">
      {{ queuedJob.state === 'running' ? 'Running…' : `Resume queued — #${queuedJob.position}` }}
    </span>
    <button
      v-else
      type="button"
      class="btn-resume-agent"
      :disabled="!agentName || !userCanEnqueue || submitting"
      :title="tooltip"
      @click="handleResume"
    >
      <Play :size="13" aria-hidden="true" />
      <span>{{ submitting ? 'Queueing…' : 'Resume Agent Run' }}</span>
    </button>
  </template>
</template>

<style scoped>
.btn-resume-agent {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: var(--space-1) var(--space-3);
  border: 1px solid var(--color-warning);
  border-radius: var(--radius-sm);
  background: var(--badge-in-progress-bg);
  color: var(--badge-in-progress-text);
  font-size: var(--text-sm);
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
}
.btn-resume-agent:hover:not(:disabled) {
  filter: brightness(0.95);
}
.btn-resume-agent:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.resume-queued-badge {
  display: inline-flex;
  align-items: center;
  padding: var(--space-1) var(--space-3);
  border: 1px solid var(--color-warning);
  border-radius: var(--radius-sm);
  font-size: var(--text-sm);
  color: var(--badge-in-progress-text);
  background: var(--badge-in-progress-bg);
  white-space: nowrap;
}
</style>
