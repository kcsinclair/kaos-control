---
title: "Tests: Agent Definition of Done"
type: test
status: approved
lineage: agent-definition-of-done
parent: lifecycle/test-plans/agent-definition-of-done-5-test.md
created: "2026-12-19T09:26:00Z"
release: KC-Release6
labels:
  - agent
  - reliability
  - test
---

# Tests: Agent Definition of Done

Comprehensive backend unit, backend integration, and frontend Vitest test suites verifying the Agent Definition of Done implementation ([[agent-definition-of-done-3-be]] and [[agent-definition-of-done-4-fe]]) against [[agent-definition-of-done-2]] and [[agent-definition-of-done-5-test]].

All tests execute hermetically with `CGO_ENABLED=0`, temporary SQLite databases, temporary local git repositories, and deterministic stubs (`shell-stub` and fake `claude` CLI scripts) — zero external network calls and zero live LLM API calls.

---

## TEST-1 — Backend Unit Tests: Milestone Parser, Completion Marker, Config & DoD Evaluator

- **Test file**: `tests/dod/dod_unit_test.go` (complementing existing package-internal tests in `internal/artifact/dod_frontmatter_test.go`, `internal/agent/dod_test.go`, and `internal/config/dod_test.go`)
- **Command**: `go test -v ./tests/dod/... ./internal/artifact/... ./internal/agent/... ./internal/config/...`

| Function | Scenarios Covered |
|---|---|
| `TestParsePlanMilestones_StandardPrefixes` | Parses H2/H3 `BE-*`, `FE-*`, `TEST-*`, `M*` headings with dot, em-dash, colon, and space separators |
| `TestParsePlanMilestones_IgnoresCodeFences` | Ignores headings inside backtick and tilde fenced code blocks |
| `TestParsePlanMilestones_ManualExemptions` | Detects `[manual]`, `(manual)` (case-insensitive), `manual_milestones`, and `manual_milestones_approved` frontmatter |
| `TestParsePlanMilestones_UnparseableFailSafe` | Sets `ParseFailed: true` on malformed YAML frontmatter (NFR-2) |
| `TestAddFrontmatterListValue_Idempotent` | Appends to `manual_milestones_approved` idempotently without disturbing other frontmatter fields or body |
| `TestParseCompletionMarker_CompleteAndPartial` | Parses `KAOS-STATUS: complete` and `partial` (double-quoted, single-quoted, unquoted reasons) across Claude `type:result`, `agy` `event:result`, and plain stdout logs, with secret redaction (`[[secrets-handling]]`) |
| `TestParseCompletionMarker_TakesLastOccurrence` | Ignores prompt echo frames and takes the final `KAOS-STATUS:` line |
| `TestMatchMilestoneCommits_WordBoundary` | Asserts `BE-1` never matches `BE-10`/`BE-14` while matching `BE-1:`, `[BE-2]`, and `BE-3.` |
| `TestEvaluateDoD_AllDecisionMatrixCases` | Covers all automated+complete, missing+partial, marker mismatch override, partial marker overriding commits, manual exclusions, self-blocked preservation, unparseable fail-safe, non-milestone artifacts (`idea`, `requirement`, `doc`), QA runs, and NFR-3 legacy fallback |
| `TestDefinitionOfDoneConfig_InheritanceAndDefaults` | Project default inheritance, per-agent override, default `max_auto_continues: 0`, negative value rejection |

---

## TEST-2 — Backend Unit Tests: SQLite Persistence & Partial-Run Analytics

- **Test file**: `tests/dod/dod_persistence_reports_test.go` (complementing `internal/index/dod_index_test.go` and `internal/reports/dod_usage_test.go`)
- **Command**: `go test -v ./tests/dod/... ./internal/index/... ./internal/reports/...`

