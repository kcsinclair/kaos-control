<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

<script setup lang="ts">
import { onMounted, onUnmounted, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useProjectStore } from '@/stores/project'
import { useLocksStore } from '@/stores/locks'
import { useAgentsStore } from '@/stores/agents'
import { useSchedulerStore } from '@/stores/scheduler'
import { useAppStore } from '@/stores/app'
import { useOpenQuestionsStore } from '@/stores/openQuestions'
import { useProviderSwitchStore } from '@/stores/providerSwitch'
import { getProjectWs } from '@/api/ws'
import AppHeader from '@/components/layout/AppHeader.vue'
import AppSidebar from '@/components/layout/AppSidebar.vue'
import InitRequiredBanner from '@/components/project/InitRequiredBanner.vue'
import ConfigHealthBanner from '@/components/project/ConfigHealthBanner.vue'
import DirectiveMigrationBanner from '@/components/project/DirectiveMigrationBanner.vue'
import ProviderFailoverModal from '@/components/provider/ProviderFailoverModal.vue'

const route = useRoute()
const projectStore = useProjectStore()
const locksStore = useLocksStore()
const agentsStore = useAgentsStore()
const schedulerStore = useSchedulerStore()
const appStore = useAppStore()
const openQuestionsStore = useOpenQuestionsStore()
const providerSwitchStore = useProviderSwitchStore()

const AGENT_EVENTS     = new Set(['agent.started', 'agent.progress', 'agent.status', 'agent.finished', 'agent.failed', 'agent.permission', 'agent.quota_status', 'agent.milestone_update', 'agent.auto_continue_queued', 'agent.auto_continue_stalled', 'agent.auto_continue_exhausted'])
const LOCK_EVENTS      = new Set(['lock.acquired', 'lock.released'])
const SCHEDULER_EVENTS = new Set(['scheduler.job.started', 'scheduler.job.completed'])
const PROVIDER_SWITCH_EVENTS = new Set(['provider.switched', 'provider.restored', 'provider.primary_recovered', 'config.reloaded'])

let wsUnsub: (() => void) | null = null
let _readyCountDebounce: ReturnType<typeof setTimeout> | null = null
let _awaitingCountDebounce: ReturnType<typeof setTimeout> | null = null
let _agentsRefreshDebounce: ReturnType<typeof setTimeout> | null = null

function getProject() { return route.params.project as string }

async function syncProject() {
  const name = getProject()
  if (!projectStore.projects.length) await projectStore.fetchProjects()
  projectStore.setCurrent(name)
  await projectStore.checkInitRequired(name)
  void openQuestionsStore.fetchAwaitingAnswersCount(name)
  void providerSwitchStore.fetchStatus(name)
  void providerSwitchStore.fetchTemplates(name)
  // Primes agentsStore.agents so the header's switchover status button
  // (hasSecondaryConfigured) has real data on every project page, not just
  // once the user has visited the Agents tab.
  void agentsStore.fetchAgents(name)
}

function scheduleReadyCountRefresh(project: string) {
  if (_readyCountDebounce !== null) clearTimeout(_readyCountDebounce)
  _readyCountDebounce = setTimeout(() => {
    _readyCountDebounce = null
    void agentsStore.fetchReadyCounts(project)
  }, 500)
}

function scheduleAwaitingCountRefresh(project: string) {
  if (_awaitingCountDebounce !== null) clearTimeout(_awaitingCountDebounce)
  _awaitingCountDebounce = setTimeout(() => {
    _awaitingCountDebounce = null
    void openQuestionsStore.fetchAwaitingAnswersCount(project)
  }, 500)
}

// AgentSummary carries fallback_provider/fallback_model/is_failover
// (agentSummary in internal/http/agents.go); refresh it after config.reloaded
// so AgentPanelRow's failover badge stays live without a manual reload.
function scheduleAgentsRefresh(project: string) {
  if (_agentsRefreshDebounce !== null) clearTimeout(_agentsRefreshDebounce)
  _agentsRefreshDebounce = setTimeout(() => {
    _agentsRefreshDebounce = null
    void agentsStore.fetchAgents(project)
  }, 500)
}

function subscribeWs(project: string) {
  wsUnsub?.()
  const ws = getProjectWs(project)
  wsUnsub = ws.on((e) => {
    if (AGENT_EVENTS.has(e.type)) {
      agentsStore.onWsEvent(e.type, e.payload as Record<string, unknown>)
    } else if (LOCK_EVENTS.has(e.type)) {
      locksStore.applyEvent(e.type, e.payload as Record<string, unknown>)
    } else if (SCHEDULER_EVENTS.has(e.type)) {
      schedulerStore.onWsEvent(e.type, e.payload as Record<string, unknown>)
    } else if (PROVIDER_SWITCH_EVENTS.has(e.type)) {
      providerSwitchStore.onWsEvent(project, e.type, e.payload as Record<string, unknown>)
      if (e.type === 'config.reloaded') scheduleAgentsRefresh(project)
    } else if (e.type === 'artifact.indexed') {
      scheduleReadyCountRefresh(project)
      scheduleAwaitingCountRefresh(project)
    }
  })
}

onMounted(() => {
  void syncProject()
  subscribeWs(getProject())
  void appStore.fetchVersion()
})

watch(() => route.params.project, (newProject) => {
  if (newProject) {
    void syncProject()
    subscribeWs(newProject as string)
  }
})

onUnmounted(() => {
  wsUnsub?.()
  if (_readyCountDebounce !== null) clearTimeout(_readyCountDebounce)
  if (_awaitingCountDebounce !== null) clearTimeout(_awaitingCountDebounce)
  if (_agentsRefreshDebounce !== null) clearTimeout(_agentsRefreshDebounce)
})
</script>

<template>
  <div class="workspace">
    <AppHeader />
    <div class="workspace-body">
      <AppSidebar />
      <main class="workspace-main">
        <InitRequiredBanner
          v-if="projectStore.initRequired && projectStore.current"
          :path="projectStore.current.path"
        />
        <template v-else>
          <ConfigHealthBanner :project="getProject()" />
          <DirectiveMigrationBanner
            v-if="projectStore.directivesMigrationAvailable"
            :project="getProject()"
          />
          <RouterView />
        </template>
      </main>
    </div>
    <ProviderFailoverModal
      v-if="providerSwitchStore.modalOpen"
      :project="getProject()"
      @close="providerSwitchStore.closeModal()"
    />
  </div>
</template>

<style scoped>
.workspace {
  display: flex;
  flex-direction: column;
  height: 100vh;
  overflow: hidden;
  background: var(--color-bg);
}
.workspace-body {
  flex: 1;
  display: flex;
  overflow: hidden;
  position: relative;
}
.workspace-main {
  flex: 1;
  overflow: auto;
}
</style>
