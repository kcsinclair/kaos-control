---
title: Agent Definition of Done
type: requirement
status: approved
lineage: agent-definition-of-done
created: "2026-08-22T09:00:00Z"
priority: high
parent: lifecycle/ideas/agent-definition-of-done.md
labels:
    - agent
    - workflow
    - queue
    - artefacts
release: KC-Release6
assignees:
    - role: product-owner
      who: agent
---

# Agent Definition of Done

Parent: [[ideas/agent-definition-of-done]].
Relates to: [[agent-completion-status-detail]], [[agent-rate-limit-queue]], [[agent-run-summary-panel]].

## Problem

Today, an agent run that exits with exit code 0 and (for stream-json drivers) emits a terminal result event is treated unconditionally as successful. When `DoneOnSuccess` is set on the agent configuration, `internal/agent/agent.go` transitions the target artifact (such as a backend or frontend plan) directly to `done`.

However, agents frequently halt at intermediate checkpoints:
1. **Multi-milestone plans**: A plan may specify 10–15 milestones (e.g., `BE-1` through `BE-14`). A developer agent running for 30–45 minutes often finishes only a portion (e.g., `BE-1` through `BE-6`) before ending its turn cleanly with an explanation like "BE-7 is next". The run exits with code 0 and `is_error: false`. kaos-control marks both the run and the target plan `done`. As a result, half the implementation is missing, downstream gates are prematurely satisfied, and no visual cue indicates that work remains.
2. **Defensive or phased execution**: A test-developer agent may deliberately implement only the subset of integration tests that the current backend code supports, noting the remaining test milestones in prose while exiting cleanly. The test plan is still marked `done`.
3. **Absence of automated verification**: Clean process termination is conflated with milestone satisfaction. There is currently no mechanism comparing the milestones required by a plan against the git commits produced during the run, nor is there a structured protocol for the agent to report partial completion.
4. **Manual re-queuing friction**: When a run terminates partially, human intervention is required to inspect git history, hand-edit the plan's status back to `in-development`, compose a resume prompt specifying remaining milestones, and manually re-launch or re-enqueue the agent.

## Goals / Non-goals

### Goals

- Establish an automated, deterministic Definition of Done (DoD) verification mechanism in the agent supervisor before marking target artifacts `done`.
- For milestone-driven artifacts (backend plans, frontend plans, test plans), verify that every mandatory milestone heading has at least one corresponding git commit produced or referenced.
- Parse a structured agent completion hint marker (`KAOS-STATUS: complete` or `KAOS-STATUS: partial next=<milestone> reason=<...>`) from run outputs, while ensuring the system verification check remains authoritative over agent self-reporting.
- Provide support for explicitly excluding milestones intended for human execution (e.g., `manual: true` or `[manual]`).
- If incomplete milestones remain on a successful process exit, transition or retain the target artifact in `in-development` (rather than `done`), record the completed vs. remaining milestones on the run record, and surface this in the UI.
- Support optional auto-continue re-queuing: automatically re-enqueue the agent for partial runs up to a configurable maximum attempt threshold, with safety guards to halt looping when no forward commit progress is made.
- Expose definition-of-done metrics and partial-run statistics in agent run summaries and analytics reports.

### Non-goals

- Semantic analysis of code changes beyond commit message matching and git tree diff inspection.
- Replacing the QA agent or running automated test suites as part of the backend/frontend developer run finish check (QA remains a dedicated lifecycle stage).
- Enforcing milestone commit checks on non-milestone artifact types (such as `idea`, `requirement`, or `doc`), which rely on artifact creation checks and status markers rather than heading-level commit references.
- Arbitrary multi-agent handoffs outside the existing work queue and lineage state machine.

## Detailed Requirements

### Architecture-Breaking Requirements

None. The proposed capabilities operate strictly within the recorded architecture:
- **Modular monolith**: All changes reside within `internal/agent`, `internal/index`, `internal/workflow`, and the embedded Vue frontend.
- **Local filesystem source of truth**: Milestones are parsed from markdown artifact files under `lifecycle/`, and commit references are verified against the local git repository (`internal/git`).
- **Index as a cache**: Run outcomes, milestone statuses, and completion summaries are cached in SQLite tables (`agent_runs`) and broadcast via WebSocket events (`agent.finished`, `queue.*`).
- **Single self-contained binary**: No external database or background worker service is introduced. Queue dispatching and supervisor checks remain in-process Go routines.

### Functional Requirements

#### FR-1: Milestone Parsing and Definition of Done Evaluation

