// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, afterEach } from 'vitest'
import { reloadProject } from '../projects'
import type { ProjectReloadResult } from '@/types/api'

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

describe('projects API — reloadProject', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('posts to /p/<encoded-project>/reload and returns ProjectReloadResult', async () => {
    const payload: ProjectReloadResult = {
      ok: true,
      project: 'my project',
      agents: 6,
      reindexed: true,
    }
    const mock = mockFetch(200, payload)

    const result = await reloadProject('my project')

    const url = new URL(mock.mock.calls[0][0] as string)
    const init = mock.mock.calls[0][1] as RequestInit
    expect(url.pathname).toBe('/api/p/my%20project/reload')
    expect(init.method).toBe('POST')
    expect(result).toEqual(payload)
  })
})
