---
title: '"Awaiting operator decision" banner never shows: job ID compared with run ID'
type: defect
status: done
lineage: partial-commit-banner-never-shows
created: "2026-12-18T07:37:39+10:00"
priority: high
labels:
    - defect
    - queue
    - failover
release: KC-Release6
related_to:
    - requirements/agent-switchover-and-failover-2.md
assignees:
    - role: frontend-developer
      who: agent
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
---

# "Awaiting operator decision" banner never shows: job ID compared with run ID

FR-7.3 of [agent-switchover-and-failover-2](../requirements/agent-switchover-and-failover-2.md) says a job held for a suspected partial commit is surfaced to the operator. In practice the operator never sees it.

## Reproduction Steps

1. Queue an agent job on a plan whose agent commits after each milestone.
2. Let the run hit a usage limit after it has made at least one commit.
3. The daemon logs `queue: suspected partial commit; holding job for operator decision` and `operations.yaml` gets `awaiting_operator_decision: true` with `awaiting_decision_job_id: <queue job id>`.
4. Open the run in the run details dialog.

Seen on kaos-pipe, 17 Dec 2026: queue job `b3ef7a24a851b576`, run `70e8780e0fb44318`.

## Expected Behaviour

The run details dialog shows the "Awaiting operator decision" banner, and something visible outside the dialog (header badge, queue panel) says a job is waiting for a decision.

## Actual Behaviour

No banner. `web/src/components/agent/RunDetailModal.vue` (around line 69) compares `agent.awaiting_decision_job_id` (a **queue job ID**) with `props.runId` (a **run ID**). They are different ID spaces, so the comparison is never true. `providerSwitch.awaitingDecisionAgents` is computed but nothing renders it. The queue simply moves on to the next job and the held job is forgotten.

## Fix Notes

- Record the run ID alongside the job ID when the hold is set (`SetAwaitingOperatorDecision`), and compare like with like.
- Render `awaitingDecisionAgents` somewhere always visible (header or queue panel), linking to the run.
- Add a test that sets a hold through the real dispatcher path and asserts the banner appears.