| Function | Scenarios Covered |
|---|---|
| `TestAgentRuns_DoDMigrationAndRestartPersistence` | Opens a legacy SQLite DB lacking DoD columns, migrates with zero data loss, stores 14-milestone partial run (`completed`, `remaining`, `manual`, `auto_continue_count`), closes/reopens, and verifies verbatim persistence |
| `TestLatestMilestoneProgressByTargetPath` | Verifies latest terminal run progress is returned and active `running` runs do not shadow it |
| `TestBuildAgentUsageReport_PartialRunRates` | Seeds `complete`, `partial`, `exempt`, and legacy (`NULL`) runs across 2 agents and 2 models; verifies `partial_count`, `partial_rate`, `auto_continued_count` across `Overall`, `PerModel`, `PerAgent`, and time-series buckets; verifies zero-run windows report `0` (not `NaN`) |

---

## TEST-3 — Backend Integration Tests: Milestone DoD, Marker Overrides, Git Timing & WebSocket Events

- **Test file**: `tests/integration/agent_dod_test.go` (`//go:build integration`)
- **Command**: `go test -v -tags integration ./tests/integration/ -run TestAgentDoD`

| Function | Scenarios Covered |
|---|---|
| `TestAgentDoD_PartialMilestones_StaysInDevelopment` | 14-milestone plan with 6 committed stays `in-development`, persists DoD fields across index reopen, and exposes `milestone_progress` (`6/14`) on `GET /api/p/{project}/artifacts` |
| `TestAgentDoD_AllMilestonesCommitted_TransitionsToDone` | 5-milestone plan with all commits + `KAOS-STATUS: complete` transitions to `done` |
| `TestAgentDoD_MarkerOverride_CompleteClaimWithMissingCommits` | False `KAOS-STATUS: complete` with missing commits overridden to `partial`, plan stays `in-development`, `error_details.marker_mismatch == true`, and `# dod_warning:` logged |
| `TestAgentDoD_MarkerPartialOverridesCommits` | Explicit `KAOS-STATUS: partial` with all commits present keeps plan `in-development` and run `partial` |
| `TestAgentDoD_ManualMilestonesExcludedFromDeveloperDone` | `[manual]` heading + frontmatter `manual_milestones` excluded from automated check; plan transitions to `done` with `milestones_manual` recorded |
| `TestAgentDoD_CrossRunCommitAccumulation` | Run 1 commits `BE-1..BE-3` (partial), Run 2 commits `BE-4..BE-5` and accumulates across runs to transition to `done` |
| `TestAgentDoD_NonMilestoneArtifactsAndQA` | Verifies `requirements-analyst` partial/complete gating on requirement creation and `qa` partial gating when no test command ran |
| `TestAgentDoD_WebSocketEvents` | Verifies both `agent.milestone_update` and `agent.finished` include all DoD milestone fields |
| `TestAgentDoD_GitCommitVerificationPerformance` | NFR-1: 200-commit git repo `CommitsSinceFull` + `EvaluateDoD` completes under 500 ms |
| `TestAgentDoD_BackwardCompatibility_NoMilestonesNoConfig` | NFR-3: unconfigured legacy plan without milestones still transitions to `done` on clean exit |
| `TestAgentDoD_NFR4_AutoCommitBeforeEvaluation` | Dirty file inside `allowed_write_paths` is auto-committed before DoD evaluation and counted as forward progress |

---

## TEST-4 — Backend Integration Tests: Auto-Continue Dispatcher, Loop Guard & Resume API

- **Test file**: `tests/integration/agent_dod_autocontinue_test.go` (`//go:build integration`)
- **Command**: `go test -v -tags integration ./tests/integration/ -run 'TestAutoContinue|TestResumeAPI'`

