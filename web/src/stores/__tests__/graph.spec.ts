// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, beforeEach, vi } from 'vitest'
import { setActivePinia, createPinia } from 'pinia'
import { useGraphStore } from '../graph'
import * as graphApi from '@/api/graph'
import type { GraphNode } from '@/types/api'

// Frontend plan: lifecycle/frontend-plans/architectural-artefacts-4-fe.md — Milestone 2
//
// Files under lifecycle/architecture/ carry no lineage (FR-19/FR-20). Verifies the graph
// store's default filtering does not drop these nodes just because lineage is empty.

function makeNode(overrides: Partial<GraphNode>): GraphNode {
  return {
    id: 'lifecycle/architecture/microservices.md',
    title: 'Microservices',
    type: 'architecture',
    status: 'approved',
    stage: 'architecture',
    lineage: '',
    slug: 'microservices',
    index: 0,
    ...overrides,
  }
}

describe('graph store — architecture-zone nodes with empty lineage', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('renders an architecture node with empty lineage by default (no lineage filter applied)', () => {
    const store = useGraphStore()
    store.rawNodes = [makeNode({})]

    expect(store.filteredNodes.map((n) => n.id)).toContain('lifecycle/architecture/microservices.md')
  })

  it('includes the empty-lineage node in uniqueLineages without throwing', () => {
    const store = useGraphStore()
    store.rawNodes = [makeNode({})]

    expect(store.uniqueLineages).toContain('')
  })

  it('does not drop the node when an unrelated lineage filter is active', () => {
    const store = useGraphStore()
    store.rawNodes = [
      makeNode({}),
      { id: 'lifecycle/ideas/login.md', title: 'Login', type: 'idea', status: 'draft', stage: 'ideas', lineage: 'login', slug: 'login', index: 0 },
    ]
    // No lineages selected — both nodes render (empty filter = no restriction).
    expect(store.filteredNodes.length).toBe(2)
  })

  it('resolves cross-type wiki edge targets when fetchGraph loads nodes and edges', async () => {
    const spy = vi.spyOn(graphApi, 'getGraph').mockResolvedValue({
      nodes: [
        makeNode({
          id: 'lifecycle/test-plans/mcp-interface-5-test.md',
          title: 'MCP Test Plan',
          type: 'plan-test',
          status: 'in-development',
          stage: 'test-plans',
          lineage: 'mcp-interface',
          slug: 'mcp-interface',
          index: 5,
        }),
        makeNode({
          id: 'lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md',
          title: 'Pure-Go SQLite Index',
          type: 'adr',
          status: 'approved',
          stage: 'architecture',
          lineage: '',
          slug: 'adr-0003-pure-go-sqlite-index',
          index: 0,
        }),
      ],
      edges: [
        {
          source: 'lifecycle/test-plans/mcp-interface-5-test.md',
          target: 'lifecycle/test-plans/adr-0003-pure-go-sqlite-index.md',
          kind: 'wiki',
        },
      ],
    })

    const store = useGraphStore()
    await store.fetchGraph('kaos-control')
    spy.mockRestore()

    expect(store.currentProject).toBe('kaos-control')
    expect(store.rawEdges).toEqual([
      {
        source: 'lifecycle/test-plans/mcp-interface-5-test.md',
        target: 'lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md',
        kind: 'wiki',
      },
    ])
    expect(store.filteredEdges).toEqual(store.rawEdges)
  })
})
