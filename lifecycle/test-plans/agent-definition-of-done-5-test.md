---
title: "Test Plan: Agent Definition of Done"
type: plan-test
status: in-development
lineage: agent-definition-of-done
parent: lifecycle/requirements/agent-definition-of-done-2.md
created: "2026-12-19T03:05:00Z"
release: KC-Release6
---

# Test Plan: Agent Definition of Done

Comprehensive unit, integration, and frontend tests verifying all Definition of Done capabilities delivered by [[agent-definition-of-done-3-be]] and [[agent-definition-of-done-4-fe]] against every functional requirement, non-functional requirement, and acceptance criterion in [[agent-definition-of-done-2]].

Cross-linked plans:
- Requirement: [[agent-definition-of-done-2]]
- Backend plan: [[agent-definition-of-done-3-be]]
- Frontend plan: [[agent-definition-of-done-4-fe]]

## Architecture Conformance

All tests conform to `lifecycle/architecture/architecture-summary.md`, `modular-monolith.md`, and `go-vue.md`:

- **Hermetic, deterministic execution**: Go unit and integration tests run with `CGO_ENABLED=0` against temporary SQLite databases, temporary local git repositories, and the built-in `shell-stub` driver — zero external network calls, zero external LLM API dependencies, and zero reliance on real Claude/Gemini binaries.
- **Sandboxing & security verification**: Integration tests assert path-traversal rejection (`[[filesystem-sandboxing]]`), role-based access control on manual-milestone approvals, and secret masking in DoD diagnostic logs (`[[secrets-handling]]`).
- **Dual frontend test suites**: Frontend tests follow existing Vitest + Vue Test Utils patterns in `tests/web/` so both `make test-unit`, `make test-integration`, `cd tests/web && pnpm test`, and `cd web && pnpm test` pass cleanly.

No architecture-breaking requirements or new ADRs are required.

---

### TEST-1. Backend Unit Tests: Milestone Parser, Completion Marker Parser, Config, and DoD Evaluator

#### Description

Verify all pure-Go parsing, config resolution, commit-matching, and DoD decision logic in isolation with exhaustive edge-case coverage (covers [[agent-definition-of-done-3-be]] BE-1 and BE-2).

#### Files to change

