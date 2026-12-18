// SPDX-License-Identifier: AGPL-3.0-or-later

import { api } from './client'
import type { LintReport } from '@/types/api'

export function getProjectLint(project: string): Promise<LintReport> {
  return api.get<LintReport>(`/p/${encodeURIComponent(project)}/lint`)
}

export function fixProjectLint(project: string): Promise<LintReport> {
  return api.post<LintReport>(`/p/${encodeURIComponent(project)}/lint/fix`)
}
