---
title: "evaluateQADoD unreachable NFR-3 fallback leaves test artifacts stuck in in-qa"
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
2. Observe 7 QA / `type: test` integration tests in `tests/integration` fail because the target `type: test` artifact remains in `status: in-qa` after a successful (`done`) QA run instead of returning to `status: approved`.

## Expected Behaviour

When a QA agent completes a run cleanly (exit `0`, run status `done`) against an `approved` `type: test` artifact in a project without explicit `definition_of_done` configuration (`!in.DoDConfig.Configured`) and without a `KAOS-STATUS:` marker (`!marker.Found`), `evaluateQADoD` (`internal/agent/dod.go:489-536`) should preserve legacy NFR-3 behaviour so `internal/agent/agent.go:1891-1894` transitions the artifact from `in-qa` back to `approved` on disk and in the index.

## Actual Behaviour

In `internal/agent/dod.go:508`, the NFR-3 unconfigured-DoD fallback in `evaluateQADoD` requires `strings.TrimSpace(in.LogContent) == ""`:

```go
if !in.DoDConfig.Configured && !marker.Found && strings.TrimSpace(in.LogContent) == "" {
```

Because `openRunLog`/`WriteFinishedAndClose` (`internal/agent/runlog.go:36-52, 102-112`) always write header/footer lines into the run log and `claude-code-cli` runs must emit `system/init` + `type:result` JSON lines to pass truncated-stream detection (`internal/agent/agent.go:1668`), `strings.TrimSpace(in.LogContent) == ""` is never true. `evaluateQADoD` therefore returns `CompletionStatus: "partial"`, causing `internal/agent/agent.go:1891-1894` to leave the test artifact stuck in `status: in-qa` and causing follow-up QA runs to fail with HTTP 409 (`test artifact is already in-qa; another QA run may be active`).

Affected tests (7 top-level tests in `tests/integration`):
- `TestAgentLifecycleType_PostRunSuccessReturnsToApproved` (`tests/integration/agent_lifecycle_type_test.go:118`)
- `TestAgentLifecycleType_RunAllowedAfterFirstCompletes` (`tests/integration/agent_lifecycle_type_test.go:254`)
- `TestConcurrentRunUnderContention` (`tests/integration/concurrent_run_under_contention_test.go:46`)
- `TestConcurrentRunUnderContentionMultipleRepetitions` (`tests/integration/concurrent_run_under_contention_test.go:90`, `iteration_0`–`iteration_4`)
- `TestConcurrentRunUnderHighLoad` (`tests/integration/concurrent_run_under_contention_test.go:137`)
- `TestLifecycleE2E_FullCycleApprovedInQAApproved` (`tests/integration/test_lifecycle_e2e_test.go:64,69`)
- `TestLifecycleE2E_FullCycleWithDefect` (`tests/integration/test_lifecycle_e2e_test.go:155`)

Note: Overlaps with existing draft defects `dod-qa-unconfigured-fallback-blocks-test-status-reset.md`, `dod-qa-unconfigured-fallback-never-triggers.md`, and `agent-definition-of-done-qa-dod-blocks-test-reset.md`.

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_PostRunSuccessReturnsToApproved (0.49s)
    agent_lifecycle_type_test.go:118: expected status: approved after successful QA run; got:
        ---
        title: Post-Run Success
        type: test
        status: in-qa
        lineage: postrun-success
        ---
        
        Test body.

--- FAIL: TestAgentLifecycleType_RunAllowedAfterFirstCompletes (0.28s)
    agent_lifecycle_type_test.go:254: expected status: approved after first run completes; got:
        ---
        title: Run After Complete
        type: test
        status: in-qa
        lineage: run-after-complete
        ---
        
        Test body.

--- FAIL: TestConcurrentRunUnderContention (0.29s)
    concurrent_run_under_contention_test.go:46: expected status: approved after first run completes; got:
        ---
        title: Concurrent Contention Test
        type: test
        status: in-qa
        lineage: concurrent-contention
        ---
        
        Test body.

--- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions (1.47s)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_0 (0.30s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_1 (0.30s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_2 (0.29s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_3 (0.28s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_4 (0.29s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got:
            ---
            title: Concurrent Iteration Test
            type: test
            status: in-qa
            lineage: concurrent-iteration
            ---
            
            Test body.

--- FAIL: TestConcurrentRunUnderHighLoad (0.29s)
    concurrent_run_under_contention_test.go:137: expected status: approved after first run completes; got:
        ---
        title: High Load Test
        type: test
        status: in-qa
        lineage: high-load
        ---
        
        Test body.

--- FAIL: TestLifecycleE2E_FullCycleApprovedInQAApproved (0.27s)
    test_lifecycle_e2e_test.go:64: after run 1 completion, expected status: approved; got:
        ---
        title: E2E Full Cycle
        type: test
        status: in-qa
        lineage: e2e-full-cycle
        ---
        
        Test body.
    test_lifecycle_e2e_test.go:69: expected status 202, got 409: {"error":{"code":"run_error","message":"test artifact is already in-qa; another QA run may be active"}}

--- FAIL: TestLifecycleE2E_FullCycleWithDefect (1.08s)
    test_lifecycle_e2e_test.go:155: test artifact must return to 'approved' after successful run with defect; got:
        ---
        title: E2E With Defect
        type: test
        status: in-qa
        lineage: e2e-with-defect
        ---
        
        Test body.

FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	373.279s
```
