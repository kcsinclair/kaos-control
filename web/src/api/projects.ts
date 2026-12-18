// SPDX-License-Identifier: AGPL-3.0-or-later

import { api } from './client'
import type {
  ProjectSummary,
  ProjectReloadResult,
  CreateProjectPayload,
  CreateProjectResult,
  UpdateProjectPayload,
  CheckDirectoryRequest,
  CheckDirectoryResult,
  InitProjectResult,
} from '@/types/api'

export function listProjects() {
  return api.get<{ projects: ProjectSummary[] }>('/projects')
}

export function getProject(name: string) {
  return api.get<ProjectSummary>(`/projects/${encodeURIComponent(name)}`)
}

export function createProject(payload: CreateProjectPayload) {
  return api.post<CreateProjectResult>('/projects', payload)
}

export function updateProject(name: string, payload: UpdateProjectPayload) {
  return api.put<ProjectSummary>(`/projects/${encodeURIComponent(name)}`, payload)
}

export function deleteProject(name: string) {
  return api.delete<{ ok: boolean }>(`/projects/${encodeURIComponent(name)}`)
}

export function initProject(name: string) {
  return api.post<InitProjectResult>(`/projects/${encodeURIComponent(name)}/init`)
}

export function checkDirectory(payload: CheckDirectoryRequest) {
  return api.post<CheckDirectoryResult>('/projects/check-directory', payload)
}

export function reloadProject(name: string): Promise<ProjectReloadResult> {
  return api.post<ProjectReloadResult>(`/p/${encodeURIComponent(name)}/reload`)
}
