// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import MilestoneProgress from '@/components/agent/MilestoneProgress.vue'
import {
  formatMilestoneRange,
  formatMilestoneSummary,
  buildResumePrompt,
} from '@/lib/milestones'

describe('milestones helpers and MilestoneProgress', () => {
  it('compresses contiguous milestone IDs into ranges and formats summary text', () => {
    const completed = ['BE-1', 'BE-2', 'BE-3', 'BE-4', 'BE-5', 'BE-6']
    const remaining = ['BE-7', 'BE-8', 'BE-9', 'BE-10', 'BE-11', 'BE-12', 'BE-13', 'BE-14']

    expect(formatMilestoneRange(completed)).toBe('BE-1..BE-6')
    expect(formatMilestoneRange(remaining)).toBe('BE-7..BE-14')
    expect(formatMilestoneRange(['BE-1', 'BE-3', 'BE-4', 'FE-1'])).toBe('BE-1, BE-3..BE-4, FE-1')

    expect(formatMilestoneSummary(completed, remaining)).toBe(
      'done: BE-1..BE-6; remaining: BE-7..BE-14',
    )
    expect(formatMilestoneSummary(completed, remaining, ['BE-15'])).toBe(
      'done: BE-1..BE-6; remaining: BE-7..BE-14; manual: BE-15',
    )
  })

  it('builds canonical FR-4.2 resume prompt', () => {
    const completed = ['BE-1', 'BE-2', 'BE-3', 'BE-4', 'BE-5', 'BE-6']
    const remaining = ['BE-7', 'BE-8', 'BE-9', 'BE-10', 'BE-11', 'BE-12', 'BE-13', 'BE-14']

    expect(buildResumePrompt(completed, remaining)).toBe(
      'RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-6]. Resume implementation at milestone BE-7. Remaining milestones: [BE-7..BE-14].',
    )
  })

  it('renders green completed badges, amber remaining badges, and grey manual badges labelled Left for human execution', () => {
    const wrapper = mount(MilestoneProgress, {
      props: {
        completionStatus: 'partial',
        total: 4,
        completed: ['BE-1', 'BE-2'],
        remaining: ['BE-3', 'BE-4'],
        manual: ['BE-5'],
        mode: 'detailed',
      },
    })

    const completedBadges = wrapper.findAll('.mp-badge-completed')
    const remainingBadges = wrapper.findAll('.mp-badge-remaining')
    const manualBadges = wrapper.findAll('.mp-badge-manual')

    expect(completedBadges.map((b) => b.text().trim())).toEqual(['✓ BE-1', '✓ BE-2'])
    expect(remainingBadges.map((b) => b.text().trim())).toEqual(['BE-3', 'BE-4'])
    expect(manualBadges.map((b) => b.text().trim())).toEqual(['BE-5'])

    expect(wrapper.find('.mp-manual-label').text()).toContain('Left for human execution')
    expect(wrapper.find('[data-testid="milestone-completion-status"]').text()).toBe('Partial')
  })

  it('renders completion marker mismatch warning when markerMismatch is true', () => {
    const wrapper = mount(MilestoneProgress, {
      props: {
        completionStatus: 'partial',
        total: 3,
        completed: ['BE-1'],
        remaining: ['BE-2', 'BE-3'],
        markerMismatch: true,
        mode: 'detailed',
      },
    })

    const alert = wrapper.find('.mp-mismatch-warning')
    expect(alert.exists()).toBe(true)
    expect(alert.attributes('role')).toBe('alert')
    expect(alert.text()).toContain('KAOS-STATUS: complete')
    expect(alert.text()).toContain('overrode status to partial')
  })

  it('renders auto-continue count pill when autoContinueCount > 0', () => {
    const wrapper = mount(MilestoneProgress, {
      props: {
        completionStatus: 'partial',
        total: 5,
        completed: ['BE-1', 'BE-2'],
        remaining: ['BE-3', 'BE-4', 'BE-5'],
        autoContinueCount: 2,
      },
    })

    const pill = wrapper.find('.mp-autocontinue-pill')
    expect(pill.exists()).toBe(true)
    expect(pill.text()).toContain('Auto-continue #2')
  })

  it('sets accessible progressbar ARIA attributes', () => {
    const wrapper = mount(MilestoneProgress, {
      props: {
        completionStatus: 'partial',
        total: 14,
        completed: ['BE-1', 'BE-2', 'BE-3', 'BE-4', 'BE-5', 'BE-6'],
        remaining: ['BE-7', 'BE-8', 'BE-9', 'BE-10', 'BE-11', 'BE-12', 'BE-13', 'BE-14'],
      },
    })

    const bar = wrapper.find('progress[role="progressbar"]')
    expect(bar.exists()).toBe(true)
    expect(bar.attributes('aria-valuenow')).toBe('6')
    expect(bar.attributes('aria-valuemax')).toBe('14')
    expect(bar.attributes('aria-label')).toBe('Milestone progress: 6 of 14 completed')
  })
})
