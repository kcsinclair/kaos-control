---
title: gemini-cli (agy) quota errors (AGY_ERROR / RESOURCE_EXHAUSTED 429) are not detected for queue pause and auto-restart
type: defect
status: draft
lineage: gemini-cli-quota-auto-restart
created: "2026-12-20T09:55:00+10:00"
priority: high
labels:
  - defect
  - agent
  - queue
  - rate-limit
  - reliability
assignees:
  - role: backend-developer
    who: agent
parent: lifecycle/tests/agent-definition-of-done-6-test.md
---

# gemini-cli (agy) quota errors (`AGY_ERROR` / `RESOURCE_EXHAUSTED` 429) are not detected for queue pause and auto-restart

## Reproduction Steps

1. Configure a project agent (e.g. `test-developer` in `lifecycle/config.yaml`) with `driver: gemini-cli` and run a queued job against an artifact (observed on run `758c0fd4d53d1cae`, target `lifecycle/test-plans/agent-definition-of-done-5-test.md`).
2. Exhaust the Antigravity (`agy`) individual quota so `agy` terminates with its quota error output:
   ```text
   error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 52m54s.
   AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 52m54s.","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true,"error_id":"335c28e6-567d-46e4-8480-27d555f6a3d5-192"}
   ```
3. Observe the run outcome and queue state in kaos-control.

## Expected Behaviour

1. The agent supervisor detects the `agy` quota exhaustion error (`AGY_ERROR` with `status: "RESOURCE_EXHAUSTED"` / `error_code: 429`, or the plain `error: Individual quota reached...` message) regardless of whether `agy` emits it on `stdout` or `stderr`.
2. Before broadcasting `agent.failed`, the supervisor emits a single `queue.rate_limit` event with `kind: "rate_limit"` and `raw_text` preserving the reset text (e.g. `"RESOURCE_EXHAUSTED (code 429): Individual quota reached. ... Resets in 52m54s."`).
3. The queue dispatcher routes the failure through `handleClassifiedFailure` → `failover` (if automated switchover is enabled and a healthy secondary provider exists) or `pause_queue` (`handleRateLimit`), marking the failed attempt, re-enqueueing the job at the head of the queue (within `max_attempts`), and pausing the queue until `now + 52m54s + resume_grace`.
4. `queue.ParseResetTime` accurately parses relative `"Resets in 52m54s"` durations (including `XhYmZs`, `YmZs`, `Ym`, `Zs` combinations) instead of falling back to the 30-minute `fallback_pause_minutes` default (which would wake up ~23 minutes too early and immediately hit the quota again).

## Actual Behaviour

The run terminates as an unclassified hard failure (`status=failed`, `failure_reason=""`). No `queue.rate_limit` event is emitted, the queue is not paused, no failover is attempted, and the job is marked `StateFailed` in the queue without being re-enqueued for auto-restart.

## Root Cause

Four gaps across `internal/agent/` and `internal/queue/` prevent `gemini-cli` quota errors from reaching the rate-limit / auto-restart path:

1. **`gemini-cli` stderr is never inspected for rate limits, and non-NDJSON stdout degrades to plain `output` events**
   - In `internal/agent/gemini_cli.go:110-165`, `stderr` is only copied into `logWriter` and the `StderrTail` ring buffer (`rb`), never forwarded to `progressCh`.
   - Even if `error:` / `AGY_ERROR:` lines arrive on `stdout`, they are not JSON objects containing an `"event"` key, so `gemini_cli.go:135-142` wraps them as `{"type": "output", "text": line + "\n"}`.
   - On exit, `cliProcess.Wait()` returns a plain `*exec.ExitError` (not `*RunError`), so the post-`Wait` `queue.rate_limit` check at `internal/agent/agent.go:1594-1606` does not fire.

2. **`extractRateLimitText` only recognises Claude Code `stream-json` shapes**
   - `internal/agent/agent.go:3039-3086` only matches:
     - top-level `ev["error"] == "rate_limit"`
     - nested `ev["error"].type` containing `"rate_limit"` or `"overloaded"`
     - `ev["type"] == "result"` with `ev["is_error"] == true`
   - It ignores `{"type": "output", "text": "..."}` events, `agy` `{"event": "result", ...}` error events (`internal/agent/agy_result.go`), and `proc.StderrTail()` after `proc.Wait()`.
   - Additionally, `looksLikeQuotaExhausted` (`internal/agent/agent.go:3116`) does not match `"quota reached"` or `"RESOURCE_EXHAUSTED"` unless `"429"` also happens to be present.

