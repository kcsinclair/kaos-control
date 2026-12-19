// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, afterEach } from 'vitest'
import { getAgentUsageReport } from '../reports'
import type { AgentUsageReport } from '@/types/api'

// Frontend plan: lifecycle/frontend-plans/cli-artifacts-and-project-tools-4-fe.md — Milestone 2

function mockFetch(status: number, body: unknown): ReturnType<typeof vi.fn> {
  const mock = vi.fn().mockResolvedValue(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    }),
  )
  vi.stubGlobal('fetch', mock)
  return mock
}

const emptyReport: AgentUsageReport = {
  summary: {
    overall: {
      run_count: 0,
      success_count: 0,
      failure_count: 0,
      metrics_unavailable_count: 0,
      total_cost_usd: 0,
      total_input_cost_usd: 0,
      total_output_cost_usd: 0,
      total_duration_ms: 0,
      total_input_tokens: 0,
      total_cache_creation_tokens: 0,
      total_cache_read_tokens: 0,
      total_output_tokens: 0,
      mean_duration_ms: null,
      median_duration_ms: null,
      p95_duration_ms: null,
      mean_cost_usd: null,
      mean_output_tokens_per_second: null,
      mean_ttft_ms: null,
      p95_ttft_ms: null,
      cache_hit_ratio: null,
    },
    per_model: [],
    per_agent: [],
  },
  series: [],
  series_by_model: {},
}

describe('reports API — getAgentUsageReport', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('forwards since alongside bucket, agent, status, and tz params', async () => {
    const mock = mockFetch(200, emptyReport)

    await getAgentUsageReport('my project', {
      since: '7d',
      bucket: 'day',
      tz: 'UTC',
      agent: ['analyst', 'backend-developer'],
      status: ['succeeded', 'failed'],
    })

    const url = new URL(mock.mock.calls[0][0] as string)
    expect(url.pathname).toBe('/api/p/my%20project/reports/agent-usage')
    expect(url.searchParams.get('since')).toBe('7d')
    expect(url.searchParams.get('from')).toBeNull()
    expect(url.searchParams.get('to')).toBeNull()
    expect(url.searchParams.get('bucket')).toBe('day')
    expect(url.searchParams.get('tz')).toBe('UTC')
    expect(url.searchParams.getAll('agent')).toEqual(['analyst', 'backend-developer'])
    expect(url.searchParams.getAll('status')).toEqual(['succeeded', 'failed'])
  })

  it('preserves existing from/to query encoding when since is omitted', async () => {
    const mock = mockFetch(200, emptyReport)
    const from = '2026-12-01T00:00:00Z'
    const to = '2026-12-18T00:00:00Z'

    const report = await getAgentUsageReport('kaos-control', {
      from,
      to,
      bucket: 'week',
      tz: 'Australia/Brisbane',
    })

    const url = new URL(mock.mock.calls[0][0] as string)
    expect(url.pathname).toBe('/api/p/kaos-control/reports/agent-usage')
    expect(url.searchParams.get('from')).toBe(from)
    expect(url.searchParams.get('to')).toBe(to)
    expect(url.searchParams.get('since')).toBeNull()
    expect(url.searchParams.get('bucket')).toBe('week')
    expect(url.searchParams.get('tz')).toBe('Australia/Brisbane')
    expect(report).toEqual(emptyReport)
  })
})
