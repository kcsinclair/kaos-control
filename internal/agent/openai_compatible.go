// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
)

// ErrModelLoadTimeout indicates the model did not produce a first token
// within the dedicated loading timeout, most likely because it is still
// lazy-loading weights into memory (local-model-operability Milestone 3).
var ErrModelLoadTimeout = errors.New("model did not respond within the loading timeout")

// providerDisconnectBackoff is the exponential backoff schedule between
// in-loop retry attempts after a mid-stream disconnect (FR-6.2). The
// chat-completions request re-sends the full messages array each turn, so a
// retry is a byte-identical resend — no session context is lost.
var providerDisconnectBackoff = []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

// ProviderDisconnectCollapseWindow bounds how close together two disconnects
// must be to collapse into a single rolling-hour-threshold occurrence
// (Resolved Question 1, FR-6.5): one full backoff cycle, so a single
// incident that trips several retries in a row cannot spend the FR-6.3
// budget on its own. Exported for internal/project's RecordDisconnect call.
var ProviderDisconnectCollapseWindow = func() time.Duration {
	var total time.Duration
	for _, d := range providerDisconnectBackoff {
		total += d
	}
	return total
}()

// OpenAICompatibleDriver implements Driver by communicating with an OpenAI-compatible
// /v1/chat/completions endpoint using a multi-turn tool calling agent loop.
type OpenAICompatibleDriver struct {
	Providers  []config.Provider
	HTTPClient *http.Client
}

// openAIProcess implements Process for an OpenAI-compatible driver run.
type openAIProcess struct {
	cancel   context.CancelFunc
	progress chan ProgressEvent
	stderr   *ringBuf
	done     chan error
}

func (p *openAIProcess) Wait() error                    { return <-p.done }
func (p *openAIProcess) Progress() <-chan ProgressEvent { return p.progress }
func (p *openAIProcess) StderrTail() string             { return p.stderr.String() }
func (p *openAIProcess) Kill() error {
	p.cancel()
	return nil
}

type openAIChatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type openAIStreamChoice struct {
	Index int `json:"index"`
	Delta struct {
		Role             string `json:"role"`
		Content          string `json:"content"`
		ReasoningContent string `json:"reasoning_content"`
		ToolCalls        []struct {
			Index    int    `json:"index"`
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type openAICostDetails struct {
	UpstreamInferenceCost            float64 `json:"upstream_inference_cost,omitempty"`
	UpstreamInferencePromptCost      float64 `json:"upstream_inference_prompt_cost,omitempty"`
	UpstreamInferenceCompletionsCost float64 `json:"upstream_inference_completions_cost,omitempty"`
}

type openAIPromptTokensDetails struct {
	CachedTokens     int `json:"cached_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	AudioTokens      int `json:"audio_tokens,omitempty"`
	VideoTokens      int `json:"video_tokens,omitempty"`
}

type openAICompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
	ImageTokens     int `json:"image_tokens,omitempty"`
	AudioTokens     int `json:"audio_tokens,omitempty"`
}

type openAIStreamUsage struct {
	PromptTokens            int                            `json:"prompt_tokens"`
	CompletionTokens        int                            `json:"completion_tokens"`
	TotalTokens             int                            `json:"total_tokens"`
	Cost                    *float64                       `json:"cost,omitempty"`
	IsBYOK                  *bool                          `json:"is_byok,omitempty"`
	PromptTokensDetails     *openAIPromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CostDetails             *openAICostDetails             `json:"cost_details,omitempty"`
	CompletionTokensDetails *openAICompletionTokensDetails `json:"completion_tokens_details,omitempty"`
}

type openAIStreamChunk struct {
	ID      string               `json:"id"`
	Model   string               `json:"model,omitempty"`
	Choices []openAIStreamChoice `json:"choices"`
	Usage   *openAIStreamUsage   `json:"usage,omitempty"`
}

// isOpenRouterProvider reports whether the provider is OpenRouter.
func isOpenRouterProvider(prov config.Provider) bool {
	return strings.Contains(prov.BaseURL, "openrouter.ai") || prov.Name == "openrouter"
}

// isUsageParamError reports whether an HTTP 400 error message indicates that
// usage parameters (stream_options, include_usage, usage) are unsupported.
func isUsageParamError(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "stream_options") ||
		strings.Contains(m, "include_usage") ||
		strings.Contains(m, "usage")
}

// Start initiates the OpenAI-compatible agent run.
func (d *OpenAICompatibleDriver) Start(ctx context.Context, run Run) (Process, error) {
	providerName := run.ProviderName
	var prov *config.Provider
	for i := range d.Providers {
		if d.Providers[i].Name == providerName {
			prov = &d.Providers[i]
			break
		}
	}
	if prov == nil {
		return nil, fmt.Errorf("provider %q not found", providerName)
	}

	if run.Model == "" {
		return nil, fmt.Errorf("model is required for openai-compatible agent %q", run.AgentName)
	}

	client := d.HTTPClient
	if client == nil {
		client = &http.Client{}
	}

	tools := DefaultOpenAITools()
	// Shell is opt-in per agent: advertise the bash tool only when the agent has
	// a non-empty bash_allowlist. v1 excluded shell entirely because small local
	// models are least trustworthy with it, so the allowlist is both the switch
	// and the grant.
	bashEnabled := len(run.BashAllowlist) > 0
	if bashEnabled {
		tools = append(tools, BashTool())
	}

	// Timeout configuration. timeout_minutes: 0 means UNLIMITED across
	// kaos-control — the runner in agent.go documents "timeout_minutes=0
	// disables the timeout" and gemini-cli maps 0 onto a 24h --print-timeout.
	// This driver previously coerced 0 to a private 10-minute default, so an
	// agent explicitly configured as unbounded was killed at 601s with
	// "context deadline exceeded", overriding the timeout the runner had
	// already decided. Honour the caller's context when unbounded.
	runCtx, cancel := runContextFor(ctx, run.TimeoutMinutes)

	// Preflight capability verification (FR-5b)
	if err := VerifyToolCapability(runCtx, client, *prov, run.Model, tools); err != nil {
		cancel()
		return nil, fmt.Errorf("preflight capability check failed: %w", err)
	}

	maxIterations := run.MaxToolIterations
	if maxIterations <= 0 {
		maxIterations = 25
	}

	systemPrompt, userPrompt := splitPrompt(run.PromptText)

	var messages []openAIChatMessage
	if systemPrompt != "" {
		messages = append(messages, openAIChatMessage{Role: "system", Content: systemPrompt})
	}
	messages = append(messages, openAIChatMessage{Role: "user", Content: userPrompt})

	rb := newRingBuf(4 * 1024)
	progressCh := make(chan ProgressEvent, 64)
	doneCh := make(chan error, 1)

	proc := &openAIProcess{
		cancel:   cancel,
		progress: progressCh,
		stderr:   rb,
		done:     doneCh,
	}

	executor := &ToolExecutor{
		ProjectRoot:  run.ProjectRoot,
		AllowedPaths: run.AllowedPaths,
		ExtraEnv:     runMCPEnv(run),
	}
	// Same PolicyConfig/Evaluate path claude-mediated uses, so there is one
	// shell policy implementation rather than two. Left nil when bash is not
	// enabled, which makes the executor refuse any bash call outright.
	if bashEnabled {
		executor.Policy = &PolicyConfig{
			ProjectRoot:   run.ProjectRoot,
			AllowedPaths:  run.AllowedPaths,
			BashAllowlist: run.BashAllowlist,
			BashDenylist:  run.BashDenylist,
			ObserveOnly:   run.ObserveOnly,
		}
	}

	mask := func(s string) string {
		if prov.APIKey != "" {
			s = strings.ReplaceAll(s, prov.APIKey, "***")
		}
		if run.RunSecret != "" {
			s = strings.ReplaceAll(s, run.RunSecret, "***")
		}
		return s
	}

	var logFile *os.File
	if run.LogPath != "" {
		if err := os.MkdirAll(filepath.Dir(run.LogPath), 0o755); err != nil {
			slog.Warn("openai-compatible agent: creating log dir failed", "path", run.LogPath, "err", err)
		} else if f, err := os.OpenFile(run.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644); err != nil {
			slog.Warn("openai-compatible agent: opening log file failed", "path", run.LogPath, "err", err)
		} else {
			logFile = f
			fmt.Fprintf(logFile, "# kaos-control agent run %s\n# agent=%s role=%s driver=openai-compatible provider=%s base_url=%s model=%s\n# started=%s\n",
				run.RunID, run.AgentName, run.Role, prov.Name, prov.BaseURL, run.Model, time.Now().Format(time.RFC3339))
			if systemPrompt != "" {
				fmt.Fprintf(logFile, "\n# system_prompt:\n%s\n", mask(systemPrompt))
			}
			fmt.Fprintf(logFile, "\n# user_prompt:\n%s\n\n", mask(userPrompt))
		}
	}

	writeLog := func(s string) {
		if logFile != nil {
			masked := mask(s)
			_, _ = logFile.WriteString(masked)
			if !strings.HasSuffix(masked, "\n") {
				_, _ = logFile.WriteString("\n")
			}
		}
	}

	// Wire denial reporting now that writeLog exists. A denial is written as a
	// distinct, greppable marker: the raw "# tool result: permission denied…"
	// line is present but buried among thousands of stream lines, so an operator
	// facing a paused queue had no obvious way to find what was refused.
	if executor.Policy != nil {
		userOnDenial := run.OnBashDenial
		executor.OnDenial = func(d Decision, toolName string, toolInput map[string]any) {
			cmd, _ := toolInput["command"].(string)
			writeLog(fmt.Sprintf("# DENIED tool=%s rule=%s reason=%s command=%q",
				toolName, d.Rule, d.Reason, cmd))
			if userOnDenial != nil {
				userOnDenial(d, toolName, toolInput)
			}
		}
	}

	go func() {
		defer cancel()
		defer close(progressCh)
		defer func() {
			if logFile != nil {
				fmt.Fprintf(logFile, "\n# finished=%s\n", time.Now().Format(time.RFC3339))
				_ = logFile.Close()
			}
		}()

		writeLog("# event: started")
		select {
		case progressCh <- ProgressEvent{Raw: "started"}:
		default:
		}

		startTime := time.Now()
		var ttftRecorded atomic.Bool
		var loadTimedOut atomic.Bool

		// recordTTFT marks the moment the model shows *any* sign of life —
		// content, reasoning tokens, or a tool-call delta all count equally.
		// The load-timeout watchdog below only cares whether the model is
		// producing something; gating on delta.content alone left reasoning
		// models (which stream reasoning_content first) and pure tool-call
		// turns exposed to being killed mid-response.
		recordTTFT := func() {
			if ttftRecorded.CompareAndSwap(false, true) && run.OnTTFT != nil {
				run.OnTTFT(time.Since(startTime).Milliseconds())
			}
		}

		// emitStage records TTFT and, the first time it's called for a given
		// stage, emits a progress event for it. reasoning and generating are
		// tracked separately (rather than sharing one "first token" flag) so
		// a reasoning model shows a distinct "reasoning" stage instead of
		// silently reusing "generating" for tokens that aren't the answer.
		emitStage := func(sent *atomic.Bool, stage string) {
			recordTTFT()
			if sent.CompareAndSwap(false, true) {
				select {
				case progressCh <- ProgressEvent{
					Raw: stage,
					Event: map[string]any{
						"type":  "status",
						"stage": stage,
					},
				}:
				default:
				}
			}
		}
		var reasoningStageSent, generatingStageSent atomic.Bool

		// Warmup detection (Milestone 3): local inference servers often
		// lazy-load multi-gigabyte weights on the first request, pausing
		// 30-120s with no visible progress. The warmup watcher surfaces that
		// to the UI once 5s elapse without a token; the load-timeout watcher
		// bounds the wait with a dedicated, configurable timeout (default
		// 60s) distinct from the overall run timeout, so a stuck load fails
		// clearly instead of silently consuming the whole run budget.
		//
		// Both watchers run in their own goroutine and race their timer
		// against stopTimers, which the deferred cleanup below closes (and
		// waits on) before progressCh is closed — without that, a watcher
		// could still be sending on progressCh after this goroutine closes
		// it, which panics.
		loadTimeout := run.ModelLoadingTimeout
		if loadTimeout <= 0 {
			loadTimeout = 60 * time.Second
		}
		stopTimers := make(chan struct{})
		var timersWG sync.WaitGroup

		timersWG.Add(1)
		go func() {
			defer timersWG.Done()
			select {
			case <-time.After(5 * time.Second):
			case <-stopTimers:
				return
			}
			if ttftRecorded.Load() {
				return
			}
			select {
			case progressCh <- ProgressEvent{
				Raw: "warming_up",
				Event: map[string]any{
					"type":    "status",
					"stage":   "warming_up",
					"message": "Awaiting first token (model may be warming up)...",
				},
			}:
			case <-stopTimers:
			}
		}()

		timersWG.Add(1)
		go func() {
			defer timersWG.Done()
			select {
			case <-time.After(loadTimeout):
			case <-stopTimers:
				return
			}
			if ttftRecorded.Load() {
				return
			}
			loadTimedOut.Store(true)
			cancel()
		}()

		defer func() {
			close(stopTimers)
			timersWG.Wait()
		}()

		// wrapLoadTimeout replaces a context-cancellation error with a clear
		// ErrModelLoadTimeout when the cancellation was caused by the
		// load-timeout watcher (rather than a user Kill or the overall run
		// timeout).
		wrapLoadTimeout := func(err error) error {
			if loadTimedOut.Load() && !ttftRecorded.Load() {
				return fmt.Errorf("%w after %s", ErrModelLoadTimeout, loadTimeout)
			}
			return err
		}

		endpointURL := buildEndpointURL(prov.BaseURL, "v1/chat/completions")
		isOpenRouter := isOpenRouterProvider(*prov)
		usageParamsSupported := true
		usageSource := "provider_stream"

		var (
			totalPromptTokens     int64
			totalCachedTokens     int64
			totalCompletionTokens int64
			totalCostUSD          float64
			costReported          bool
			totalDurationApiMs    int64
			completedTurns        int
			lastResponseModel     string
		)

		emitResultEvent := func(subtype string, isErr bool, resultText string) {
			if usageSource == "provider_stream" && totalPromptTokens == 0 && totalCompletionTokens == 0 {
				usageSource = "none"
			}

			inputTokens := totalPromptTokens - totalCachedTokens
			if inputTokens < 0 {
				inputTokens = 0
			}

			reportedModel := lastResponseModel
			if reportedModel == "" {
				reportedModel = run.Model
			}

			actualCost := 0.0
			if costReported {
				actualCost = totalCostUSD
			}

			resultPayload := map[string]any{
				"type":            "result",
				"subtype":         subtype,
				"is_error":        isErr,
				"result":          resultText,
				"total_cost_usd":  actualCost,
				"duration_ms":     time.Since(startTime).Milliseconds(),
				"duration_api_ms": totalDurationApiMs,
				"num_turns":       completedTurns,
				"usage": map[string]any{
					"input_tokens":                inputTokens,
					"cache_creation_input_tokens": int64(0),
					"cache_read_input_tokens":     totalCachedTokens,
					"output_tokens":               totalCompletionTokens,
				},
				"driver":        "openai-compatible",
				"provider":      prov.Name,
				"usage_source":  usageSource,
				"cost_reported": costReported,
				"model":         reportedModel,
			}

			resBytes, err := json.Marshal(resultPayload)
			if err == nil {
				resLine := string(resBytes)
				writeLog(resLine)
				select {
				case progressCh <- ProgressEvent{
					Raw:   mask(resLine),
					Event: resultPayload,
				}:
				default:
				}
			}
		}

		var recoveredTotalCount int

		for turn := 1; turn <= maxIterations; turn++ {
			if err := runCtx.Err(); err != nil {
				err = wrapLoadTimeout(err)
				rb.Write([]byte(mask(err.Error())))
				writeLog("# error: " + err.Error())
				emitResultEvent("failure", true, err.Error())
				doneCh <- err
				return
			}

			writeLog(fmt.Sprintf("\n# turn %d", turn))

			buildReqBody := func() map[string]any {
				body := map[string]any{
					"model":    run.Model,
					"messages": messages,
					"tools":    tools,
					"stream":   true,
				}
				if usageParamsSupported {
					body["stream_options"] = map[string]any{"include_usage": true}
					if isOpenRouter {
						body["usage"] = map[string]any{"include": true}
					}
				}
				return body
			}

			reqBody := buildReqBody()
			bodyBytes, err := json.Marshal(reqBody)
			if err != nil {
				rb.Write([]byte(mask(err.Error())))
				writeLog("# error: " + err.Error())
				emitResultEvent("failure", true, err.Error())
				doneCh <- err
				return
			}

			type toolCallBuilder struct {
				id       string
				callType string
				name     string
				args     strings.Builder
			}
			var (
				toolCallBuilders map[int]*toolCallBuilder
				turnContent      strings.Builder
				turnReasoning    strings.Builder
				finishReason     string
				sseLines         int
				scanErr          error
				reqSentAt        time.Time
				headersAt        time.Time
				turnUsage        *openAIStreamUsage
				turnModel        string
			)

			// Mid-stream disconnect retry (FR-6.1/6.2): the chat-completions
			// request re-sends the identical messages array each turn, so a
			// retry after a dropped connection is a byte-identical resend —
			// no session context is lost. Each failed attempt's partial
			// output is discarded and the request retried with exponential
			// backoff (2s/8s/30s) before the turn is reported as failed.
			for attempt := 0; ; attempt++ {
				httpReq, err := http.NewRequestWithContext(runCtx, http.MethodPost, endpointURL, bytes.NewReader(bodyBytes))
				if err != nil {
					rb.Write([]byte(mask(err.Error())))
					writeLog("# error: " + err.Error())
					emitResultEvent("failure", true, err.Error())
					doneCh <- err
					return
				}
				httpReq.Header.Set("Content-Type", "application/json")
				httpReq.Header.Set("Accept", "text/event-stream")
				applyProviderHeaders(httpReq, *prov)

				// Timing around the request is the difference between a diagnosable
				// provider_disconnected and a bare "connection reset by peer". Run
				// 97078a4c1bf40c04 died here with no indication of whether the wait
				// was ours or the provider's, which cost a round of server-log
				// forensics to establish.
				reqSentAt = time.Now()
				writeLog(fmt.Sprintf("# request: turn %d sent, %d bytes (attempt %d)", turn, len(bodyBytes), attempt+1))

				resp, err := client.Do(httpReq)
				if err != nil {
					err = wrapLoadTimeout(err)
					rb.Write([]byte(mask(err.Error())))
					writeLog(fmt.Sprintf("# error: %s (no response headers after %s)",
						err.Error(), time.Since(reqSentAt).Round(time.Millisecond)))
					emitResultEvent("failure", true, err.Error())
					doneCh <- wrapHTTPError(err, 0)
					return
				}
				headersAt = time.Now()
				writeLog(fmt.Sprintf("# response: HTTP %d, headers after %s",
					resp.StatusCode, headersAt.Sub(reqSentAt).Round(time.Millisecond)))

				if resp.StatusCode != http.StatusOK {
					respBody, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					rawErrStr := extractErrorMessage(respBody)

					// Fallback retry logic: HTTP 400 rejecting usage parameters
					if resp.StatusCode == http.StatusBadRequest && usageParamsSupported && isUsageParamError(rawErrStr) {
						usageParamsSupported = false
						usageSource = "none"
						slog.Warn("agent: provider rejected usage parameters; falling back without them", "provider", prov.Name, "err", rawErrStr)
						writeLog(fmt.Sprintf("# usage_params_unsupported: %s", prov.Name))

						reqBody = buildReqBody()
						bodyBytes, err = json.Marshal(reqBody)
						if err != nil {
							rb.Write([]byte(mask(err.Error())))
							writeLog("# error: " + err.Error())
							emitResultEvent("failure", true, err.Error())
							doneCh <- err
							return
						}
						// Retry the same attempt index without consuming disconnect budget
						attempt--
						continue
					}

					errMsg := fmt.Sprintf("provider %q returned HTTP %d: %s", prov.Name, resp.StatusCode, rawErrStr)
					rb.Write([]byte(mask(errMsg)))
					writeLog("# error: " + errMsg)
					emitResultEvent("failure", true, errMsg)
					doneCh <- wrapProviderHTTPError(fmt.Errorf("%s", errMsg), resp.StatusCode, respBody)
					return
				}

				toolCallBuilders = make(map[int]*toolCallBuilder)
				turnContent.Reset()
				turnReasoning.Reset()
				finishReason = ""
				sseLines = 0
				turnUsage = nil
				turnModel = ""

				sc := bufio.NewScanner(resp.Body)
				sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

				for sc.Scan() {
					line := sc.Text()
					if line == "" {
						continue
					}
					sseLines++
					if !strings.HasPrefix(line, "data:") {
						continue
					}
					dataContent := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
					if dataContent == "[DONE]" {
						break
					}

					writeLog(dataContent)

					var chunk openAIStreamChunk
					if err := json.Unmarshal([]byte(dataContent), &chunk); err == nil {
						if chunk.Model != "" {
							turnModel = chunk.Model
						}
						if chunk.Usage != nil {
							turnUsage = chunk.Usage
						}

						var rawMap map[string]any
						_ = json.Unmarshal([]byte(dataContent), &rawMap)
						select {
						case progressCh <- ProgressEvent{Raw: mask(dataContent), Event: rawMap}:
						default:
						}

						for _, choice := range chunk.Choices {
							if choice.Delta.ReasoningContent != "" {
								emitStage(&reasoningStageSent, "reasoning")
								turnReasoning.WriteString(choice.Delta.ReasoningContent)
							}
							if choice.Delta.Content != "" {
								emitStage(&generatingStageSent, "generating")
								turnContent.WriteString(choice.Delta.Content)
							}
							for _, tc := range choice.Delta.ToolCalls {
								emitStage(&generatingStageSent, "generating")
								b, exists := toolCallBuilders[tc.Index]
								if !exists {
									b = &toolCallBuilder{callType: "function"}
									toolCallBuilders[tc.Index] = b
								}
								if tc.ID != "" {
									b.id = tc.ID
								}
								if tc.Type != "" {
									b.callType = tc.Type
								}
								if tc.Function.Name != "" {
									b.name += tc.Function.Name
								}
								if tc.Function.Arguments != "" {
									b.args.WriteString(tc.Function.Arguments)
								}
							}
							if choice.FinishReason != nil {
								finishReason = *choice.FinishReason
							}
						}
					}
				}

				scanErr = sc.Err()
				resp.Body.Close()
				if scanErr == nil {
					break // stream completed cleanly — proceed with this attempt's output
				}

				// A cancelled runCtx (load timeout, overall run timeout, or a
				// user Kill) is what actually explains the scan error, not a
				// provider disconnect — stop retrying and let the handling
				// below report the cancellation.
				if runCtx.Err() != nil {
					break
				}

				// A genuine mid-stream disconnect (FR-6.1). Record it — a run
				// that eventually succeeds after retrying still contributes
				// every disconnect it hit to the rolling-hour count (FR-6.3) —
				// and note whether any token had already streamed (FR-6.5): a
				// post-first-token retry re-bills the prompt, a pre-first-token
				// retry is a free byte-identical resend.
				postFirstToken := ttftRecorded.Load()
				if run.OnProviderDisconnect != nil {
					run.OnProviderDisconnect(prov.Name, time.Now())
				}
				// FR-10.1: every provider_disconnected transition is logged to
				// the application log (provider name only — never secret
				// material, NFR-1), in addition to the per-run log below.
				slog.Warn("agent: provider disconnected mid-stream", "run_id", run.RunID,
					"provider", prov.Name, "post_first_token", postFirstToken, "sse_lines", sseLines,
					"attempt", attempt+1, "max_attempts", len(providerDisconnectBackoff))
				writeLog(fmt.Sprintf(
					"# provider_disconnected: %s (post_first_token=%v, %d SSE lines this attempt, stream died %s after headers, %s after send)",
					scanErr.Error(), postFirstToken, sseLines,
					time.Since(headersAt).Round(time.Millisecond),
					time.Since(reqSentAt).Round(time.Millisecond)))
				select {
				case progressCh <- ProgressEvent{
					Raw: "provider_disconnected",
					Event: map[string]any{
						"type":             "provider_disconnected",
						"provider":         prov.Name,
						"post_first_token": postFirstToken,
					},
				}:
				default:
				}

				if attempt >= len(providerDisconnectBackoff) {
					break // retry budget exhausted — report the failure below
				}
				backoff := providerDisconnectBackoff[attempt]
				writeLog(fmt.Sprintf("# retrying turn %d after disconnect: attempt %d/%d, backoff %s",
					turn, attempt+1, len(providerDisconnectBackoff), backoff))
				select {
				case <-time.After(backoff):
				case <-runCtx.Done():
				}
				// loop continues: retry with the identical request
			}

			if scanErr != nil {
				// A cancelled runCtx (load timeout, overall run timeout, or a
				// user Kill) is what actually explains the scan error; report
				// that cancellation instead of falling through to "no tool
				// calls" below, which would otherwise record an empty
				// response as a successful completion.
				if ctxErr := runCtx.Err(); ctxErr != nil {
					err := wrapLoadTimeout(ctxErr)
					rb.Write([]byte(mask(err.Error())))
					writeLog("# error: " + err.Error())
					emitResultEvent("failure", true, err.Error())
					doneCh <- err
					return
				}
				rb.Write([]byte(mask(scanErr.Error())))
				writeLog(fmt.Sprintf(
					"# error: %s (stream died %s after headers, %s after send; %d SSE lines received; retries exhausted)",
					scanErr.Error(),
					time.Since(headersAt).Round(time.Millisecond),
					time.Since(reqSentAt).Round(time.Millisecond),
					sseLines))
				emitResultEvent("failure", true, scanErr.Error())
				doneCh <- scanErr
				return
			}

			// Turn succeeded: accumulate usage metrics and API duration
			completedTurns++
			turnDuration := time.Since(reqSentAt).Milliseconds()
			totalDurationApiMs += turnDuration
			if turnModel != "" {
				lastResponseModel = turnModel
			}
			if turnUsage != nil {
				totalPromptTokens += int64(turnUsage.PromptTokens)
				totalCompletionTokens += int64(turnUsage.CompletionTokens)
				if turnUsage.PromptTokensDetails != nil {
					totalCachedTokens += int64(turnUsage.PromptTokensDetails.CachedTokens)
				}
				if turnUsage.Cost != nil {
					totalCostUSD += *turnUsage.Cost
					costReported = true
				}
			}

			// The full reasoning text is already present in the raw stream
			// lines logged above (writeLog(dataContent)); only note its size
			// here rather than duplicating potentially large think-traces in
			// the log body (fix guidance item 4).
			if turnReasoning.Len() > 0 {
				writeLog(fmt.Sprintf("# reasoning: %d chars this turn (see raw stream lines above)", turnReasoning.Len()))
			}

			// Assemble structured tool calls ordered by index
			var indices []int
			for idx := range toolCallBuilders {
				indices = append(indices, idx)
			}
			sort.Ints(indices)

			var turnToolCalls []ToolCall
			for _, idx := range indices {
				b := toolCallBuilders[idx]
				callID := b.id
				if callID == "" {
					callID = fmt.Sprintf("call_%d", idx+1)
				}
				turnToolCalls = append(turnToolCalls, ToolCall{
					ID:   callID,
					Type: b.callType,
					Function: FunctionCallInfo{
						Name:      b.name,
						Arguments: b.args.String(),
					},
				})
			}

			// Fallback: Native tool-call recovery (FR-5a) if no structured tool calls were emitted
			if len(turnToolCalls) == 0 && turnContent.Len() > 0 {
				recovered, remaining := ParseNativeCalls(turnContent.String())
				if len(recovered) > 0 {
					turnToolCalls = recovered
					turnContent.Reset()
					turnContent.WriteString(remaining)
					recoveredTotalCount += len(recovered)
					writeLog(fmt.Sprintf("# recovered %d native tool call(s) (FR-5a)", len(recovered)))
				}
			}

			// If tool calls were requested, execute them and continue the loop
			if len(turnToolCalls) > 0 {
				contentStr := turnContent.String()
				var contentAny any
				if contentStr != "" {
					contentAny = contentStr
				}
				messages = append(messages, openAIChatMessage{
					Role:      "assistant",
					Content:   contentAny,
					ToolCalls: turnToolCalls,
				})

				for _, tc := range turnToolCalls {
					writeLog(fmt.Sprintf("# executing tool %s (id: %s) with args: %s", tc.Function.Name, tc.ID, tc.Function.Arguments))

					toolResult, execErr := executor.Execute(runCtx, tc.Function.Name, tc.Function.Arguments)
					if execErr != nil {
						rb.Write([]byte(mask(execErr.Error())))
						writeLog("# error executing tool: " + execErr.Error())
						emitResultEvent("failure", true, execErr.Error())
						doneCh <- execErr
						return
					}

					writeLog(fmt.Sprintf("# tool result (%s): %s", tc.ID, toolResult))
					messages = append(messages, openAIChatMessage{
						Role:       "tool",
						ToolCallID: tc.ID,
						Name:       tc.Function.Name,
						Content:    toolResult,
					})
				}
				continue
			}

			// No tool calls: final answer reached
			completed := ProgressEvent{
				Raw: "completed",
				Event: map[string]any{
					"type":     "completed",
					"response": turnContent.String(),
				},
			}
			writeLog("# event: completed")
			writeLog(turnContent.String())
			if recoveredTotalCount > 0 {
				writeLog(fmt.Sprintf("# summary: recovered_native_tool_calls=%d finish_reason=%s", recoveredTotalCount, finishReason))
			} else {
				writeLog(fmt.Sprintf("# summary: finish_reason=%s", finishReason))
			}
			select {
			case progressCh <- completed:
			default:
			}

			emitResultEvent("success", false, turnContent.String())
			doneCh <- nil
			return
		}

		// Turn loop cap exceeded
		capErr := fmt.Errorf("max tool iterations cap (%d) reached without finish_reason: stop: %w", maxIterations, ErrMaxIterationsReached)
		rb.Write([]byte(mask(capErr.Error())))
		writeLog("# error: " + capErr.Error())
		emitResultEvent("failure", true, capErr.Error())
		doneCh <- capErr
	}()

	return proc, nil
}

// runContextFor derives the run context from an agent's timeout_minutes.
//
// timeout_minutes: 0 means UNLIMITED across kaos-control — agent.go documents
// "timeout_minutes=0 disables the timeout" and gemini-cli maps 0 onto a 24h
// --print-timeout. This driver previously coerced 0 to a private 10-minute
// default, so a qa agent explicitly configured unbounded was killed at 601s
// with "context deadline exceeded" (run c38b0f28a9cb5816), silently overriding
// the unbounded context the runner had already created.
func runContextFor(ctx context.Context, timeoutMinutes int) (context.Context, context.CancelFunc) {
	if timeoutMinutes > 0 {
		return context.WithTimeout(ctx, time.Duration(timeoutMinutes)*time.Minute)
	}
	return context.WithCancel(ctx)
}
