---
title: "evaluateNonMilestoneDoD missing NFR-3 unconfigured fallback breaks done_on_success"
type: defect
status: draft
lineage: cli-queue-and-agent-runs
parent: lifecycle/tests/cli-queue-and-agent-runs-6-test.md
labels: [defect]
created: "2026-12-20T08:33:00+10:00"
assignees:
  - role: backend-developer
    who: agent
---

## Reproduction Steps

1. Run the Go integration test suite:
   ```sh
   make test-integration
   ```
   (or directly: `go test -count=1 -tags=integration ./tests/integration -run 'TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour|TestAnalystStatusSetsDoneAfterSuccess|TestOpenAIAgentRun_StatusLifecycle'`).

## Expected Behaviour

Per NFR-3 (Backward Compatibility) of `lifecycle/requirements/agent-definition-of-done-2.md`, projects and agents without an explicit `definition_of_done` configuration (`!in.DoDConfig.Configured`) and without a `KAOS-STATUS:` marker (`!marker.Found`) must continue to honour `done_on_success: true` without breakage (matching `evaluateMilestonePlanDoD` at `internal/agent/dod.go:414-421`). When a `done_on_success: true` agent finishes cleanly on a `type: idea` artifact in an unconfigured project, the artifact status should transition to `done`.

## Actual Behaviour

`evaluateNonMilestoneDoD` (`internal/agent/dod.go:538-585`) has no NFR-3 backward-compatibility fallback when `!in.DoDConfig.Configured && !marker.Found`. Even when `definition_of_done` is unconfigured, it unconditionally runs `verifyLineageArtifactType(in.Index, art.FM.Lineage, []string{"requirement"})` for `type: idea` artifacts, returns `CompletionStatus: "partial"` with `ShouldMarkDone: false`, and `internal/agent/agent.go:1901` sets the artifact status to `in-development` instead of `done`.

This causes 3 integration tests in `tests/integration` to fail:

- `TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour` (`tests/integration/agent_lifecycle_type_test.go:183`)
- `TestAnalystStatusSetsDoneAfterSuccess` (`tests/integration/agent_status_test.go:151`)
- `TestOpenAIAgentRun_StatusLifecycle` (`tests/integration/openai_agent_run_test.go:483`)

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour (0.32s)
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
    openai_agent_run_test.go:483: expected artifact status 'done', got &{Path:lifecycle/ideas/test-idea.md ... Type:idea Status:in-development ...}
FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	376.664s
```
