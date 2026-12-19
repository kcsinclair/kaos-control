// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import RunDetailModal from '@/components/agent/RunDetailModal.vue'
import MilestoneProgress from '@/components/agent/MilestoneProgress.vue'
import * as agentsApi from '@/api/agents'
import { useAgentsStore } from '@/stores/agents'
import type { AgentRunRow } from '@/types/api'

vi.mock('@/api/agents', () => ({
  getRun: vi.fn(),
  listRuns: vi.fn().mockResolvedValue({ runs: [] }),
  listAgents: vi.fn().mockResolvedValue({ agents: [] }),
  listRunsByTargetPath: vi.fn().mockResolvedValue([]),
  startRun: vi.fn().mockResolvedValue({ run_id: 'mock' }),
  killRun: vi.fn().mockResolvedValue({}),
  getRunLog: vi.fn().mockResolvedValue(''),
  getRunResult: vi.fn().mockResolvedValue({ result: null }),
}))

vi.mock('@/api/queue', () => ({
  listQueue: vi.fn().mockResolvedValue({ running: null, pending: [], recent: [], paused: false }),
  enqueue: vi.fn().mockResolvedValue(undefined),
  cancelQueue: vi.fn(),
  pauseQueue: vi.fn(),
  resumeQueue: vi.fn(),
}))

vi.mock('@/api/ws', () => ({
  getAppWs: vi.fn(() => ({ on: vi.fn(() => () => {}) })),
}))

vi.mock('@/stores/providerSwitch', () => ({
  useProviderSwitchStore: () => ({
    status: { agents: [] },
    fetchStatus: vi.fn().mockResolvedValue(undefined),
  }),
}))

const teleportStub = { template: '<div><slot /></div>' }
const routerLinkStub = { template: '<a><slot /></a>' }

function mountModal(runId = 'run-dod-1') {
  return mount(RunDetailModal, {
    props: { project: 'testproject', runId },
    global: { stubs: { Teleport: teleportStub, RouterLink: routerLinkStub } },
  })
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  vi.mocked(agentsApi.getRunLog).mockResolvedValue('')
  vi.mocked(agentsApi.getRunResult).mockResolvedValue({ result: null })
})

describe('RunDetailModal Definition of Done integration', () => {
  it('displays MilestoneProgress for partial run with completed, remaining, and manual milestones', async () => {
    const partialRun: AgentRunRow = {
      run_id: 'run-dod-1',
      agent_name: 'backend-developer',
      role: 'backend-developer',
      target_path: 'lifecycle/backend-plans/demo-3-be.md',
      started_at: '2026-12-19T10:00:00Z',
      finished_at: '2026-12-19T10:04:00Z',
      status: 'done',
      exit_code: 0,
      stderr_tail: '',
      artifacts_produced: [],
      completion_status: 'partial',
      milestones_total: 4,
      milestones_completed: ['BE-1', 'BE-2'],
      milestones_remaining: ['BE-3', 'BE-4'],
      milestones_manual: ['BE-5'],
      auto_continue_count: 1,
    }
    vi.mocked(agentsApi.getRun).mockResolvedValueOnce({ run: partialRun })

    const wrapper = mountModal('run-dod-1')
    await flushPromises()

    const mp = wrapper.findComponent(MilestoneProgress)
    expect(mp.exists()).toBe(true)
    expect(mp.text()).toContain('2/4 milestones')
    expect(mp.text()).toContain('Partial')
    expect(mp.text()).toContain('Auto-continue #1')
    expect(mp.text()).toContain('BE-1')
    expect(mp.text()).toContain('BE-3')
    expect(mp.text()).toContain('Left for human execution')
    expect(mp.text()).toContain('BE-5')
  })

  it('updates milestone progress live on agent.milestone_update and agent.finished WebSocket events in agentsStore', async () => {
    const runningRun: AgentRunRow = {
      run_id: 'run-ws-live',
      agent_name: 'backend-developer',
      role: 'backend-developer',
      target_path: 'lifecycle/backend-plans/demo-3-be.md',
      started_at: '2026-12-19T10:00:00Z',
      status: 'running',
      stderr_tail: '',
      artifacts_produced: [],
    }
    vi.mocked(agentsApi.getRun).mockResolvedValueOnce({ run: runningRun })

    const store = useAgentsStore()
    store.runs = [{ ...runningRun }]

    const wrapper = mountModal('run-ws-live')
    await flushPromises()

    // Live milestone update arrives mid-run.
    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-ws-live',
      agent: 'backend-developer',
      milestones_total: 3,
      milestones_completed: ['BE-1'],
      milestones_remaining: ['BE-2', 'BE-3'],
      milestones_manual: ['BE-4'],
    })
    await nextTick()

    let mp = wrapper.findComponent(MilestoneProgress)
    expect(mp.exists()).toBe(true)
    expect(mp.text()).toContain('1/3 milestones')

    // Terminal agent.finished arrives with authoritative DoD evaluation.
    store.onWsEvent('agent.finished', {
      run_id: 'run-ws-live',
      agent: 'backend-developer',
      status: 'done',
      completion_status: 'partial',
      milestones_total: 3,
      milestones_completed: ['BE-1', 'BE-2'],
      milestones_remaining: ['BE-3'],
      milestones_manual: ['BE-4'],
      auto_continue_count: 1,
    })
    await nextTick()

    mp = wrapper.findComponent(MilestoneProgress)
    expect(mp.text()).toContain('2/3 milestones')
    expect(mp.text()).toContain('Partial')
    expect(mp.text()).toContain('Auto-continue #1')
    expect(store.runs[0].completion_status).toBe('partial')
    expect(store.runs[0].milestones_completed).toEqual(['BE-1', 'BE-2'])
  })

  it('shows marker mismatch banner when error_details.marker_mismatch is true', async () => {
    const mismatchRun: AgentRunRow = {
      run_id: 'run-mismatch',
      agent_name: 'backend-developer',
      role: 'backend-developer',
      target_path: 'lifecycle/backend-plans/demo-3-be.md',
      started_at: '2026-12-19T10:00:00Z',
      finished_at: '2026-12-19T10:02:00Z',
      status: 'done',
      exit_code: 0,
      stderr_tail: '',
      artifacts_produced: [],
      completion_status: 'partial',
      milestones_total: 3,
      milestones_completed: ['BE-1'],
      milestones_remaining: ['BE-2', 'BE-3'],
      error_details: { marker_mismatch: true },
    }
    vi.mocked(agentsApi.getRun).mockResolvedValueOnce({ run: mismatchRun })

    const wrapper = mountModal('run-mismatch')
    await flushPromises()

    const warning = wrapper.find('.mp-mismatch-warning')
    expect(warning.exists()).toBe(true)
    expect(warning.text()).toContain('KAOS-STATUS: complete')
  })

  it('hides MilestoneProgress for legacy runs with no milestone data', async () => {
    const legacyRun: AgentRunRow = {
      run_id: 'run-legacy',
      agent_name: 'backend-developer',
      role: 'backend-developer',
      target_path: 'lifecycle/backend-plans/legacy-3-be.md',
      started_at: '2026-12-19T10:00:00Z',
      finished_at: '2026-12-19T10:02:00Z',
      status: 'done',
      exit_code: 0,
      stderr_tail: '',
      artifacts_produced: [],
    }
    vi.mocked(agentsApi.getRun).mockResolvedValueOnce({ run: legacyRun })

    const wrapper = mountModal('run-legacy')
    await flushPromises()

    expect(wrapper.findComponent(MilestoneProgress).exists()).toBe(false)
  })
})
