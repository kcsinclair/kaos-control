// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { nextTick } from 'vue'
import { mount, flushPromises, DOMWrapper, enableAutoUnmount } from '@vue/test-utils'
import { setActivePinia, createPinia } from 'pinia'
import type { AgentRunRow } from '@/types/api'
import { useAgentsStore } from '@/stores/agents'
import * as agentsApi from '@/api/agents'
import RunDetailModal from '../RunDetailModal.vue'

// Frontend plan: lifecycle/frontend-plans/mcp-interface-4-fe.md
// FE-2 & FE-3 — live Milestone Progress display in RunDetailModal.
enableAutoUnmount(afterEach)

function makeRun(overrides: Partial<AgentRunRow> = {}): AgentRunRow {
  return {
    run_id: 'run-ms-1',
    agent_name: 'backend-developer',
    role: 'backend-developer',
    target_path: 'lifecycle/backend-plans/mcp-interface-3-be.md',
    started_at: '2026-12-19T01:00:00Z',
    status: 'running',
    stderr_tail: '',
    artifacts_produced: [],
    ...overrides,
  }
}

async function mountModal(runId = 'run-ms-1') {
  mount(RunDetailModal, {
    props: { project: 'testproject', runId },
    global: { stubs: { RouterLink: true } },
  })
  await flushPromises()
  return new DOMWrapper(document.body)
}

describe('RunDetailModal — Milestone Progress (FR-21)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.restoreAllMocks()
    vi.spyOn(agentsApi, 'getRunResult').mockResolvedValue({ result: null })
    vi.spyOn(agentsApi, 'getRunLog').mockResolvedValue('')
  })

  it('stays hidden when a run has no milestone data', async () => {
    vi.spyOn(agentsApi, 'getRun').mockResolvedValue({
      run: makeRun({ status: 'done' }),
    })

    const wrapper = await mountModal()

    expect(wrapper.find('.rdm-milestones').exists()).toBe(false)
  })

  it('renders completed and remaining badges, summary counter, and report entries from the run snapshot', async () => {
    vi.spyOn(agentsApi, 'getRun').mockResolvedValue({
      run: makeRun({
        milestones_total: 4,
        milestones_completed: ['BE-1', 'BE-2'],
        milestones_remaining: ['BE-3', 'BE-4'],
        milestone_reports: [
          {
            milestone: 'BE-1',
            next: 'BE-2',
            note: 'Schema and persistence complete',
            timestamp: '2026-12-19T01:05:00Z',
          },
          {
            milestone: 'BE-2',
            next: 'BE-3',
            note: 'Protocol engine complete',
            timestamp: '2026-12-19T01:12:00Z',
          },
        ],
      }),
    })

    const wrapper = await mountModal()

    expect(wrapper.find('.rdm-milestones').exists()).toBe(true)
    expect(wrapper.find('.rdm-milestones-summary').text()).toBe('2 / 4 milestones completed')

    const completedPills = wrapper.findAll('[data-milestone-state="completed"]')
    const remainingPills = wrapper.findAll('[data-milestone-state="remaining"]')
    expect(completedPills.map((p) => p.text())).toEqual(['✓ BE-1', '✓ BE-2'])
    expect(remainingPills.map((p) => p.text())).toEqual(['BE-3', 'BE-4'])

    const reports = wrapper.findAll('.rdm-milestone-report-row')
    expect(reports).toHaveLength(2)
    expect(reports[0].text()).toContain('BE-1')
    expect(reports[0].text()).toContain('→ BE-2')
    expect(reports[0].text()).toContain('Schema and persistence complete')
    expect(reports[1].text()).toContain('BE-2')
  })

  it('updates live when agent.milestone_update fires while the modal is open', async () => {
    vi.spyOn(agentsApi, 'getRun').mockResolvedValue({
      run: makeRun({ status: 'running' }),
    })

    const wrapper = await mountModal('run-live-1')
    expect(wrapper.find('.rdm-milestones').exists()).toBe(false)

    const agentsStore = useAgentsStore()
    agentsStore.onWsEvent('agent.milestone_update', {
      run_id: 'run-live-1',
      agent: 'backend-developer',
      milestone: 'BE-1',
      next: 'BE-2',
      note: 'Persistence ready',
      milestones_total: 3,
      milestones_completed: ['BE-1'],
      milestones_remaining: ['BE-2', 'BE-3'],
      timestamp: '2026-12-19T01:05:00Z',
    })
    await nextTick()

    expect(wrapper.find('.rdm-milestones').exists()).toBe(true)
    expect(wrapper.find('.rdm-milestones-summary').text()).toBe('1 / 3 milestones completed')
    expect(wrapper.findAll('[data-milestone-state="completed"]').map((p) => p.text())).toEqual(['✓ BE-1'])
    expect(wrapper.findAll('[data-milestone-state="remaining"]').map((p) => p.text())).toEqual(['BE-2', 'BE-3'])

    agentsStore.onWsEvent('agent.milestone_update', {
      run_id: 'run-live-1',
      agent: 'backend-developer',
      milestone: 'BE-2',
      next: 'BE-3',
      note: 'Core engine ready',
      milestones_total: 3,
      milestones_completed: ['BE-1', 'BE-2'],
      milestones_remaining: ['BE-3'],
      timestamp: '2026-12-19T01:10:00Z',
    })
    await nextTick()

    expect(wrapper.find('.rdm-milestones-summary').text()).toBe('2 / 3 milestones completed')
    expect(wrapper.findAll('[data-milestone-state="completed"]').map((p) => p.text())).toEqual(['✓ BE-1', '✓ BE-2'])
    expect(wrapper.findAll('[data-milestone-state="remaining"]').map((p) => p.text())).toEqual(['BE-3'])
    expect(wrapper.findAll('.rdm-milestone-report-row')).toHaveLength(2)
  })

  it('shows reported count label when milestones_total is omitted', async () => {
    vi.spyOn(agentsApi, 'getRun').mockResolvedValue({
      run: makeRun({
        milestones_completed: ['M1', 'M2'],
      }),
    })

    const wrapper = await mountModal()

    expect(wrapper.find('.rdm-milestones-summary').text()).toBe('2 milestones reported')
  })
})
