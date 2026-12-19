---
title: "evaluateQADoD unreachable NFR-3 fallback leaves test artifacts stuck in in-qa"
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
   (or directly: `go test -count=1 -tags=integration ./tests/integration -run 'TestAgentLifecycleType_PostRunSuccessReturnsToApproved|TestAgentLifecycleType_RunAllowedAfterFirstCompletes|TestConcurrentRunUnderContention|TestConcurrentRunUnderHighLoad|TestLifecycleE2E_FullCycle'`).

## Expected Behaviour

Per NFR-3 (Backward Compatibility) of `lifecycle/requirements/agent-definition-of-done-2.md`, projects and agents without an explicit `definition_of_done` configuration (`!in.DoDConfig.Configured`) and without a `KAOS-STATUS:` marker (`!marker.Found`) must preserve legacy post-run status behaviour. When a QA agent completes a run cleanly (`status: "done"`) against an `approved` `type: test` artifact in an unconfigured project, the artifact on disk must transition from `in-qa` back to `approved` so subsequent QA runs are permitted.

## Actual Behaviour

In `internal/agent/dod.go:501-510`, `evaluateQADoD` gates the NFR-3 fallback on `strings.TrimSpace(in.LogContent) == ""`:

```go
if !in.DoDConfig.Configured && !marker.Found && strings.TrimSpace(in.LogContent) == "" {
```

Because `internal/agent/agent.go` always produces non-empty run logs (and stream-json `system/init` + `result` lines are required to pass precheck and truncated-stream detection), `strings.TrimSpace(in.LogContent) == ""` is never true for real or stub runs. `evaluateQADoD` therefore returns `CompletionStatus: "partial"` even when `in.DoDConfig.Configured == false` and `!marker.Found`, causing `internal/agent/agent.go:1897` (`if eval.CompletionStatus != "partial"`) to skip resetting the `type: test` artifact from `in-qa` back to `approved`. Any follow-up QA run on that artifact then fails with HTTP 409 (`test artifact is already in-qa; another QA run may be active`).

This causes 7 integration tests in `tests/integration` to fail:

- `TestAgentLifecycleType_PostRunSuccessReturnsToApproved` (`tests/integration/agent_lifecycle_type_test.go:118`)
- `TestAgentLifecycleType_RunAllowedAfterFirstCompletes` (`tests/integration/agent_lifecycle_type_test.go:254`)
- `TestConcurrentRunUnderContention` (`tests/integration/concurrent_run_under_contention_test.go:46`)
- `TestConcurrentRunUnderContentionMultipleRepetitions` (`tests/integration/concurrent_run_under_contention_test.go:90`, `iteration_0`–`iteration_4`)
- `TestConcurrentRunUnderHighLoad` (`tests/integration/concurrent_run_under_contention_test.go:137`)
- `TestLifecycleE2E_FullCycleApprovedInQAApproved` (`tests/integration/test_lifecycle_e2e_test.go:64,69`)
- `TestLifecycleE2E_FullCycleWithDefect` (`tests/integration/test_lifecycle_e2e_test.go:155`)

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_PostRunSuccessReturnsToApproved (0.27s)
    agent_lifecycle_type_test.go:118: expected status: approved after successful QA run; got:
        ---
        title: Post-Run Success
        type: test
        status: in-qa
        lineage: postrun-success
        ---

        Test body.

--- FAIL: TestAgentLifecycleType_RunAllowedAfterFirstCompletes (0.30s)
    agent_lifecycle_type_test.go:254: expected status: approved after first run completes; got:
        ---
        title: Run After Complete
        type: test
        status: in-qa
        lineage: run-after-complete
        ---

        Test body.

--- FAIL: TestConcurrentRunUnderContention (0.30s)
    concurrent_run_under_contention_test.go:46: expected status: approved after first run completes; got:
        ---
        title: Concurrent Contention Test
        type: test
        status: in-qa
        lineage: concurrent-contention
        ---

        Test body.

--- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions (1.48s)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_0 (0.28s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: ... status: in-qa
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_1 (0.34s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: ... status: in-qa
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_2 (0.29s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: ... status: in-qa
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_3 (0.28s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: ... status: in-qa
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_4 (0.29s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: ... status: in-qa

--- FAIL: TestConcurrentRunUnderHighLoad (0.28s)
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
FAIL	github.com/kaos-control/kaos-control/tests/integration	376.664s
```
