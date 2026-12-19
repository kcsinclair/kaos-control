// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import AgentConfigForm, { type AgentFormData } from '@/components/agent/AgentConfigForm.vue'
import type { AgentSummary } from '@/types/api'

vi.mock('@/stores/providers', () => ({
  useProvidersStore: () => ({
    providers: [],
    models: new Map(),
    health: new Map(),
    probeResults: new Map(),
    fetchProviders: vi.fn().mockResolvedValue(undefined),
    fetchModels: vi.fn().mockResolvedValue(undefined),
    probeProvider: vi.fn().mockResolvedValue(undefined),
  }),
}))

beforeEach(() => {
  setActivePinia(createPinia())
})

describe('AgentConfigForm Definition of Done fields', () => {
  it('loads and saves definition_of_done fields without stripping unrelated agent config keys', async () => {
    const initial: AgentSummary = {
      name: 'backend-developer',
      roles: ['backend-developer'],
      driver: 'claude-code-cli',
      model: 'claude-sonnet-4-6',
      timeout_minutes: 30,
      allowed_write_paths: ['internal', 'cmd'],
      git_identity: {
        name: 'Backend Developer Agent',
        email: 'backend-developer@test.local',
      },
      prompt_templates: {
        'backend-developer': 'Implement {target_path}',
      },
      definition_of_done: {
        milestones: true,
        completion_marker: true,
        max_auto_continues: 2,
      },
    }

    const wrapper = mount(AgentConfigForm, {
      props: {
        initial,
        availableRoles: ['backend-developer', 'frontend-developer', 'analyst'],
        existingNames: ['backend-developer'],
      },
    })

    // Initial DoD values loaded into inputs.
    const milestonesInput = wrapper.find<HTMLInputElement>('#acf-dod-milestones')
    const markerInput = wrapper.find<HTMLInputElement>('#acf-dod-marker')
    const maxContinuesInput = wrapper.find<HTMLInputElement>('#acf-dod-max-continues')

    expect(milestonesInput.element.checked).toBe(true)
    expect(markerInput.element.checked).toBe(true)
    expect(maxContinuesInput.element.value).toBe('2')

    // Update DoD fields: uncheck completion_marker, bump max_auto_continues to 3.
    await markerInput.setValue(false)
    await maxContinuesInput.setValue('3')
    await wrapper.find('form').trigger('submit')

    const emitted = wrapper.emitted('submit')
    expect(emitted).toBeTruthy()
    const payload = emitted![0][0] as AgentFormData

    // Updated definition_of_done fields persisted.
    expect(payload.definition_of_done).toEqual({
      milestones: true,
      completion_marker: false,
      max_auto_continues: 3,
    })

    // Unrelated agent config keys preserved intact.
    expect(payload.name).toBe('backend-developer')
    expect(payload.roles).toEqual(['backend-developer'])
    expect(payload.driver).toBe('claude-code-cli')
    expect(payload.model).toBe('claude-sonnet-4-6')
    expect(payload.timeout_minutes).toBe(30)
    expect(payload.allowed_write_paths).toEqual(['internal', 'cmd'])
    expect(payload.git_identity_name).toBe('Backend Developer Agent')
    expect(payload.git_identity_email).toBe('backend-developer@test.local')
    expect(payload.prompt_templates).toEqual({ 'backend-developer': 'Implement {target_path}' })
  })
})
