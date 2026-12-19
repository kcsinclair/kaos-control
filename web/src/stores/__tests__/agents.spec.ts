// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import { useAgentsStore } from '../agents'

// Frontend plan: lifecycle/frontend-plans/rate-limit-event-detection-4-fe.md
// Milestone 2 — cache latest quota status per run; Milestone 3 — graceful
// no-consumer handling for agent.quota_status.

describe('agents store — agent.quota_status caching', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('populates quotaForRun on agent.quota_status', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.quota_status', {
      run_id: 'run-1',
      bucket: 'five_hour',
      status: 'warning',
      resets_at: '2026-08-15T04:00:00Z',
      overage_available: true,
    })

    expect(store.quotaForRun('run-1')).toEqual({
      run_id: 'run-1',
      bucket: 'five_hour',
      status: 'warning',
      resets_at: '2026-08-15T04:00:00Z',
      overage_available: true,
    })
  })

  it('replaces the cached value on a subsequent event for the same run', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.quota_status', {
      run_id: 'run-1',
      bucket: 'five_hour',
      status: 'allowed',
      overage_available: false,
    })
    store.onWsEvent('agent.quota_status', {
      run_id: 'run-1',
      bucket: 'five_hour',
      status: 'rejected',
      overage_available: false,
      overage_disabled_reason: 'not_configured',
    })

    expect(store.quotaForRun('run-1')?.status).toBe('rejected')
  })

  it('clears the entry on the run reaching a terminal state', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.quota_status', {
      run_id: 'run-1',
      bucket: 'weekly',
      status: 'warning',
      overage_available: false,
    })
    expect(store.quotaForRun('run-1')).not.toBeNull()

    store.onWsEvent('agent.finished', { run_id: 'run-1' })

    expect(store.quotaForRun('run-1')).toBeNull()
  })

  it('is a no-op with no console warning and does not disrupt sibling handling', () => {
    const store = useAgentsStore()
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})

    store.onWsEvent('agent.quota_status', {
      run_id: 'run-1',
      bucket: 'unknown',
      status: 'unknown',
      overage_available: false,
    })
    store.onWsEvent('agent.progress', { run_id: 'run-1', raw: 'still working' })

    expect(warnSpy).not.toHaveBeenCalled()
    expect(store.progressLines.get('run-1')).toEqual(['still working'])

    warnSpy.mockRestore()
  })
})

// Frontend plan: lifecycle/frontend-plans/gemini-cli-stream-json-4-fe.md
// Milestone 1 — normalize agy (gemini-cli) stream-json progress events,
// discriminated by `event` rather than `type`.
describe('agents store — agy (gemini-cli) progress event formatting', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('renders a concise line for an init event', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.progress', {
      run_id: 'run-1',
      event: { event: 'init', conversation_id: 'c1', init: { cwd: '/repo' } },
    })

    expect(store.progressLines.get('run-1')).toEqual(['▸ session started (/repo)'])
  })

  it('renders text_delta for a step_update carrying it', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.progress', {
      run_id: 'run-1',
      event: {
        event: 'step_update',
        step_update: { step_index: 1, step_type: 'assistant', state: 'running', text_delta: '  hello world  ' },
      },
    })

    expect(store.progressLines.get('run-1')).toEqual(['hello world'])
  })

  it('renders a status line for a step_update with no text_delta', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.progress', {
      run_id: 'run-1',
      event: { event: 'step_update', step_update: { step_type: 'tool_call', state: 'running' } },
    })

    expect(store.progressLines.get('run-1')).toEqual(['▸ tool_call: running'])
  })

  it('renders a terminal line for a result event', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.progress', {
      run_id: 'run-1',
      event: { event: 'result', result: { status: 'SUCCESS', response: 'OK\n', num_turns: 1 } },
    })

    expect(store.progressLines.get('run-1')).toEqual(['▸ result: success'])
  })

  it('does not regress Claude Code progress rendering', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.progress', {
      run_id: 'run-1',
      event: { type: 'system', subtype: 'init' },
    })

    expect(store.progressLines.get('run-1')).toEqual(['▸ session started'])
  })
})

