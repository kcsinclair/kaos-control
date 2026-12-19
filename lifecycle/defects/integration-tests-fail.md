---
title: Integration tests failed in internal/agent
type: defect
status: blocked
lineage: adr-mediated-agent-driver-permission-model
created: "2026-09-01T19:00:00Z"
parent: lifecycle/tests/agent-permission-precheck-6-test.md
labels:
    - defect
assignees:
    - role: product-owner
      who: agent
---

## Reproduction Steps
1. Run the integration test suite:
   `make test-integration`

## Expected Behaviour
All integration tests in `github.com/kaos-control/kaos-control/tests/integration` should pass.

## Actual Behaviour
The integration test suite failed (`FAIL github.com/kaos-control/kaos-control/tests/integration`).

## Logs / Output
```
FAIL
FAIL	github.com/kaos-control/kaos-control/tests/integration	307.461s
?   	github.com/kaos-control/kaos-control/tests/integration/testutil	[no test files]
?   	github.com/kaos-control/kaos-control/tests/integration/testutil/fake_precheck_claude	[no test files]
?   	github.com/kaos-control/kaos-control/web	[no test files]
FAIL
```

## Open Questions

1. **Is this defect already resolved or superseded by `lifecycle/defects/agent-permission-precheck-integration-timeout-7-defect.md`?**
   - On current `HEAD` (`5fc1f12a`), running `go test -v -count=1 -tags=integration ./tests/integration/...` passes **1,264 / 1,264** tests with **0 failures** (`ok github.com/kaos-control/kaos-control/tests/integration 332.492s`), including all `TestAgentPrecheck_*` and `TestMediatedDriver_*` tests.
   - `go test -count=1 ./internal/agent/...` (`22.484s`) and `go test -count=1 -tags=integration ./internal/... ./cmd/...` also pass completely.
   - This defect was filed on `2026-09-01` (commit `772a5393`) against the same parent (`lifecycle/tests/agent-permission-precheck-6-test.md`) as `lifecycle/defects/agent-permission-precheck-integration-timeout-7-defect.md` (commit `6a71f806`, now `status: done`). Multiple fixes have landed since then (`307789f3`, `9d79d9b2`, `99129c4d`, `38121e7a`, and `0d1e29cd`).
   - Should this defect be closed/abandoned as already resolved, or is there still a specific problem to fix?

2. **Which specific test(s) failed and with what error output?**
   - The `## Logs / Output` section only contains the final 6 summary lines of `go test` and does not include any `--- FAIL:` test name or assertion failure. If a specific test still fails intermittently or under particular conditions, please provide the failing test name(s) and failure log.

3. **Should the >5m total runtime of `tests/integration` vs `bashTimeout` (`5m`) in `internal/agent/openai_tools.go` be addressed here?**
   - Even with 0 test failures, `tests/integration` takes ~`332s` (`5m32s`, with `TestFailover_ProviderDisconnect_ThresholdPausesQueue` taking `41.59s`), which exceeds `const bashTimeout = 5 * time.Minute` (`300s`) in `internal/agent/openai_tools.go`. An `openai-compatible` QA agent invoking `make test-integration` in a single `bash` tool call will still hit that 5-minute tool timeout. Should raising or configuring `bashTimeout` be implemented as part of this defect, or tracked separately?
   - *(Note for context: when running the full `make test-integration`, the separate `github.com/kaos-control/kaos-control/tests` package currently fails `TestDevopsLintPipeline_ExecutesAgainstRealRepo` because `govulncheck` flags Go 1.26.11 stdlib vulnerabilities fixed in Go 1.26.12 and `golang.org/x/net@v0.60.0` fixed in `v0.64.0`. That failure is unrelated to `tests/integration` and `internal/agent`.)*
