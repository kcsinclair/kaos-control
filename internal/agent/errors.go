// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// Structured failure-reason codes (local-model-operability FR-3/NFR-2).
// These classify why an agent run failed so the UI can show actionable
// remediation instead of a raw stack trace. Not every run failure is
// classifiable — ClassifyRunError returns "" when it can't confidently
// match one of these.
const (
	FailureReasonToolsUnsupported      = "tools_unsupported"
	FailureReasonModelNotFound         = "model_not_found"
	FailureReasonModelUnloaded         = "model_unloaded"
	FailureReasonEndpointUnreachable   = "endpoint_unreachable"
	FailureReasonProviderDisconnected  = "provider_disconnected"
	FailureReasonInterruptedByRestart  = "interrupted_by_restart"
	FailureReasonContextWindowExceeded = "context_window_exceeded"
	// #nosec G101 -- a failure-reason label, not a credential; flagged only because the name contains "Token".
	FailureReasonTurnTokenCeiling     = "turn_token_ceiling"
	FailureReasonMaxIterationsReached = "max_iterations_reached"
	FailureReasonAuthError            = "auth_error"
	FailureReasonTimeout              = "timeout"
	FailureReasonInsufficientCredits  = "insufficient_credits"
	FailureReasonPostResultHang       = "post_result_hang"
	FailureReasonProcessKilled        = "process_killed"
	FailureReasonAgentError           = "agent_error"
)

// ErrMaxIterationsReached indicates the openai-compatible driver hit its
// max_tool_iterations cap without the model ever returning finish_reason:
// stop — i.e. the agent never completed its task.
var ErrMaxIterationsReached = errors.New("max tool iterations reached")