3. **`ClassifyRunError` has no classification for `AGY_ERROR` / `RESOURCE_EXHAUSTED` / HTTP 429**
   - `internal/agent/errors.go:180-243` matches `http 402` / `insufficient_quota` / `credit balance is too low`, `401`/`403`, context-window errors, etc., but has no branch for `RESOURCE_EXHAUSTED` or `AGY_ERROR` / 429 quota limits.
   - Consequently `agent.failed` is broadcast with `failure_reason: ""`, and the dispatcher's `default` branch (`internal/queue/dispatcher.go:489-496`) marks the job terminally failed with no pause, retry, or failover.

4. **`ParseResetTime` does not parse relative `"Resets in <duration>"` strings**
   - `internal/queue/parser.go:28-144` only supports:
     1. RFC3339 timestamps
     2. `"retry after N seconds|minutes"`
     3. `"resets HH:MMam/pm (TZ)"`
     4. `"resets HH:MMam/pm"`
   - It cannot parse `"Resets in 52m54s"` (or `"Resets in 1h12m30s"`, `"Resets in 45s"`), so `handleRateLimit` (`internal/queue/dispatcher.go:993-1002`) would log `"queue: rate-limit text not parsed; using fallback pause"` and pause for only `fallback_pause_minutes` (default 30 min) instead of 52m54s.

## Logs / Output

```text
# kaos-control agent run 758c0fd4d53d1cae
# agent=test-developer role=test-developer driver=gemini-cli provider= model=gemini-4-neon
# args=[--dangerously-skip-permissions --output-format stream-json --add-dir /Users/keith/Code/kaos-control --print-timeout 24h --prompt You are a test developer for the Innovation Maker project.
Read the test plan at lifecycle/test-plans/agent-definition-of-done-5-test.md and implement integration tests
in the repo-root tests/ directory.

error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 52m54s.
AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 52m54s.","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true,"error_id":"335c28e6-567d-46e4-8480-27d555f6a3d5-192"}
```

## Suggested Fix

### 1. Parse `AGY_ERROR:` payloads and `gemini-cli` quota output in `internal/agent/`

- Add a helper (e.g. `extractAgyRateLimit(text string) (rawText string, kind RateLimitKind, ok bool)`) that:
  1. Looks for an `AGY_ERROR:` prefix on a line, parses the trailing JSON object (`short_error`, `status`, `error_code`, `retryable`), and matches:
     - `status == "RESOURCE_EXHAUSTED"` or `error_code == 429` → `RateLimitKindRateLimit` with `rawText = short_error` (falling back to the raw line if `short_error` is empty).
     - `status == "UNAVAILABLE"` / `"OVERLOADED"` or `error_code == 503` / `529` (when `retryable` is true) → `RateLimitKindOverloaded`.
     - Does **not** treat non-rate-limit `AGY_ERROR`s (e.g. 400 invalid argument, 401/403 auth errors) as rate limits.
  2. Falls back to matching plain-text quota lines such as `quota reached` / `RESOURCE_EXHAUSTED` (extend `quotaExhaustedRE` in `internal/agent/agent.go:3116` conservatively with `quota reached|resource_exhausted` so plain `error: Individual quota reached... Resets in 52m54s.` is also matched if `AGY_ERROR:` is absent).
- Wire this detection in **two places** in `internal/agent/agent.go`, guarded by a per-run `rateLimitBroadcasted bool` so `queue.rate_limit` is broadcast **at most once** per run (preventing duplicate events when both `error:` and `AGY_ERROR:` lines appear):
  1. **Mid-stream (`extractRateLimitText`)**: inspect `{"type": "output", "text": "..."}` events and `agy` `{"event": "result", "result": {"status": ..., "response": ...}}` error events (note `agy` uses `"event": "result"`, not `"type": "result"`). Prefer `AGY_ERROR` over plain text when present in the same chunk.
  2. **Post-`proc.Wait()` fallback** (`internal/agent/agent.go:1594-1606`, before `agent.failed` is broadcast at line 2169): when `waitErr != nil` and `!rateLimitBroadcasted`, inspect `proc.StderrTail()` (and `resultEventText` if any) using `extractAgyRateLimit` (and `looksLikeQuotaExhausted` for CLI drivers). If matched, broadcast `queue.rate_limit` with `run_id`, `raw_text`, and `kind`.