// Frontend plan: lifecycle/frontend-plans/mcp-interface-4-fe.md
// FE-2 & FE-3 — live milestone updates via agent.milestone_update WS events.
describe('agents store — agent.milestone_update handling', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('updates matching run, milestoneProgressByRun, and progressLines', () => {
    const store = useAgentsStore()
    store.runs = [
      {
        run_id: 'run-mcp-1',
        agent_name: 'backend-developer',
        role: 'backend-developer',
        target_path: 'lifecycle/backend-plans/mcp-interface-3-be.md',
        started_at: '2026-12-19T01:00:00Z',
        status: 'running',
        stderr_tail: '',
        artifacts_produced: [],
      },
    ]

    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-mcp-1',
      agent: 'backend-developer',
      target_path: 'lifecycle/backend-plans/mcp-interface-3-be.md',
      milestone: 'BE-3',
      next: 'BE-4',
      note: 'All 9 read tools implemented',
      milestones_total: 6,
      milestones_completed: ['BE-1', 'BE-2', 'BE-3'],
      milestones_remaining: ['BE-4', 'BE-5', 'BE-6'],
      timestamp: '2026-12-19T01:10:00Z',
    })

    expect(store.runs[0].milestones_total).toBe(6)
    expect(store.runs[0].milestones_completed).toEqual(['BE-1', 'BE-2', 'BE-3'])
    expect(store.runs[0].milestones_remaining).toEqual(['BE-4', 'BE-5', 'BE-6'])
    expect(store.runs[0].milestone_reports).toEqual([
      {
        milestone: 'BE-3',
        next: 'BE-4',
        note: 'All 9 read tools implemented',
        timestamp: '2026-12-19T01:10:00Z',
      },
    ])

    const snap = store.milestonesForRun('run-mcp-1')
    expect(snap).not.toBeNull()
    expect(snap?.milestone).toBe('BE-3')
    expect(snap?.milestones_completed).toEqual(['BE-1', 'BE-2', 'BE-3'])
    expect(store.milestoneProgressByRun.get('run-mcp-1')).toEqual(snap)

    expect(store.progressLines.get('run-mcp-1')).toEqual([
      '✓ milestone BE-3 completed (next: BE-4) — All 9 read tools implemented',
    ])
  })

  it('deduplicates repeated milestone IDs across events and enforces the 200-line progress cap', () => {
    const store = useAgentsStore()
    store.runs = [
      {
        run_id: 'run-dup',
        agent_name: 'frontend-developer',
        role: 'frontend-developer',
        target_path: 'lifecycle/frontend-plans/mcp-interface-4-fe.md',
        started_at: '2026-12-19T01:00:00Z',
        status: 'running',
        stderr_tail: '',
        artifacts_produced: [],
        milestones_completed: ['FE-1'],
        milestones_remaining: ['FE-2', 'FE-3'],
      },
    ]

    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-dup',
      agent: 'frontend-developer',
      milestone: 'FE-1',
      note: 'first report',
      milestones_total: 3,
      milestones_completed: ['FE-1', 'FE-1'],
      milestones_remaining: ['FE-1', 'FE-2', 'FE-3'],
      timestamp: '2026-12-19T01:05:00Z',
    })
    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-dup',
      agent: 'frontend-developer',
      milestone: 'FE-1',
      note: 'updated report',
      milestones_total: 3,
      milestones_completed: ['FE-1'],
      milestones_remaining: ['FE-2', 'FE-3'],
      timestamp: '2026-12-19T01:06:00Z',
    })

    expect(store.runs[0].milestones_completed).toEqual(['FE-1'])
    expect(store.runs[0].milestones_remaining).toEqual(['FE-2', 'FE-3'])
    expect(store.runs[0].milestone_reports).toHaveLength(1)
    expect(store.runs[0].milestone_reports?.[0].note).toBe('updated report')

    // Pre-fill 199 lines and verify ring cap stays at 200.
    store.progressLines.set('run-cap', Array.from({ length: 199 }, (_, i) => `line ${i}`))
    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-cap',
      agent: 'frontend-developer',
      milestone: 'FE-1',
      milestones_completed: ['FE-1'],
      timestamp: '2026-12-19T01:07:00Z',
    })
    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-cap',
      agent: 'frontend-developer',
      milestone: 'FE-2',
      milestones_completed: ['FE-1', 'FE-2'],
      timestamp: '2026-12-19T01:08:00Z',
    })
    const lines = store.progressLines.get('run-cap')!
    expect(lines).toHaveLength(200)
    expect(lines[lines.length - 1]).toBe('✓ milestone FE-2 completed')
  })

  it('stores snapshot in milestoneProgressByRun even when run is not yet in runs[]', () => {
    const store = useAgentsStore()
    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-unloaded',
      agent: 'backend-developer',
      milestone: 'BE-1',
      milestones_total: 4,
      milestones_completed: ['BE-1'],
      milestones_remaining: ['BE-2', 'BE-3', 'BE-4'],
      timestamp: '2026-12-19T01:00:00Z',
    })

    expect(store.runs).toHaveLength(0)
    expect(store.milestonesForRun('run-unloaded')?.milestones_completed).toEqual(['BE-1'])
    expect(store.milestonesForRun('run-unloaded')?.milestones_total).toBe(4)
  })

  it('preserves milestone fields when agent.finished arrives without overwriting with undefined', () => {
    const store = useAgentsStore()
    store.runs = [
      {
        run_id: 'run-fin',
        agent_name: 'backend-developer',
        role: 'backend-developer',
        target_path: 'lifecycle/backend-plans/mcp-interface-3-be.md',
        started_at: '2026-12-19T01:00:00Z',
        status: 'running',
        stderr_tail: '',
        artifacts_produced: [],
      },
    ]

    store.onWsEvent('agent.milestone_update', {
      run_id: 'run-fin',
      agent: 'backend-developer',
      milestone: 'BE-1',
      note: 'done',
      milestones_total: 2,
      milestones_completed: ['BE-1'],
      milestones_remaining: ['BE-2'],
      timestamp: '2026-12-19T01:05:00Z',
    })

    // Terminal event without milestone fields must preserve existing milestone state.
    store.onWsEvent('agent.finished', {
      run_id: 'run-fin',
      status: 'done',
      artifacts: ['internal/mcp/server.go'],
    })

    expect(store.runs[0].status).toBe('done')
    expect(store.runs[0].milestones_total).toBe(2)
    expect(store.runs[0].milestones_completed).toEqual(['BE-1'])
    expect(store.runs[0].milestones_remaining).toEqual(['BE-2'])
    expect(store.runs[0].milestone_reports).toHaveLength(1)
    expect(store.milestonesForRun('run-fin')?.milestones_completed).toEqual(['BE-1'])
  })
})
