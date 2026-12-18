---
title: CLI Commands for Artifacts, Questions, Releases and Project Health — Backend Plan
type: plan-backend
status: in-development
lineage: cli-artifacts-and-project-tools
parent: lifecycle/requirements/cli-artifacts-and-project-tools-2.md
created: "2026-12-18T08:45:00Z"
release: KC-Release6
---

# CLI Commands for Artifacts, Questions, Releases and Project Health — Backend Plan

Implements the server-side endpoints, linting engine, shared CLI HTTP/identity layer, and new CLI subcommand families (`artifacts`, `questions`, `doctor`/`lint`, `project`, `releases show`, `defects`, `reports usage`) specified in [[cli-artifacts-and-project-tools-2]].

Cross-linked plans:
- Frontend plan: [[cli-artifacts-and-project-tools-4-fe]]
- Test plan: [[cli-artifacts-and-project-tools-5-test]]
- Related lineages: [[kaos-control-devops-cli]], [[cli-queue-and-agent-runs]], [[open-questions-gui]], [[agent-usage-analytics-report]], [[auth-role-checks-mutations]].

## Architecture Conformance

All work conforms to `lifecycle/architecture/architecture-summary.md`, `modular-monolith.md`, and `go-vue.md`:

- **Single self-contained binary** ([[adr-0003-pure-go-sqlite-index]], [[adr-0004-embedded-spa-single-binary]]): All subcommands compile into `cmd/kaos-control` with zero cgo or external binary dependencies.
- **Disk is authoritative; index is a cache** ([[index-is-a-cache]]): Every state mutation routes through the running daemon's HTTP API over loopback, writes markdown/config to disk first, updates the SQLite index synchronously, and broadcasts WebSocket events. No CLI command opens `index.db` or `queue.db` directly (preserving existing offline `releases rehydrate` as the sole exception noted in Non-goals).
- **Sandboxed filesystem access** ([[filesystem-sandboxing]]): All user-supplied artifact paths, parent references, and lint auto-fix relocations resolve through `internal/sandbox.Resolve`, failing closed on traversal or escape.
- **Trusted local identity & secrets hygiene** ([[adr-0001-no-header-based-client-ip-trust]], [[secrets-handling]]): CLI requests authenticate via `Authorization: Bearer <token>` or loopback-only `X-Kaos-Local-User: <email>`. Token values are never logged, printed, or echoed to stdout/stderr.
- **Directives single source of truth** ([[adr-0005-agents-md-primary-directives]], [[adr-0006-mediated-agent-driver-permission-model]]): Directive write-path drift detection and `--fix` delegate to `internal/directives` rather than duplicating role/stack path tables.

No architecture-breaking requirements or new ADRs are required.

---

## Milestone 1 — Shared CLI Client, Identity, Project Inference, Flag Reordering, and Formatting (`internal/cliclient`)

### Description

Extract and generalise the CLI client, identity resolution, project inference, exit-code contract, and output formatting into a shared internal package `internal/cliclient` so all new subcommands (plus `internal/releasescmd`, and future [[cli-queue-and-agent-runs]] commands) share one consistent implementation without circular dependencies with `cmd/kaos-control`.

Key details to get right:
1. **Exit codes (FR-18):** Define `ExitOK = 0`, `ExitOpFailed = 1`, `ExitUsage = 2`, `ExitIdentityUnresolved = 3`, `ExitForbidden = 4`.
2. **Go `flag.FlagSet` argument reordering:** Standard `flag.FlagSet.Parse` stops at the first positional argument, but FR-2/FR-4/FR-6/FR-10/FR-11/FR-12 all permit trailing flags such as `artifacts show <path> --json` or `artifacts status <path> <status> --note "..." --json`. Provide `ReorderArgs(fs *flag.FlagSet, args []string) []string` that moves recognised flags (and their argument values for non-boolean flags, stopping at `--`) before positional arguments prior to `fs.Parse`. Map `flag.ErrHelp` to `ExitOK` and any flag/usage error to `ExitUsage` (`2`).
3. **Project inference (FR-16):** Support `--project <name>` explicitly; when omitted, inspect `os.Getwd()` (normalised via `filepath.EvalSymlinks` to avoid macOS `/var` vs `/private/var` mismatches):
   - Walk upward looking for `.kaos-control.yaml` (if present, read `project:`/`name:` or match its directory against registered projects).
   - Match against registered project roots from `config.LoadProjectRegistry(appCfg.ProjectsDir)`; if the local registry is empty/unavailable (e.g. remote `KAOS_CONTROL_SERVER`), fall back to `GET /api/projects`.
   - Require exactly one unambiguous match; otherwise print an actionable message to `os.Stderr` prompting `--project <name>` and return `ExitOpFailed` (`1`).
