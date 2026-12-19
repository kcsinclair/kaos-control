---
title: Per-Agent Sampling Parameters
type: requirement
status: blocked
lineage: agent-sampling-parameters
created: "2026-12-20T08:17:26+10:00"
priority: normal
parent: lifecycle/ideas/agent-sampling-parameters.md
labels:
    - feature
    - open-provider-support
    - agents
release: KC-Release6
assignees:
    - role: product-owner
      who: agent
---

# Per-Agent Sampling Parameters

Parent: [[ideas/agent-sampling-parameters]].
Relates to: [[open-provider-support]], [[provider-model-for-agents]], [[local-model-operability]], [[agent-logging-provider-driver]], [[inline-driver-provider-abstraction]], [[agent-editor-incomplete-config-load]], [[agent-switchover-and-failover]], [[agent-run-summary-panel]], [[architecture-summary]], [[secrets-handling]], [[index-is-a-cache]].

## Problem

Agent model invocations across `openai-compatible`, `gemini`, and `inline` (`ideachat`) paths currently omit all generation sampling parameters (other than an internal `MaxTokens` field on `ideachat.ModelConfig` that is not wired to configuration). Every agent run therefore inherits whatever defaults the upstream provider or local inference server happens to apply.

This creates four concrete operational limitations:

1. **No role-appropriate determinism or creativity control**: Analytical, review, and code-generation agents cannot be pinned to low `temperature` (including `0` for greedy decoding), while exploratory or ideation agents cannot be given higher creativity settings.
2. **Inability to follow model-author recommendations**: Open-weight models commonly hosted via llama.cpp, vLLM, Ollama, or OpenRouter (such as Qwen and Gemma coding models) document specific `temperature`, `top_p`, `top_k`, `min_p`, and `repeat_penalty` combinations required for reliable tool calling and code quality.
3. **Uncontrolled output length**: Operators cannot cap verbose local models with `max_tokens` or raise low server defaults that truncate long file-writing responses.
4. **Non-reproducible evaluation and debugging**: Operators cannot supply a fixed `seed` for repeatable runs or inspect the exact sampling configuration that produced a historical run in the run log and run detail view.

This requirement brings the per-agent sampling concept originated by Hugo Burton in GitHub PR #25 onto the `openai-compatible` + `providers` architecture ([[open-provider-support]]), extends it to common standard and inference-server sampling knobs, and adds consistent support for the `gemini` REST API and `inline` (`ideachat`) paths while preserving strict backwards compatibility.

## Goals / Non-goals

### Goals

- Support an optional `sampling` configuration block on each agent in `lifecycle/config.yaml` and optional provider-level default `sampling` settings on each provider in `~/.kaos-control/config.yaml`.
- Guarantee strict backwards compatibility: unset parameters are completely omitted from outbound API requests (no implicit code-level defaults), while explicit zero values (such as `temperature: 0`) are transmitted verbatim.
- Enforce clear per-field precedence: agent override > active provider default > omitted (model/provider default), including across provider failover.
- Support standard OpenAI-compatible sampling fields, common local-inference extensions (`top_k`, `min_p`, `repeat_penalty`), an optional `extra_body` pass-through map for `openai-compatible` providers, and mapped `generationConfig` fields for the `gemini` REST API driver.
- Apply the same `sampling` resolution to `inline` (`ideachat`) calls routed through an `openai-compatible` provider.
- Validate all configured ranges and invariants at config load and API write time with clear errors naming the provider/agent and field, and emit non-fatal warnings when `sampling` is configured on CLI drivers that cannot apply it.
- Handle HTTP 400 unsupported-parameter rejections from strict `openai-compatible` servers gracefully via targeted fallback retry or clear parameter-naming error reporting.
- Record the effective sampling parameters used for each run in the run log header and `agent_runs` record, and expose them read-only in the agent, provider, and run detail UI.

### Non-goals

- Per-run, per-prompt, or per-role sampling overrides inside a single agent definition.
- Passing sampling flags to external CLI subprocess drivers (`claude-code-cli`, `claude-mediated`, `claude-env`, `codex-cli`, `gemini-cli`, `shell-stub`).
- Reintroducing or modifying the separate `llama.cpp` driver from PR #25 (superseded by `openai-compatible` + `providers`).
- Full UI form editing of sampling parameters in v1 (UI is read-only in v1; YAML and Provider REST API are the authoring surfaces, while UI saves must preserve existing YAML `sampling` blocks untouched).
- Analytics report grouping, filtering, or A/B comparison charts by sampling preset in `ReportsView.vue` (deferred to a future iteration).

