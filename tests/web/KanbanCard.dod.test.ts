// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import KanbanCard from '@/components/artifact/KanbanCard.vue'
import type { ArtifactRow } from '@/types/api'

const pushMock = vi.fn()
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: pushMock }),
}))

function makeArtifact(overrides: Partial<ArtifactRow> = {}): ArtifactRow {
  return {
    path: 'lifecycle/backend-plans/demo-3-be.md',
    rel_path: 'lifecycle/backend-plans/demo-3-be.md',
    slug: 'demo-3-be',
    lineage: 'demo',
    index: 3,
    stage: 'backend-plans',
    type: 'plan-backend',
    status: 'in-development',
    title: 'Backend Plan: Demo',
    frontmatter: {
      title: 'Backend Plan: Demo',
      type: 'plan-backend',
      status: 'in-development',
      lineage: 'demo',
    },
    mtime: '2026-12-19T10:00:00Z',
    created: '2026-12-19T09:00:00Z',
    agent_run_count: 1,
    ...overrides,
  }
}

describe('KanbanCard partial milestone progress pill', () => {
  it('displays amber partial progress pill (6/14 milestones) for in-development plans with partial runs', () => {
    const artifact = makeArtifact({
      status: 'in-development',
      milestone_progress: {
        last_run_id: 'run-1',
        agent_name: 'backend-developer',
        completion_status: 'partial',
        milestones_total: 14,
        milestones_completed: ['BE-1', 'BE-2', 'BE-3', 'BE-4', 'BE-5', 'BE-6'],
        milestones_remaining: ['BE-7', 'BE-8', 'BE-9', 'BE-10', 'BE-11', 'BE-12', 'BE-13', 'BE-14'],
        auto_continue_count: 0,
      },
    })

    const wrapper = mount(KanbanCard, {
      props: {
        artifact,
        cardFields: ['type', 'age'],
        age: '2h',
        project: 'testproject',
      },
    })

    const pill = wrapper.find('.card-partial-pill')
    expect(pill.exists()).toBe(true)
    expect(pill.text()).toBe('6/14 milestones')
    expect(pill.attributes('title')).toContain('BE-7..BE-14')
  })

  it('hides partial progress pill when plan status is done or completion_status is complete', () => {
    const donePlan = makeArtifact({
      status: 'done',
      milestone_progress: {
        last_run_id: 'run-2',
        agent_name: 'backend-developer',
        completion_status: 'partial',
        milestones_total: 14,
        milestones_completed: ['BE-1', 'BE-2'],
        milestones_remaining: ['BE-3'],
        auto_continue_count: 0,
      },
    })
    const wDone = mount(KanbanCard, {
      props: { artifact: donePlan, cardFields: ['type'], age: '1h', project: 'testproject' },
    })
    expect(wDone.find('.card-partial-pill').exists()).toBe(false)

    const completeRunPlan = makeArtifact({
      status: 'in-development',
      milestone_progress: {
        last_run_id: 'run-3',
        agent_name: 'backend-developer',
        completion_status: 'complete',
        milestones_total: 4,
        milestones_completed: ['BE-1', 'BE-2', 'BE-3', 'BE-4'],
        milestones_remaining: [],
        auto_continue_count: 0,
      },
    })
    const wComplete = mount(KanbanCard, {
      props: { artifact: completeRunPlan, cardFields: ['type'], age: '1h', project: 'testproject' },
    })
    expect(wComplete.find('.card-partial-pill').exists()).toBe(false)
  })
})
