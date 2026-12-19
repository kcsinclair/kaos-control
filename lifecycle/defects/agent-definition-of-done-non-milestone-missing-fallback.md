---
title: Non-milestone DoD lacks NFR-3 unconfigured fallback, breaking done_on_success
type: defect
status: draft
lineage: agent-definition-of-done
parent: lifecycle/tests/agent-definition-of-done-6-test.md
labels: [defect]
created: "2026-12-20T09:56:00+10:00"
assignees:
  - role: backend-developer
    who: agent
---

## Reproduction Steps

1. From the repository root, run the Go integration test suite:
   ```sh
   make test-integration
   ```
   (or directly `go test ./tests/integration -count=1 -tags=integration -run 'TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour|TestAnalystStatusSetsDoneAfterSuccess|TestOpenAIAgentRun_StatusLifecycle'`).
2. Observe all 3 tests fail after the agent run exits cleanly (`status: done`) because the target `type: idea` artifact remains in `status: in-development` instead of transitioning to `status: done`.

## Expected Behaviour

Per NFR-3 of `lifecycle/requirements/agent-definition-of-done-2.md`, existing projects and agents lacking `definition_of_done` configuration (`!in.DoDConfig.Configured`) and emitting no `KAOS-STATUS:` completion marker must preserve legacy `done_on_success` behaviour (consistent with the fallback in `evaluateMilestonePlanDoD` at `internal/agent/dod.go:407-415`). When an unconfigured agent with `done_on_success: true` exits cleanly against a `type: idea` artifact, `evaluateNonMilestoneDoD` should return `CompletionStatus: "exempt", ShouldMarkDone: in.DoneOnSuccess`, allowing the artifact to transition to `status: done`.

## Actual Behaviour

`evaluateNonMilestoneDoD` (`internal/agent/dod.go:524-567`) has no `!in.DoDConfig.Configured && !marker.Found` fallback. For `type: idea` (`dod.go:536-537`), it unconditionally runs `verifyLineageArtifactType(in.Index, art.FM.Lineage, []string{"requirement"})`. Because the test agents (`stub-done-agent` and `openai-done-agent`) do not create a `requirement` artifact and do not configure `definition_of_done`, `evaluateNonMilestoneDoD` returns `CompletionStatus: "partial", ShouldMarkDone: false`, causing `internal/agent/agent.go:1863-1865` to keep the artifact at `status: in-development`.

Affected tests (3):

- `TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour` (`tests/integration/agent_lifecycle_type_test.go:183`)
- `TestAnalystStatusSetsDoneAfterSuccess` (`tests/integration/agent_status_test.go:151`)
- `TestOpenAIAgentRun_StatusLifecycle` (`tests/integration/openai_agent_run_test.go:483`)

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_NonTestArtifactUsesExistingBehaviour (0.28s)
    agent_lifecycle_type_test.go:183: expected status: done for non-test artifact with done_on_success; got:
        ---
        title: Non-Test Done
        type: idea
        status: in-development
        lineage: non-test-done
        ---
        
        Idea body.
--- FAIL: TestAnalystStatusSetsDoneAfterSuccess (0.26s)
    agent_status_test.go:151: expected status: done after successful run with done_on_success=true; got:
        ---
        title: Done On Success Test
        type: idea
        status: in-development
        lineage: done-on-success
        ---
        
        Idea body.
--- FAIL: TestOpenAIAgentRun_StatusLifecycle (0.18s)
    openai_agent_run_test.go:483: expected artifact status 'done', got &{Path:lifecycle/ideas/test-idea.md RelPath:test-idea.md Slug:test-idea Lineage:test-idea Index:0 Stage:ideas Type:idea Status:in-development Title:Test Idea Assignees:[] FM:{Title:Test Idea Type:idea Status:in-development Lineage:test-idea Created: Priority: Parent: Labels:[] DependsOn:[] Blocks:[] Related:[] Members:[] EvolvesInto:[] AlternativeTo:[] ComposedWith:[] Release: Sprint: Assignees:[] Summary: Function: Description: RiceReach:<nil> RiceImpact:<nil> RiceConfidence:<nil> RiceEffort:<nil> ManualMilestones:[] ManualMilestonesApproved:[]} Mtime:2026-12-20 09:49:04 +1000 AEST Created:2026-12-20 09:49:04 +1000 AEST AgentRunCount:0 ActiveAgentStatus: RiceScore:<nil> MilestoneProgress:<nil>}
FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	355.102s
```
