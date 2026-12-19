// SPDX-License-Identifier: AGPL-3.0-or-later

import type { GraphEdge, GraphNode } from '@/types/api'

/**
 * Extract the directory portion of a slash-separated path (e.g.
 * "lifecycle/test-plans/foo.md" → "lifecycle/test-plans").
 */
function dirname(path: string): string {
  const idx = path.lastIndexOf('/')
  return idx === -1 ? '' : path.slice(0, idx)
}

/**
 * Extract the filename portion of a slash-separated path (e.g.
 * "lifecycle/test-plans/foo.md" → "foo.md").
 */
function basename(path: string): string {
  const idx = path.lastIndexOf('/')
  return idx === -1 ? path : path.slice(idx + 1)
}

/**
 * Strip any `#heading` anchor embedded by wiki links like `[[slug#section]]`.
 * The backend's `normaliseLinkTarget` appends `.md` unconditionally, producing
 * paths such as `lifecycle/test-plans/mcp-interface-2#FR-1.md`.
 */
function stripAnchor(path: string): string {
  const hashIdx = path.indexOf('#')
  if (hashIdx === -1) return path
  const slashAfterHash = path.indexOf('/', hashIdx)
  if (slashAfterHash !== -1) return path
  const before = path.slice(0, hashIdx)
  const after = path.slice(hashIdx)
  if (after.endsWith('.md') && !before.endsWith('.md')) {
    return `${before}.md`
  }
  return before
}

function isSyntheticNode(node: GraphNode): boolean {
  return Boolean(node.synthetic) || node.id.startsWith('release:') || node.id.startsWith('label::')
}

function stageRank(node: GraphNode, source: string): number {
  const sourceInDocsOrFeatures =
    source.startsWith('lifecycle/docs/') || source.startsWith('lifecycle/features/')
  if (node.id.startsWith('lifecycle/ideas/')) return sourceInDocsOrFeatures ? 2 : 1
  if (node.id.startsWith('lifecycle/features/')) return sourceInDocsOrFeatures ? 1 : 2
  if (node.id.startsWith('lifecycle/test-plans/')) return 1
  if (node.id.startsWith('lifecycle/tests/')) return 2
  return 1
}

/**
 * Deterministically choose the best candidate when multiple artifacts share a
 * basename (e.g. promoted `lifecycle/architecture/go-vue.md` vs catalog
 * `lifecycle/architecture/tech-stacks/go-vue.md`, or `lifecycle/ideas/foo.md`
 * vs `lifecycle/features/foo.md`).
 */
function pickBestCandidate(candidates: GraphNode[], source: string): GraphNode {
  if (candidates.length === 1) return candidates[0]
  return [...candidates].sort((a, b) => {
    const depthDiff = a.id.split('/').length - b.id.split('/').length
    if (depthDiff !== 0) return depthDiff

    const stageDiff = stageRank(a, source) - stageRank(b, source)
    if (stageDiff !== 0) return stageDiff

    return a.id.localeCompare(b.id)
  })[0]
}

/**
 * Resolve unresolved graph edge targets against the known project artifact nodes.
 *
 * When the backend parses a single-component wiki link (e.g. `[[mcp-interface-2]]`
 * or `[[adr-0003-pure-go-sqlite-index]]`) inside `lifecycle/test-plans/mcp-interface-5-test.md`,
 * `normaliseLinkTarget` has no index context and prepends the source artifact's
 * directory (`lifecycle/test-plans/`). This helper maps such unresolved targets
 * to the matching indexed artifact's canonical path while leaving already-valid
 * targets, synthetic nodes, and genuinely dangling links intact.
 */
export function resolveEdgeTargets(edges: GraphEdge[], nodes: GraphNode[]): GraphEdge[] {
  if (edges.length === 0 || nodes.length === 0) return edges

  const exactIds = new Set<string>()
  const artifactNodes: GraphNode[] = []
  const byBasename = new Map<string, GraphNode[]>()
  const byBasenameLower = new Map<string, GraphNode[]>()

  for (const node of nodes) {
    exactIds.add(node.id)
    if (isSyntheticNode(node)) continue
    artifactNodes.push(node)

    const base = basename(node.id)
    const exactList = byBasename.get(base)
    if (exactList) exactList.push(node)
    else byBasename.set(base, [node])

    const lower = base.toLowerCase()
    const lowerList = byBasenameLower.get(lower)
    if (lowerList) lowerList.push(node)
    else byBasenameLower.set(lower, [node])
  }

  function resolveTarget(target: string, source: string): string {
    if (exactIds.has(target) || target.startsWith('release:') || target.startsWith('label::')) {
      return target
    }

    const cleaned = stripAnchor(target)
    if (cleaned !== target && exactIds.has(cleaned)) {
      return cleaned
    }

    const sameDir = dirname(cleaned) === dirname(source)

    // Partial relative paths like `decisions/adr-0001-...` are normalised by the
    // backend to `lifecycle/decisions/adr-0001-....md`. Match by trailing path
    // suffix against real artifact paths (e.g. `lifecycle/architecture/decisions/...`).
    if (!sameDir && cleaned.startsWith('lifecycle/')) {
      const subPath = cleaned.slice('lifecycle/'.length)
      if (subPath.includes('/')) {
        const suffix = `/${subPath}`
        let suffixMatches = artifactNodes.filter(
          (n) => n.id !== source && n.id.endsWith(suffix),
        )
        if (suffixMatches.length === 0) {
          const suffixLower = suffix.toLowerCase()
          suffixMatches = artifactNodes.filter(
            (n) => n.id !== source && n.id.toLowerCase().endsWith(suffixLower),
          )
        }
        if (suffixMatches.length > 0) {
          return pickBestCandidate(suffixMatches, source).id
        }
      }
    }

    const base = basename(cleaned)
    const rawCandidates = byBasename.get(base) ?? byBasenameLower.get(base.toLowerCase()) ?? []
    const candidates = rawCandidates.filter((n) => n.id !== source)
    if (candidates.length === 0) return target

    if (sameDir) {
      return pickBestCandidate(candidates, source).id
    }

    // Explicit non-matching directory: only resolve if the filename is unambiguous
    // across the entire project (avoids false positives for generic names like README.md).
    if (candidates.length === 1) {
      return candidates[0].id
    }

    return target
  }

  const seen = new Set<string>()
  const resolved: GraphEdge[] = []

  for (const edge of edges) {
    const nextTarget = resolveTarget(edge.target, edge.source)
    const dedupKey = `${edge.source}\0${nextTarget}\0${edge.kind}`
    if (seen.has(dedupKey)) continue
    seen.add(dedupKey)
    resolved.push(nextTarget === edge.target ? edge : { ...edge, target: nextTarget })
  }

  return resolved
}