## Detailed Requirements

### Architecture-Breaking Requirements

None. Every requirement below conforms to [[architecture-summary]], [[modular-monolith]], [[go-vue]], and the recorded ADRs and standards:

- **Single self-contained binary ([[adr-0003-pure-go-sqlite-index]], [[adr-0004-embedded-spa-single-binary]])**: Satisfied. All backend changes live in existing Go packages (`internal/config`, `internal/agent`, `internal/ideachat`, `internal/index`, `internal/http`), using the existing pure-Go `modernc.org/sqlite` driver and embedded Vue 3 SPA. No external services or cgo dependencies are introduced.
- **Local filesystem is the source of truth ([[index-is-a-cache]])**: Satisfied. Agent sampling configuration is authored in `lifecycle/config.yaml` and provider defaults in `~/.kaos-control/config.yaml`. The new nullable `sampling_json` column on `agent_runs` caches the resolved execution snapshot (matching existing `driver`/`provider`/`model` run metadata), while the per-run log file on disk also records `# sampling=...`.
- **Mediated agent execution and filesystem sandboxing ([[adr-0006-mediated-agent-driver-permission-model]], [[filesystem-sandboxing]])**: Satisfied. Sampling parameters affect only model token-generation requests and do not alter tool mediation, `allowed_write_paths`, bash allow/deny policy, or sandbox path resolution.
- **Secrets handling ([[secrets-handling]])**: Satisfied. Sampling parameters are non-secret generation settings; `extra_body` is explicitly restricted to non-secret request options and run-log masking remains active across all logged request/error output.
- **Direct-served, no trusted proxy hop ([[adr-0001-no-header-based-client-ip-trust]])**: Unaffected.

No new ADR is required.

### Functional Requirements

#### FR-1: Configuration Schema (`SamplingConfig`)

- **FR-1.1**: Introduce a `SamplingConfig` struct in `internal/config` with pointer/nullable scalar fields so that "unset" (`nil`) is strictly distinguishable from an explicit zero value (`0` or `0.0`):

  | YAML / JSON key | Go type | Valid range / rule | OpenAI-compatible wire key | Gemini API (`generationConfig`) wire key |
  | --- | --- | --- | --- | --- |
  | `temperature` | `*float64` | finite, `0.0 <= v <= 2.0` | `temperature` | `temperature` |
  | `top_p` | `*float64` | finite, `0.0 <= v <= 1.0` | `top_p` | `topP` |
  | `top_k` | `*int` | `v >= 0` | `top_k` | `topK` |
  | `min_p` | `*float64` | finite, `0.0 <= v <= 1.0` | `min_p` | *(not applicable)* |
  | `max_tokens` | `*int` | `v > 0` | `max_tokens` | `maxOutputTokens` |
  | `seed` | `*int` | any integer | `seed` | `seed` |
  | `presence_penalty` | `*float64` | finite, `-2.0 <= v <= 2.0` | `presence_penalty` | `presencePenalty` |
  | `frequency_penalty` | `*float64` | finite, `-2.0 <= v <= 2.0` | `frequency_penalty` | `frequencyPenalty` |
  | `repeat_penalty` | `*float64` | finite, `v > 0.0` | `repeat_penalty` | *(not applicable)* |
  | `stop` | `[]string` | elements must be non-empty strings | `stop` | `stopSequences` |
  | `extra_body` | `map[string]any` | non-reserved keys; JSON-serialisable values | merged at top level | *(not applicable)* |

- **FR-1.2**: Add an optional `Sampling *SamplingConfig` field (`yaml:"sampling,omitempty" json:"sampling,omitempty"`) to:
  - `config.AgentConfig` (and `agentConfigRaw` / `AgentConfig.UnmarshalYAML`) in `lifecycle/config.yaml`.
  - `config.ProviderConfig` in `~/.kaos-control/config.yaml`.
- **FR-1.3**: Provide an `IsEmpty() bool` helper on `*SamplingConfig` returning `true` when the receiver is `nil` or every field is `nil` / empty (`len(Stop) == 0` and `len(ExtraBody) == 0`).

#### FR-2: Strict Backwards Compatibility & Zero-Value Fidelity

