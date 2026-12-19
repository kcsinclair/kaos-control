// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { ref } from 'vue'
import ResumeAgentButton from '@/components/artifact/ResumeAgentButton.vue'
import ArtifactMilestonePanel from '@/components/artifact/ArtifactMilestonePanel.vue'
import * as artifactsApi from '@/api/artifacts'
import type { ArtifactDetail } from '@/types/api'
import type { QueueSnapshot } from '@/api/queue'

const snapshotRef = ref<QueueSnapshot>({
  running: null,
  pending: [],
  recent: [],
  paused: false,
  paused_until: null,
  pause_reason: null,
})

const enqueueMock = vi.fn().mockResolvedValue(undefined)
const userRolesRef = ref<string[]>(['backend-developer'])
const uiSuccessMock = vi.fn()
const uiErrorMock = vi.fn()

vi.mock('@/api/artifacts', () => ({
  approveManualMilestone: vi.fn().mockResolvedValue({
    artifact: {
      path: 'lifecycle/backend-plans/demo-3-be.md',
      frontmatter: {
        title: 'Backend Plan',
        type: 'plan-backend',
        status: 'in-development',
        lineage: 'demo',
        manual_milestones: ['BE-14'],
        manual_milestones_approved: ['BE-14'],
      },
    },
    manual_milestones_approved: ['BE-14'],
  }),
}))

vi.mock('@/stores/queue', () => ({
  useQueueStore: () => ({
    get snapshot() { return snapshotRef.value },
    enqueue: enqueueMock,
  }),
}))

vi.mock('@/stores/agents', () => ({
  useAgentsStore: () => ({
    agents: [
      {
        name: 'backend-developer',
        roles: ['backend-developer'],
        source_types: ['plan-backend'],
      },
    ],
  }),
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    me: { email: 'user@test.local', roles: { testproject: userRolesRef.value } },
    isAuthenticated: true,
    rolesForProject: () => userRolesRef.value,
  }),
}))

vi.mock('@/stores/ui', () => ({
  useUiStore: () => ({
    success: uiSuccessMock,
    error: uiErrorMock,
  }),
}))

function makePartialPlan(overrides: Partial<ArtifactDetail> = {}): ArtifactDetail {
  return {
    path: 'lifecycle/backend-plans/demo-3-be.md',
    rel_path: 'lifecycle/backend-plans/demo-3-be.md',
    slug: 'demo-3-be',
    lineage: 'demo',
    index: 3,
    stage: 'backend-plans',
    type: 'plan-backend',
    status: 'in-development',
    title: 'Backend Plan',
    frontmatter: {
      title: 'Backend Plan',
      type: 'plan-backend',
      status: 'in-development',
      lineage: 'demo',
      manual_milestones: ['BE-14'],
      manual_milestones_approved: [],
    },
    mtime: '2026-12-19T10:00:00Z',
    created: '2026-12-19T09:00:00Z',
    agent_run_count: 1,
    body: '### BE-1\n',
    body_html: '<h3>BE-1</h3>',
    file_sha: 'abc123',
    milestone_progress: {
      last_run_id: 'run-1',
      agent_name: 'backend-developer',
      completion_status: 'partial',
      milestones_total: 4,
      milestones_completed: ['BE-1', 'BE-2'],
      milestones_remaining: ['BE-3', 'BE-4'],
      milestones_manual: ['BE-14'],
      auto_continue_count: 0,
    },
    ...overrides,
  }
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  userRolesRef.value = ['backend-developer']
  snapshotRef.value = {
    running: null,
    pending: [],
    recent: [],
    paused: false,
    paused_until: null,
    pause_reason: null,
  }
})