4. **Identity resolution (FR-17):** Preserve exact precedence: `--token` → `KAOS_CONTROL_TOKEN` → `--as <email>` → `os/user.Current().Username` matched via `EmailForLinuxUser`.
   - Provide `ResolveIdentity(flags, proj)` for project-scoped commands and `ResolveAppIdentity(flags, appCfg, hintProjectPath)` for app-level commands (`project list`, `project register`) that may run outside any registered project directory: when no token/`--as` is given, check `hintProjectPath` (if provided) and then registered projects in `appCfg.ProjectsDir` for an unambiguous `linux_user` mapping. Exit `3` (`ExitIdentityUnresolved`) if unresolved, without sending unauthenticated mutations.
   - Never log or echo bearer token values.
5. **HTTP client & error decoding:** Support `Get`, `Post`, `Put`, `Delete` against loopback (`appCfg.Server.Listen` with wildcard hosts rewritten to `127.0.0.1`, overridable via `KAOS_CONTROL_SERVER`). Decode both nested `{"error":{"code","message"},"missing":[...],"allowed_targets":[...]}` (the server's `apiError` shape) and flat `{"error","message"}` error payloads. Map:
   - `401` → `ExitIdentityUnresolved` (`3`)
   - `403` → `ExitForbidden` (`4`)
   - `409` when `error.code == "gate_not_ready"` → `ExitForbidden` (`4`), printing missing required plans to stderr
   - Other non-2xx → `ExitOpFailed` (`1`)
6. **Output helpers:** Aligned table printer (`text/tabwriter`), unadorned JSON printer to `os.Stdout`, currency formatter (`$X.XX`), and integer comma thousand-separator formatter (`1,234,567`).

### Files to change

- **New** `internal/cliclient/exitcodes.go` — Exit code constants (`0`, `1`, `2`, `3`, `4`).
- **New** `internal/cliclient/flags.go` — `CommonFlags` (`--project`, `--token`, `--as`, `--json`), `RegisterCommonFlags`, `ReorderArgs`, and `ParseFlags` returning `ExitUsage` (`2`) on syntax errors and `ExitOK` (`0`) on `-h`/`--help`.
- **New** `internal/cliclient/identity.go` — `AuthMode`, `ResolveIdentity`, `ResolveAppIdentity`, token-redaction guarantees.
- **New** `internal/cliclient/project.go` — `LoadAppConfig`, `SelectProject` (cwd walk for `.kaos-control.yaml`, local registry match with symlink resolution, `GET /api/projects` fallback, ambiguity handling).
- **New** `internal/cliclient/client.go` — `Client`, `New`, `Get`, `Post`, `Put`, `Delete`, `Response`, nested/flat `apiError` decoding, HTTP status → exit code mapping.
- **New** `internal/cliclient/format.go` — `WriteTable`, `WriteJSON`, `FormatUSD`, `FormatIntComma`.
- **New** `internal/cliclient/cliclient_test.go` — Unit tests for flag reordering, identity precedence, project inference, error mapping, and formatters.

### Acceptance criteria

- [ ] `ReorderArgs` correctly parses flags placed before or after positional arguments (e.g. `show path --json`, `status path approved --note "ok" --json`) and honours `--`.
- [ ] Unrecognised flags or missing required positional arguments return exit code `2` with usage on stderr.
- [ ] Identity precedence follows `--token` → `KAOS_CONTROL_TOKEN` → `--as` → `linux_user`; unresolved identity exits `3` without making HTTP calls; token values never appear in stdout/stderr.
- [ ] Project inference resolves `.kaos-control.yaml`, registered project roots, and `GET /api/projects` fallback, and fails with exit `1` on ambiguous or unregistered cwd.
- [ ] HTTP `401`→`3`, `403`→`4`, `409 gate_not_ready`→`4`, other non-2xx→`1`; diagnostics go exclusively to stderr.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/cliclient/...` pass.

---

## Milestone 2 — Additive Server API Support (Reload, Report `since`, Transition Aliases, Project Registration Validation, Release Lookup)

### Description

Add the small, backwards-compatible server-side HTTP enhancements required by FR-4, FR-9, FR-10, FR-11, FR-12, and FR-15 without breaking any existing web UI or API callers (aligned with [[cli-artifacts-and-project-tools-4-fe]] Milestone 1):

1. **Dynamic project reload (FR-11):** Add `POST /api/p/{project}/reload` (`handleReloadProject`), role-gated via `requireRole(w, r, p, RolesDevopsOrAdmin...)`. It must:
   - Call `p.ReloadConfig()` to reload `lifecycle/config.yaml` and refresh `p.Agents.SetAgents(cfg.Agents)` without terminating active agent runs. (If `p.Agents == nil` previously and `cfg.Agents` is now non-empty, initialise/log cleanly without panicking.)
   - Call `p.Idx.Scan(p.Config().Stages)` to refresh the SQLite artifact cache from disk.
   - Call `release.Rehydrate(r.Context(), release.NewStore(p.Idx.DB()), p.Entry.Name, p.Entry.Path)` so release metadata is also refreshed.
   - Return `200 OK` with `{"ok": true, "project": p.Entry.Name, "agents": len(p.Config().Agents), "reindexed": true}`.
2. **Project list health status & strict existing registration (FR-9, FR-10):**
   - Add additive `Status string` (`json:"status"`) to `projectSummary` in `internal/http/projects.go`: `"uninitialised"` when `!initialised`, `"degraded"` when `len(p.Config().RepairNotes) > 0`, otherwise `"ready"`.
   - Add additive `RequireInitialised bool` (`json:"require_initialised,omitempty"`) to `createProjectRequest` in `handleCreateProject`. When `true`: verify `config.IsInitialised(target)` (i.e. `lifecycle/config.yaml` exists) AND `config.LoadProject(target)` succeeds (returning `400 Bad Request` with a clear error if missing or invalid), skip `initcmd.ScaffoldProject`, persist the registry YAML, and call `s.RegisterProject(entry)` to activate runtime watching immediately without daemon restart. Existing web UI callers omitting `require_initialised` retain 100% identical behaviour.
3. **Transition payload aliases (FR-4):** In `handleTransitionArtifact` (`internal/http/transition.go`), keep `to` and `comment` as the canonical JSON fields and accept `target_status` (when `to == ""`) and `note` (when `comment == ""`) as backwards-compatible aliases.
4. **Agent usage report `since` parameter (FR-15):** In `handleGetAgentUsageReport` (`internal/http/reports.go`), accept optional `?since=<duration>` (e.g. `7d`, `24h`, `2w`, `30m`) when `from` is omitted, computing `from = to.Add(-dur)`. Return `400 Bad Request` on invalid duration strings. Existing `from`/`to` behaviour is unchanged.
5. **Release ID resolution (FR-12):** In `resolveReleaseID` (`internal/http/releases.go`), if exact slug lookup fails, try `store.GetBySlug(projectID, release.Slugify(ref))` before numeric ID fallback so `KC-Release6`, `kc-release6`, and numeric IDs all resolve consistently.

### Files to change

- **`internal/http/server.go`** — Register `r.Post("/reload", s.handleReloadProject)` inside `/api/p/{project}`.
- **`internal/http/projects.go`** — Add `Status` to `projectSummary`, add `RequireInitialised` handling to `handleCreateProject`, and implement `handleReloadProject`.
- **`internal/http/transition.go`** — Accept `target_status` and `note` fallback JSON fields in `handleTransitionArtifact`.
- **`internal/http/reports.go`** — Add `parseSinceDuration` helper and optional `since` query parameter support in `handleGetAgentUsageReport`.
- **`internal/http/releases.go`** — Add `release.Slugify(ref)` fallback in `resolveReleaseID`.
- **`internal/http/projects_test.go`** (or extend `create_project_test.go`), **`internal/http/reports_test.go`**, **`internal/http/releases_test.go`** — Unit tests for the new/extended handlers and role gates.

### Acceptance criteria

- [ ] `POST /api/p/{project}/reload` reloads `lifecycle/config.yaml`, re-scans the index, rehydrates releases, does not terminate active runs, and returns `403` for callers lacking `product-owner`/`devops`.
- [ ] `POST /api/projects` with `require_initialised: true` rejects missing/invalid `lifecycle/config.yaml` with `400`, registers valid projects into the live server immediately without scaffolding, and leaves existing UI callers unaffected.
- [ ] `GET /api/projects` returns `status` (`ready` | `uninitialised` | `degraded`) on each project summary.
- [ ] `GET /api/p/{project}/reports/agent-usage?since=7d` computes the expected window and rejects malformed `since` values with `400`.
- [ ] `POST /api/p/{project}/artifacts/*path/transition` accepts both `{to, comment}` and `{target_status, note}`.
- [ ] `GET /api/p/{project}/releases/KC-Release6` resolves the release by name/slug as well as numeric ID.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/http/...` pass.

---

## Milestone 3 — Project Linting & Safe Auto-Fix Engine (`internal/lint` + HTTP API)

### Description

Build the server-mediated diagnostic and safe auto-fix engine backing `kaos-control doctor` / `kaos-control lint [--fix]` (FR-7, FR-8). Keeping all filesystem inspection and mutations on the server enforces Goal 2, NFR-3, [[filesystem-sandboxing]], and [[index-is-a-cache]].

1. **Directives helper (`internal/directives/config_patch.go`):** Export a read-only helper `ExpectedAgentWritePaths(m DirectiveModel) map[string][]string` returning the canonical `allowed_write_paths` for each of the six standard agents so `internal/lint` reuses the exact single source of truth from `directives` without duplicating maps.
2. **Lint engine (`internal/lint/`):** Implement `Run(p *project.Project) (*Report, error)` inspecting markdown files under `lifecycle/` (via `sandbox.Resolve`) and `lifecycle/config.yaml`:
   - `missing-frontmatter`: Flags missing `title`, `type`, `status`, `lineage` (exempting standing reference paths `artifact.IsArchitecturePath` and `artifact.IsFeaturePath`), YAML parse errors, and unknown `type`/`status` as `ERROR`; flags missing `created` as `WARNING` with remediation `kaos-control backfill-created`.
   - `broken-parent`: Resolves `FM.Parent` via `sandbox.Resolve(projectRoot, parent)` and flags missing or escaping parent files as `ERROR` (not auto-fixable).
   - `invalid-lineage-index`: For non-standing artifacts (excluding `lifecycle/architecture/**`, `lifecycle/features/**`, `lifecycle/releases/**`), checks §3.3 and §4.4: rejects `-1` indices, duplicate indices within a lineage, and child index ≤ parent index as `ERROR` (not auto-fixable).
   - `misplaced-artifact`: Compares `FM.Type` against canonical stage directory (`idea→ideas`, `requirement→requirements`, `plan-backend→backend-plans`, `plan-frontend→frontend-plans`, `plan-test→test-plans`, `test→tests`, `prototype→prototypes`, `defect→defects`, `doc→docs`, skipping standing paths `lifecycle/architecture/**`, `lifecycle/features/**`, `lifecycle/releases/**`). Reports as `WARNING`, `Fixable: true`.
   - `unintended-open-questions`: Flags standing/explanatory documents (`type` in `doc`, `feature`, `architecture`, `tech-stack`, `adr`) containing an `## Open Questions` heading (case-insensitive, matching `artifact.HasOpenQuestions`) as `WARNING` with remediation to rename the heading.
   - `unparseable-open-questions`: Flags artifacts with an `## Open Questions` heading whose section has non-empty content that `artifact.ParseOpenQuestions` cannot parse (or contains non-list, non-blockquote prose lines that would be silently dropped) as `ERROR`, `Fixable: true`.
   - `directive-write-paths-drift`: When `directives.BuildModel(projectRoot)` succeeds (a tech stack is promoted), compares each standard agent's `allowed_write_paths` in `lifecycle/config.yaml` against `directives.ExpectedAgentWritePaths(model)`. Flags drift as `WARNING`, `Fixable: true`.
3. **Safe auto-fix (`internal/lint/fix.go`):** Implement `Fix(p *project.Project) (*Report, error)` applying only safe mutations and re-running `Run` afterward so the returned report includes both `fixes_applied` and remaining findings:
   - `misplaced-artifact`: Computes canonical destination via `sandbox.Resolve`; skips (recording remediation) if destination already exists; otherwise moves via `os.Rename`, rewrites inbound links across referencing files (reusing shared link-rewriting helper), updates index (`DeletePath` + `IndexFile`), commits to git if configured, and broadcasts `artifact.indexed`.
   - `unparseable-open-questions`: Reformats non-blank lines under `## Open Questions` (stripping stray leading `>`, `*`, or plain-paragraph wrappers) into canonical numbered list items (`1. ...`, `2. ...`) while leaving frontmatter and all other body sections byte-for-byte intact; writes atomically, re-indexes via `p.Idx.IndexFile`, and broadcasts `artifact.indexed`.
   - `directive-write-paths-drift`: Calls `directives.PatchAgentConfig(projectRoot, model)` and `p.ReloadConfig()`.
   - Unsafe issues (`missing-frontmatter`, `broken-parent`, `invalid-lineage-index`, destination collisions) are never auto-mutated and retain clear `remediation` text.
4. **HTTP handlers (`internal/http/lint.go`):**
   - `GET /api/p/{project}/lint` — returns `lint.Report` JSON (read-only; any authenticated user).
   - `POST /api/p/{project}/lint/fix` — role-gated via `requireRole(w, r, p, RolesAdminOnly...)` (since it may patch `lifecycle/config.yaml` and move files); runs `lint.Fix(p)` and returns the resulting `lint.Report` JSON.

### Files to change

- **`internal/directives/config_patch.go`** — Export `ExpectedAgentWritePaths(m DirectiveModel) map[string][]string`.
- **`internal/artifact/links.go`** (or extract from **`internal/http/write.go`**) — Export `RewriteLinks` helper so both `handleRenameArtifact` and `internal/lint` share one inbound-link rewriter.
- **New** `internal/lint/lint.go` — `Severity`, `Finding`, `FixAction`, `Report`, and all 7 diagnostic rules.
- **New** `internal/lint/fix.go` — Safe auto-fix implementation for `misplaced-artifact`, `unparseable-open-questions`, and `directive-write-paths-drift`.
- **New** `internal/lint/lint_test.go` — Unit tests covering every rule, standing-path exemptions, safe auto-fixes, collision safety, and body preservation.
- **New** `internal/http/lint.go` — `handleLintProject` and `handleLintFixProject`.
- **`internal/http/server.go`** — Register `r.Get("/lint", s.handleLintProject)` and `r.Post("/lint/fix", s.handleLintFixProject)` under `/api/p/{project}`.

### Acceptance criteria

- [ ] `GET /api/p/{project}/lint` detects all 5 requirement categories (7 rules) with accurate `ERROR`/`WARNING` severities and completes in `< 500ms` on a 2,000-artifact project (NFR-2).
- [ ] `POST /api/p/{project}/lint/fix` requires `product-owner` role (`403` otherwise), safely relocates misplaced files (with inbound link updates + re-index), normalises unparseable open questions without corrupting surrounding markdown, syncs drifted `allowed_write_paths` + reloads config, and leaves unsafe issues untouched with remediation advice.
- [ ] All path operations pass through `internal/sandbox.Resolve`.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/lint/... ./internal/directives/... ./internal/http/...` pass.

---

## Milestone 4 — `artifacts` and `questions` CLI Subcommand Groups

### Description

Implement the `kaos-control artifacts` (FR-1 through FR-4) and `kaos-control questions` (FR-5, FR-6) subcommands using `internal/cliclient`:

1. **`cmd/kaos-control/artifactscmd/`**:
   - `artifacts list [--project P] [--type T] [--status S] [--release R] [--lineage L] [--json]`
     - Calls `GET /api/p/{project}/artifacts?limit=0` with optional query params `type`, `status`, `release`, `lineage`.
     - Table columns: `Path`, `Type`, `Status`, `Lineage`, `Priority`, `Release`, `Title`.
     - `--json`: emits the raw JSON array of artifact objects (`items`).
   - `artifacts show [--project P] <path> [--json]`
     - Calls `GET /api/p/{project}/artifacts/*path`, `GET /api/p/{project}/artifacts/*path/history` (git commits), `GET /api/p/{project}/agents/runs?target_path=<path>` (recent agent runs), and (when `lineage != ""`) `GET /api/p/{project}/artifacts?lineage=<lineage>&limit=0` to find immediate children (`row.FM.Parent == path`).
     - Human output prints parsed frontmatter fields (`title`, `type`, `status`, `lineage`, `parent`, `priority`, `release`, `assignees`, `labels`), parent & immediate child links, and recent agent run / history summary.
     - `--json`: emits a single structured JSON object combining `artifact`, `parent`, `children`, `runs`, and `history`.
   - `artifacts lineage [--project P] <slug> [--json]`
     - Calls `GET /api/p/{project}/artifacts?lineage=<slug>&limit=0`, sorts chronologically (`index ASC, path ASC`), and renders the chain from originating idea to requirement, plans, tests, defects, and release with relative path, index, type, status, and title. Returns exit `1` if no artifacts exist for `<slug>`.
     - `--json`: emits the ordered JSON array of lineage artifacts.
   - `artifacts status [--project P] <path> <target-status> [--note "text"] [--json]`
     - Calls `POST /api/p/{project}/artifacts/*path/transition` with `{"to": "<target-status>", "comment": "<note>"}`.
     - Prints the transitioned artifact summary (or raw server JSON under `--json`).
     - Maps `403` (role/state violation) and `409 gate_not_ready` (missing required plans) to exit `4` with the server's specific error message and missing plans/allowed targets on stderr; `400`/`404` → exit `1`.

2. **`cmd/kaos-control/questionscmd/`**:
   - `questions list [--project P] [--json]`
     - Calls `GET /api/p/{project}/artifacts?awaiting_answers=true&limit=0`, then for each artifact calls `GET /api/p/{project}/artifacts/*path/open-questions`.
     - Displays each blocked artifact's path, assignees, open question count, and each question numbered `1..N` (translating the server's 0-based `Question.Index` to 1-based display), marking already-answered vs unanswered questions.
     - `--json`: emits a JSON array of `{path, title, assignees, questions}` objects (with 1-based `number` alongside `index`, `text`, `answer`).
   - `questions answer [--project P] <path> <question-index> "<answer-text>" [--json]`
     - Validates `<question-index>` is a positive 1-based integer (`ExitUsage` `2` if non-numeric or `< 1`; `ExitOpFailed` `1` if out of range for the artifact's open questions).
     - Fetches `GET /api/p/{project}/artifacts/*path` (capturing `frontmatter` and `file_sha`) and `GET /api/p/{project}/artifacts/*path/open-questions`.
     - Computes `complete = true` iff setting question `questionIndex-1` to `answerText` leaves every question in the section with a non-empty answer.
     - Calls `POST /api/p/{project}/artifacts/*path/open-questions/preview` with `{"answers": {"<idx-1>": "<answer-text>"}, "complete": complete}` (enforces `product-owner` role → `403` maps to exit `4`).
     - Persists via `PUT /api/p/{project}/artifacts/*path` with `{"frontmatter": fm, "body": preview.Body, "expected_sha": file_sha}`. When `complete == true`, the server's synchronous re-index auto-unblocks the artifact from `blocked` to `draft`.
     - Prints confirmation (including whether the artifact was resolved/unblocked to `draft`) or JSON `{path, question_index, resolved, status}` under `--json`.

### Files to change

- **New** `cmd/kaos-control/artifactscmd/artifactscmd.go` — Subcommand dispatcher + `--help`.
- **New** `cmd/kaos-control/artifactscmd/list.go`, `show.go`, `lineage.go`, `status.go`.
- **New** `cmd/kaos-control/artifactscmd/artifactscmd_test.go` — Unit tests with `httptest.Server` verifying requests, table/JSON rendering, and exit codes.
- **New** `cmd/kaos-control/questionscmd/questionscmd.go` — Subcommand dispatcher + `--help`.
- **New** `cmd/kaos-control/questionscmd/list.go`, `answer.go`.
- **New** `cmd/kaos-control/questionscmd/questionscmd_test.go` — Unit tests verifying 1-based→0-based translation, partial vs final answer (`complete: true`), `expected_sha` forwarding, and `403`→exit `4`.

### Acceptance criteria

- [ ] `artifacts list`, `show`, `lineage`, `status` and `questions list`, `answer` all support `--project`, `--token`, `--as`, `--json`, and `--help`.
- [ ] `artifacts status` exits `4` on role denial and on `gate_not_ready` missing-plans conflict.
- [ ] `questions answer` translates 1-based indices to 0-based server indices, writes blockquote answers via preview + PUT, and triggers auto-unblock to `draft` when the last question is answered.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./cmd/kaos-control/artifactscmd/... ./cmd/kaos-control/questionscmd/...` pass.

---

## Milestone 5 — `doctor`/`lint`, `project`, `releases show`, `defects`, `reports usage`, and Root Dispatch

### Description

Implement the remaining CLI subcommand families (FR-7 through FR-15) and wire all new commands into `cmd/kaos-control/main.go`:

1. **`cmd/kaos-control/lintcmd/`** (`doctor` and alias `lint`, FR-7, FR-8):
   - `kaos-control doctor [--project P] [--fix] [--json]` and `kaos-control lint [--project P] [--fix] [--json]` share the same runner.
   - Without `--fix`: calls `GET /api/p/{project}/lint`. With `--fix`: calls `POST /api/p/{project}/lint/fix`.
   - Human output groups/prints issues with severity (`ERROR`/`WARNING`), rule, path, message, and remediation (plus a summary of applied fixes when `--fix` ran).
   - `--json`: emits the server's `lint.Report` JSON to stdout.
   - Exit code: `0` if `error_count == 0` (warnings alone do not fail the command), `1` if unresolved `ERROR` findings remain; `4` if `--fix` is rejected with `403`.
2. **`cmd/kaos-control/projectcmd/`** (FR-9, FR-10, FR-11):
   - `project list [--json]`: resolves identity via `ResolveAppIdentity`, calls `GET /api/projects`, prints aligned table (`Name`, `Path`, `Status`, `Initialised`) or raw JSON array under `--json`.
   - `project register <path> [--name <id>] [--json]`: resolves `<path>` to an absolute path, derives default `--name` from `filepath.Base(absPath)` if omitted, resolves identity via `ResolveAppIdentity(flags, appCfg, absPath)`, calls `POST /api/projects` with `{"name": name, "path": absPath, "mode": "existing", "require_initialised": true}`. Prints confirmation or JSON result.
   - `project reload <name> [--json]`: resolves identity using `<name>`'s project config (or explicit `--token`/`--as`), calls `POST /api/p/{name}/reload`. Prints confirmation or JSON result; `403` exits `4`.
3. **`internal/releasescmd/releasescmd.go`** (FR-12):
   - Update `Run(args []string) int` to return conventional exit codes (`0`/`1`/`2`/`3`/`4`) while preserving `releases rehydrate` 100% (including all flags and JSON stdout output tested by `tests/cli_releases_rehydrate_test.go`).
   - Add `releases --help` and `releases show [--project P] <release-id> [--json]`:
     - Calls `GET /api/p/{project}/releases/{releaseID}` and `GET /api/p/{project}/releases/{releaseID}/artifacts`.
     - Computes days remaining from `end_date` (handling past/today/unscheduled cleanly), groups artifacts by `status`, lists open blockers (`status == "blocked"`), total count, and completion percentage (`done / total * 100`, `0%` when empty).
     - Human output prints metadata header + status breakdown + open blockers; `--json` emits `{release, days_remaining, total_artifacts, done_artifacts, completion_percent, by_status, blockers, artifacts}`.
4. **`cmd/kaos-control/defectscmd/`** (FR-13, FR-14):
   - `defects list [--project P] [--status S] [--severity Sev] [--json]`: calls `GET /api/p/{project}/artifacts?type=defect&limit=0` (forwarding `status` and mapping `--severity` to `priority`), renders table (`Path`, `Title`, `Status`, `Priority`, `Assigned Role`) or raw JSON array.
   - `defects raise [--project P] --from-run <run-id> [--title <title>] [--severity <sev>] [--json]`:
     - Validates `--from-run` is non-empty (`ExitUsage` `2` if omitted).
     - Calls `GET /api/p/{project}/agents/runs/{run_id}`, `GET /api/p/{project}/agents/runs/{run_id}/result`, and best-effort `GET /api/p/{project}/agents/runs/{run_id}/log` (capping included log excerpt to last ~100 lines / 8 KB).
     - Fetches `GET /api/p/{project}/artifacts/*target_path` (when `run.TargetPath != ""`) to inherit lineage and infer default assignee role (`frontend-plans` → `frontend-developer`, `test-plans`/`tests` → `test-developer`, else `backend-developer`).
     - Generates a valid slug (lowercase alphanumeric + hyphens), structured defect markdown body (`## Reproduction Steps`, `## Expected Behaviour`, `## Actual Behaviour`, `## Logs / Output`), and submits via `POST /api/p/{project}/artifacts` with `stage: "defects"`, `frontmatter.type: "defect"`, `frontmatter.status: "draft"`, `frontmatter.labels: ["defect"]`, `frontmatter.parent: run.TargetPath`, and `frontmatter.priority: severity`.
     - Prints created defect path (or server JSON under `--json`); `403` exits `4`.
5. **`cmd/kaos-control/reportscmd/`** (FR-15):
   - `reports usage [--project P] [--since <duration>] [--by-agent] [--by-model] [--json]` (default `--since 7d`):
     - Calls `GET /api/p/{project}/reports/agent-usage?since=<duration>`.
     - Human output prints overall summary (total runs, succeeded, failed, total cost formatted `$X.XX`, prompt/input tokens and completion/output tokens formatted with comma thousand-separators) plus per-agent and/or per-model tables (showing both when neither `--by-agent` nor `--by-model` is set, or filtering to the requested table(s) when set).
     - `--json`: outputs the raw JSON report from the server.
6. **`cmd/kaos-control/main.go`**:
   - Register `artifacts`, `questions`, `doctor`, `lint`, `project`, `defects`, `reports` in the dispatch switch with `os.Exit(<pkg>.Run(os.Args[2:]))`, and update `case "releases": os.Exit(releasescmd.Run(os.Args[2:]))`.
   - Update top-level `usage` text so `kaos-control --help` lists all new command families clearly.

### Files to change

- **New** `cmd/kaos-control/lintcmd/lintcmd.go`, `lintcmd_test.go`
- **New** `cmd/kaos-control/projectcmd/projectcmd.go`, `projectcmd_test.go`
- **`internal/releasescmd/releasescmd.go`** + **New** `internal/releasescmd/show.go`, `show_test.go`
- **New** `cmd/kaos-control/defectscmd/defectscmd.go`, `list.go`, `raise.go`, `defectscmd_test.go`
- **New** `cmd/kaos-control/reportscmd/reportscmd.go`, `usage.go`, `reportscmd_test.go`
- **`cmd/kaos-control/main.go`** — Wire all new subcommand groups and update `usage`.

### Acceptance criteria

- [ ] `kaos-control --help` lists `artifacts`, `questions`, `doctor`, `lint`, `project`, `releases`, `defects`, and `reports`.
- [ ] `doctor` and `lint [--fix]` report diagnostics cleanly, return `0` when error-free and `1` when unresolved errors exist, and enforce admin authz (`4`) on `--fix`.
- [ ] `project list`, `project register <path> [--name <id>]`, and `project reload <name>` manage projects dynamically on a running daemon without restarting.
- [ ] `releases show <release-id>` displays release metadata, days remaining, grouped artifact counts, open blockers, and completion percentage; `releases rehydrate` continues to pass all existing tests.
- [ ] `defects list` and `defects raise --from-run <run-id>` list defects and create properly linked defect artifacts via `POST /api/p/:project/artifacts`.
- [ ] `reports usage` formats USD currency to two decimal places and token counts with comma thousand-separators, honouring `--since`, `--by-agent`, `--by-model`, and `--json`.
- [ ] `make lint` (`go vet` + `staticcheck`) and `make test-unit` pass cleanly across all packages.