- **FR-2.1**: **Omit when unset**: If a sampling parameter is unset at both the agent and provider levels, its JSON key MUST be omitted completely from the outbound HTTP request body.
- **FR-2.2**: **No implicit defaults in code**: Neither `internal/config`, `internal/agent`, nor `internal/ideachat` may inject fallback sampling values (such as `temperature: 0.7` or `max_tokens: 4096`) when a field is unset.
- **FR-2.3**: **Zero values preserved**: Explicit zero values (`temperature: 0`, `top_p: 0`, `top_k: 0`, `min_p: 0`, `seed: 0`, `presence_penalty: 0`, `frequency_penalty: 0`) MUST be serialised and transmitted as `0` in outbound requests (never treated as unset).
- **FR-2.4**: **Byte-identical baseline**: Existing `lifecycle/config.yaml` and `~/.kaos-control/config.yaml` files without a `sampling` block MUST load unchanged, and drivers MUST emit byte-identical request payloads compared to current behaviour (for `gemini`, the `generationConfig` key itself MUST be omitted when no Gemini-supported sampling field is set).

#### FR-3: Precedence & Effective Resolution

- **FR-3.1**: Provide `config.EffectiveSampling(agent, provider *SamplingConfig) *SamplingConfig` performing a **per-field** merge:
  1. For each scalar field: use the agent value if non-nil; otherwise use the provider value if non-nil; otherwise leave `nil`.
  2. For `stop`: use the agent's non-empty `stop` slice if set; otherwise use the provider's non-empty `stop` slice if set; otherwise leave empty.
  3. For `extra_body`: shallow-merge key by key, starting with the provider's `extra_body` map and overwriting with any matching keys from the agent's `extra_body` map.
  4. If the resulting merged `SamplingConfig` is empty, return `nil`.
- **FR-3.2**: **Failover awareness ([[agent-switchover-and-failover]])**: When an agent is currently switched or failed over to an alternate provider (resolved via `config.EffectiveProvider`), provider-level `sampling` defaults MUST be taken from the **effective active provider**, not the bypassed primary provider.

#### FR-4: Validation & Driver-Compatibility Warnings

- **FR-4.1**: Provide `config.ValidateSampling(scope string, s *SamplingConfig) error` called from:
  - `validateApp` for each provider in `~/.kaos-control/config.yaml`,
  - `validateProject` for each agent in `lifecycle/config.yaml`,
  - `POST /api/providers` and `PUT /api/providers/:name` (returning HTTP 400 on violation).
- **FR-4.2**: Validation errors MUST identify the offending agent or provider name and exact field path, following existing validation formatting (e.g., `project config: agent "backend-developer-local" sampling.temperature must be between 0 and 2, got 2.5`; `providers[0] "local-llama": sampling.max_tokens must be > 0, got 0`).
- **FR-4.3**: Validation MUST reject:
  - Any float field whose value is `NaN` or `±Inf`.
  - Any scalar field outside the valid range in FR-1.1.
  - Any `stop` entry that is an empty string (`""`).
  - Any `extra_body` key that matches a reserved protocol key (`model`, `messages`, `tools`, `stream`, `stream_options`, `usage`, `contents`, `systemInstruction`, `generationConfig`) or collides with a first-class typed sampling key (`temperature`, `top_p`, `top_k`, `min_p`, `max_tokens`, `seed`, `presence_penalty`, `frequency_penalty`, `repeat_penalty`, `stop`) — forcing operators to use the validated first-class field rather than bypassing range checks via `extra_body`.
  - Any `extra_body` value that cannot be marshalled to JSON.
- **FR-4.4**: **CLI / unsupported driver warnings (non-fatal)**:
  - When a non-empty `sampling` block is configured on an agent whose driver does not accept sampling parameters (`claude-code-cli`, `claude-mediated`, `claude-env`, `codex-cli`, `gemini-cli`, `shell-stub`, or `inline` with empty `provider`), `LoadProject` MUST succeed and emit a structured `slog.Warn` naming the agent, its driver, and noting that `sampling` parameters will be ignored.
- **FR-4.5**: **Partial-support warnings for `gemini` (non-fatal)**:
  - When `driver: gemini` has `min_p`, `repeat_penalty`, or `extra_body` configured, `LoadProject` MUST succeed and emit a structured `slog.Warn` naming the agent and each unsupported field that will be omitted at runtime.

#### FR-5: `openai-compatible` Driver Integration & HTTP 400 Fallback

