// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import * as queueApi from '@/api/queue'
import type { QueueJob, QueueSnapshot } from '@/api/queue'
import { useQueueStore } from '../queue'

// Frontend plan: lifecycle/frontend-plans/cli-queue-and-agent-runs-4-fe.md
// Milestone 2 — Surface Custom CLI Pause Reasons & Verify Real-Time WebSocket Reactivity.

type WsEventHandler = (e: { type: string; payload: Record<string, unknown> }) => void
let wsHandler: WsEventHandler | null = null

vi.mock('@/api/ws', () => ({
  getAppWs: vi.fn(() => ({
    on: vi.fn((handler: WsEventHandler) => {
      wsHandler = handler
      return () => {}
    }),
  })),
}))

function emptySnapshot(overrides: Partial<QueueSnapshot> = {}): QueueSnapshot {
  return {
    running: null,
    pending: [],
    recent: [],
    paused: false,
    paused_until: null,
    pause_reason: null,
    ...overrides,
  }
}

function mockFetch(status: number, body?: unknown): ReturnType<typeof vi.fn> {
  const mock = vi.fn().mockResolvedValue(
    status === 204
      ? new Response(null, { status: 204 })
      : new Response(JSON.stringify(body), {
          status,
          headers: { 'Content-Type': 'application/json' },
        }),
  )
  vi.stubGlobal('fetch', mock)
  return mock
}

describe('useQueueStore — queue.paused & queue.resumed WS handling', () => {
  beforeEach(() => {
    wsHandler = null
    setActivePinia(createPinia())
  })

  afterEach(() => {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })

  it('records custom CLI pause_reason from queue.paused WS event', async () => {
    vi.spyOn(queueApi, 'listQueue').mockResolvedValue(emptySnapshot())
    const store = useQueueStore()
    await store.fetch()

    wsHandler?.({
      type: 'queue.paused',
      payload: {
        pause_reason: 'Deploying DB migration',
        reason: 'Deploying DB migration',
        paused_until: null,
      },
    })

    expect(store.snapshot.paused).toBe(true)
    expect(store.snapshot.paused_until).toBeNull()
    expect(store.snapshot.pause_reason).toBe('Deploying DB migration')
  })

  it('falls back to payload.reason when queue.paused omits pause_reason', async () => {
    vi.spyOn(queueApi, 'listQueue').mockResolvedValue(emptySnapshot())
    const store = useQueueStore()
    await store.fetch()

    wsHandler?.({
      type: 'queue.paused',
      payload: {
        reason: 'Maintenance window',
        manual: true,
      },
    })

    expect(store.snapshot.paused).toBe(true)
    expect(store.snapshot.pause_reason).toBe('Maintenance window')
  })

  it('clears paused, paused_until, and pause_reason on queue.resumed', async () => {
    vi.spyOn(queueApi, 'listQueue').mockResolvedValue(
      emptySnapshot({
        paused: true,
        paused_until: '2026-12-19T12:00:00Z',
        pause_reason: 'Deploying DB migration',
      }),
    )
    const store = useQueueStore()
    await store.fetch()

    wsHandler?.({ type: 'queue.resumed', payload: {} })

    expect(store.snapshot.paused).toBe(false)
    expect(store.snapshot.paused_until).toBeNull()
    expect(store.snapshot.pause_reason).toBeNull()
  })

  it('forwards optional reason from store.pause() to queueApi.pauseQueue', async () => {
    const pauseSpy = vi.spyOn(queueApi, 'pauseQueue').mockResolvedValue(undefined)
    const store = useQueueStore()

    await store.pause()
    await store.pause('maintenance')

    expect(pauseSpy).toHaveBeenNthCalledWith(1, undefined)
    expect(pauseSpy).toHaveBeenNthCalledWith(2, 'maintenance')
  })
})

describe('queue API — pauseQueue & listQueueJobs request encoding', () => {
  afterEach(() => {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })

  it('pauseQueue() sends null when reason is omitted', async () => {
    const fetchMock = mockFetch(204)

    await queueApi.pauseQueue()

    const url = new URL(fetchMock.mock.calls[0][0] as string)
    const init = fetchMock.mock.calls[0][1] as RequestInit
    expect(url.pathname).toBe('/api/queue/pause')
    expect(init.method).toBe('POST')
    expect(init.body).toBe('null')
  })

  it('pauseQueue(reason) sends JSON { reason } when provided', async () => {
    const fetchMock = mockFetch(204)

    await queueApi.pauseQueue('maintenance')

    const url = new URL(fetchMock.mock.calls[0][0] as string)
    const init = fetchMock.mock.calls[0][1] as RequestInit
    expect(url.pathname).toBe('/api/queue/pause')
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body as string)).toEqual({ reason: 'maintenance' })
  })

  it('listQueueJobs() calls /api/queue/jobs without query params when omitted', async () => {
    const job: QueueJob = {
      id: 'job-1',
      project: 'kaos-control',
      artifact_path: 'lifecycle/ideas/foo.md',
      agent_name: 'requirements-analyst',
      state: 'pending',
      attempts: 0,
      enqueued_at: '2026-12-19T00:00:00Z',
      position: 1,
      enqueued_by: 'ops@example.com',
    }
    const fetchMock = mockFetch(200, { jobs: [job] })

    const result = await queueApi.listQueueJobs()

    const url = new URL(fetchMock.mock.calls[0][0] as string)
    const init = fetchMock.mock.calls[0][1] as RequestInit
    expect(url.pathname).toBe('/api/queue/jobs')
    expect(url.search).toBe('')
    expect(init.method).toBe('GET')
    expect(result.jobs).toEqual([job])
  })

  it('listQueueJobs(params) encodes project, state, and limit query parameters', async () => {
    const fetchMock = mockFetch(200, { jobs: [] })

    await queueApi.listQueueJobs({
      project: 'my project',
      state: 'failed',
      limit: 25,
    })

    const url = new URL(fetchMock.mock.calls[0][0] as string)
    expect(url.pathname).toBe('/api/queue/jobs')
    expect(url.searchParams.get('project')).toBe('my project')
    expect(url.searchParams.get('state')).toBe('failed')
    expect(url.searchParams.get('limit')).toBe('25')
  })
})