- **`internal/artifact/milestones_test.go`** — new unit tests:
  1. `TestParsePlanMilestones_StandardPrefixes` — parses H2 and H3 headings with `BE-1`, `FE-2`, `TEST-3`, `M4` (with dot, em-dash, colon, or space separators).
  2. `TestParsePlanMilestones_IgnoresCodeFences` — headings inside `` ```markdown `` fenced blocks are ignored.
  3. `TestParsePlanMilestones_ManualExemptions` — detects `[manual]`, `(manual)` (case-insensitive), frontmatter `manual_milestones`, and `manual_milestones_approved`.
  4. `TestParsePlanMilestones_UnparseableFailSafe` — malformed YAML frontmatter sets `ParseFailed: true` (NFR-2).
  5. `TestAddFrontmatterListValue` — appends to `manual_milestones_approved` idempotently without disturbing other frontmatter fields or markdown body.
- **`internal/agent/dod_test.go`** — new unit tests:
  1. `TestParseCompletionMarker_CompleteAndPartial` — parses `KAOS-STATUS: complete`, `KAOS-STATUS: partial next=BE-7 reason="context budget reached"`, single-quoted and unquoted reasons, across Claude `type:result`, `agy` `event:result`, and plain stdout logs.
  2. `TestParseCompletionMarker_TakesLastOccurrence` — earlier prompt echo or reasoning mentioning `KAOS-STATUS:` is overridden by the final status line.
  3. `TestMatchMilestoneCommits_WordBoundary` — asserts `BE-1` does NOT falsely match commit `"BE-10: add cache"` or `"BE-14: deploy"`, while matching `"BE-1: init"`, `"[BE-1] init"`, and `"implement BE-1."`.
  4. `TestEvaluateDoD_AllDecisionMatrixCases`:
     - All automated milestones committed + `KAOS-STATUS: complete` → `complete`, `ShouldMarkDone: true`.
     - Missing commits + `KAOS-STATUS: partial` → `partial`, `ShouldMarkDone: false`, accurate `Completed`/`Remaining`.
     - Missing commits + `KAOS-STATUS: complete` → overridden to `partial`, `ShouldMarkDone: false`, `MarkerMismatch: true` (FR-2.3).
     - All commits present + `KAOS-STATUS: partial` → stays `partial`, `ShouldMarkDone: false` (FR-2.3).
     - Manual milestones excluded from automated check; automated complete → `complete`, `ShouldMarkDone: true`, manual IDs in `MilestonesManual` (FR-5.2).
     - Target artifact self-blocked (`status: blocked`) → `PreserveBlocked: true`, `ShouldMarkDone: false`.
     - Unparseable plan markdown → `partial`, `ShouldMarkDone: false` (NFR-2).
     - Non-milestone artifacts (`idea`, `requirement`, `doc`) with and without produced artifacts (FR-3.1).
     - QA runs with and without executed test commands / recorded outcomes (FR-3.2).
     - Legacy backward compatibility when `definition_of_done` is unconfigured and plan has no milestones (NFR-3).
- **`internal/config/config_test.go`** — extend with:
  1. `TestDefinitionOfDoneConfig_InheritanceAndDefaults` — project default, per-agent override, `max_auto_continues` default `0`, negative value validation failure.

#### Acceptance criteria

- [ ] All unit tests pass with `go test ./internal/artifact/... ./internal/agent/... ./internal/config/...`.
- [ ] Every branch of FR-1, FR-2, FR-3, FR-5, NFR-2, and NFR-3 is covered without external dependencies.

---

### TEST-2. Backend Unit Tests: SQLite Schema Persistence and Partial-Run Analytics

#### Description

Verify idempotent SQLite migrations, server-restart persistence of milestone columns, latest-progress overlay queries, and partial-run aggregation in analytics reports (covers [[agent-definition-of-done-3-be]] BE-3 and BE-7).

#### Files to change

- **`internal/index/index_agent_runs_test.go`** — extend with:
  1. `TestAgentRuns_DoDMigrationAndRestartPersistence` — open a legacy DB lacking the new columns, re-open with `index.Open`, insert and update a run with `completion_status: "partial"`, `milestones_total: 14`, `milestones_completed: ["BE-1",...,"BE-6"]`, `milestones_remaining: ["BE-7",...,"BE-14"]`, `milestones_manual: ["BE-14"]`, `auto_continue_count: 1`, close and reopen the DB, and assert every field matches verbatim.
  2. `TestLatestMilestoneProgressByTargetPath` — seed multiple runs for the same target path and verify the latest terminal run's progress is returned cleanly.
- **`internal/reports/agent_usage_test.go`** — extend with:
  1. `TestBuildAgentUsageReport_PartialRunRates` — seed a mix of `complete`, `partial`, `exempt`, and legacy (`NULL`) runs across 2 agents and 2 models (including auto-continued runs); assert `partial_count`, `partial_rate`, and `auto_continued_count` match expected values in `Overall`, `PerModel`, `PerAgent`, and time-series buckets, and verify zero-run windows report `0` (not `NaN`).

#### Acceptance criteria

- [ ] All tests pass with `go test ./internal/index/... ./internal/reports/...`.
- [ ] Legacy SQLite databases migrate with zero data loss and all milestone fields survive close/reopen.

---

### TEST-3. Backend Integration Tests: Milestone DoD End-to-End, Marker Overrides, Git Timing, and WebSocket Events

#### Description

End-to-end integration tests running real agent runs via `shell-stub` against a real temporary git repository, live HTTP server, SQLite index, and project WebSocket hub (covers [[agent-definition-of-done-3-be]] BE-2, BE-3, BE-4).

#### Files to change

- **`tests/integration/agent_dod_test.go`** — new integration test file (`//go:build integration`):
  1. `TestAgentDoD_PartialMilestones_StaysInDevelopment`
     - Create backend plan with `BE-1`..`BE-14`.
     - Run stub agent that commits `BE-1`..`BE-6` and emits `KAOS-STATUS: partial next=BE-7 reason="checkpoint"`.
     - Assert plan stays `in-development` (NOT `done`), run row has `completion_status == "partial"`, `milestones_total == 14`, `milestones_completed` has 6 items, `milestones_remaining` has 8 items.
     - Restart/reopen index and assert milestone data persists.
     - Assert `GET /api/p/{project}/artifacts` includes `milestone_progress` (`6/14`) on the plan.
  2. `TestAgentDoD_AllMilestonesCommitted_TransitionsToDone`
     - Create backend plan with `BE-1`..`BE-5`.
     - Run stub agent that commits each milestone (`BE-1`..`BE-5`) and emits `KAOS-STATUS: complete`.
     - Assert plan transitions to `done` and run row has `completion_status == "complete"`.
  3. `TestAgentDoD_MarkerOverride_CompleteClaimWithMissingCommits`
     - Create plan with `BE-1`..`BE-5`.
     - Stub agent commits only `BE-1`..`BE-2` yet prints `KAOS-STATUS: complete`.
     - Assert system overrides to `completion_status == "partial"`, plan remains `in-development`, `error_details.marker_mismatch == true`, and run log records the mismatch warning.
  4. `TestAgentDoD_MarkerPartialOverridesCommits`
     - Stub agent commits `BE-1`..`BE-3` (all milestones) yet prints `KAOS-STATUS: partial next=BE-3 reason="needs polish"`.
     - Assert plan remains `in-development` and `completion_status == "partial"`.
  5. `TestAgentDoD_ManualMilestonesExcludedFromDeveloperDone`
     - Plan has `BE-1`, `BE-2`, `### BE-3. Deploy to prod [manual]`, and frontmatter `manual_milestones: [BE-4]`.
     - Stub agent commits `BE-1` and `BE-2` and emits `KAOS-STATUS: complete`.
     - Assert plan transitions to `done`, `milestones_manual` contains `BE-3` and `BE-4`.
  6. `TestAgentDoD_CrossRunCommitAccumulation` (Resolved Question 1)
     - Run 1 commits `BE-1`..`BE-3` → plan stays `in-development`.
     - Run 2 commits `BE-4`..`BE-5` → Run 2 counts commits from both runs since `in-development` and transitions plan to `done`.
  7. `TestAgentDoD_NonMilestoneArtifactsAndQA`
     - Verify `requirements-analyst` producing no requirement artifact (and not blocking) marks run `partial` and does not mark idea `done`; producing valid requirement marks `complete`.
     - Verify `qa` run with no test command execution marks `partial` and does not reset test artifact to `approved`.
  8. `TestAgentDoD_WebSocketEvents`
     - Subscribe to project WS hub, execute a partial run, and assert both `agent.milestone_update` and `agent.finished` include `completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, and `milestones_manual`.
  9. `TestAgentDoD_GitCommitVerificationPerformance` (NFR-1)
     - Seed a temporary git repo with 200 commits and assert `CommitsSinceFull` + `EvaluateDoD` completes in under 500 ms.
  10. `TestAgentDoD_BackwardCompatibility_NoMilestonesNoConfig` (NFR-3)
      - Legacy plan without milestone headings and no `definition_of_done` block with `done_on_success: true` still transitions to `done` on clean exit.
  11. `TestAgentDoD_NFR4_AutoCommitBeforeEvaluation`
      - Stub agent edits a file without running `git commit` itself; verify auto-commit executes cleanly before DoD evaluates git state.

#### Acceptance criteria

- [ ] All tests pass with `go test -tags integration ./tests/integration/ -run TestAgentDoD`.
- [ ] All timing assertions pass reliably without flakiness.

---

### TEST-4. Backend Integration Tests: Auto-Continue Dispatcher, Loop Guard, and Resume API

#### Description

Verify automated continuation re-queueing, the zero-progress loop guard, attempt budget exhaustion, and one-click resume HTTP endpoints (covers [[agent-definition-of-done-3-be]] BE-5).

#### Files to change

- **`tests/integration/agent_dod_autocontinue_test.go`** — new integration test file (`//go:build integration`):
  1. `TestAutoContinue_ProgressAdvancesAndCompletes`
     - Configure `definition_of_done: { milestones: true, completion_marker: true, max_auto_continues: 2 }`.
     - Enqueue a plan (`BE-1`..`BE-4`). Stub script commits `BE-1`..`BE-2` on run 1 (exits `partial`), receives `RESUME INSTRUCTION: ... Resume implementation at milestone BE-3` on run 2, commits `BE-3`..`BE-4`, and exits `complete`.
     - Assert 2 runs executed, run 2 received the exact resume preamble and had `auto_continue_count == 1`, and the plan transitioned to `done`.
  2. `TestAutoContinue_ZeroProgressGuardAbortsLoop`
     - Configure `max_auto_continues: 3`.
     - Stub script commits `BE-1` on run 1 (`partial`), then on run 2 makes **zero** git commits and **zero** new milestones (`partial`).
     - Assert auto-continue aborts immediately (no run 3 is enqueued), `agent.auto_continue_stalled` WS event is broadcast, a feed event is recorded, and plan stays `in-development`.
  3. `TestAutoContinue_MaxBudgetExhausted`
     - Configure `max_auto_continues: 1`.
     - Stub script commits 1 milestone per run on a 5-milestone plan.
     - Assert exactly 2 runs execute (initial + 1 auto-continue), no 3rd run is queued, `agent.auto_continue_exhausted` WS event + feed event are emitted, and plan remains `in-development`.
  4. `TestResumeAPI_DispatchesInDevelopmentPlan`
     - Leave a plan in `in-development` with partial milestones.
     - `POST /api/queue` with `resume_prompt: "RESUME INSTRUCTION: ..."` → assert 201 and dispatcher runs the job (not skipped despite `status != "approved"`), passing `resume_prompt` into the agent prompt.
     - `POST /api/p/{project}/agents/{name}/run` with `resume_prompt` → assert 202 and prompt contains the preamble.