- **FR-1.1**: When a run completes cleanly (exit code 0, no unhandled fatal error, and result event `is_error: false`), and the agent is configured with `done_on_success: true` on an artifact that defines milestones (such as `plan-backend`, `plan-frontend`, `plan-test`), kaos-control MUST evaluate the artifact's milestones before transitioning the artifact to `done`.
- **FR-1.2**: The parser MUST extract all milestone identifiers from markdown headings matching standard patterns:
  - Heading 3 or Heading 2 with a milestone prefix: `### (BE-\d+|FE-\d+|TEST-\d+|M\d+)\.?\s+(.*)`
  - Headings tagged with manual exemption markers (e.g., `[manual]`, `(manual)`, or frontmatter milestone exclusion lists) MUST be identified and marked as exempt from automated developer completion checks.
- **FR-1.3**: For each non-manual milestone identifier, kaos-control MUST inspect the git commits made during the run (or on the feature branch / lineage since the plan became active). A milestone is satisfied if at least one commit message contains the milestone identifier (e.g., `BE-3` or `[BE-3]`).
- **FR-1.4**: If ALL non-manual milestones have matching commits:
  - The plan passes the milestone DoD check.
  - The artifact is transitioned to `done` (subject to agent marker rules in FR-2).
- **FR-1.5**: If ANY non-manual milestone lacks a matching commit:
  - The plan FAILS the milestone DoD check.
  - The artifact MUST NOT be transitioned to `done`. Its status MUST be set to `in-development`.
  - The run record MUST be stamped with completion state `partial`.
  - The completed milestone list, remaining milestone list, and exempt manual milestone list MUST be recorded on the run record.

#### FR-2: Agent Completion Status Marker Protocol

- **FR-2.1**: Agent prompt templates for developer and planning roles MUST include an explicit directive instructing the agent to terminate its final response or summary with a structured status line:
  - On complete satisfaction of all required tasks: `KAOS-STATUS: complete`
  - On intermediate or partial checkpoint completion: `KAOS-STATUS: partial next=<milestone-id> reason="<short explanation>"`
- **FR-2.2**: The agent supervisor MUST parse the stdout stream and the final `type:result` text for the `KAOS-STATUS:` directive.
- **FR-2.3**: System verification is authoritative over agent self-reporting:
  - If the agent outputs `KAOS-STATUS: complete` but FR-1 detects uncommitted milestones, the run status is forced to `partial`. The inconsistency MUST be flagged in the run log and completion summary.
  - If the agent outputs `KAOS-STATUS: partial`, the run MUST NOT mark the artifact `done`, even if commit message matching could not find missing milestone references.
  - If the agent omits the `KAOS-STATUS:` marker altogether on a milestone-bearing artifact, the status defaults to evaluating the FR-1 milestone commit check; if milestones are absent or ambiguous, it defaults to `partial`.

#### FR-3: Artifact Types Without Headings (Requirements, Tests, Docs)

- **FR-3.1**: For artifact types that do not have milestone headings (e.g., `idea` processed by `requirements-analyst`, `requirement` processed by `planning-analyst` producing plans, `doc` processed by `tech-writer`):
  - Completion is verified by output artifact production: the run is complete only if the expected output artifact(s) (e.g., requirements document, plan triplet, doc file) were created within `allowed_write_paths` and indexed without parse errors.
  - If no expected artifact was produced and no blocking open questions were added, the run is marked `partial` or `failed`, and the input artifact is NOT marked `done`.
- **FR-3.2**: For `qa` runs:
  - DoD is verified by execution of test commands and recording test outcomes (pass report or defect artifacts created in `lifecycle/defects/`).

#### FR-4: Automated Continuations and Re-queueing

- **FR-4.1**: Projects and agents MAY configure an `auto_continue` policy in `lifecycle/config.yaml`:
  ```yaml
  definition_of_done:
    milestones: true
    completion_marker: true
    max_auto_continues: 2 # default 0 (disabled)
  ```
- **FR-4.2**: If a run ends with status `partial` and the remaining auto-continue budget for that artifact lineage has not been exhausted:
  - The dispatcher MUST verify the "progress guard": the run must have produced at least one new git commit or satisfied at least one new milestone compared to the previous run state.
  - If no forward progress was made (zero new commits / zero milestones advanced), auto-continue MUST abort immediately to prevent infinite token loops, marking the run as stalled and notifying the operator.
  - If forward progress was made, kaos-control automatically enqueues a new run for the same agent on the same target artifact, injecting a resume preamble:
    `RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-6]. Resume implementation at milestone BE-7. Remaining milestones: [BE-7..BE-14].`
- **FR-4.3**: When `max_auto_continues` is reached without all milestones being complete, the artifact remains `in-development`, the queue halts auto-continuation for that artifact, and a notification/feed event is broadcast prompting human review.