var (
	toolsUnsupportedRemediation = []string{
		"The model or provider rejected or silently dropped the tools parameter.",
		"Verify the model supports function calling (check the provider's model card).",
		"For llama-server, ensure it was started with --jinja and a tool-calling chat template.",
	}
	// providerDisconnectedRemediation covers a connection dropped after the
	// request was accepted, which is a different failure from an unreachable
	// endpoint: the base_url is correct and the server is running.
	//
	// The first version of this text blamed model swapping. Server-log forensics
	// on run 97078a4c1bf40c04 disproved that: the llama.cpp backend logged no
	// error, cancel, timeout, eviction, swap or restart, and the final request
	// completed normally ("natural end", 16 tokens, 9s). The client received
	// ZERO bytes for that turn and then a reset on the router port, with both
	// sides showing a multi-minute stall where no data flowed. The drop was in
	// the router hop, not the inference backend — so the remediation must not
	// send operators looking at the model.
	//
	// Note the reset can arrive with no bytes received at all, which makes the
	// turn safely retryable: no tokens were consumed and no partial output was
	// produced.
	// interruptedByRestartRemediation covers a run that was still in flight when
	// kaos-control itself restarted. Crash recovery fails the row wholesale, so
	// exit_code, stderr_tail and the terminal result are all absent — the run
	// looks like an unexplained failure even when the agent had already finished
	// its work and committed it (observed: run 2073eaa29f90f088, tech-writer,
	// which completed with is_error:false one second before a restart).
	interruptedByRestartRemediation = []string{
		"kaos-control restarted while this run was still in flight, so its outcome was never recorded.",
		"The agent may well have COMPLETED its work — check the run log for a terminal result event, and check git for a commit from this agent.",
		"Re-run only if the work is genuinely missing; agents are not always idempotent.",
		"Avoid restarting the server while long agent runs are in progress.",
	}

	providerDisconnectedRemediation = []string{
		"The connection was dropped after the request was accepted. The endpoint is reachable and this is usually transient.",
		"Check the hop in front of the model first. Where a router or proxy fronts the backend (llama.cpp's own router, llama-swap, nginx), the reset is often there rather than in the model — confirm by looking for a matching error in the BACKEND log before blaming the model.",
		"A clean backend log that shows the request completing normally means the response was lost on the way back; look at the proxy's timeouts and any idle-connection reaping.",
		"If the server does swap or unload models on demand, a swap can also reset in-flight streams — but verify it happened rather than assuming it.",
		"Retry the run. If the stream failed before any token arrived, nothing was consumed and the turn is safe to repeat.",
	}
	modelUnloadedRemediation = []string{
		"The provider reported the model as unloaded or failed to allocate memory for it.",
		"For Ollama/llama.cpp, confirm the host has enough free RAM/VRAM for this model's quantization.",
		"Retry once the server finishes loading, or choose a smaller quantization.",
	}
	contextWindowRemediation = []string{
		"The model's context window was exceeded during prompt generation or a multi-turn loop.",
		"Shorten the input artifact, reduce max_tool_iterations, or choose a model with a larger context window.",
	}
	turnTokenCeilingRemediation = []string{
		"The model hit its per-turn generation token limit without completing a tool call.",
		"Increase the provider's per-request max_tokens, if configurable, or simplify the prompt.",
	}
	maxIterationsRemediation = []string{
		"The agent reached max_tool_iterations without finishing its task.",
		"Increase 'max_tool_iterations' on this agent's config, or split the target artifact into smaller milestones.",
	}
	authErrorFailureRemediation = []string{
		"The provider rejected the request as unauthorized (401/403).",
		"Verify the provider's 'api_key' is set and has not expired or been revoked.",
	}
	insufficientCreditsRemediation = []string{
		"The provider account has run out of credit (HTTP 402 or insufficient_quota).",
		"Add credit to the provider account, or raise the spending limit on this API key.",
		"If the account still has some credit, other requests in flight may have reserved it: wait for them to finish, or run fewer agents at once.",
		"To keep working now, switch this agent to another provider.",
	}
	runTimeoutRemediation = []string{
		"The run exceeded its configured timeout_minutes.",
		"Increase 'timeout_minutes' on this agent's config, or check whether the provider is unusually slow/overloaded.",
	}
	hardCeilingTimeoutRemediation = []string{
		"The run hit the app-level hard run-duration ceiling (agent.max_run_duration_minutes) and was terminated so it could not hold a concurrency slot and lineage lock indefinitely.",
		"Inspect the run log to check whether the process hung or genuinely needed more time.",
		"Raise 'max_run_duration_minutes' under 'agent:' in ~/.kaos-control/config.yaml or configure an explicit per-agent 'timeout_minutes'.",
	}
	postResultHangRemediation = []string{
		"The agent emitted its terminal result event, but the CLI process did not exit within the post-result grace period and was terminated.",
		"Inspect the run log around '# result_received=' and '# post_result_terminated=' to review what the agent reported before hanging.",
		"If the CLI needs longer to flush or shut down helpers after finishing, increase 'post_result_grace_seconds' under 'agent:' in ~/.kaos-control/config.yaml.",
	}
	processKilledRemediation = []string{
		"The agent subprocess was terminated by a signal (exit code -1) without exiting cleanly.",
		"Check host memory/OOM logs and the run log (around '# result_received=' and '# finished=') to see why the process died.",
		"Inspect `git status` before re-running in case the agent left partial changes.",
	}
	agentErrorRemediation = []string{
		"The agent CLI reported an error in its terminal result event.",
		"Inspect error_details.result_error and the run log for the exact failure message returned by the CLI.",
		"Retry once the underlying API or environment issue is resolved.",
	}
)

// ClassifyRunError inspects a driver failure (err), the run's captured
// stderr tail, and any extra structured details, and returns a
// FailureReason* code with matching remediation steps and a sanitized
// errorDetails map suitable for persistence and WebSocket broadcast.
// Returns reason == "" when the failure doesn't match a known pattern —
// callers should treat that as "unclassified", not an error.
//
// Matching precedence: known sentinel errors (from this driver's own
// preflight/streaming code) first, then *RunError's HTTP classification,
// then best-effort text matching against err/stderr for patterns emitted by
// third-party providers we don't control (llama.cpp, Ollama, OpenRouter,
// etc). All returned text is passed through maskSecretsInText first
// (standards/secrets-handling.md).
func ClassifyRunError(err error, stderr string, details map[string]any) (reason string, remediation []string, errorDetails map[string]any) {
	if err == nil && strings.TrimSpace(stderr) == "" {
		return "", nil, nil
	}

	reason, remediation = classifyReason(err, stderr)
	if reason == "" {
		return "", nil, nil
	}

	errorDetails = make(map[string]any, len(details)+2)
	for k, v := range details {
		if s, ok := v.(string); ok {
			errorDetails[k] = maskSecretsInText(s)
		} else {
			errorDetails[k] = v
		}
	}
	if err != nil {
		errorDetails["message"] = maskSecretsInText(err.Error())
	}
	if excerpt := strings.TrimSpace(stderr); excerpt != "" {
		if len(excerpt) > 500 {
			excerpt = excerpt[len(excerpt)-500:]
		}
		errorDetails["stderr_excerpt"] = maskSecretsInText(excerpt)
	}

	return reason, remediation, errorDetails
}

