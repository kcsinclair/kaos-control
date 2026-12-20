---
title: "evaluateNonMilestoneDoD missing unconfigured fallback blocks done_on_success transition"
type: defect
status: draft
lineage: cli-artifacts-and-project-tools
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
labels: [defect]
created: "2026-12-20T10:24:00+10:00"
assignees:
  - role: backend-developer
    who: agent
---

## Reproduction Steps

1. From the repository root, run the Go integration test suite:
   ```sh
   make test-integration
   ```
2. Observe 3 `tests/integration` tests targeting `type: idea` artifacts with `done_on_success: true` fail because the artifact remains in `status: in-development` after a clean run exit (`status: done`) instead of transitioning to `status: done`.

## Expected Behaviour

When an agent configured with `done_on_success: true` completes cleanly (exit `0`) on a non-milestone artifact (`type: idea`) in a project without explicit `definition_of_done` configuration (`!in.DoDConfig.Configured`) and without emitting a `KAOS-STATUS:` marker (`!marker.Found`), `evaluateNonMilestoneDoD` (`internal/agent/dod.go:538-589`) should preserve legacy NFR-3 behaviour (consistent with `evaluateMilestonePlanDoD` at `internal/agent/dod.go:413`) and allow `internal/agent/agent.go:1895-1899` to mark the artifact `status: done`.

## Actual Behaviour

`evaluateNonMilestoneDoD` (`internal/agent/dod.go:538-589`) has no `!in.DoDConfig.Configured && !marker.Found` fallback. For `type: idea`, it unconditionally invokes `verifyLineageArtifactType(in.Index, art.FM.Lineage, []string{"requirement"})` (`internal/agent/dod.go:550-552`). When no `requirement` artifact exists in the lineage, it returns `CompletionStatus: "partial", ShouldMarkDone: false` (`internal/agent/dod.go:571-581`), causing `internal/agent/agent.go:1895-1899` to keep `desiredStatus = "in-development"` instead of transitioning the artifact to `done`.

Affected tests (3 tests in `tests/integration`):
- `TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour` (`tests/integration/agent_lifecycle_type_test.go:183`)
- `TestAnalystStatusSetsDoneAfterSuccess` (`tests/integration/agent_status_test.go:151`)
- `TestOpenAIAgentRun_StatusLifecycle` (`tests/integration/openai_agent_run_test.go:483`)

Note: Overlaps with existing draft defects `dod-non-milestone-missing-unconfigured-fallback.md` and `agent-definition-of-done-non-milestone-missing-fallback.md`.

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour (0.30s)
    agent_lifecycle_type_test.go:183: expected status: done for non-test artifact with done_on_success; got:
        ---
        title: Non-Test Done
        type: idea
        status: in-development
        lineage: non-test-done
        ---
        
        Idea body.

--- FAIL: TestAnalystStatusSetsDoneAfterSuccess (0.30s)
    agent_status_test.go:151: expected status: done after successful run with done_on_success=true; got:
        ---
        title: Done On Success Test
        type: idea
        status: in-development
        lineage: done-on-success
        ---
        
        Idea body.

--- FAIL: TestOpenAIAgentRun_StatusLifecycle (0.19s)
    openai_agent_run_test.go:483: expected artifact status 'done', got &{Path:lifecycle/ideas/test-idea.md RelPath:test-idea.md Slug:test-idea Lineage:test-idea Index:0 Stage:ideas Type:idea Status:in-development Title:Test Idea Assignees:[] FM:{Title:Test Idea Type:idea Status:in-development Lineage:test-idea Created: Priority: Parent: Labels:[] DependsOn:[] Blocks:[] Related:[] Members:[] EvolvesInto:[] AlternativeTo:[] ComposedWith:[] Release: Sprint: Assignees:[] Summary: Function: Description: RiceReach:<nil> RiceImpact:<nil> RiceConfidence:<nil> RiceEffort:<nil> ManualMilestones:[] ManualMilestonesApproved:[]} Mtime:2026-12-20 10:01:59 +1000 AEST Created:2026-12-20 10:01:59 +1000 AEST AgentRunCount:0 ActiveAgentStatus: RiceScore:<nil> MilestoneProgress:<nil>}

FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	373.279s
```
