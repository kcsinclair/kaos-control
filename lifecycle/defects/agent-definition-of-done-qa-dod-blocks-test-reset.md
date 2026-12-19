---
title: Unconfigured QA DoD fallback is unreachable, preventing test artifact reset to approved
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
   (or directly `go test ./tests/integration -count=1 -tags=integration -run 'TestAgentLifecycleType_PostRunSuccessReturnsToApproved|TestAgentLifecycleType_RunAllowedAfterFirstCompletes|TestConcurrentRunUnderContention|TestConcurrentRunUnderHighLoad|TestLifecycleE2E_FullCycle'`).
2. Observe all 7 QA `type: test` lifecycle integration tests fail after a clean (exit 0) QA agent run because the target `type: test` artifact remains stuck in `status: in-qa` instead of resetting to `status: approved`.

## Expected Behaviour

Per NFR-3 of `lifecycle/requirements/agent-definition-of-done-2.md`, existing projects and agents without `definition_of_done` configured (`!in.DoDConfig.Configured`) and without an explicit `KAOS-STATUS:` marker must preserve legacy post-run behaviour. When an unconfigured QA agent exits cleanly (`status: done`), `evaluateQADoD` (`internal/agent/dod.go:483-522`) should return `CompletionStatus: "exempt"` (not `"partial"`) so that `internal/agent/agent.go:1857-1861` resets the `type: test` artifact from `in-qa` back to `approved` and allows subsequent QA runs.

## Actual Behaviour

In `internal/agent/dod.go:499-507`, the NFR-3 fallback inside `evaluateQADoD` requires `strings.TrimSpace(in.LogContent) == ""`:

```go
if !in.DoDConfig.Configured && !marker.Found && strings.TrimSpace(in.LogContent) == "" {
    return DoDEvaluation{
        CompletionStatus: "exempt",
        ShouldMarkDone:   in.DoneOnSuccess,
        Marker:           marker,
    }
}
```

For `claude-code-cli` runs (including all fake-claude test harnesses in `tests/integration`), the run log is never empty — it always contains supervisor header lines and the `{"type":"system","subtype":"init",...}` / `{"type":"result",...}` JSON frames. As a result, the fallback never triggers, `evaluateQADoD` returns `CompletionStatus: "partial"`, and `internal/agent/agent.go:1857-1861` skips resetting `status: in-qa` to `status: approved` (even in `TestLifecycleE2E_FullCycleWithDefect` where a defect artifact was written and committed). Subsequent QA runs on the same test artifact are then rejected with `409 Conflict` (`test artifact is already in-qa; another QA run may be active`).

Affected tests (7):

- `TestAgentLifecycleType_PostRunSuccessReturnsToApproved` (`tests/integration/agent_lifecycle_type_test.go:118`)
- `TestAgentLifecycleType_RunAllowedAfterFirstCompletes` (`tests/integration/agent_lifecycle_type_test.go:254`)
- `TestConcurrentRunUnderContention` (`tests/integration/concurrent_run_under_contention_test.go:46`)
- `TestConcurrentRunUnderContentionMultipleRepetitions` (`iteration_0`–`iteration_4`, `tests/integration/concurrent_run_under_contention_test.go:90`)
- `TestConcurrentRunUnderHighLoad` (`tests/integration/concurrent_run_under_contention_test.go:137`)
- `TestLifecycleE2E_FullCycleApprovedInQAApproved` (`tests/integration/test_lifecycle_e2e_test.go:64,69`)
- `TestLifecycleE2E_FullCycleWithDefect` (`tests/integration/test_lifecycle_e2e_test.go:155`)

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_PostRunSuccessReturnsToApproved (0.25s)
    agent_lifecycle_type_test.go:118: expected status: approved after successful QA run; got:
        ---
        title: Post-Run Success
        type: test
        status: in-qa
        lineage: postrun-success
        ---
        
        Test body.
--- FAIL: TestAgentLifecycleType_RunAllowedAfterFirstCompletes (0.26s)
    agent_lifecycle_type_test.go:254: expected status: approved after first run completes; got:
        ---
        title: Run After Complete
        type: test
        status: in-qa
        lineage: run-after-complete
        ---
        
        Test body.
--- FAIL: TestConcurrentRunUnderContention (0.26s)
    concurrent_run_under_contention_test.go:46: expected status: approved after first run completes; got:
        ---
        title: Concurrent Contention Test
        type: test
        status: in-qa
        lineage: concurrent-contention
        ---
        
        Test body.
--- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions (1.33s)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_0 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_1 (0.27s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_2 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_3 (0.27s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_4 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
--- FAIL: TestConcurrentRunUnderHighLoad (0.26s)
    concurrent_run_under_contention_test.go:137: expected status: approved after first run completes; got:
        ---
        title: High Load Test
        type: test
        status: in-qa
        lineage: high-load
        ---
        
        Test body.
--- FAIL: TestLifecycleE2E_FullCycleApprovedInQAApproved (0.26s)
    test_lifecycle_e2e_test.go:64: after run 1 completion, expected status: approved; got:
        ---
        title: E2E Full Cycle
        type: test
        status: in-qa
        lineage: e2e-full-cycle
        ---
        
        Test body.
    test_lifecycle_e2e_test.go:69: expected status 202, got 409: {"error":{"code":"run_error","message":"test artifact is already in-qa; another QA run may be active"}}
--- FAIL: TestLifecycleE2E_FullCycleWithDefect (1.05s)
    test_lifecycle_e2e_test.go:155: test artifact must return to 'approved' after successful run with defect; got:
        ---
        title: E2E With Defect
        type: test
        status: in-qa
        lineage: e2e-with-defect
        ---
        
        Test body.
FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	355.102s
```
