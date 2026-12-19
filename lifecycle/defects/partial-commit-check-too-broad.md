---
title: 'Partial-commit check holds every rate-limited run that commits per milestone, or that anyone else committed during'
type: defect
status: done
lineage: partial-commit-check-too-broad
created: "2026-12-18T07:37:39+10:00"
priority: high
labels:
    - defect
    - queue
    - rate-limit
release: KC-Release6
related_to:
    - requirements/agent-switchover-and-failover-2.md
    - ideas/agent-definition-of-done.md
assignees:
    - role: backend-developer
      who: agent
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
---

# Partial-commit check holds every rate-limited run that commits per milestone, or that anyone else committed during

## Reproduction Steps

1. Queue a developer agent on a plan with several milestones; the agent commits after each one (the recommended practice).
2. The run hits a usage or rate limit after the first commit.
3. Optionally, a person commits an unrelated file to the same repo while the run is going.

Seen on kaos-pipe: 17 Dec 2026 (backend-developer, 8 milestone commits, then the 5-hour limit), 16 Dec (test-developer) and 15 Dec (frontend-developer). Each was held instead of restarted, and each looked like an agent that "stopped early".

## Expected Behaviour

The queue pauses until the limit resets, then **carries on with the interrupted job**. Work the run already committed is kept and the re-run resumes from it, as FR-7's purpose (do not duplicate finished work) intends.

## Actual Behaviour

`DetectPartialCommit` (`cmd/kaos-control/main.go` around line 389) returns true when the repository has **any** commit since the job started (`p.Git.CommitsSince`). So:

- any run that commits per milestone and is then rate-limited is held, never restarted;
- a commit by a person or another tool during the run also triggers the hold;
- the hold is invisible (see defect `partial-commit-banner-never-shows`), so the queue looks like it dropped the job.

## Fix Notes

- Only count commits made by **that run**: kaos-control already tags its own commits with `[run:<id>]`; agent commits could carry a `Run-Id:` trailer injected through the prompt or a commit hook. Ignore other commits.
- Tell apart "the run finished and committed, then died" (FR-7's original case: hold or mark done) from "the run committed some milestones and was interrupted" (re-queue with a resume note: which milestones are done, which is next). An approved plan with milestone headings makes this checkable, which ties in with the definition-of-done idea.
- Make the behaviour configurable per project: `hold`, `resume` (default for plans with milestones), `restart`.
