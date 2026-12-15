---
title: Definition of done for agent runs
type: idea
status: clarifying
lineage: agent-definition-of-done
created: "2026-12-16T08:30:00+10:00"
priority: high
labels:
    - agent
    - workflow
    - queue
    - artefacts
release: KC-Release6
---

# Definition of done for agent runs

relates-to: [[ideas/agent-completion-status-detail]], [[ideas/agent-rate-limit-queue]]

## Raw Idea

An agent run that exits cleanly is treated as "the plan is done", even when the agent stopped part way through. kaos-control needs a definition of done that it checks, rather than trusting a clean exit. This is a gap in the design, not a bug.

## What happened

On 15 Dec 2026 the kaos-pipe backend plan (`lifecycle/backend-plans/kaos-pipe-3-be.md`) had 14 milestones, BE-1 to BE-14. The backend-developer run (`0bda9b431df5de68`, Sonnet) worked for 37 minutes and 91 turns. It committed BE-1 to BE-6, then ended its turn with "BE-7 is next". The run ended `success`, `end_turn`, with the closing result event and no error. kaos-control marked the run `done` and, because of `DoneOnSuccess`, set the plan to `done`. Half the backend was missing, and nothing in the UI showed it.

The test-developer run on the same release did the same thing for a sound reason. It built only the tests the backend could support, said so in its test artifact, and its plan was still marked `done`.

The frontend run on the same release finished all of its milestones, FE-0 to FE-8. So this depends on the run, but any plan with many milestones can end like this. Agents stop at natural checkpoints.

## Where it happens

`internal/agent/agent.go`, in the run-finish handling (around the `DoneOnSuccess` branch). A run is `done` when the process exits cleanly and, for stream-json drivers, a result event was seen. The truncated-stream check catches crashes, but nothing compares what was built against what the artifact asked for.

## Idea: a definition of done kaos-control checks

1. **Milestone check for plans (the main fix).** After a run on a plan, list the plan's milestone headings (for example `### BE-7. …`) and check that each has a commit referencing it. Agents are already told to commit each milestone with a message naming its heading. If any are missing:
   - set the plan to `in-development`, not `done`;
   - record "done: BE-1 to BE-6; remaining: BE-7 to BE-14" on the run and the artifact;
   - show it in the run's completion status (see agent-completion-status-detail).
2. **A completion line from the agent.** Add a generated line to agent prompts: end with `KAOS-STATUS: complete`, or `KAOS-STATUS: partial next=<milestone> reason=<…>`. kaos-control parses it from the result text. A missing line counts as partial. The line is only a hint: rule 1 still applies, so an agent can't mark itself done.
3. **Continue automatically (optional, per agent).** If a run ends partial, re-queue the same agent on the same artifact with a "resume at <milestone>" note, up to a limit (for example 3 runs). Stop if a run makes no new commits, so an agent that is stuck doesn't loop.
4. **Allowed exclusions.** Some milestones legitimately need a person (for example "BE-14: deploy on sif"). Let a plan mark a milestone `manual: true` (or similar) so it doesn't count against done, and is listed as "left for a person".
5. **Other artifact types.** Requirements and test plans have no milestones. For those, use rule 2 plus the existing checks. For QA, done means the tests ran and the results were recorded.

## Thoughts

- Per-project and per-agent configuration, for example `definition_of_done: { milestones: true, completion_marker: true, auto_continue: 2 }` in `config.yaml`.
- A plan reopened by this check should be easy to queue again, with the remaining milestones shown, so a person doesn't have to hand-edit the plan's status and add a resume note (as was done for kaos-pipe on 16 Dec 2026).
- Report partial runs in agent-usage reports, so it's visible how often plans need more than one run and which models stop early.
