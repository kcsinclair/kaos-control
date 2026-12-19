---
title: QA DoD unconfigured fallback never triggers, leaving test artifacts stuck in in-qa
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
   (or directly `go test ./tests/integration -count=1 -tags=integration -run 'TestAgentLifecycleType_PostRunSuccessReturnsToApproved|TestAgentLifecycleType_RunAllowedAfterFirstCompletes|TestConcurrentRunUnder|TestLifecycleE2E_FullCycle'`).
2. Observe all 7 QA `type: test` lifecycle integration tests fail after the QA agent run completes with `status: done` because the test artifact remains in `status: in-qa` on disk instead of returning to `status: approved`.

## Expected Behaviour

When a `qa` agent run completes cleanly (exit `0`) on a `type: test` artifact in a project without `definition_of_done` configured (`!in.DoDConfig.Configured`) and no `KAOS-STATUS:` marker was emitted, `evaluateQADoD` (`internal/agent/dod.go:489-537`) should honour the NFR-3 legacy fallback and allow `internal/agent/agent.go:1891-1894` to transition the `type: test` artifact back from `in-qa` to `approved` so subsequent QA runs are permitted.

## Actual Behaviour

In `internal/agent/dod.go:508`, the NFR-3 fallback checks:

```go
if !in.DoDConfig.Configured && !marker.Found && strings.TrimSpace(in.LogContent) == ""
```

Because the agent supervisor always writes `# kaos-control agent run <id>\n# agent=...` header lines to the run log (`internal/agent/agent.go:346`, `gemini.go:166`, `openai_compatible.go:259`), `strings.TrimSpace(in.LogContent)` is never empty for any supervised run (and stub drivers also emit JSON event lines). Consequently, the fallback never triggers, `evaluateQADoD` returns `CompletionStatus: "partial"`, and `internal/agent/agent.go:1891-1894` skips resetting the `type: test` artifact from `in-qa` back to `approved`. Any follow-up QA run on the artifact is then rejected with HTTP `409` (`test artifact is already in-qa; another QA run may be active`).

Affected tests (7 top-level tests, including 5 subtests):

- `TestAgentLifecycleType_PostRunSuccessReturnsToApproved` (`tests/integration/agent_lifecycle_type_test.go:118`)
- `TestAgentLifecycleType_RunAllowedAfterFirstCompletes` (`tests/integration/agent_lifecycle_type_test.go:254`)
- `TestConcurrentRunUnderContention` (`tests/integration/concurrent_run_under_contention_test.go:46`)
- `TestConcurrentRunUnderContentionMultipleRepetitions` (`/iteration_0` through `/iteration_4`, `tests/integration/concurrent_run_under_contention_test.go:90`)
- `TestConcurrentRunUnderHighLoad` (`tests/integration/concurrent_run_under_contention_test.go:137`)
- `TestLifecycleE2E_FullCycleApprovedInQAApproved` (`tests/integration/test_lifecycle_e2e_test.go:64,69`)
- `TestLifecycleE2E_FullCycleWithDefect` (`tests/integration/test_lifecycle_e2e_test.go:155`)

## Logs / Output

```text
--- FAIL: TestAgentLifecycleType_PostRunSuccessReturnsToApproved (0.46s)
    agent_lifecycle_type_test.go:118: expected status: approved after successful QA run; got:
        ---
        title: Post-Run Success
        type: test
        status: in-qa
        lineage: postrun-success
        ---
        
        Test body.
--- FAIL: TestAgentLifecycleType_RunAllowedAfterFirstCompletes (0.24s)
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
--- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions (1.32s)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_0 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: status: in-qa (type: test, lineage: concurrent-iteration)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_1 (0.27s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: status: in-qa (type: test, lineage: concurrent-iteration)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_2 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: status: in-qa (type: test, lineage: concurrent-iteration)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_3 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: status: in-qa (type: test, lineage: concurrent-iteration)
    --- FAIL: TestConcurrentRunUnderContentionMultipleRepetitions/iteration_4 (0.26s)
        concurrent_run_under_contention_test.go:90: expected status: approved after first run completes; got: status: in-qa (type: test, lineage: concurrent-iteration)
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
--- FAIL: TestLifecycleE2E_FullCycleWithDefect (1.04s)
    test_lifecycle_e2e_test.go:155: test artifact must return to 'approved' after successful run with defect; got:
        ---
        title: E2E With Defect
        type: test
        status: in-qa
        lineage: e2e-with-defect
        ---
        
        Test body.
FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	348.063s
```
