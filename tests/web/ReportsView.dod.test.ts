// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import SummaryTiles from '@/components/reports/SummaryTiles.vue'
import PerModelTable from '@/components/reports/PerModelTable.vue'
import PerAgentTable from '@/components/reports/PerAgentTable.vue'
import type { AgentUsageSummary } from '@/types/api'

function makeSummary(overrides: Partial<AgentUsageSummary['overall']> = {}): AgentUsageSummary {
  return {
    overall: {
      run_count: 10,
      success_count: 9,
      failed_count: 1,
      killed_count: 0,
      metrics_unavailable_count: 0,
      partial_count: 3,
      partial_rate: 0.3,
      auto_continued_count: 2,
      total_cost_usd: 1.5,
      mean_cost_usd: 0.15,
      median_cost_usd: 0.14,
      total_input_tokens: 10000,
      total_output_tokens: 5000,
      total_cache_creation_tokens: 0,
      total_cache_read_tokens: 2000,
      cache_hit_ratio: 0.2,
      mean_duration_ms: 12000,
      median_duration_ms: 11000,
      mean_ttft_ms: 800,
      median_ttft_ms: 750,
      ...overrides,
    },
    per_model: [],
    per_agent: [],
  }
}

describe('ReportsView Definition of Done partial-run analytics', () => {
  it('SummaryTiles renders overall partial run rate and dash when run_count is 0', () => {
    const wrapper = mount(SummaryTiles, {
      props: { summary: makeSummary({ run_count: 10, partial_count: 3, partial_rate: 0.3, auto_continued_count: 2 }) },
    })

    const tiles = wrapper.findAll('.dash-tile')
    const partialTile = tiles.find((t) => t.find('.tile-label').text() === 'Partial run rate')
    expect(partialTile).toBeDefined()
    expect(partialTile!.find('.tile-value').text()).toBe('30.0%')
    expect(partialTile!.find('.tile-subtitle').text()).toBe('3 partial · 2 auto-continued')

    // Zero runs -> renders em-dash (—), never NaN.
    const wZero = mount(SummaryTiles, {
      props: { summary: makeSummary({ run_count: 0, partial_count: 0, partial_rate: 0, auto_continued_count: 0 }) },
    })
    const zeroTile = wZero.findAll('.dash-tile').find((t) => t.find('.tile-label').text() === 'Partial run rate')
    expect(zeroTile!.find('.tile-value').text()).toBe('—')
  })

  it('PerModelTable renders sortable Partial runs and Partial % columns and includes them in CSV export', async () => {
    const base = makeSummary().overall
    const rows = [
      { ...base, model: 'claude-sonnet', run_count: 10, partial_count: 2, partial_rate: 0.2, auto_continued_count: 1 },
      { ...base, model: 'claude-opus', run_count: 4, partial_count: 3, partial_rate: 0.75, auto_continued_count: 2 },
    ]
    const wrapper = mount(PerModelTable, { props: { rows } })

    const headers = wrapper.findAll('thead th').map((th) => th.text().replace(/[▲▼]/g, '').trim())
    expect(headers).toContain('Partial runs')
    expect(headers).toContain('Partial %')

    // Sort by Partial % (defaults to desc on first click -> claude-opus 75.0% first).
    const partialPctBtn = wrapper.findAll('thead button.th-sort-btn').find((b) => b.text().includes('Partial %'))
    expect(partialPctBtn).toBeDefined()
    await partialPctBtn!.trigger('click')

    const bodyRows = wrapper.findAll('tbody tr')
    expect(bodyRows[0].text()).toContain('claude-opus')
    expect(bodyRows[0].text()).toContain('75.0%')
    expect(bodyRows[1].text()).toContain('claude-sonnet')
    expect(bodyRows[1].text()).toContain('20.0%')

    // Intercept Blob creation on CSV export to verify Partial runs & Partial % columns are exported.
    let capturedCsv = ''
    const origCreateObjectURL = URL.createObjectURL
    const origRevokeObjectURL = URL.revokeObjectURL
    const createSpy = vi.fn((blob: Blob) => {
      void blob.text().then((t) => { capturedCsv = t })
      return 'blob:mock'
    })
    URL.createObjectURL = createSpy
    URL.revokeObjectURL = vi.fn()
    try {
      await wrapper.find('button.btn-secondary').trigger('click')
      await new Promise((resolve) => setTimeout(resolve, 10))
    } finally {
      URL.createObjectURL = origCreateObjectURL
      URL.revokeObjectURL = origRevokeObjectURL
    }

    expect(createSpy).toHaveBeenCalledTimes(1)
    expect(capturedCsv).toContain('Partial runs,Partial %')
    expect(capturedCsv).toContain('claude-opus')
    expect(capturedCsv).toContain('75.0%')
  })

  it('PerAgentTable renders per-agent partial run rates, auto-continued counts, and sorts by Partial %', async () => {
    const base = makeSummary().overall
    const rows = [
      { ...base, agent_name: 'backend-developer', run_count: 8, partial_count: 1, partial_rate: 0.125, auto_continued_count: 1 },
      { ...base, agent_name: 'frontend-developer', run_count: 4, partial_count: 3, partial_rate: 0.75, auto_continued_count: 4 },
    ]
    const wrapper = mount(PerAgentTable, { props: { rows } })

    const headers = wrapper.findAll('thead th').map((th) => th.text().replace(/[▲▼]/g, '').trim())
    expect(headers).toContain('Agent')
    expect(headers).toContain('Partial runs')
    expect(headers).toContain('Partial %')
    expect(headers).toContain('Auto-continued')

    // Click Partial % header -> descending puts frontend-developer (75.0%, 4 auto-continued) first.
    const partialPctBtn = wrapper.findAll('thead button.th-sort-btn').find((b) => b.text().includes('Partial %'))
    expect(partialPctBtn).toBeDefined()
    await partialPctBtn!.trigger('click')

    let bodyRows = wrapper.findAll('tbody tr')
    expect(bodyRows[0].text()).toContain('frontend-developer')
    expect(bodyRows[0].text()).toContain('75.0%')
    expect(bodyRows[1].text()).toContain('backend-developer')
    expect(bodyRows[1].text()).toContain('12.5%')

    // Click Partial % again -> ascending puts backend-developer (12.5%) first.
    await partialPctBtn!.trigger('click')
    bodyRows = wrapper.findAll('tbody tr')
    expect(bodyRows[0].text()).toContain('backend-developer')
    expect(bodyRows[1].text()).toContain('frontend-developer')
  })
})
