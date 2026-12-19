// SPDX-License-Identifier: AGPL-3.0-or-later

import { api } from '@/api/client'

export interface QueueJob {
  id: string
  project: string
  artifact_path: string
  agent_name: string
  state: 'pending' | 'running' | 'completed' | 'failed' | 'skipped' | 'cancelled'
  reason?: string
  attempts: number
  enqueued_at: string
  started_at?: string
  finished_at?: string
  position: number
  enqueued_by: string
  resume_prompt?: string
  auto_continue_count?: number
}

export interface QueueSnapshot {
  running: QueueJob | null
  pending: QueueJob[]
  recent: QueueJob[]
  paused: boolean
  paused_until: string | null
  pause_reason: string | null
}

export interface ListQueueJobsParams {
  project?: string
  state?: QueueJob['state']
  limit?: number
}

export const listQueue = () => api.get<QueueSnapshot>('/queue')

export const listQueueJobs = (params?: ListQueueJobsParams) => {
  const q = new URLSearchParams()
  if (params?.project) q.set('project', params.project)
  if (params?.state) q.set('state', params.state)
  if (params?.limit !== undefined) q.set('limit', String(params.limit))
  const qs = q.toString()
  return api.get<{ jobs: QueueJob[] }>(`/queue/jobs${qs ? '?' + qs : ''}`)
}

export const enqueue = (b: {
  project: string
  artifact_path: string
  agent: string
  resume_prompt?: string
  auto_continue_count?: number
}) =>
  api.post<{ id: string; position: number }>('/queue', b)

export const cancelQueue = (id: string) => api.delete<void>(`/queue/${id}`)

export const pauseQueue = (reason?: string) =>
  api.post<void>('/queue/pause', reason ? { reason } : null)

export const resumeQueue = () => api.post<void>('/queue/resume', null)