#### Acceptance criteria

- [ ] All tests pass with `go test -tags integration ./tests/integration/ -run 'TestAutoContinue|TestResumeAPI'`.
- [ ] Zero-progress loop guard deterministically prevents runaway re-enqueueing.

---

### TEST-5. Backend Integration Tests: Manual Milestone Sign-Off and Parent Requirement / Release Gating

#### Description

Verify Resolved Question 2: approver sign-off of manual milestones persists to disk/git, enforces RBAC and path sandboxing, and gates parent requirement completion and release packaging (covers [[agent-definition-of-done-3-be]] BE-6).

#### Files to change

- **`tests/integration/agent_dod_manual_gate_test.go`** — new integration test file (`//go:build integration`):
  1. `TestManualMilestoneGate_BlocksParentRequirementDone`
     - Create a lineage with a `requirement` (`in-qa` or `approved`) and a child `plan-backend` (`done`) containing `### BE-3. Deploy on sif [manual]`.
     - Attempt `POST .../transition` on the requirement to `done` → assert `409 Conflict` with `code: "manual_milestones_pending"` and `pending_manual_milestones` containing `BE-3`.
     - Call `GET /api/p/{project}/status-check?lineage=...` → assert `can_advance: false` and `blocked_reason` mentions `BE-3`.
  2. `TestManualMilestoneGate_BlocksReleasePackaging`
     - Assign the requirement to a release. Attempt `PUT /api/p/{project}/releases/{id}` setting `status: "released"` → assert `409 Conflict` (`manual_milestones_pending`).
  3. `TestApproveManualMilestone_RoleEnforcementAndSandbox`
     - Non-approver role (`analyst` or `backend-developer`) calling `POST .../manual-milestones/BE-3/approve` → assert `403 Forbidden`.
     - Path traversal attempt (`../../etc/passwd`) → assert `400` / rejected by sandbox.
  4. `TestApproveManualMilestone_UnblocksRequirementAndRelease`
     - Approver calls `POST .../manual-milestones/BE-3/approve` → assert `200 OK`, disk frontmatter now includes `manual_milestones_approved: [BE-3]`, git commit recorded, and index updated.
     - Retry requirement transition to `done` and release transition to `released` → both now succeed (`200 OK`).

