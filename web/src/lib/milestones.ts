// SPDX-License-Identifier: AGPL-3.0-or-later

const MILESTONE_ID_PARTS_RE = /^([A-Za-z]+-?)(\d+)$/

interface ParsedMilestoneId {
  raw: string
  prefix: string
  num: number
  hasNum: boolean
}

function parseMilestoneId(id: string): ParsedMilestoneId {
  const trimmed = id.trim()
  const match = MILESTONE_ID_PARTS_RE.exec(trimmed)
  if (!match) {
    return { raw: trimmed, prefix: '', num: 0, hasNum: false }
  }
  const num = Number.parseInt(match[2], 10)
  if (Number.isNaN(num)) {
    return { raw: trimmed, prefix: '', num: 0, hasNum: false }
  }
  return {
    raw: trimmed,
    prefix: match[1].toUpperCase(),
    num,
    hasNum: true,
  }
}

/**
 * Collapses consecutive milestone IDs sharing the same prefix into readable
 * ranges (e.g. `['BE-1','BE-2','BE-3']` -> `'BE-1..BE-3'`;
 * `['BE-1','BE-3','BE-4']` -> `'BE-1, BE-3..BE-4'`).
 *
 * Mirrors `artifact.FormatMilestoneRange` in `internal/artifact/milestones.go`.
 */
export function formatMilestoneRange(ids: readonly string[] | null | undefined): string {
  if (!ids || ids.length === 0) return ''
  const clean = ids.map((id) => id.trim()).filter(Boolean)
  if (clean.length === 0) return ''

  const parts: string[] = []
  let i = 0
  while (i < clean.length) {
    const start = parseMilestoneId(clean[i])
    let j = i
    if (start.hasNum) {
      let prev = start
      while (j + 1 < clean.length) {
        const next = parseMilestoneId(clean[j + 1])
        if (next.hasNum && next.prefix === prev.prefix && next.num === prev.num + 1) {
          j++
          prev = next
        } else {
          break
        }
      }
    }
    if (j === i) {
      parts.push(clean[i])
    } else {
      parts.push(`${clean[i]}..${clean[j]}`)
    }
    i = j + 1
  }
  return parts.join(', ')
}

/**
 * Builds a compact summary line for milestone progress
 * (e.g. `'done: BE-1..BE-6; remaining: BE-7..BE-14'`).
 */
export function formatMilestoneSummary(
  completed: readonly string[] | null | undefined,
  remaining: readonly string[] | null | undefined,
  manual?: readonly string[] | null,
): string {
  const parts: string[] = []
  const completedRange = formatMilestoneRange(completed)
  if (completedRange) parts.push(`done: ${completedRange}`)
  const remainingRange = formatMilestoneRange(remaining)
  if (remainingRange) parts.push(`remaining: ${remainingRange}`)
  const manualRange = formatMilestoneRange(manual)
  if (manualRange) parts.push(`manual: ${manualRange}`)
  return parts.join('; ')
}

/**
 * Generates the canonical FR-4.2 resume preamble for a partial plan run.
 *
 * Mirrors `artifact.BuildResumePrompt` in `internal/artifact/milestones.go`.
 */
export function buildResumePrompt(
  completed: readonly string[] | null | undefined,
  remaining: readonly string[] | null | undefined,
): string {
  const cleanRemaining = (remaining ?? []).map((id) => id.trim()).filter(Boolean)
  const next = cleanRemaining[0] ?? ''
  const completedSummary = formatMilestoneRange(completed)
  const remainingSummary = formatMilestoneRange(cleanRemaining)

  if (!completedSummary) {
    if (!next) {
      return 'RESUME INSTRUCTION: Previous run stopped before completing all required work. Review remaining tasks and finish implementation.'
    }
    return `RESUME INSTRUCTION: Previous run completed no milestones. Resume implementation at milestone ${next}. Remaining milestones: [${remainingSummary}].`
  }
  if (!next) {
    return `RESUME INSTRUCTION: Previous run completed milestones [${completedSummary}]. Verify any remaining tasks and finish implementation.`
  }
  return `RESUME INSTRUCTION: Previous run completed milestones [${completedSummary}]. Resume implementation at milestone ${next}. Remaining milestones: [${remainingSummary}].`
}