- **FR-5.1**: Pass the effective resolved `*config.SamplingConfig` onto `agent.Run.Sampling` in `agent.Manager.StartRunWithOptions` (resolving against the active provider's `Sampling`).
- **FR-5.2**: In `OpenAICompatibleDriver.Start` (`internal/agent/openai_compatible.go`), apply every non-nil field of `run.Sampling` and every entry of `run.Sampling.ExtraBody` inside `buildReqBody()` so that all agent turns — including multi-turn tool-call turns and mid-stream disconnect retries — carry the resolved sampling parameters.
- **FR-5.3**: **Preflight exclusion**: Preflight capability probes (`VerifyToolCapability` and `probeModelAvailability` in `internal/agent/openai_preflight.go`) MUST NOT apply agent or provider `sampling` parameters; they keep their fixed `max_tokens: 1` probe payload.
- **FR-5.4**: **HTTP 400 unsupported-parameter detection and fallback**:
  - Mirroring the existing `usageParamsSupported` / `isUsageParamError` fallback in `openai_compatible.go`: if a turn receives HTTP 400 and the response body indicates an unsupported/unknown parameter matching one or more keys actually sent from `run.Sampling` (standard extensions such as `top_k`, `min_p`, `repeat_penalty`, `seed`, penalties, `stop`, or keys from `extra_body`), the driver MUST:
    1. Drop the rejected key(s) from the active sampling map for the remainder of the run,
    2. Emit a `slog.Warn` and a per-run log comment `# sampling_param_unsupported: provider=<name> dropped=<comma-separated-keys>`, and
    3. Retry the turn immediately without consuming the mid-stream disconnect retry budget.
  - Fallback retries MUST be bounded so a single turn cannot loop (each parameter may be dropped at most once per run).
  - If HTTP 400 occurs for a parameter that cannot be dropped (e.g., an invalid value rejected by the provider, or a retry still returns 400), the run MUST fail with an error message naming the provider, HTTP status, and the offending parameter name when identifiable from the response body.

#### FR-6: `gemini` REST API Driver Integration

- **FR-6.1**: Extend `geminiRequest` in `internal/agent/gemini.go` with an optional `GenerationConfig *geminiGenerationConfig` (`json:"generationConfig,omitempty"`), where every field inside `geminiGenerationConfig` uses pointer types (or `omitempty` slice for `stopSequences`) mapped per FR-1.1 (`temperature`, `topP`, `topK`, `maxOutputTokens`, `seed`, `presencePenalty`, `frequencyPenalty`, `stopSequences`).
- **FR-6.2**: Populate `GenerationConfig` only when at least one Gemini-supported field in `run.Sampling` is set; leave it `nil` (omitted from JSON) otherwise.
- **FR-6.3**: Silently omit `min_p`, `repeat_penalty`, and `extra_body` from the Gemini payload (having warned per FR-4.5).

#### FR-7: `inline` (`ideachat`) Integration

- **FR-7.1**: Extend `ideachat.ModelConfig` with an optional `Sampling *config.SamplingConfig` field.
- **FR-7.2**: In `resolveIdeaCaptureConfig` (`internal/http/idea_chat.go`), when an `inline` agent resolves a `provider`, compute `config.EffectiveSampling(agent.Sampling, provider.Sampling)` and attach it to `ModelConfig.Sampling`.
- **FR-7.3**: In `openAICompleter.Complete` (`internal/ideachat/openai_completer.go`), build the `/v1/chat/completions` request payload with all set fields from `cfg.Sampling` (including `extra_body`), omitting unset fields. If `cfg.Sampling` does not set `max_tokens` and `cfg.MaxTokens > 0`, preserve existing `cfg.MaxTokens` behaviour; if `cfg.Sampling.MaxTokens` is set, it takes precedence.
- **FR-7.4**: When `ModelConfig.Provider == nil` (Claude CLI fallback), `ModelConfig.Sampling` is ignored.

#### FR-8: Observability, Persistence, and REST APIs

- **FR-8.1**: **Run log header**: When a run executes on a sampling-capable driver (`openai-compatible`, `gemini`) with non-empty effective sampling parameters, the run log header MUST include a `# sampling=<compact-json>` line listing only the effective parameters actually resolved for that run. When no sampling parameters are set (or on CLI drivers where sampling is ignored), omit the `# sampling=` line.
- **FR-8.2**: **Run record persistence**:
  - Add a nullable `sampling_json TEXT` column to the `agent_runs` SQLite table via an idempotent `ALTER TABLE agent_runs ADD COLUMN sampling_json TEXT` migration in `internal/index/index.go`.
  - Add `Sampling *config.SamplingConfig` (`json:"sampling,omitempty"`) to `index.AgentRunRow`.
  - Stamp the effective resolved `Sampling` onto the run row at run insertion (for sampling-capable drivers when non-empty; `NULL` otherwise). Legacy rows with `NULL` MUST decode cleanly with `Sampling == nil`.
- **FR-8.3**: **Agents API (`GET /api/p/:project/agents`)**:
  - Extend `agentSummary` with:
    - `sampling` (`*config.SamplingConfig`, `omitempty`): the agent's own configured `sampling` block from `lifecycle/config.yaml`.
    - `effective_sampling` (`*config.SamplingConfig`, `omitempty`): the resolved merge of agent `sampling` over its effective active provider's `sampling` (omitted when empty or for CLI drivers where sampling does not apply).
- **FR-8.4**: **Providers API (`/api/providers`, `/api/providers/:name`)**:
  - `GET /api/providers` and `GET /api/providers/:name`: include `sampling` on each provider object in `maskedProviders()` when non-empty.
  - `POST /api/providers`: accept optional `sampling`, validate via `config.ValidateSampling`, and persist to `~/.kaos-control/config.yaml`.
  - `PUT /api/providers/:name`: accept optional `sampling` using presence detection (e.g., `json.RawMessage` / wrapper) so that:
    - Omitting `"sampling"` from the PUT body preserves the provider's existing `sampling` configuration untouched (preventing UI edits to URL/headers/API key from wiping YAML-configured defaults).
    - Sending `"sampling": null` or `"sampling": {}` clears the provider's `sampling` defaults.
    - Sending a non-empty `"sampling"` object validates and updates it.

#### FR-9: Read-Only UI Display & Safe Config Round-Trip

- **FR-9.1**: **Agent panel / settings view**: Display a read-only summary of effective sampling parameters (e.g., compact key=value pills such as `temp=0.2`, `top_p=0.9`, `max_tokens=8192`) in the agent configuration/detail view when non-empty, distinguishing agent overrides from provider-inherited defaults where applicable. Hide the section when no sampling parameters are configured.
- **FR-9.2**: **Provider settings view**: Display a read-only summary of configured provider default sampling parameters in `ProviderSettingsView.vue` when non-empty.
- **FR-9.3**: **Run detail modal (`RunDetailModal.vue`)**: Display a compact read-only "Sampling" metadata row in the run detail header showing `run.sampling` key-value pairs whenever the run recorded non-empty sampling parameters; omit the row when unset.
- **FR-9.4**: **Lossless UI round-trip ([[agent-editor-incomplete-config-load]])**: Editing and saving an agent via `AgentConfigForm.vue` or a provider via `ProviderForm.vue` MUST preserve any existing `sampling` block (including `extra_body` and zero values) without stripping or altering it.

### Non-Functional Requirements

- **NFR-1: Security & Secret Hygiene ([[secrets-handling]])**: Neither `sampling` nor `extra_body` may bypass existing API-key or `RunSecret` masking in run logs and error messages. Documentation and config comments MUST note that `extra_body` is non-secret and must never hold tokens or credentials.
- **NFR-2: Deterministic Serialisation**: Run log `# sampling=...` lines and `sampling_json` snapshots MUST serialise deterministically (sorted JSON object keys, standard Go `encoding/json`) and omit unset keys.
- **NFR-3: Zero Performance Overhead**: Sampling resolution and validation run in-memory at config load and run start with negligible (< 1 ms) overhead and no extra network requests.
- **NFR-4: Attribution & Delivery**: The implementing commit(s) MUST include a `Co-Authored-By` trailer crediting Hugo Burton, and GitHub PR #25 MUST be closed with a link to the merged commit.

## Acceptance Criteria

- [ ] An `openai-compatible` agent with no `sampling` block (and a provider with no `sampling` block) sends a byte-identical `/v1/chat/completions` JSON request body to current behaviour (verified by unit test).
- [ ] A `gemini` agent with no `sampling` block omits `generationConfig` completely and sends a byte-identical request body to current behaviour (verified by unit test).
- [ ] Explicit zero values (`temperature: 0`, `top_p: 0`, `top_k: 0`, `min_p: 0`, `seed: 0`, `presence_penalty: 0`, `frequency_penalty: 0`) are serialised as `0` in outbound requests rather than omitted.
- [ ] Per-field precedence works as specified: agent fields override provider defaults, unset agent fields inherit provider defaults, and fields unset in both are omitted; under provider failover ([[agent-switchover-and-failover]]), defaults are inherited from the active failover provider.
- [ ] `extra_body` keys are shallow-merged (agent over provider) and emitted on `openai-compatible` requests; reserved protocol keys (`model`, `messages`, `tools`, `stream`, `stream_options`, `usage`) and collisions with typed sampling keys are rejected at validation time.
- [ ] Preflight capability probes (`VerifyToolCapability` in `internal/agent/openai_preflight.go`) continue to send `max_tokens: 1` unaffected by agent/provider `sampling`.
- [ ] Out-of-range values (e.g., `temperature: 2.5`, `top_p: -0.1`, `max_tokens: 0`, `repeat_penalty: 0`, `presence_penalty: 3`, empty `stop` string, `NaN`/`Inf`) are rejected at config load and on `POST/PUT /api/providers` with errors naming the agent/provider and exact field.
- [ ] Configuring `sampling` on CLI drivers (`claude-code-cli`, `claude-mediated`, `claude-env`, `codex-cli`, `gemini-cli`) logs a non-fatal warning naming the agent and driver, and runs succeed unchanged.
- [ ] Configuring `min_p`, `repeat_penalty`, or `extra_body` on a `gemini` agent logs a non-fatal warning and omits those fields from the Gemini `generationConfig` request; all supported Gemini fields (`temperature`, `topP`, `topK`, `maxOutputTokens`, `seed`, `presencePenalty`, `frequencyPenalty`, `stopSequences`) are mapped accurately.
- [ ] When an `openai-compatible` server returns HTTP 400 rejecting an unsupported sampling parameter (e.g., `min_p` or `repeat_penalty`), the driver logs `# sampling_param_unsupported`, drops the rejected parameter for the remainder of the run, and retries once without consuming disconnect retries; non-droppable HTTP 400 errors surface the rejected parameter name in the run failure message.
- [ ] `inline` (`ideachat`) agents bound to an `openai-compatible` provider apply resolved `sampling` parameters to `/v1/chat/completions` requests while preserving legacy `ModelConfig.MaxTokens` fallback when `sampling.max_tokens` is unset ([[inline-driver-provider-abstraction]]).
- [ ] Effective sampling parameters appear in the per-run log header (`# sampling=...`), are persisted in `agent_runs.sampling_json`, and are returned by `GET /api/p/:project/runs` and `GET /api/p/:project/runs/:run_id` ([[agent-logging-provider-driver]]).
- [ ] `GET /api/p/:project/agents` returns `sampling` and `effective_sampling`; `GET /api/providers` returns `sampling`; editing an agent or provider in the UI without modifying sampling preserves existing YAML `sampling` blocks untouched ([[agent-editor-incomplete-config-load]]).
- [ ] The UI displays read-only sampling parameter summaries in the agent details/settings view, provider settings view, and `RunDetailModal` header when configured, and hides them when unset ([[agent-run-summary-panel]]).
- [ ] Hugo Burton is credited with `Co-Authored-By` on the implementing commit(s) and PR #25 is closed with a link to the merged implementation.

## Open Questions

1. **Include `extra_body` in v1?** This requirement includes `extra_body` (scoped to `openai-compatible`, with reserved-key and typed-field collision rejection) so operators can pass provider-specific options such as OpenRouter `provider` routing or `reasoning` without schema changes. *(Recommendation: keep `extra_body` in v1 — minimal implementation complexity and prevents immediate follow-up churn for OpenRouter/llama.cpp users.)*
2. **Keep UI read-only in v1?** Consistent with the idea's "read-only to start" note, FR-9 displays configured and effective sampling values read-only while guaranteeing lossless round-trip on existing agent/provider form saves. *(Recommendation: keep UI read-only in v1 and add form inputs for sampling in a follow-up once usage patterns stabilise.)*
3. **Defer usage-report aggregation?** Effective sampling parameters are persisted on `agent_runs.sampling_json` and exposed via the runs API in v1, while `ReportsView.vue` / `internal/reports` grouping or filtering by sampling settings is out of scope. *(Recommendation: defer report aggregation until there is demand for comparing cost/success across sampling presets.)*
