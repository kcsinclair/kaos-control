---
title: 'An "awaiting operator decision" hold has no resume or dismiss action and is never cleared'
type: defect
status: done
lineage: awaiting-decision-hold-cannot-be-cleared
created: "2026-12-18T07:37:39+10:00"
priority: medium
labels:
    - defect
    - queue
    - failover
release: KC-Release6
related_to:
    - requirements/agent-switchover-and-failover-2.md
assignees:
    - role: backend-developer
      who: agent
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
---

# An "awaiting operator decision" hold has no resume or dismiss action and is never cleared

## Reproduction Steps

1. Get a job held for a suspected partial commit (see `partial-commit-check-too-broad`).
2. Look for a way to resume, restart or dismiss it in the UI, API or CLI.
3. Run the same agent again successfully.
4. Read `<project>/operations.yaml`.

## Expected Behaviour

FR-7.3 leaves the choice to the operator, so the operator needs actions: **resume** (re-queue at the head with a resume note), **restart** (re-queue from scratch), and **dismiss**. The flag clears when one is chosen, and also when a later run for that agent on the same artifact completes.

## Actual Behaviour

There is no action. The flag stays in `operations.yaml` indefinitely. On kaos-pipe, three were left from 15, 16 and 17 Dec 2026, long after each agent had run again. The only way to clear them was `POST /api/p/{project}/provider-switch/restore-all`, which is meant for provider failover and writes misleading "restore" entries to the failover history.

## Fix Notes

- Add `POST /api/p/{project}/queue/held/{job_id}/resume|restart|dismiss` (and the matching CLI command from the `cli-queue-and-agent-runs` idea), plus buttons on the banner.
- Clear the hold when a run for the same agent and artifact finishes.
- `restore-all` should not be the way to clear holds.
