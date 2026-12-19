// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi } from 'vitest'
import { shallowMount } from '@vue/test-utils'
import FrontmatterPanel from '../FrontmatterPanel.vue'
import ReleaseDropdown from '../ReleaseDropdown.vue'
import type { ArtifactDetail } from '@/types/api'

// Stub the API so no real HTTP calls happen when child component modules load.
vi.mock('@/api/artifacts', () => ({
  patchRelease: vi.fn(),
  patchPriority: vi.fn(),
  getAllowedTargets: vi.fn(),
  transitionArtifact: vi.fn(),
}))
vi.mock('@/api/releases', () => ({
  listReleases: vi.fn(),
}))
vi.mock('@/api/devops', () => ({
  listRuns: vi.fn(),
}))
vi.mock('@/stores/agents', () => ({
  useAgentsStore: () => ({
    artifactRuns: [],
    fetchRunsForArtifact: vi.fn(),
  }),
}))
vi.mock('@/stores/theme', () => ({
  useThemeStore: () => ({
    isDark: false,
  }),
}))
vi.mock('@/stores/queue', () => ({
  useQueueStore: () => ({
    snapshot: { running: null, pending: [] },
  }),
}))

/** Build a minimal ArtifactDetail for use in tests. */
function makeArtifact(overrides?: Partial<ArtifactDetail['frontmatter']>): ArtifactDetail {
  return {
    path: 'lifecycle/ideas/test.md',
    slug: 'test',
    lineage: 'test',
    index: 0,
    stage: 'ideas',
    type: 'idea',
    status: 'draft',
    title: 'Test Artifact',
    frontmatter: {
      title: 'Test Artifact',
      type: 'idea',
      status: 'draft',
      lineage: 'test',
      ...overrides,
    },
    mtime: '2026-01-01T00:00:00Z',
    created: '2026-01-01T00:00:00Z',
    body: 'Body text.',
    body_html: '<p>Body text.</p>',
    file_sha: 'abc123',
  }
}

describe('FrontmatterPanel', () => {
  // ── TC1: Field order ───────────────────────────────────────────────────────

  it('renders Status, Priority, and Release as the first three dt elements', () => {
    const wrapper = shallowMount(FrontmatterPanel, {
      props: { artifact: makeArtifact() },
    })
    const dts = wrapper.findAll('dt')
    expect(dts.length).toBeGreaterThanOrEqual(3)
    expect(dts[0].text()).toBe('Status')
    expect(dts[1].text()).toBe('Priority')
    expect(dts[2].text()).toBe('Release')
  })

  // ── TC2: Release always visible with "None" when artifact has no release ───

  it('renders the Release row with "None" when artifact has no release field', () => {
    const wrapper = shallowMount(FrontmatterPanel, {
      // No project/targetPath → renders static span, no ReleaseDropdown
      props: { artifact: makeArtifact({ release: undefined }) },
    })
    const dts = wrapper.findAll('dt')
    const releaseLabel = dts.find((dt) => dt.text() === 'Release')
    expect(releaseLabel).toBeTruthy()

    // Find the parent row element and check its text content includes 'None'
    const releaseRow = releaseLabel!.element.closest('.fm-row')
    expect(releaseRow).toBeTruthy()
    expect(releaseRow!.textContent).toContain('None')
  })

  // ── TC3: ReleaseDropdown rendered when project and targetPath are provided ─

  it('renders a ReleaseDropdown component when project and targetPath are provided', () => {
    const wrapper = shallowMount(FrontmatterPanel, {
      props: {
        artifact: makeArtifact({ release: 'v1.0' }),
        project: 'testproject',
        targetPath: 'lifecycle/ideas/test.md',
      },
    })
    // shallowMount stubs child components; findComponent resolves the stub
    expect(wrapper.findComponent(ReleaseDropdown).exists()).toBe(true)
  })

  // ── TC4: Event propagation from ReleaseDropdown ────────────────────────────

  it('emits releaseChanged when the ReleaseDropdown emits changed', async () => {
    const wrapper = shallowMount(FrontmatterPanel, {
      props: {
        artifact: makeArtifact(),
        project: 'testproject',
        targetPath: 'lifecycle/ideas/test.md',
      },
    })
    const dropdown = wrapper.findComponent(ReleaseDropdown)
    expect(dropdown.exists()).toBe(true)

    // Simulate the dropdown emitting 'changed' with a release name
    await dropdown.vm.$emit('changed', 'v2.0')

    expect(wrapper.emitted('releaseChanged')).toBeTruthy()
    expect(wrapper.emitted('releaseChanged')![0]).toEqual(['v2.0'])
  })
})

