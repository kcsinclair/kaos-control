// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect } from 'vitest'
import { resolveEdgeTargets } from '../resolveEdges'
import type { GraphEdge, GraphNode } from '@/types/api'

function makeNode(id: string, overrides: Partial<GraphNode> = {}): GraphNode {
  const filename = id.slice(id.lastIndexOf('/') + 1).replace(/\.md$/, '')
  const parts = id.split('/')
  const stage = parts.length >= 2 ? parts[1] : ''
  return {
    id,
    title: filename,
    type: 'doc',
    status: 'approved',
    stage,
    lineage: filename,
    slug: filename,
    index: 0,
    ...overrides,
  }
}

describe('resolveEdgeTargets', () => {
  const projectNodes: GraphNode[] = [
    makeNode('lifecycle/test-plans/mcp-interface-5-test.md', { type: 'plan-test', index: 5 }),
    makeNode('lifecycle/requirements/mcp-interface-2.md', { type: 'requirement', index: 2 }),
    makeNode('lifecycle/backend-plans/mcp-interface-3-be.md', { type: 'plan-backend', index: 3 }),
    makeNode('lifecycle/frontend-plans/mcp-interface-4-fe.md', { type: 'plan-frontend', index: 4 }),
    makeNode('lifecycle/architecture/decisions/adr-0001-no-header-based-client-ip-trust.md', { type: 'adr', lineage: '' }),
    makeNode('lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md', { type: 'adr', lineage: '' }),
    makeNode('lifecycle/architecture/standards/index-is-a-cache.md', { type: 'doc', lineage: 'standard-index-is-a-cache' }),
    makeNode('lifecycle/architecture/go-vue.md', { type: 'tech-stack', lineage: '' }),
    makeNode('lifecycle/architecture/tech-stacks/go-vue.md', { type: 'tech-stack', lineage: '' }),
    makeNode('lifecycle/ideas/agent-directives-generation.md', { type: 'idea' }),
    makeNode('lifecycle/features/agent-directives-generation.md', { type: 'feature' }),
    makeNode('lifecycle/docs/overview.md', { type: 'doc' }),
    makeNode('lifecycle/architecture/README.md', { type: 'doc' }),
    makeNode('lifecycle/prototypes/README.md', { type: 'doc' }),
  ]

  it('resolves cross-type wiki link targets that inherited the source artifact folder', () => {
    const source = 'lifecycle/test-plans/mcp-interface-5-test.md'
    const edges: GraphEdge[] = [
      { source, target: 'lifecycle/requirements/mcp-interface-2.md', kind: 'parent' },
      { source, target: 'lifecycle/test-plans/mcp-interface-2.md', kind: 'wiki' },
      { source, target: 'lifecycle/test-plans/mcp-interface-3-be.md', kind: 'wiki' },
      { source, target: 'lifecycle/test-plans/mcp-interface-4-fe.md', kind: 'wiki' },
      { source, target: 'lifecycle/test-plans/adr-0003-pure-go-sqlite-index.md', kind: 'wiki' },
      { source, target: 'lifecycle/test-plans/index-is-a-cache.md', kind: 'wiki' },
    ]

    const resolved = resolveEdgeTargets(edges, projectNodes)

    expect(resolved).toEqual([
      { source, target: 'lifecycle/requirements/mcp-interface-2.md', kind: 'parent' },
      { source, target: 'lifecycle/requirements/mcp-interface-2.md', kind: 'wiki' },
      { source, target: 'lifecycle/backend-plans/mcp-interface-3-be.md', kind: 'wiki' },
      { source, target: 'lifecycle/frontend-plans/mcp-interface-4-fe.md', kind: 'wiki' },
      { source, target: 'lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md', kind: 'wiki' },
      { source, target: 'lifecycle/architecture/standards/index-is-a-cache.md', kind: 'wiki' },
    ])
  })

  it('resolves partial relative paths by trailing path suffix', () => {
    const source = 'lifecycle/test-plans/mcp-interface-5-test.md'
    const edges: GraphEdge[] = [
      { source, target: 'lifecycle/decisions/adr-0001-no-header-based-client-ip-trust.md', kind: 'wiki' },
    ]

    const resolved = resolveEdgeTargets(edges, projectNodes)

    expect(resolved).toEqual([
      { source, target: 'lifecycle/architecture/decisions/adr-0001-no-header-based-client-ip-trust.md', kind: 'wiki' },
    ])
  })

  it('strips embedded heading anchors before resolving targets', () => {
    const source = 'lifecycle/test-plans/mcp-interface-5-test.md'
    const edges: GraphEdge[] = [
      { source, target: 'lifecycle/test-plans/mcp-interface-2#FR-1.md', kind: 'wiki' },
    ]

    const resolved = resolveEdgeTargets(edges, projectNodes)

    expect(resolved).toEqual([
      { source, target: 'lifecycle/requirements/mcp-interface-2.md', kind: 'wiki' },
    ])
  })

  it('prefers promoted shallower architecture artifacts over catalog entries when basenames collide', () => {
    const source = 'lifecycle/test-plans/mcp-interface-5-test.md'
    const edges: GraphEdge[] = [
      { source, target: 'lifecycle/test-plans/go-vue.md', kind: 'wiki' },
    ]

    const resolved = resolveEdgeTargets(edges, projectNodes)

    expect(resolved[0].target).toBe('lifecycle/architecture/go-vue.md')
  })

  it('disambiguates idea vs feature basenames based on source zone', () => {
    const fromPlan: GraphEdge[] = [
      {
        source: 'lifecycle/test-plans/mcp-interface-5-test.md',
        target: 'lifecycle/test-plans/agent-directives-generation.md',
        kind: 'wiki',
      },
    ]
    const fromDocs: GraphEdge[] = [
      {
        source: 'lifecycle/docs/overview.md',
        target: 'lifecycle/docs/agent-directives-generation.md',
        kind: 'wiki',
      },
    ]

    expect(resolveEdgeTargets(fromPlan, projectNodes)[0].target).toBe(
      'lifecycle/ideas/agent-directives-generation.md',
    )
    expect(resolveEdgeTargets(fromDocs, projectNodes)[0].target).toBe(
      'lifecycle/features/agent-directives-generation.md',
    )
  })

  it('preserves exact node matches, synthetic targets, and genuinely dangling links', () => {
    const source = 'lifecycle/test-plans/mcp-interface-5-test.md'
    const edges: GraphEdge[] = [
      { source, target: 'lifecycle/architecture/tech-stacks/go-vue.md', kind: 'related_to' },
      { source, target: 'release:1', kind: 'assigned' },
      { source, target: 'label::frontend', kind: 'label' },
      { source, target: 'lifecycle/test-plans/non-existent-artifact.md', kind: 'wiki' },
      { source, target: 'lifecycle/unknown/README.md', kind: 'wiki' },
    ]

    const resolved = resolveEdgeTargets(edges, projectNodes)

    expect(resolved).toEqual(edges)
  })

  it('deduplicates edges that resolve to the same (source, target, kind)', () => {
    const source = 'lifecycle/test-plans/mcp-interface-5-test.md'
    const edges: GraphEdge[] = [
      { source, target: 'lifecycle/requirements/mcp-interface-2.md', kind: 'wiki' },
      { source, target: 'lifecycle/test-plans/mcp-interface-2.md', kind: 'wiki' },
    ]

    const resolved = resolveEdgeTargets(edges, projectNodes)

    expect(resolved).toEqual([
      { source, target: 'lifecycle/requirements/mcp-interface-2.md', kind: 'wiki' },
    ])
  })

  it('returns edges unchanged when no nodes are available', () => {
    const edges: GraphEdge[] = [
      {
        source: 'lifecycle/test-plans/mcp-interface-5-test.md',
        target: 'lifecycle/test-plans/adr-0003-pure-go-sqlite-index.md',
        kind: 'wiki',
      },
    ]

    expect(resolveEdgeTargets(edges, [])).toBe(edges)
  })
})
