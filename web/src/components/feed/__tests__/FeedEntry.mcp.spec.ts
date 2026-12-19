// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import { createRouter, createMemoryHistory } from 'vue-router'
import { Wrench } from 'lucide-vue-next'
import type { FeedEvent } from '@/types/api'
import FeedEntry from '../FeedEntry.vue'
import FeedFilterBar from '../FeedFilterBar.vue'

// Frontend plan: lifecycle/frontend-plans/mcp-interface-4-fe.md
// FE-3 — Activity Feed rendering and filtering for FR-24 mcp_tool_call audit events.

async function createTestRouter(initialPath = '/p/kaos-control/feed') {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/p/:project/feed', component: { template: '<div />' } },
      { path: '/p/:project/agents', component: { template: '<div />' } },
      { path: '/p/:project/artifacts/:pathMatch(.*)*', component: { template: '<div />' } },
    ],
  })
  await router.push(initialPath)
  await router.isReady()
  return router
}

function makeMcpEvent(overrides: Partial<FeedEvent> = {}): FeedEvent {
  return {
    id: 42,
    event_type: 'mcp_tool_call',
    timestamp: Math.floor(Date.now() / 1000) - 30,
    actor: 'agent:backend-developer',
    summary: 'MCP set_status (success)',
    ...overrides,
  }
}

describe('FeedEntry — mcp_tool_call audit events (FR-24)', () => {
  it('renders actor, summary, Wrench icon, and artifact link when artifact_path is present', async () => {
    const router = await createTestRouter()
    const wrapper = mount(FeedEntry, {
      props: {
        project: 'kaos-control',
        event: makeMcpEvent({ artifact_path: 'lifecycle/ideas/mcp-interface.md' }),
      },
      global: { plugins: [router] },
    })

    expect(wrapper.find('.feed-actor').text()).toBe('agent:backend-developer')
    expect(wrapper.find('.feed-summary').text()).toBe('MCP set_status (success)')
    expect(wrapper.findComponent(Wrench).exists()).toBe(true)

    const link = wrapper.find('a.feed-entry-link')
    expect(link.attributes('href')).toBe('/p/kaos-control/artifacts/lifecycle/ideas/mcp-interface.md')
  })

  it('links to agents view when run_id is set without artifact_path', async () => {
    const router = await createTestRouter()
    const wrapper = mount(FeedEntry, {
      props: {
        project: 'kaos-control',
        event: makeMcpEvent({
          summary: 'MCP report_progress (success)',
          run_id: 'run-123',
          artifact_path: undefined,
        }),
      },
      global: { plugins: [router] },
    })

    expect(wrapper.findComponent(Wrench).exists()).toBe(true)
    expect(wrapper.find('a.feed-entry-link').attributes('href')).toBe('/p/kaos-control/agents')
  })

  it('stays safely on current feed route when neither artifact_path nor run_id is present', async () => {
    const router = await createTestRouter('/p/kaos-control/feed')
    const wrapper = mount(FeedEntry, {
      props: {
        project: 'kaos-control',
        event: makeMcpEvent({
          actor: 'user:keith@example.com',
          summary: 'MCP kill_run (rejected)',
          artifact_path: undefined,
          run_id: undefined,
        }),
      },
      global: { plugins: [router] },
    })

    expect(wrapper.find('.feed-actor').text()).toBe('user:keith@example.com')
    expect(wrapper.find('.feed-summary').text()).toBe('MCP kill_run (rejected)')
    expect(wrapper.findComponent(Wrench).exists()).toBe(true)
    expect(wrapper.find('a.feed-entry-link').attributes('href')).toBe('/p/kaos-control/feed')
  })
})

describe('FeedFilterBar — MCP filter chip (FR-24)', () => {
  it('includes an MCP chip mapped to mcp_tool_call and emits toggle', async () => {
    const wrapper = mount(FeedFilterBar, {
      props: { activeTypes: new Set<string>() },
    })

    const chips = wrapper.findAll('button.filter-chip')
    const mcpChip = chips.find((btn) => btn.text().trim() === 'MCP')
    expect(mcpChip).toBeDefined()
    expect(mcpChip!.attributes('aria-pressed')).toBe('false')
    expect(mcpChip!.findComponent(Wrench).exists()).toBe(true)

    await mcpChip!.trigger('click')
    expect(wrapper.emitted('toggle')).toEqual([['mcp_tool_call', true]])
  })

  it('marks the MCP chip as active when mcp_tool_call is in activeTypes', () => {
    const wrapper = mount(FeedFilterBar, {
      props: { activeTypes: new Set<string>(['mcp_tool_call']) },
    })

    const mcpChip = wrapper.findAll('button.filter-chip').find((btn) => btn.text().trim() === 'MCP')
    expect(mcpChip!.classes()).toContain('filter-chip--active')
    expect(mcpChip!.attributes('aria-pressed')).toBe('true')
  })
})