// Frontend plan: lifecycle/frontend-plans/architectural-artefacts-4-fe.md — Milestone 2
//
// Files under lifecycle/architecture/ carry no lineage/-N index (FR-19/FR-20) — the panel
// must not show a "missing lineage" placeholder for them, and a parent: pointing at a
// catalog entry must resolve as a normal link rather than a broken-link state.
describe('FrontmatterPanel — architecture-zone artefacts', () => {
  it('hides the Lineage row for a promoted architecture artefact with empty lineage', () => {
    const artifact = makeArtifact({ type: 'architecture', lineage: '' })
    artifact.path = 'lifecycle/architecture/microservices.md'
    artifact.lineage = ''

    const wrapper = shallowMount(FrontmatterPanel, { props: { artifact } })
    const dts = wrapper.findAll('dt').map((dt) => dt.text())
    expect(dts).not.toContain('Lineage')
  })

  it('still shows the Lineage row for a regular (non-architecture) artefact', () => {
    const wrapper = shallowMount(FrontmatterPanel, { props: { artifact: makeArtifact() } })
    const dts = wrapper.findAll('dt').map((dt) => dt.text())
    expect(dts).toContain('Lineage')
  })

  it('renders a parent edge to a catalog entry as a resolvable RouterLink', () => {
    const artifact = makeArtifact({ type: 'architecture', lineage: '', parent: 'lifecycle/architecture/architectures/microservices.md' })
    artifact.path = 'lifecycle/architecture/microservices.md'

    const wrapper = shallowMount(FrontmatterPanel, {
      props: {
        artifact,
        project: 'testproject',
        edges: [{
          source: 'lifecycle/architecture/microservices.md',
          target: 'lifecycle/architecture/architectures/microservices.md',
          kind: 'parent',
        }],
      },
      global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } },
    })

    const link = wrapper.find('.rel-path-link')
    expect(link.exists()).toBe(true)
    expect(link.text()).toBe('lifecycle/architecture/architectures/microservices.md')
  })

  it('resolves outbound wiki links to each target artifact’s actual type/path instead of the current folder', () => {
    const artifact = makeArtifact({ type: 'plan-test', lineage: 'mcp-interface' })
    artifact.path = 'lifecycle/test-plans/mcp-interface-5-test.md'
    artifact.stage = 'test-plans'

    const wrapper = shallowMount(FrontmatterPanel, {
      props: {
        artifact,
        project: 'kaos-control',
        edges: [
          {
            source: 'lifecycle/test-plans/mcp-interface-5-test.md',
            target: 'lifecycle/test-plans/adr-0003-pure-go-sqlite-index.md',
            kind: 'wiki',
          },
          {
            source: 'lifecycle/test-plans/mcp-interface-5-test.md',
            target: 'lifecycle/test-plans/mcp-interface-2.md',
            kind: 'wiki',
          },
        ],
        nodes: [
          {
            id: 'lifecycle/test-plans/mcp-interface-5-test.md',
            title: 'MCP Test Plan',
            type: 'plan-test',
            status: 'done',
            stage: 'test-plans',
            lineage: 'mcp-interface',
            slug: 'mcp-interface',
            index: 5,
          },
          {
            id: 'lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md',
            title: 'Pure-Go SQLite Index',
            type: 'adr',
            status: 'approved',
            stage: 'architecture',
            lineage: '',
            slug: 'adr-0003-pure-go-sqlite-index',
            index: 0,
          },
          {
            id: 'lifecycle/requirements/mcp-interface-2.md',
            title: 'MCP Interface Requirements',
            type: 'requirement',
            status: 'done',
            stage: 'requirements',
            lineage: 'mcp-interface',
            slug: 'mcp-interface',
            index: 2,
          },
        ],
      },
      global: { stubs: { RouterLink: { props: ['to'], template: '<a :href="to"><slot /></a>' } } },
    })

    const links = wrapper.findAll('.rel-path-link')
    expect(links).toHaveLength(2)
    expect(links[0].text()).toBe('lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md')
    expect(links[0].attributes('href')).toBe(
      '/p/kaos-control/artifacts/lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md',
    )
    expect(links[0].attributes('aria-label')).toBe(
      'LINKS TO lifecycle/architecture/decisions/adr-0003-pure-go-sqlite-index.md',
    )
    expect(links[1].text()).toBe('lifecycle/requirements/mcp-interface-2.md')
    expect(links[1].attributes('href')).toBe(
      '/p/kaos-control/artifacts/lifecycle/requirements/mcp-interface-2.md',
    )
  })
})