describe('ResumeAgentButton and manual milestone sign-off', () => {
  it('enqueues agent with generated resume_prompt on click for in-development partial plan', async () => {
    const wrapper = mount(ResumeAgentButton, {
      props: { artifact: makePartialPlan(), project: 'testproject' },
    })

    const btn = wrapper.find('button.btn-resume-agent')
    expect(btn.exists()).toBe(true)
    expect(btn.attributes('disabled')).toBeUndefined()

    await btn.trigger('click')
    await flushPromises()

    expect(enqueueMock).toHaveBeenCalledTimes(1)
    expect(enqueueMock).toHaveBeenCalledWith({
      project: 'testproject',
      artifact_path: 'lifecycle/backend-plans/demo-3-be.md',
      agent: 'backend-developer',
      resume_prompt:
        'RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-2]. Resume implementation at milestone BE-3. Remaining milestones: [BE-3..BE-4].',
    })
  })

  it('disables button when user lacks agent role or shows queued badge when job is already queued', () => {
    // 1. User lacks backend-developer / product-owner role -> button disabled.
    userRolesRef.value = ['qa']
    const wNoRole = mount(ResumeAgentButton, {
      props: { artifact: makePartialPlan(), project: 'testproject' },
    })
    const btn = wNoRole.find('button.btn-resume-agent')
    expect(btn.exists()).toBe(true)
    expect(btn.attributes('disabled')).toBeDefined()

    // 2. Job already queued -> button replaced with queued badge (prevents duplicate enqueue).
    userRolesRef.value = ['backend-developer']
    snapshotRef.value = {
      running: null,
      pending: [
        {
          id: 'job-1',
          project: 'testproject',
          artifact_path: 'lifecycle/backend-plans/demo-3-be.md',
          agent_name: 'backend-developer',
          enqueued_by: 'user@test.local',
          state: 'pending',
          position: 1,
          enqueued_at: '2026-12-19T10:05:00Z',
        },
      ],
      recent: [],
      paused: false,
      paused_until: null,
      pause_reason: null,
    }
    const wQueued = mount(ResumeAgentButton, {
      props: { artifact: makePartialPlan(), project: 'testproject' },
    })
    expect(wQueued.find('button.btn-resume-agent').exists()).toBe(false)
    expect(wQueued.find('.resume-queued-badge').text()).toContain('Resume queued — #1')
  })

  it('hides button when plan has no remaining automated milestones', () => {
    const plan = makePartialPlan({
      milestone_progress: {
        last_run_id: 'run-2',
        agent_name: 'backend-developer',
        completion_status: 'partial',
        milestones_total: 2,
        milestones_completed: ['BE-1', 'BE-2'],
        milestones_remaining: [],
        auto_continue_count: 0,
      },
    })
    const wrapper = mount(ResumeAgentButton, {
      props: { artifact: plan, project: 'testproject' },
    })
    expect(wrapper.find('button.btn-resume-agent').exists()).toBe(false)
    expect(wrapper.find('.resume-queued-badge').exists()).toBe(false)
  })

  it('manual milestone check-off button calls approveManualMilestone for approver role and is hidden for non-approvers', async () => {
    // Non-approver (backend-developer) -> approve button is hidden.
    userRolesRef.value = ['backend-developer']
    const wDev = mount(ArtifactMilestonePanel, {
      props: { artifact: makePartialPlan(), project: 'testproject' },
    })
    expect(wDev.find('.amp-manual-item[data-manual-milestone="BE-14"]').exists()).toBe(true)
    expect(wDev.find('button.amp-btn-approve').exists()).toBe(false)

    // Approver -> approve button visible and calls approveManualMilestone on click.
    userRolesRef.value = ['approver']
    const wApprover = mount(ArtifactMilestonePanel, {
      props: { artifact: makePartialPlan(), project: 'testproject' },
    })
    const approveBtn = wApprover.find('button.amp-btn-approve')
    expect(approveBtn.exists()).toBe(true)

    await approveBtn.trigger('click')
    await flushPromises()

    expect(artifactsApi.approveManualMilestone).toHaveBeenCalledWith(
      'testproject',
      'lifecycle/backend-plans/demo-3-be.md',
      'BE-14',
    )
    expect(wApprover.emitted('manual-approved')).toBeTruthy()
  })
})
