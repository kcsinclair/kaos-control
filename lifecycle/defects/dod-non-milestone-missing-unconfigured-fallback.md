---
title: Non-milestone DoD lacks unconfigured fallback, blocking done_on_success transition
type: defect
status: draft
lineage: mcp-interface
parent: lifecycle/tests/mcp-interface-6-test.md
labels: [defect]
created: "2026-12-20T09:28:00+10:00"
assignees:
  - role: backend-developer
    who: agent
---

## Reproduction Steps

1. From the repository root, run:
   ```sh
   make test-integration
   ```
   (or directly `go test ./tests/integration -count=1 -tags=integration -run 'TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour|TestAnalystStatusSetsDoneAfterSuccess|TestOpenAIAgentRun_StatusLifecycle'`).
2. Observe all 3 tests fail after the agent run exits `0` (`status: done`) because the target `type: idea` artifact remains in `status: in-development` instead of transitioning to `status: done`.

## Expected Behaviour

When an agent configured with `done_on_success: true` completes cleanly (exit `0`) on a non-milestone artifact (such as `type: idea`) in a project without `definition_of_done` configured (`!in.DoDConfig.Configured`) and no `KAOS-STATUS:` marker was emitted, `evaluateNonMilestoneDoD` (`internal/agent/dod.go:539-589`) should preserve legacy `done_on_success` behaviour (consistent with the NFR-3 fallback in `evaluateMilestonePlanDoD` at `internal/agent/dod.go:413-420`), allowing the artifact status to transition to `done`.

## Actual Behaviour

Unlike `evaluateMilestonePlanDoD` (`internal/agent/dod.go:413-420`), `evaluateNonMilestoneDoD` (`internal/agent/dod.go:539-589`) has no `!in.DoDConfig.Configured && !marker.Found` fallback. For `type: idea`, it unconditionally runs `verifyLineageArtifactType(in.Index, art.FM.Lineage, []string{"requirement"})` (`dod.go:552-553`). When no `requirement` artifact exists in the lineage, `evaluateNonMilestoneDoD` returns `CompletionStatus: "partial", ShouldMarkDone: false`, causing `internal/agent/agent.go:1895-1900` to keep `desiredStatus = "in-development"` instead of transitioning the artifact to `done`.

Affected tests:

- `TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour` (`tests/integration/agent_lifecycle_type_test.go:183`)
- `TestAnalystStatusSetsDoneAfterSuccess` (`tests/integration/agent_status_test.go:151`)
- `TestOpenAIAgentRun_StatusLifecycle` (`tests/integration/openai_agent_run_test.go:483`)

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour (0.27s)
    agent_lifecycle_type_test.go:183: expected status: done for non-test artifact with done_on_success; got:
        ---
        title: Non-Test Done
        type: idea
        status: in-development
        lineage: non-test-done
        ---
        
        Idea body.
--- FAIL: TestAnalystStatusSetsDoneAfterSuccess (0.51s)
    agent_status_test.go:151: expected status: done after successful run with done_on_success=true; got:
        ---
        title: Done On Success Test
        type: idea
        status: in-development
        lineage: done-on-success
        ---
        
        Idea body.
--- FAIL: TestOpenAIAgentRun_StatusLifecycle (0.18s)
    openai_agent_run_test.go:483: expected artifact status 'done', got &{Path:lifecycle/ideas/test-idea.md RelPath:test-idea.md Slug:test-idea Lineage:test-idea Index:0 Stage:ideas Type:idea Status:in-development Title:Test Idea ...}
FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	348.063s
```