func classifyReason(err error, stderr string) (string, []string) {
	switch {
	case errors.Is(err, ErrModelNotFound):
		return FailureReasonModelNotFound, modelNotFoundRemediation
	case errors.Is(err, ErrEndpointUnreachable):
		return FailureReasonEndpointUnreachable, endpointUnreachableRemediation
	case errors.Is(err, ErrToolsUnsupported), errors.Is(err, ErrToolsSilentlyDropped):
		return FailureReasonToolsUnsupported, toolsUnsupportedRemediation
	case errors.Is(err, ErrModelLoadTimeout):
		return FailureReasonModelUnloaded, modelUnloadedRemediation
	case errors.Is(err, ErrMaxIterationsReached):
		return FailureReasonMaxIterationsReached, maxIterationsRemediation
	case errors.Is(err, context.DeadlineExceeded):
		return FailureReasonTimeout, runTimeoutRemediation
	}

	var runErr *RunError
	if errors.As(err, &runErr) {
		if strings.Contains(runErr.Error(), "HTTP 503") {
			return FailureReasonModelUnloaded, modelUnloadedRemediation
		}
		if runErr.Kind == RateLimitKindInsufficientCredits {
			return FailureReasonInsufficientCredits, insufficientCreditsRemediation
		}
		if runErr.Kind == RateLimitKindUnreachable {
			return FailureReasonEndpointUnreachable, endpointUnreachableRemediation
		}
	}

	var combined strings.Builder
	if err != nil {
		combined.WriteString(err.Error())
		combined.WriteByte(' ')
	}
	combined.WriteString(stderr)
	lower := strings.ToLower(combined.String())
	if lower == "" {
		return "", nil
	}

	switch {
	case containsAny(lower, "http 402", "insufficient_quota", "insufficient credits", "credit balance is too low"):
		return FailureReasonInsufficientCredits, insufficientCreditsRemediation
	case containsAny(lower, "401", "403", "unauthorized", "invalid api key", "invalid_api_key", "authentication failed"):
		return FailureReasonAuthError, authErrorFailureRemediation
	case containsAny(lower, "context_length_exceeded", "context length exceeded", "context window", "maximum context length", "exceeds the model's context", "too many tokens"):
		return FailureReasonContextWindowExceeded, contextWindowRemediation
	case containsAny(lower, "max tool iterations reached", "max tool iterations cap"):
		return FailureReasonMaxIterationsReached, maxIterationsRemediation
	case containsAny(lower, `"finish_reason":"length"`, "finish_reason: length"):
		return FailureReasonTurnTokenCeiling, turnTokenCeilingRemediation
	case containsAny(lower, "model not found", "no such model", "model_not_found", "does not exist"):
		return FailureReasonModelNotFound, modelNotFoundRemediation
	case containsAny(lower, "connection reset", "connection closed", "broken pipe", "unexpected eof", "econnreset", "stream closed"):
		// Checked BEFORE the unreachable branch: its "eof" needle would
		// otherwise swallow "unexpected eof" and report a reachable server as
		// unreachable.
		return FailureReasonProviderDisconnected, providerDisconnectedRemediation
	case containsAny(lower, "connection refused", "no such host", "dial tcp", "i/o timeout", "unreachable", "eof"):
		return FailureReasonEndpointUnreachable, endpointUnreachableRemediation
	}

	return "", nil
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

// maskSecretsInText redacts bearer tokens and common API-key/auth-header
// patterns before error text is persisted or broadcast
// (standards/secrets-handling.md: keep secrets out of logs and API
// responses). Best-effort: it catches the shapes providers commonly echo
// back in error bodies, not an exhaustive secret scanner.
var (
	bearerPattern = regexp.MustCompile(`(?i)(Bearer\s+)\S+`)
	// apiKeyPattern intentionally excludes "authorization": that header is
	// almost always "Bearer <token>", already handled by bearerPattern; a
	// key=value match here would instead mask the word "Bearer" itself and
	// leave the actual token exposed right after it.
	apiKeyPattern = regexp.MustCompile(`(?i)("?(?:api[_-]?key|access[_-]?token|auth[_-]?token)"?\s*[:=]\s*"?)[^"\s,}]+`)
)

func maskSecretsInText(s string) string {
	s = bearerPattern.ReplaceAllString(s, "${1}***")
	s = apiKeyPattern.ReplaceAllString(s, "${1}***")
	return s
}