| Function | Scenarios Covered |
|---|---|
| `TestAutoContinue_ProgressAdvancesAndCompletes` | 4-milestone plan completes across 2 runs (`auto_continue_count == 1`), verifies run 2 received exact canonical `RESUME INSTRUCTION:` preamble, plan transitions to `done` |
| `TestAutoContinue_ZeroProgressGuardAbortsLoop` | Run 2 with zero git commits and zero new milestones aborts immediately (no run 3), broadcasts `agent.auto_continue_stalled`, records `agent_stalled` feed event, keeps plan `in-development` |
| `TestAutoContinue_MaxBudgetExhausted` | `max_auto_continues: 1` executes exactly 2 runs, emits `agent.auto_continue_exhausted` + feed event, keeps plan `in-development` |
| `TestResumeAPI_DispatchesInDevelopmentPlan` | Verifies both `POST /api/queue` (201, not skipped despite `in-development`) and `POST /api/p/{project}/agents/{name}/run` (202) dispatch and pass `resume_prompt` into the agent prompt |

---

## TEST-5 — Backend Integration Tests: Manual Milestone Sign-Off & Parent / Release Gating

- **Test file**: `tests/integration/agent_dod_manual_gate_test.go` (`//go:build integration`)
- **Command**: `go test -v -tags integration ./tests/integration/ -run 'TestManualMilestoneGate|TestApproveManualMilestone'`

| Function | Scenarios Covered |
|---|---|
| `TestManualMilestoneGate_BlocksParentRequirementDone` | Blocks requirement transition to `done` with `409 manual_milestones_pending` (`BE-3`) and marks `status-check` `can_advance: false` |
| `TestManualMilestoneGate_BlocksReleasePackaging` | Blocks release transition to `shipped` with `409 manual_milestones_pending` |
| `TestApproveManualMilestone_RoleEnforcementAndSandbox` | Enforces `403 Forbidden` for non-approver role (`backend-developer`), rejects `../../etc/passwd` traversal, and rejects escaping symlinks with `400 invalid_path` (`[[filesystem-sandboxing]]`) |
| `TestApproveManualMilestone_UnblocksRequirementAndRelease` | Approver sign-off updates disk frontmatter (`manual_milestones_approved: [BE-3]`), records git commit, survives full SQLite index rebuild from disk (`[[index-is-a-cache]]`), and unblocks both requirement `done` and release `shipped` |

---

## TEST-6 — Frontend Unit & Integration Tests (Vitest + Vue Test Utils)

- **Command**: `cd tests/web && pnpm test` (plus `cd tests/web && pnpm run lint`)

| File | Scenarios Covered |
|---|---|
| `tests/web/MilestoneProgress.test.ts` | Range compression (`BE-1..BE-6`), summary formatting, canonical FR-4.2 `buildResumePrompt`, completed/remaining/manual badges (`Left for human execution`), `markerMismatch` alert, `autoContinueCount` pill, progressbar ARIA attributes |
| `tests/web/RunDetailModal.dod.test.ts` | Partial run `MilestoneProgress` rendering, live `agent.milestone_update` + `agent.finished` WS store updates, `marker_mismatch` banner, hidden for legacy runs |
| `tests/web/KanbanCard.dod.test.ts` | Amber `6/14 milestones` pill on `in-development` partial plans; hidden for `done` or `complete` plans |
| `tests/web/ResumeAgentButton.test.ts` | One-click enqueue with generated `resume_prompt`, role-based disabled state, queued-badge deduplication, hidden when no remaining milestones, approver-only manual milestone check-off calling `approveManualMilestone` |
| `tests/web/AgentConfigForm.dod.test.ts` | Loads and saves `definition_of_done` fields while preserving unrelated agent config keys |
| `tests/web/ReportsView.dod.test.ts` | `SummaryTiles` partial run rate + zero-run dash, `PerModelTable` sortable `Partial runs`/`Partial %` columns + CSV export, `PerAgentTable` per-agent partial rates, auto-continued counts, and sorting |
| `tests/web/SummaryTiles.test.ts` | Updated existing tile count and label assertions for the new `Partial run rate` summary tile (7 tiles) |
| `tests/web/PerModelTable.test.ts` | Updated existing sort-toggle assertion to click the accessible `button.th-sort-btn` inside `th.sortable-th` |
