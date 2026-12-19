// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

// ServerInstructions returns the built-in MCP server instructions advertised
// in InitializeResult.Instructions (FR-4). It teaches connected LLM clients
// the kaos-control artifact lifecycle, lineage naming rules, required
// frontmatter schema, and open-question resolution syntax.
func ServerInstructions() string {
	return `kaos-control (Innovation Maker) MCP Server Instructions

1. Artifact Lifecycle Stages & Transition Order
   Standard lifecycle progression:
     raw -> draft -> clarifying -> planning -> in-development -> in-qa -> approved -> done
   Additional lifecycle states:
     blocked   — waiting on open questions or an external dependency
     rejected  — returned by reviewer/approver for replanning
     abandoned — intentionally discontinued
   Always mutate artifact statuses via the set_status tool so workflow state-machine
   rules, caller role permissions, and required-plans gates (e.g. planning -> in-development
   requiring approved plan-backend, plan-frontend, and plan-test artifacts) are enforced.

2. Lineage Slug & Monotonic Index Naming Rules
   All artifacts belonging to one idea share a lowercase alphanumeric-with-hyphens lineage
   slug and carry a monotonic index across stages, with optional stage suffixes:
     lifecycle/ideas/login.md                 (originating idea — no numeric suffix)
     lifecycle/requirements/login-2.md        (indices start at -2)
     lifecycle/backend-plans/login-3-be.md    (stage suffix -be)
     lifecycle/frontend-plans/login-4-fe.md   (stage suffix -fe)
     lifecycle/test-plans/login-5-test.md     (stage suffix -test)
   - Never reuse a lineage index; rejected-and-replanned artifacts take the next index.
   - Exception: standing reference artifacts under lifecycle/architecture/ (catalog entries,
     promoted architecture/tech-stack docs, ADRs adr-0001-<slug>.md, and standards) use clean
     slug filenames with no lineage index.

3. Required YAML Frontmatter Schema
   Every markdown artifact must carry YAML frontmatter containing:
     title:    human-readable artifact title
     type:     idea | requirement | ticket | plan-backend | plan-frontend | plan-dev |
               plan-test | test | prototype | release | sprint | defect | doc | feature |
               architecture | tech-stack | adr
     status:   raw | draft | clarifying | planning | in-development | in-qa | approved |
               rejected | abandoned | done | blocked
     lineage:  lineage slug shared across related artifacts
     parent:   project-relative path to the preceding artifact (required for non-originating artifacts)
     created:  RFC3339 creation timestamp (server-stamped on create)

4. Open Questions & Auto-Unblock Syntax
   Blocking questions on an artifact are written as a numbered list under a level-2
   heading "## Open Questions":
     ## Open Questions

     1. Should bearer tokens support expiry?
     > Yes, default to 30 days with optional non-expiring service tokens.
   - Answers are placed as markdown blockquotes ("> ...") immediately beneath each numbered item.
   - Use the answer_question tool (1-based question_number) to record answers.
   - Once every numbered question has an answer, "## Open Questions" is renamed to
     "## Resolved Questions" and the artifact automatically unblocks from "blocked" to "draft".
`
}