#### Acceptance criteria

- [ ] All tests pass with `go test -tags integration ./tests/integration/ -run 'TestManualMilestoneGate|TestApproveManualMilestone'`.
- [ ] Disk frontmatter remains the authoritative record across index rebuilds.

---

### TEST-6. Frontend Unit & Integration Tests: MilestoneProgress, RunDetailModal, Artifact Views, Config Form, and Reports

#### Description

Vitest + Vue Test Utils tests covering every frontend component, Pinia store handler, and report column delivered in [[agent-definition-of-done-4-fe]] FE-1 through FE-6.

#### Files to change

- **`tests/web/MilestoneProgress.test.ts`** — new test file:
  1. `compresses contiguous milestone IDs into ranges and formats summary text` (`BE-1..BE-6`, `BE-7..BE-14`).
  2. `builds canonical FR-4.2 resume prompt` (`RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-6]. Resume implementation at milestone BE-7. Remaining milestones: [BE-7..BE-14].`).
  3. `renders green completed badges, amber remaining badges, and grey manual badges labelled Left for human execution`.
  4. `renders completion marker mismatch warning when markerMismatch is true`.
  5. `renders auto-continue count pill when autoContinueCount > 0`.
  6. `sets accessible progressbar ARIA attributes`.
- **`tests/web/RunDetailModal.dod.test.ts`** — new test file:
  1. `displays MilestoneProgress for partial run with completed, remaining, and manual milestones`.
  2. `updates milestone progress live on agent.milestone_update and agent.finished WebSocket events in agentsStore`.
  3. `shows marker mismatch banner when error_details.marker_mismatch is true`.
  4. `hides MilestoneProgress for legacy runs with no milestone data`.
