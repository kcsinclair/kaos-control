---
title: Test pipeline does not run the web/ component suite (web/src/**/__tests__)
type: defect
status: blocked
lineage: pipeline-missing-web-component-suite
created: "2026-08-24T11:00:00+10:00"
priority: high
labels:
    - defect
    - ci
    - testing
    - frontend
release: KC-Release6
assignees:
    - role: product-owner
      who: agent
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
---

# Test pipeline does not run the web/ component suite (web/src/**/__tests__)

## Reproduction Steps

1. Inspect `lifecycle/devops/all-tests.yaml` (and the test-runner agent's suite list).
2. Note the frontend step is `cd tests/web && pnpm test`.
3. Observe there is no step running `cd web && pnpm test`.

## Expected Behaviour

Every frontend unit/component suite runs in the pipeline and via the test-runner
agent, so a "green" run means all frontend tests pass.

## Actual Behaviour

The pipeline runs only `tests/web` (~1548 tests). The **`web/` component suite**
(`web/src/**/__tests__`, ~193 tests — e.g. `ScaffoldStep.spec.ts`,
`RunHistory.spec.ts`) is **never run by CI or the test-runner**. During the
KC-Release5 release prep the test-runner reported a clean run, yet the `web/`
suite had 3 failing `ScaffoldStep.spec.ts` tests (stale after the
wizard-skip-scaffolding Milestone 2 UI change). They were only found by running
`cd web && pnpm test` manually. This is a release-gate blind spot: the pipeline
can report green while frontend tests are red.

## Fix guidance

Add a **"Frontend component tests"** step to `lifecycle/devops/all-tests.yaml`
running `cd web && pnpm test`, and include it in the test-runner agent's suite
set so failures are surfaced (and auto-filed) like the others. Consider a single
root script that runs both `web` and `tests/web` so neither can be forgotten.

## Notes

Surfaced during KC-Release5 release prep. Deferred to KC-Release6; the 3
ScaffoldStep failures themselves were fixed on kc-dev so the release is not
blocked, but the pipeline gap remains.

## Open Questions

Cannot implement the fix for this defect from the `test-developer` role without
violating the configured write scope (`allowed_write_paths` in
`lifecycle/config.yaml` and ADR-0006 `adr-0006-mediated-agent-driver-permission-model`),
and cannot write reliable regression tests until the exact pipeline/Makefile
change is decided and implemented.

Verified current state on disk:
- `lifecycle/devops/all-tests.yaml` runs only `cd tests/web && pnpm test` (`Frontend tests`); no step runs `cd web && pnpm test`.
- `lifecycle/devops/test-frontend.yaml` likewise runs only `cd tests/web && pnpm test`.
- `lifecycle/config.yaml` `test-runner` agent (lines 885–890) runs `cd tests/web && pnpm test` but omits `cd web && pnpm test` (whereas `qa` and `qa-or` already include both). `lifecycle/config-default.yaml` mirrors the same omission.
- `Makefile` `test-all` target (lines 70–71) runs only `cd tests/web && pnpm test`, and there is no `test-frontend` target combining both suites.
- None of `lifecycle/devops/`, `lifecycle/config.yaml`, or `Makefile` are in `test-developer`'s `allowed_write_paths` (`tests`, `web/src`, `lifecycle/tests`, `lifecycle/test-plans`, `lifecycle/architecture/decisions`). All three *are* already in `backend-developer`'s `allowed_write_paths`.

Blocking questions for product-owner:

1. **Role reassignment:** Should this defect be reassigned to `backend-developer` (the agent whose `allowed_write_paths` already covers `lifecycle/devops`, `lifecycle/config.yaml`, and `Makefile`, since no `devops` agent is configured) to implement the pipeline/config/Makefile fix first, with `test-developer` writing regression integration tests under `tests/` afterward?
2. **Separate step vs. unified root script/target:** The fix guidance mentions both adding a separate `"Frontend component tests"` step (`cd web && pnpm test`) to `lifecycle/devops/all-tests.yaml` and considering *"a single root script that runs both `web` and `tests/web` so neither can be forgotten."* Which shape is wanted:
   - (a) Keep two separate steps (`Frontend tests` → `cd tests/web && pnpm test` and `Frontend component tests` → `cd web && pnpm test`) in `lifecycle/devops/all-tests.yaml` (and `test-frontend.yaml`), and list both commands in `test-runner`'s prompt (matching `qa`/`qa-or`), or
   - (b) Add a single root Makefile target (e.g. `make test-frontend`) running both suites sequentially and invoke that single target from `Makefile`'s `test-all`, `lifecycle/devops/all-tests.yaml`, `lifecycle/devops/test-frontend.yaml`, and `test-runner`?
3. **Scope of companion files:** Should `lifecycle/devops/test-frontend.yaml`, `Makefile` (`test-all`), and `lifecycle/config-default.yaml` be updated alongside `lifecycle/devops/all-tests.yaml` and `lifecycle/config.yaml` so every entry point covers both frontend suites?
4. **Regression test coverage:** Once the fix lands, should `test-developer` add an integration test under `tests/` (similar to `tests/devops_lint_pipeline_test.go` / `tests/frontend_lint_makefile_test.go`) asserting that the real `lifecycle/devops/all-tests.yaml`, `lifecycle/devops/test-frontend.yaml`, `Makefile`, and `lifecycle/config.yaml` `test-runner` prompt all cover both `tests/web` and `web` (and update the mirrored `allTestsPipelineYAML` fixture in `tests/integration/devops_test_all_test.go`)?

No test code or companion artifact has been written; stopping here pending direction.