#### FR-5: Manual Exclusions and Exemptions

- **FR-5.1**: Plans can mark specific milestones as non-automated using any of:
  - Heading tag: `### BE-14. Deploy on sif [manual]`
  - Frontmatter metadata:
    ```yaml
    manual_milestones:
      - BE-14
    ```
- **FR-5.2**: Manual milestones are tracked as `manual_pending` and displayed in the UI as "Left for human execution", but they DO NOT prevent an automated developer agent run from achieving `done` if all automated milestones are satisfied.

#### FR-6: Persistence, Observability, and UI

- **FR-6.1**: The SQLite `agent_runs` table schema MUST be extended with:
  - `completion_status TEXT` (`complete`, `partial`, `exempt`)
  - `milestones_total INTEGER`
  - `milestones_completed TEXT` (JSON array of strings)
  - `milestones_remaining TEXT` (JSON array of strings)
  - `auto_continue_count INTEGER DEFAULT 0`
- **FR-6.2**: The WebSocket hub MUST broadcast `agent.milestone_update` and include milestone completion details in `agent.finished`.
- **FR-6.3**: UI Updates:
  - In `AgentsRunsView` and `RunDetailModal`, display a "Milestone Progress" component showing completed vs. remaining milestones with distinct visual badges (green for complete, amber for remaining, grey for manual).
  - In artifact views (Kanban cards, artifact details), if a plan is `in-development` after an agent run, display a "Partial Progress" pill (e.g., "6/14 milestones") and a one-click "Resume Agent Run" button pre-configured with the resume prompt.
  - In agent usage and analytics reports, aggregate partial run rates per agent and model to identify models prone to early truncation.

### Non-functional Requirements

- **NFR-1: Determinism and Safety**: Commit log verification must query the local git repository directly and complete in under 500 ms for normal plan lineages.
- **NFR-2: Fail-Safe Default**: If milestone parsing fails due to unparseable markdown syntax, the system MUST default to conservative handling: do not automatically transition to `done`; flag for human review.
- **NFR-3: Backward Compatibility**: Existing projects and agents lacking milestone headings or `definition_of_done` configuration must continue to function using existing `DoneOnSuccess` behaviour without breakage.
- **NFR-4: Process Cleanliness**: Subprocess cancellation, log flushing, and git commit finalizing must occur cleanly before evaluating milestone DoD so that the git commit tree reflects the true final state of the run.

## Acceptance Criteria

- [ ] Given a backend plan with milestones `BE-1` through `BE-14`, when an agent run commits only `BE-1` through `BE-6` and exits cleanly with `KAOS-STATUS: partial`, the target plan remains in status `in-development` and is NOT marked `done`.
- [ ] Given a backend plan with milestones `BE-1` through `BE-5`, when an agent run commits each milestone with `BE-1` through `BE-5` referenced in commit messages and exits cleanly, the target plan is transitioned to `done`.
- [ ] When an agent outputs `KAOS-STATUS: complete` but commit inspection reveals that required milestone headings lack matching git commits, the system overrides the agent claim, marks the completion status `partial`, and leaves the plan in `in-development`.
- [ ] Milestones annotated with `[manual]` are excluded from the required automated milestone set and displayed as "Manual / Human Task" in run summaries.
- [ ] When `auto_continue` is configured with `max_auto_continues: 2`, an agent that completes partial milestones and makes commit progress is automatically re-enqueued with a resume prompt specifying the next milestone.
- [ ] When an auto-continued agent makes zero commits during a run, auto-continue aborts immediately to prevent loops, and a warning is logged and broadcast.
- [ ] For artifact types without milestones (such as ideas or docs), completion verification checks for expected artifact production and non-error status markers rather than milestone headings.
- [ ] The run detail modal and artifact view display completed vs. remaining milestones (e.g., `done: BE-1..BE-6; remaining: BE-7..BE-14`).
- [ ] Milestone progress, completion status, and remaining milestones are saved in the `agent_runs` database table and survive server restart.
- [ ] Integration test suite covers milestone parsing, commit matching, completion marker overrides, and auto-continue loop guards.

## Resolved Questions

- Should milestone commit references be restricted strictly to commits authored by the specific agent run, or should any commit on the lineage branch since the plan was created count towards satisfaction? *(Recommendation: Count all commits on the lineage branch since the plan entered `in-development`, avoiding penalties when multiple runs contribute to the same plan).*

> Accept recommendation

- Should manual milestones block the overall release or parent requirement gating, even though they do not block the developer agent from finishing its run? *(Recommendation: Yes; parent requirement gates should require all milestones, including manual ones, to be checked off by an approver before release packaging).*

> Accept recommendation
