// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, afterEach } from 'vitest'
import { getProjectLint, fixProjectLint } from '../lint'
import type { LintReport } from '@/types/api'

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

const sampleReport: LintReport = {
  project: 'my project',
  findings: [
    {
      rule: 'misplaced-artifact',
      severity: 'WARNING',
      path: 'lifecycle/ideas/foo.md',
      message: 'artifact misplaced',
      remediation: 'move file',
      fixable: true,
    },
  ],
  error_count: 0,
  warning_count: 1,
  files_scanned: 12,
}

describe('lint API', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('getProjectLint fetches GET /p/<encoded-project>/lint', async () => {
    const mock = mockFetch(200, sampleReport)

    const report = await getProjectLint('my project')

    const url = new URL(mock.mock.calls[0][0] as string)
    const init = mock.mock.calls[0][1] as RequestInit
    expect(url.pathname).toBe('/api/p/my%20project/lint')
    expect(init.method).toBe('GET')
    expect(report).toEqual(sampleReport)
  })

  it('fixProjectLint posts to POST /p/<encoded-project>/lint/fix', async () => {
    const fixedReport: LintReport = {
      ...sampleReport,
      findings: [],
      warning_count: 0,
      fixes_applied: [
        {
          rule: 'misplaced-artifact',
          path: 'lifecycle/ideas/foo.md',
          action: 'moved to lifecycle/requirements/foo.md',
          applied: true,
        },
      ],
    }
    const mock = mockFetch(200, fixedReport)

    const report = await fixProjectLint('my project')

    const url = new URL(mock.mock.calls[0][0] as string)
    const init = mock.mock.calls[0][1] as RequestInit
    expect(url.pathname).toBe('/api/p/my%20project/lint/fix')
    expect(init.method).toBe('POST')
    expect(report).toEqual(fixedReport)
  })
})
