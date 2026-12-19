---
title: "Backend Plan: Agent Definition of Done"
type: plan-backend
status: in-development
lineage: agent-definition-of-done
parent: lifecycle/requirements/agent-definition-of-done-2.md
created: "2026-12-19T03:05:00Z"
release: KC-Release6
---

# Backend Plan: Agent Definition of Done

Implements automated Definition of Done (DoD) verification in the agent supervisor, milestone heading and completion-marker parsing, git commit verification, persistent run milestone tracking, safe auto-continue re-queueing with a zero-progress guard, approver sign-off and parent/release gating for manual milestones, and partial-run analytics aggregation as specified in [[agent-definition-of-done-2]].

Cross-linked plans:
- Requirement: [[agent-definition-of-done-2]]
- Frontend plan: [[agent-definition-of-done-4-fe]]
- Test plan: [[agent-definition-of-done-5-test]]
- Related lineages: [[agent-completion-status-detail]], [[agent-rate-limit-queue]], [[agent-run-summary-panel]], [[mcp-interface]].

## Architecture Conformance

All work conforms to `lifecycle/architecture/architecture-summary.md`, `modular-monolith.md`, and `go-vue.md`:

- **Single self-contained binary** ([[adr-0003-pure-go-sqlite-index]], [[adr-0004-embedded-spa-single-binary]]): All DoD evaluation, milestone/marker parsing, git log verification, queue auto-continuation, and analytics aggregation are pure Go inside existing packages (`internal/config`, `internal/artifact`, `internal/git`, `internal/index`, `internal/agent`, `internal/queue`, `internal/workflow`, `internal/reports`, `internal/http`). No cgo, external database, or external worker service is introduced.
- **Local filesystem is the source of truth; index is a cache** ([[index-is-a-cache]]): Milestone definitions (`### BE-1. ...`, `[manual]`), frontmatter `manual_milestones`, and approver sign-offs (`manual_milestones_approved`) live in the markdown artifacts under `lifecycle/` and are written to disk first, re-indexed synchronously, and committed to git. Run-level DoD outcomes are persisted in `agent_runs` (which already survives schema rebuilds), and commit evidence is verified directly against the local git repository.
- **Sandboxed filesystem access** ([[filesystem-sandboxing]]): Every artifact path read or modified during DoD evaluation, manual-milestone approval, and parent/release gating resolves through `internal/sandbox.Resolve`, failing closed on traversal or escape attempts.
- **Secrets handling & mediated permissions** ([[secrets-handling]], [[adr-0006-mediated-agent-driver-permission-model]]): Completion marker parsing and `error_details` diagnostics run through `maskSecretsInText` before persistence or broadcast; `definition_of_done` contains only non-secret policy settings and is safe to expose on `GET /agents`.
- **Schema compatibility with [[mcp-interface]]**: All new columns on `agent_runs` and `jobs` use idempotent `ALTER TABLE ... ADD COLUMN` statements matching the exact column names (`completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, `auto_continue_count`) so either feature can land in any order without conflict.

No architecture-breaking requirements or new ADRs are required.

---

### BE-1. Definition of Done Configuration and Frontmatter Extensions (`internal/config`, `internal/artifact`, `internal/http`)

#### Description

Add structured configuration for `definition_of_done` at both project and per-agent scopes, extend artifact frontmatter for manual milestone declarations and approver sign-offs, and expose the non-secret policy on the agent summary API:

1. **Definition of Done config (`internal/config/config.go`):**
   - Add `DefinitionOfDoneConfig`:
     ```go
     type DefinitionOfDoneConfig struct {
         Milestones       *bool `yaml:"milestones,omitempty" json:"milestones,omitempty"`
         CompletionMarker *bool `yaml:"completion_marker,omitempty" json:"completion_marker,omitempty"`
         MaxAutoContinues *int  `yaml:"max_auto_continues,omitempty" json:"max_auto_continues,omitempty"`
     }
     ```
   - Add `DefinitionOfDone *DefinitionOfDoneConfig` (`yaml:"definition_of_done,omitempty" json:"definition_of_done,omitempty"`) to `config.Project`, `config.AgentConfig`, and `agentConfigRaw` (copying it in `AgentConfig.UnmarshalYAML`).
   - Add `EffectiveDefinitionOfDone(proj *Project, ag AgentConfig) ResolvedDefinitionOfDone` resolving per-agent overrides over project defaults, returning:
     - `Configured bool` — true when either project or agent explicitly declared a `definition_of_done` block (used for NFR-3 backward-compatibility fallback).
     - `Milestones bool` — defaults to `true`.
     - `CompletionMarker bool` — defaults to `true`.
     - `MaxAutoContinues int` — defaults to `0` (disabled per FR-4.1).
   - Validate in `ValidateProject` / config load that `max_auto_continues >= 0` (reject negative values with a clear validation error).
2. **Manual milestone frontmatter fields (`internal/artifact/artifact.go`):**
   - Extend `artifact.Frontmatter` with:
     ```go
     ManualMilestones         []string `yaml:"manual_milestones,omitempty" json:"manual_milestones,omitempty"`
     ManualMilestonesApproved []string `yaml:"manual_milestones_approved,omitempty" json:"manual_milestones_approved,omitempty"`
     ```
   - Add helper `AddFrontmatterListValue(raw []byte, key, value string) ([]byte, bool, error)` (or equivalent YAML-safe frontmatter updater) to append an approved milestone ID to `manual_milestones_approved` cleanly without corrupting other frontmatter fields or body content.
3. **API exposure (`internal/http/agents.go`):**
   - Add non-secret `DefinitionOfDone *config.DefinitionOfDoneConfig` (`json:"definition_of_done,omitempty"`) to `agentSummary` in `handleListAgents` (consumed by [[agent-definition-of-done-4-fe]] FE-1 and FE-5).

#### Files to change

- **`internal/config/config.go`** — Add `DefinitionOfDoneConfig`, `ResolvedDefinitionOfDone`, `EffectiveDefinitionOfDone`, wire into `Project`, `AgentConfig`, `agentConfigRaw`, `UnmarshalYAML`, and validation.
- **`internal/artifact/artifact.go`** — Add `ManualMilestones` and `ManualMilestonesApproved` to `Frontmatter`; add frontmatter list update helper.
- **`internal/http/agents.go`** — Expose `definition_of_done` on `agentSummary`.

#### Acceptance criteria

- [ ] `lifecycle/config.yaml` parses `definition_of_done` at both project root and per-agent level, with per-agent values overriding project defaults.
- [ ] Unspecified `max_auto_continues` defaults to `0`; negative values fail validation.
- [ ] `artifact.Parse` extracts `manual_milestones` and `manual_milestones_approved` from YAML frontmatter without affecting existing fields.
- [ ] `GET /api/p/{project}/agents` includes `definition_of_done` when configured and never leaks secret fields.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/config/... ./internal/artifact/...` pass.

---

### BE-2. Milestone Parser, Completion Marker Parser, Git Commit Verifier, and DoD Evaluator (`internal/git`, `internal/agent`)

#### Description

Build the deterministic, pure-Go Definition of Done evaluation engine and fast git commit lookup helpers:

1. **Git commit verification helpers (`internal/git/git.go`):**
   - Add `CommitsSinceFull(since time.Time) ([]*CommitInfo, error)` returning commits reachable from `HEAD` authored at or after `since` with their **full** commit messages (not truncated to the first line, since milestone references may appear in the subject or body). Implement a native `git log --since=... --format=...` fast path with `go-git` fallback (mirroring `FirstCommitDate`) so verification completes well under 500 ms on normal plan lineages (NFR-1).
   - Add `HeadSHA() (string, error)` returning the current `HEAD` commit hash (used for the FR-4.2 zero-progress guard).
   - Add `FirstInDevelopmentTime(relPath string) (time.Time, error)` scanning the commit history of `relPath` for the earliest commit transitioning the artifact to `in-development` (e.g., commit messages containing `→ in-development` or `-> in-development`), falling back to `FirstCommitDate(relPath)`. This implements Resolved Question 1: counting all commits on the lineage branch since the plan entered `in-development`.
2. **Plan milestone parser (`internal/agent/dod.go` — new file):**
   - Define `Milestone` (`ID`, `Title`, `Manual bool`, `Approved bool`) and `ParsedMilestones` (`All`, `Automated`, `Manual`, `ParseFailed bool`, `ParseError string`).
   - Parse H2 and H3 markdown headings matching `^#{2,3}\s+(BE-\d+|FE-\d+|TEST-\d+|M\d+)\.?(?:\s+|[—:\-]\s*)(.*)$` (skipping fenced code blocks so example headings inside `` ```markdown `` blocks are never miscounted as plan milestones).
   - Mark a milestone `Manual = true` when either:
     - Its heading title contains `[manual]` or `(manual)` (case-insensitive), OR
     - Its ID appears in `fm.ManualMilestones` (case-insensitive match, normalised to uppercase ID).
   - Mark `Approved = true` when its ID appears in `fm.ManualMilestonesApproved`.
   - Deduplicate by ID preserving document order.
   - **NFR-2 fail-safe**: if reading the file fails or `parsed.ParseErrs` reports malformed frontmatter/syntax, set `ParseFailed = true` with a diagnostic message so the evaluator never transitions the artifact to `done`.
3. **Completion status marker parser (`internal/agent/dod.go`):**
   - Define `CompletionMarker` (`Found bool`, `Status string` — `"complete"` | `"partial"`, `Next string`, `Reason string`, `RawLine string`).
   - Scan both the terminal result text (`RunResult.Result` from `ParseRunResult`, covering Claude `type:result`, `gemini-cli` `event:result`, and `openai-compatible` assistant output) and the raw run stdout log for lines matching:
     - `KAOS-STATUS:\s*complete\b`
     - `KAOS-STATUS:\s*partial(?:\s+next=([^\s]+))?(?:\s+reason=(?:"([^"]*)"|'([^']*)'|(.+)))?`
   - Select the **last** matching directive outside prompt echo lines so quoting the protocol earlier in reasoning does not shadow the final declaration.
4. **Milestone commit matcher & unified DoD evaluator (`internal/agent/dod.go`):**
   - Define `DoDEvaluation`:
     ```go
     type DoDEvaluation struct {
         CompletionStatus    string   // "complete" | "partial" | "exempt"
         ShouldMarkDone      bool
         PreserveBlocked     bool
         MilestonesTotal     int
         MilestonesCompleted []string
         MilestonesRemaining []string
         MilestonesManual    []string
         Marker              CompletionMarker
         MarkerMismatch      bool   // true when agent claimed complete but commits are missing
         NextMilestone       string // first remaining automated milestone (or marker.Next)
         Reason              string // human-readable explanation
     }
     ```
   - Match each non-manual milestone ID against collected commit messages using a word-boundary regex `(?i)(?:^|[^A-Z0-9])<ID>(?:[^A-Z0-9]|$)` (so `BE-1` does NOT match `BE-10` or `BE-14`, while matching `BE-1`, `[BE-1]`, `BE-1.`, `BE-1:`).
   - Implement exact decision rules:
     - **Self-blocked guard**: if the target artifact on disk now has `status: blocked` (agent wrote `## Open Questions` and self-blocked), set `PreserveBlocked = true`, `ShouldMarkDone = false`, `CompletionStatus = "exempt"` so DoD never clobbers a blocked artifact back to `in-development`.
     - **Milestone-bearing artifacts (`plan-backend`, `plan-frontend`, `plan-test`)** (FR-1, FR-2, FR-5, NFR-2, NFR-3):
       - If `ParseFailed`: `CompletionStatus = "partial"`, `ShouldMarkDone = false`, `Reason = "unparseable plan markdown"`.
       - If no milestones found: if `cfg.Configured && cfg.Milestones` (or marker is explicitly `partial`), default to `partial` (FR-2.3); if `!cfg.Configured` and no marker, preserve legacy `DoneOnSuccess` behaviour (`CompletionStatus = "exempt"`, `ShouldMarkDone = doneOnSuccess`, NFR-3).
       - If any automated milestone lacks a matching commit: `CompletionStatus = "partial"`, `ShouldMarkDone = false`. If `Marker.Found && Marker.Status == "complete"`, set `MarkerMismatch = true` (FR-2.3: system verification overrides agent self-reporting).
       - If all automated milestones have matching commits:
         - If `cfg.CompletionMarker && Marker.Found && Marker.Status == "partial"`: `CompletionStatus = "partial"`, `ShouldMarkDone = false` (FR-2.3: agent explicitly signalled partial).
         - Otherwise: `CompletionStatus = "complete"`, `ShouldMarkDone = doneOnSuccess`. Manual milestones are recorded in `MilestonesManual` (`manual_pending`) and do NOT block `ShouldMarkDone` (FR-5.2).
     - **Non-milestone artifacts (`idea`, `requirement`, `doc`, etc.)** (FR-3.1):
       - Verify expected output artifact(s) were created/updated within `allowed_write_paths` and indexed with zero `ParseErrs`:
         - `idea` → at least one `type: requirement` artifact in the lineage.
         - `requirement` → all `required_plans["requirement"]` (or default `plan-backend`, `plan-frontend`, `plan-test`) present in the lineage.
         - `doc` → at least one file produced within `allowed_write_paths` (e.g. `docs/`, `lifecycle/docs/`, `lifecycle/features/`) with zero parse errors.
       - Respect `KAOS-STATUS: partial` override; if expected output is missing and artifact is not `blocked`, return `CompletionStatus = "partial"`, `ShouldMarkDone = false`.
       - When `!cfg.Configured` and `done_on_success == false` (e.g. analyst agents that don't flip source status), still record `completion_status` (`complete` vs `partial`) for observability without breaking existing status transitions (NFR-3).
     - **QA runs (`test` artifact / `qa` role)** (FR-3.2):
       - Verify at least one test execution command ran (from run log `tool_use` bash events or `testrunner` summary) AND an outcome was recorded (clean pass result or defect artifact(s) created in `lifecycle/defects/`). If neither occurred or marker says `partial`, mark `CompletionStatus = "partial"` and do not reset the test artifact to `approved`.

#### Files to change

- **`internal/git/git.go`** — Add `HeadSHA()`, `CommitsSinceFull(since time.Time)`, and `FirstInDevelopmentTime(relPath string)`.
- **`internal/agent/dod.go`** — New file implementing `ParsePlanMilestones`, `ParseCompletionMarker`, `MatchMilestoneCommits`, `BuildResumePrompt`, and `EvaluateDoD`.

#### Acceptance criteria

- [ ] `ParsePlanMilestones` extracts `BE-N`, `FE-N`, `TEST-N`, `M\d+` from H2/H3 headings, ignores headings inside fenced code blocks, flags `[manual]`/`(manual)` and frontmatter `manual_milestones`, and returns `ParseFailed: true` on malformed frontmatter.
- [ ] `MatchMilestoneCommits` uses word boundaries so `BE-1` does not match `BE-10`, and matches `BE-3`, `[BE-3]`, `BE-3.`, `BE-3:`.
- [ ] `ParseCompletionMarker` parses `KAOS-STATUS: complete` and `KAOS-STATUS: partial next=... reason="..."` across Claude, Gemini CLI (`agy`), and OpenAI-compatible logs, taking the final occurrence.
- [ ] `EvaluateDoD` enforces system verification authority over agent self-reporting, preserves `blocked` status, excludes manual milestones from blocking developer `done`, and handles non-milestone + QA artifacts.
- [ ] `CommitsSinceFull` completes in < 500 ms on a 200-commit repository.
- [ ] `go build ./...` and `go vet ./...` pass.

---

### BE-3. SQLite `agent_runs` Schema Extension and Artifact Progress Overlay (`internal/index`, `internal/http`)

#### Description

Persist DoD and milestone outcomes in `agent_runs` so they survive server restarts (FR-6.1), and expose lightweight latest-run milestone progress on artifact listings and detail responses for Kanban cards and artifact views (FR-6.3):

1. **Idempotent `agent_runs` migrations (`internal/index/index.go`):**
   - In `ensureAgentRunsTable()`, append idempotent `ALTER TABLE agent_runs ADD COLUMN` statements (ignoring duplicate-column errors per existing convention):
     - `completion_status TEXT`
     - `milestones_total INTEGER`
     - `milestones_completed TEXT` (JSON array of strings)
     - `milestones_remaining TEXT` (JSON array of strings)
     - `milestones_manual TEXT` (JSON array of strings)
     - `auto_continue_count INTEGER DEFAULT 0`
   - Extend `AgentRunRow`:
     ```go
     CompletionStatus    *string  `json:"completion_status,omitempty"`
     MilestonesTotal     *int     `json:"milestones_total,omitempty"`
     MilestonesCompleted []string `json:"milestones_completed,omitempty"`
     MilestonesRemaining []string `json:"milestones_remaining,omitempty"`
     MilestonesManual    []string `json:"milestones_manual,omitempty"`
     AutoContinueCount   int      `json:"auto_continue_count"`
     ```
   - Update `InsertAgentRun`, `UpdateAgentRun`, `GetAgentRun`, `ListAgentRuns`, `ListAgentRunsByTargetPath`, `scanAgentRun`, and `scanAgentRunRow` to read/write these columns cleanly (handling SQL `NULL` on legacy rows).
   - Add `LatestMilestoneProgressByTargetPath() (map[string]*MilestoneProgressSummary, error)` querying the latest terminal run per `target_path` that has `milestones_total > 0` or `completion_status IS NOT NULL`, returning:
     ```go
     type MilestoneProgressSummary struct {
         LastRunID           string   `json:"last_run_id"`
         AgentName           string   `json:"agent_name"`
         CompletionStatus    string   `json:"completion_status"`
         MilestonesTotal     int      `json:"milestones_total"`
         MilestonesCompleted []string `json:"milestones_completed"`
         MilestonesRemaining []string `json:"milestones_remaining"`
         MilestonesManual    []string `json:"milestones_manual,omitempty"`
         AutoContinueCount   int      `json:"auto_continue_count"`
     }
     ```
   - Add `MilestoneProgress *MilestoneProgressSummary` (`json:"milestone_progress,omitempty"`) to `index.ArtifactRow` (ephemeral response overlay, matching `AgentRunCount` and `ActiveAgentStatus`).
2. **Artifact API overlay (`internal/http/artifacts.go`):**
   - In `handleListArtifacts`, overlay `item.MilestoneProgress` from `p.Idx.LatestMilestoneProgressByTargetPath()` so Kanban cards and list views display `"6/14 milestones"` with zero N+1 queries.
   - In `handleGetArtifact`, populate `row.MilestoneProgress` for the single artifact and enrich with live `manual_milestones_approved` parsed from the disk file so [[agent-definition-of-done-4-fe]] FE-4 can render the manual milestone sign-off state directly.

#### Files to change

- **`internal/index/index.go`** — Add `MilestoneProgressSummary`, extend `AgentRunRow` and `ArtifactRow`, add idempotent `ALTER TABLE` migrations, update scanners/queries, add `LatestMilestoneProgressByTargetPath`.
- **`internal/http/artifacts.go`** — Overlay `MilestoneProgress` in `handleListArtifacts` and `handleGetArtifact`.

#### Acceptance criteria

- [ ] Existing `index.db` databases migrate cleanly on startup with zero data loss; legacy `agent_runs` rows scan without error.
- [ ] Milestone fields (`completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, `milestones_manual`, `auto_continue_count`) round-trip through SQLite and survive server restarts.
- [ ] `GET /api/p/{project}/artifacts` and `GET /api/p/{project}/artifacts/*path` include `milestone_progress` for plans with milestone runs.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/index/...` pass.

---

### BE-4. Supervisor Integration, Prompt Directives, and WebSocket Broadcasts (`internal/agent`, `internal/initcmd`, `lifecycle/config.yaml`)

#### Description

Wire DoD evaluation into `Manager.StartRun` and `Manager.supervise()`, enforce NFR-4 process-and-git cleanliness before evaluation, inject completion marker directives into prompts, and broadcast structured milestone events:

1. **Prompt directives (FR-2.1):**
   - Update developer and analyst prompt templates in:
     - `internal/agent/prompt_defaults.go`
     - `internal/initcmd/templates/config.yaml.tmpl`
     - `lifecycle/config.yaml` (developer, analyst, test-developer, qa, tech-writer templates)
   - Include the explicit instruction to terminate final output with:
     - `KAOS-STATUS: complete` (when all required tasks/milestones are finished), OR
     - `KAOS-STATUS: partial next=<milestone-id> reason="<short explanation>"` (when stopping at an intermediate checkpoint).
   - Add a helper in `internal/agent/dod.go` (`EnsureCompletionMarkerDirective(prompt string) string`): in `Manager.StartRun`, when the resolved DoD config has `CompletionMarker: true` and the rendered prompt does not already contain `"KAOS-STATUS:"`, append the concise protocol footer automatically so existing custom project templates still conform.
2. **StartRun options & pre-run baseline (`internal/agent/agent.go`):**
   - Add `StartRunOptions`:
     ```go
     type StartRunOptions struct {
         Role              string
         ResumePrompt      string // prepended to rendered prompt when non-empty
         AutoContinueCount int    // 0 for initial runs; incremented on auto-continue
     }
     ```
   - Add `Manager.StartRunWithOptions(ctx context.Context, agentName, targetPath string, opts StartRunOptions, user *auth.User) (string, error)` and make `StartRun(...)` delegate to it (preserving full backwards compatibility for existing callers).
   - When `opts.ResumePrompt != ""`, prepend it clearly before the rendered prompt template.
   - Store `AutoContinueCount: opts.AutoContinueCount` on `run` and `runRow`.
   - Record pre-run baseline before launching the process:
     - `run.PreRunHeadSHA`: `m.git.HeadSHA()` (after the `active_status` bookkeeping commit, so the progress guard only counts work produced by the agent run itself).
     - `run.PreRunCompletedMilestones`: for milestone-bearing plans, evaluate currently satisfied milestone IDs before the run starts (used by the FR-4.2 progress guard).
     - `run.DoDConfig`: resolved from `config.EffectiveDefinitionOfDone(m.projectCfg, *ag)`.
3. **Clean finish sequence & DoD evaluation in `supervise()` (FR-1, FR-2, FR-3, NFR-4):**
   - Reorder the post-exit sequence in `supervise()` strictly to satisfy **NFR-4**:
     1. Wait for process exit (`proc.Wait()`), stop post-result watchdog, release active tracking and semaphore, reconcile status / auth-error / truncated-stream checks.
     2. Read the flushed run log and call `ParseRunResult(run.Driver, logContent)` to capture `runResult` and token metrics.
     3. Auto-commit any modified files within `run.AllowedPaths` (unless `hasDenials`), backfill `parent:` on new lifecycle artifacts, and re-index committed lifecycle markdown files **before** DoD evaluation so `git log` and the SQLite index reflect the true final state of the run.
     4. When `status == "done"` and `run.TargetPath != ""`:
        - Run `EvaluateDoD(...)` using the on-disk target artifact (via `sandbox.Resolve`), git commits since `FirstInDevelopmentTime` (with fallback to earliest `agent_runs.started_at` for `run.TargetPath`), `ParseCompletionMarker(logContent, runResult)`, `produced`, and `m.idx`.
        - Stamp `row.CompletionStatus`, `row.MilestonesTotal`, `row.MilestonesCompleted`, `row.MilestonesRemaining`, `row.MilestonesManual`, and `row.AutoContinueCount`.
        - If `eval.MarkerMismatch`: append a warning line (`# dod_warning: agent reported KAOS-STATUS: complete but uncommitted milestones remain: [...]`) to the run log and record `row.ErrorDetails["marker_mismatch"] = true`, `row.ErrorDetails["dod_reason"] = eval.Reason`.
        - Apply artifact status transition (skipping if `eval.PreserveBlocked`):
          - If `isTestArtifact`: reset to `"approved"` only if `eval.CompletionStatus != "partial"`; otherwise leave `"in-qa"`.
          - Else if `eval.ShouldMarkDone`: set target artifact to `"done"`.
          - Else if `eval.CompletionStatus == "partial"` and `run.DoneOnSuccess`: ensure target artifact status is `"in-development"` (never `"done"`).
        - If the target artifact's status changed, re-index it and commit the status file change cleanly (when `m.git != nil && !hasDenials`).
     5. Persist `row` via `m.idx.UpdateAgentRun(row)` and release the lineage lock.
4. **WebSocket broadcasts (FR-6.2):**
   - When milestone data is present, broadcast `agent.milestone_update` on `m.hub` with payload:
     `{run_id, agent, target_path, completion_status, milestones_total, milestones_completed, milestones_remaining, milestones_manual, auto_continue_count, marker_mismatch}`.
   - Enrich the `agent.finished` payload with `completion_status`, `milestones_total`, `milestones_completed`, `milestones_remaining`, `milestones_manual`, `auto_continue_count`, `marker_mismatch`, `next_milestone`, and `forward_progress` (boolean indicating whether `headSHA != run.PreRunHeadSHA` OR newly satisfied milestones > 0, consumed directly by the dispatcher in BE-5).

#### Files to change

- **`internal/agent/agent.go`** — Add `StartRunOptions`, `StartRunWithOptions`, `projectCfg` / `SetProjectConfig` access for DoD resolution, pre-run baseline capture, reordered NFR-4 `supervise()` finish pipeline, DoD evaluation, `agent.milestone_update` and enriched `agent.finished` broadcasts.
- **`internal/project/project.go`** — Pass project config (including `DefinitionOfDone` and `RequiredPlans`) into `agent.Manager` on open and reload.
- **`internal/agent/prompt_defaults.go`** — Add `KAOS-STATUS:` directive to developer/analyst/QA/tech-writer default prompts.
- **`internal/initcmd/templates/config.yaml.tmpl`** — Add `KAOS-STATUS:` directive to scaffolded agent prompt templates.
- **`lifecycle/config.yaml`** — Add `KAOS-STATUS:` directive to this project's developer, analyst, test-developer, qa, and tech-writer prompt templates.

#### Acceptance criteria

- [ ] Working-tree edits are flushed and committed to git before DoD evaluates commit history (NFR-4).
- [ ] A plan run committing only a subset of milestones leaves the target plan in `in-development`, stamps `completion_status = "partial"`, and records `milestones_completed`, `milestones_remaining`, and `milestones_manual`.
- [ ] An agent outputting `KAOS-STATUS: complete` with uncommitted automated milestones is overridden to `partial` with `marker_mismatch: true` logged and broadcast.
- [ ] An agent outputting `KAOS-STATUS: partial` never marks the target artifact `done`.
- [ ] An agent that self-blocks with `## Open Questions` keeps `status: blocked`.
- [ ] `agent.milestone_update` and enriched `agent.finished` events are broadcast on the project hub.
- [ ] `go build ./...` and `go vet ./...` pass.

---

### BE-5. Auto-Continue Re-Queueing, Zero-Progress Guard, and Resume API (`internal/queue`, `internal/http`, `cmd/kaos-control`)

#### Description

Enable automatic re-queueing of partial runs with a strict zero-progress loop guard (FR-4) and expose resume support on the HTTP queue and agent-run endpoints for the UI's one-click "Resume Agent Run" button (FR-6.3):

1. **Queue schema & `Job` extensions (`internal/queue/types.go`, `internal/queue/store.go`):**
   - Extend `queue.Job` with:
     ```go
     ResumePrompt      string `json:"resume_prompt,omitempty"`
     AutoContinueCount int    `json:"auto_continue_count,omitempty"`
     ```
   - In `queue.Open`, run idempotent `ALTER TABLE jobs ADD COLUMN` migrations for:
     - `resume_prompt TEXT NOT NULL DEFAULT ''`
     - `auto_continue_count INTEGER NOT NULL DEFAULT 0`
   - Persist and scan `resume_prompt` and `auto_continue_count` in `Enqueue`, `EnqueueDirect`, `dequeueWhere`, and all `List`/`Get` queries.
2. **Dispatcher auto-continue and resume gate (`internal/queue/dispatcher.go`):**
   - Extend `ProjectAccess` with:
     - `StartRunWithOptions func(ctx context.Context, agentName, targetPath, resumePrompt string, autoContinueCount int) (string, error)` (optional; falls back to `StartRun` when nil so existing tests keep working).
     - `MaxAutoContinues func(agentName string) int` (returns resolved `definition_of_done.max_auto_continues`, 0 when disabled/nil).
     - `RecordFeedEvent func(eventType, actor, artifactPath, runID, summary string)` (optional; records stalled/exhausted operator notifications in the project feed).
   - **Status gate for resume/continuation jobs**: in `processNext`, allow dispatching when `status == "in-development"` if `job.ResumePrompt != "" || job.AutoContinueCount > 0` (while keeping the existing `status == "approved"` gate for fresh non-resume jobs).
   - **Capture DoD outcome in `watchRunEvents`**: parse `completion_status`, `milestones_completed`, `milestones_remaining`, `auto_continue_count`, `next_milestone`, and `forward_progress` from `agent.finished` into `runResult`.
   - **Auto-continue decision in `processNext` (FR-4.2 / FR-4.3)**:
     - When `result.kind == "completed"` and `result.CompletionStatus == "partial"`:
       1. Mark the finished job `StateCompleted` with reason `"partial_completion"` and broadcast `queue.finished`.
       2. Query `maxContinues := pa.MaxAutoContinues(job.AgentName)`. If `maxContinues <= 0`, stop (auto-continue disabled).
       3. Check budget: if `job.AutoContinueCount >= maxContinues`:
          - Broadcast `agent.auto_continue_exhausted` on `pa.Hub` and `queue.auto_continue_exhausted` on `d.appHub`.
          - Record a project feed event (`agent_auto_continue_exhausted`) prompting human review (FR-4.3).
          - Stop.
       4. Check **progress guard** (`!result.ForwardProgress`):
          - Abort immediately — do NOT enqueue another run (FR-4.2).
          - Broadcast `agent.auto_continue_stalled` on `pa.Hub` and `queue.auto_continue_stalled` on `d.appHub`, log a warning, and record a project feed event (`agent_stalled`) notifying the operator.
          - Stop.
       5. Forward progress confirmed and budget remains:
          - Format canonical resume preamble:
            `RESUME INSTRUCTION: Previous run completed milestones [<completed-summary>]. Resume implementation at milestone <next>. Remaining milestones: [<remaining-summary>].`
          - Enqueue continuation job via `EnqueueDirect` (or `Enqueue`) with `ResumePrompt`, `AutoContinueCount: job.AutoContinueCount + 1`, `EnqueuedBy: "system:auto-continue"`, `Reason: "auto_continue"`.
          - Broadcast `queue.added` and `agent.auto_continue_queued`.
3. **HTTP endpoints & wiring (`internal/http/agents.go`, `internal/http/queue.go`, `cmd/kaos-control/main.go`):**
   - `POST /api/p/{project}/agents/{name}/run`: accept optional `resume_prompt` string in the JSON request body and call `p.Agents.StartRunWithOptions(...)`.
   - `POST /api/queue`: accept optional `resume_prompt` string in the JSON request body and store it on `queue.Job`.
   - `cmd/kaos-control/main.go`: wire `StartRunWithOptions`, `MaxAutoContinues`, and `RecordFeedEvent` in `projectLookup`.

#### Files to change

- **`internal/queue/types.go`** — Add `ResumePrompt` and `AutoContinueCount` to `Job`.
- **`internal/queue/store.go`** — Idempotent `ALTER TABLE jobs` migrations and query updates for `resume_prompt` and `auto_continue_count`.
- **`internal/queue/dispatcher.go`** — Allow `in-development` status for resume/continuation jobs, parse DoD fields in `watchRunEvents`, implement auto-continue budget + zero-progress guard + notifications.
- **`internal/http/agents.go`** — Accept optional `resume_prompt` in `handleStartAgentRun`.
- **`internal/http/queue.go`** — Accept optional `resume_prompt` in `handleEnqueue`.
- **`cmd/kaos-control/main.go`** — Wire `StartRunWithOptions`, `MaxAutoContinues`, and `RecordFeedEvent` on `queue.ProjectAccess`.

#### Acceptance criteria

- [ ] With `max_auto_continues: 2`, a partial run that produces at least one new commit or milestone automatically enqueues a continuation job carrying the canonical `RESUME INSTRUCTION:` preamble and `auto_continue_count + 1`.
- [ ] A partial run with zero new commits and zero newly satisfied milestones aborts auto-continue immediately, broadcasts `agent.auto_continue_stalled`, and writes a feed notification.
- [ ] Reaching `max_auto_continues` halts continuation, keeps the artifact `in-development`, and broadcasts `agent.auto_continue_exhausted` + feed event.
- [ ] Resume jobs (`resume_prompt != ""` or `auto_continue_count > 0`) dispatch cleanly when the target plan's status is `in-development`.
- [ ] `POST /api/queue` and `POST /api/p/{project}/agents/{name}/run` accept optional `resume_prompt`.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/queue/...` pass.

---

### BE-6. Manual Milestone Approver Sign-Off and Parent Requirement / Release Gating (`internal/workflow`, `internal/http`)

#### Description

Implement Resolved Question 2: while manual milestones do not prevent an automated developer run from completing, unchecked manual milestones MUST block parent requirement completion and release packaging until explicitly checked off by an approver:

1. **Lineage manual-milestone gate (`internal/workflow/workflow.go`):**
   - Add `PendingManualMilestone` (`ArtifactPath`, `MilestoneID`, `Title`) and:
     ```go
     func ManualMilestonesReady(idx *index.Index, projectRoot, lineage string) (bool, []PendingManualMilestone, error)
     ```
   - Scans all plan artifacts (`plan-backend`, `plan-frontend`, `plan-test`) in `lineage`, reads each file via `sandbox.Resolve(projectRoot, row.Path)`, parses manual milestones (`[manual]`/`(manual)` heading tags + frontmatter `manual_milestones`), and returns any manual milestone ID not listed in frontmatter `manual_milestones_approved`.
   - Keep the milestone parser helper shared (e.g., in `internal/artifact/milestones.go` so both `internal/agent` and `internal/workflow` import it cleanly without an import cycle).
2. **Approver sign-off endpoint (`internal/http/write.go` or `internal/http/milestones.go`, `internal/http/server.go`):**
   - Register `POST /api/p/{project}/artifacts/*path/manual-milestones/{milestone_id}/approve` (dispatched in the existing `/artifacts/*` `POST` wildcard handler in `internal/http/server.go` for suffix matching `/manual-milestones/<id>/approve`).
   - Require `approver` or `product-owner` role (`requireRole(w, r, p, RoleProductOwner, "approver")`).
   - Resolve path via `sandbox.Resolve`, verify the milestone ID exists as a manual milestone on the plan, append the ID idempotently to `manual_milestones_approved` in YAML frontmatter on disk, re-index synchronously, commit to git (`approve-milestone(<lineage>): <milestone_id> signed off by <user.Email>`), broadcast `artifact.indexed` + `feed.new`, and return `200 OK` with updated `artifact` and `manual_milestones_approved`.
3. **Gate enforcement on transitions, status check, and releases:**
   - **`internal/http/transition.go`**: When transitioning a `requirement` artifact to `done` (when `!workflow.HasProductOwner(userRoles)` or always unless explicitly signed off — enforce for all roles including `approver`, with clear `409 Conflict` payload `{"error": {"code": "manual_milestones_pending", "message": "..."}, "pending_manual_milestones": [...]}` so the approver checks off the manual milestone first).
   - **`internal/http/status_check.go`**: When `SuggestedStatus == "done"` on a `requirement` artifact, call `workflow.ManualMilestonesReady`; if pending manual milestones exist, set `CanAdvance = false` and `BlockedReason = "pending manual milestones: BE-14 (...)"`, and reject in `handleStatusCheckAdvance`.
   - **`internal/http/releases.go`**: When transitioning a release's `status` to `"released"` in `handleUpdateRelease`, inspect all artifacts assigned to that release (grouped by lineage); if any lineage has unchecked manual milestones, return `409 Conflict` with `code: "manual_milestones_pending"` and `pending_manual_milestones`.

#### Files to change

- **`internal/artifact/milestones.go`** — Shared pure-Go plan milestone parser (imported by both `internal/agent` and `internal/workflow` to keep module boundaries acyclic).
- **`internal/workflow/workflow.go`** — Add `PendingManualMilestone` and `ManualMilestonesReady`.
- **`internal/http/milestones.go`** — New handler `handleApproveManualMilestone`.
- **`internal/http/server.go`** — Dispatch `POST /artifacts/*/manual-milestones/{id}/approve`.
- **`internal/http/transition.go`** — Enforce `ManualMilestonesReady` before transitioning a `requirement` to `done`.
- **`internal/http/status_check.go`** — Surface pending manual milestones as `BlockedReason` on requirement advancement to `done`.
- **`internal/http/releases.go`** — Enforce `ManualMilestonesReady` before marking a release `released`.

#### Acceptance criteria

- [ ] `POST /api/p/{project}/artifacts/*path/manual-milestones/{id}/approve` requires `approver` or `product-owner` role (`403` for other roles), updates disk frontmatter, re-indexes, and commits to git.
- [ ] Transitioning a parent requirement to `done` returns `409 Conflict` (`manual_milestones_pending`) while any child plan has an unchecked manual milestone, and succeeds once approved.
- [ ] `GET /api/p/{project}/status-check` marks `can_advance: false` with a clear `blocked_reason` when a requirement has unchecked manual milestones.
- [ ] Marking a release `released` returns `409 Conflict` (`manual_milestones_pending`) while any member requirement has unchecked manual milestones.
- [ ] All path operations go through `sandbox.Resolve` ([[filesystem-sandboxing]]).
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/workflow/... ./internal/http/...` pass.

---

### BE-7. Agent Usage Analytics: Partial Run Rate Aggregation (`internal/reports`)

#### Description

Expose partial-run counts, partial-run rates, and auto-continue counts in the existing agent usage analytics report across overall, per-model, per-agent, and time-series dimensions (FR-6.3):

1. **Extend report structs (`internal/reports/agent_usage.go`):**
   - Add to `AgentUsageAggregate`:
     ```go
     PartialCount       int64   `json:"partial_count"`
     PartialRate        float64 `json:"partial_rate"`
     AutoContinuedCount int64   `json:"auto_continued_count"`
     ```
   - Add to `AgentUsageSeriesPoint`:
     ```go
     PartialCount int64 `json:"partial_count"`
     ```
2. **Extend SQL query and accumulators (`internal/reports/agent_usage.go`):**
   - Update `buildQuery` to select `COALESCE(completion_status, '')` and `COALESCE(auto_continue_count, 0)`.
   - In `accumulator.add` and `seriesBucket.add`:
     - Increment `partialCount` whenever `completionStatus == "partial"`.
     - Increment `autoContinuedCount` whenever `autoContinueCount > 0`.
   - In `accumulator.toAggregate()`:
     - Set `PartialCount: a.partialCount`, `AutoContinuedCount: a.autoContinuedCount`.
     - Compute `PartialRate: float64(a.partialCount) / float64(a.runCount)` when `a.runCount > 0` (0.0 otherwise).
   - Ensure existing fields (`SuccessCount`, `FailureCount`, cost/token metrics) remain backward-compatible and accurate.

#### Files to change

- **`internal/reports/agent_usage.go`** — Extend `AgentUsageAggregate`, `AgentUsageSeriesPoint`, `accumulator`, `seriesBucket`, and `buildQuery`.

#### Acceptance criteria

- [ ] `GET /api/p/{project}/reports/agent-usage` returns `partial_count`, `partial_rate`, and `auto_continued_count` in `summary.overall`, `summary.per_model`, and `summary.per_agent`, and `partial_count` in `series` points.
- [ ] Legacy rows with `completion_status IS NULL` contribute `0` to `partial_count` without breaking queries or calculations.
- [ ] `partial_rate` is `0` (not `NaN`) when `run_count == 0`.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/reports/...` pass.