- **`tests/web/KanbanCard.dod.test.ts`** — new test file:
  1. `displays amber partial progress pill (6/14 milestones) for in-development plans with partial runs`.
  2. `hides partial progress pill when plan status is done or completion_status is complete`.
- **`tests/web/ResumeAgentButton.test.ts`** — new test file:
  1. `enqueues agent with generated resume_prompt on click for in-development partial plan`.
  2. `disables button when user lacks agent role or job is already queued`.
  3. `hides button when plan has no remaining automated milestones`.
  4. `manual milestone check-off button calls approveManualMilestone for approver role and is hidden for non-approvers`.
- **`tests/web/AgentConfigForm.dod.test.ts`** — new test file:
  1. `loads and saves definition_of_done fields without stripping unrelated agent config keys`.
- **`tests/web/ReportsView.dod.test.ts`** — new test file:
  1. `SummaryTiles renders overall partial run rate and dash when run_count is 0`.
  2. `PerModelTable renders sortable Partial runs and Partial % columns and includes them in CSV export`.
  3. `PerAgentTable renders per-agent partial run rates, auto-continued counts, and sorts by Partial %`.

#### Acceptance criteria

- [ ] All new and existing frontend tests pass with `cd tests/web && pnpm test` and `cd web && pnpm test`.
- [ ] Companion test artifact `lifecycle/tests/agent-definition-of-done-6-test.md` (type: `test`, lineage: `agent-definition-of-done`, parent: `lifecycle/test-plans/agent-definition-of-done-5-test.md`) is created when this test plan is implemented, summarising all test files and coverage.