- Ensure `maskSecretsInText` is applied to `raw_text` before broadcasting/logging (per `lifecycle/architecture/standards/secrets-handling.md`).
- Confirm `watchRunEvents` (`internal/queue/dispatcher.go:713-768`) receives `queue.rate_limit` before `agent.failed` so the dispatcher enters `handleClassifiedFailure` → `handleRateLimit` (or failover).

### 2. Parse `"Resets in <duration>"` in `internal/queue/parser.go`

- Add a new branch in `ParseResetTime` (`internal/queue/parser.go:28-59`) for relative `"resets in <go-duration>"` phrases — e.g.:
  - Pattern: `(?i)resets?\s+in\s+((?:\d+\s*[hms])+)` (normalising optional whitespace between components like `"1h 5m"` → `"1h5m"` before calling `time.ParseDuration`, and also handling `"Resets in 52m54s"`, `"Resets in 45s"`, `"Resets in 2h"`, `"Resets in 1h2m3s"`).
  - Return `now.Add(d), true` when `d > 0`.
  - Keep existing patterns (RFC3339, `retry after N seconds|minutes`, `resets HH:MMam/pm [(TZ)]`) intact and ordered cleanly so `"resets in ..."` never collides with `"resets 8pm"`.

### 3. Check interaction with partial-commit check (note)

- Note that if a `gemini-cli` run had already made git commits before hitting the quota limit, `handleRateLimit` invokes `restartOrHold` (`internal/queue/dispatcher.go:1024`), which interacts with [[partial-commit-check-too-broad]]. That is tracked separately — do not change `restartOrHold` semantics in this defect.

## Verification / Acceptance Criteria

- [ ] **Unit tests in `internal/queue/parser_test.go`**:
  - `"Individual quota reached. ... Resets in 52m54s."` → `now.Add(52*time.Minute + 54*time.Second)`.
  - Full `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): ... Resets in 52m54s.", ...}` line → `now.Add(52*time.Minute + 54*time.Second)`.
  - Variants: `"Resets in 45s"`, `"Resets in 2h"`, `"Resets in 1h5m30s"`, `"resets in 10m"` (case-insensitive), `"Resets in 0s"` rejected (`ok=false`).
  - Existing RFC3339, `retry after`, and wall-clock `resets HH:MMam/pm` tests remain green.
- [ ] **Unit tests in `internal/agent/`** (e.g. `agent_test.go` / `gemini_cli_test.go`):
  - Fake `agy` binary emitting the exact `error:` + `AGY_ERROR:` lines on **stderr** and exiting non-zero → supervisor broadcasts **exactly one** `queue.rate_limit` event with `kind: "rate_limit"` and `raw_text` containing `"Resets in 52m54s"`, **before** `agent.failed`.
  - Fake `agy` binary emitting the same lines on **stdout** → same single `queue.rate_limit` broadcast (no duplicate).
  - Non-quota `AGY_ERROR` (e.g. `error_code: 400`, `status: "INVALID_ARGUMENT"`, `retryable: false`, or `error_code: 401`, `status: "UNAUTHENTICATED"`) → does **not** broadcast `queue.rate_limit`.
- [ ] **Dispatcher / queue test in `internal/queue/`**:
  - End-to-end test where a `gemini-cli` run hits the `AGY_ERROR` `RESOURCE_EXHAUSTED (code 429) ... Resets in 52m54s` failure → queue pauses with `paused_until ≈ now + 52m54s + resume_grace` (not the 30m fallback), job is re-enqueued at the head with `attempts = 2`, and automatically resumes after the pause window.
- [ ] `go build ./...`, `go vet ./...`, and `go test ./internal/agent/... ./internal/queue/...` all pass.
