---
title: 'End-of-run "git status failed: object not found" after the repository is repacked, so the run is never committed'
type: defect
status: done
lineage: git-status-object-not-found-after-repack
created: "2026-12-18T12:17:42+10:00"
priority: high
labels:
    - defect
    - git
    - agent
release: KC-Release6
assignees:
    - role: backend-developer
      who: agent
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
---

# End-of-run "git status failed: object not found" after the repository is repacked, so the run is never committed

## Reproduction Steps

1. Start the daemon with a project open (the project's go-git handle is opened once, in `internal/project/project.go` around line 142, `kgit.Open`, and kept).
2. Repack the project's objects while the daemon runs. Any of these does it: `git gc`, `git repack`, Git's automatic `gc --auto` after enough commits, or `git maintenance` writing a `multi-pack-index`. Agents commit often, so automatic repacks are common.
3. Let an agent run finish.

Seen on kaos-pipe three times: 17 Dec 2026 09:46 (run `ac0602b937e7399e`), 18 Dec 07:59 (`f0eb1a52d36b4119`) and 18 Dec 11:05 (`74ca4e3d1afb2ee4`). On 18 Dec a new pack and `multi-pack-index` were written at 11:05:31, and the run's status call failed at 11:05:35.

## Expected Behaviour

The end-of-run step lists the files the agent changed, commits them with the usual `agent(<role>): run <id> [done]` commit, and the target artifact's status change is committed too.

## Actual Behaviour

`internal/agent/agent.go` (around line 1315) logs `agent: git status failed ... git status: object not found` and skips the commit. The run still shows as done. The artifact's status change (for example `in-development` → `done`) and any files the agent left uncommitted stay in the working tree, so the next run's commits sweep them up or a person has to find them.

## Diagnosis

- The git CLI is fine, and a **fresh** `gogit.PlainOpen` + `Worktree().Status()` on the same repository at the same time succeeds (go-git v5.19.2, checked 18 Dec 2026).
- So the long-lived `*gogit.Repository` is holding a stale view of `.git/objects/pack`. After a repack, the pack files it indexed are gone and the new ones are not in its cache, so looking up an object gives "object not found".

## Fix Notes

- In `kgit.Repo`, re-open the repository (`PlainOpen`) when an operation fails with `plumbing.ErrObjectNotFound`, then retry once. Or open a fresh handle for each end-of-run status and commit, which is cheap compared with an agent run.
- Do not skip the commit silently. If status still fails, log an error and surface it on the run, so the operator knows the run's changes are uncommitted.
- Add a test: open a repo, run `git gc` (or `git repack -ad`) behind the handle's back, then call `ModifiedFiles` and `AddAndCommit`.

## Also Seen (may be separate)

Every run logs `agent: stdout readers did not drain within grace; reaping anyway` exactly 5 s after `queue: run started` (for example runs `70e8780e0fb44318`, `74ca4e3d1afb2ee4`, `2fa657fdeed70975`), while the agent goes on running normally. Something reaps a short-lived process at start-up with a 5 s grace (`reapAfterDrain` in `internal/agent/agent.go`). It looks harmless, but it adds 5 s to each start and the warning is noise. Worth a look while in this area.
