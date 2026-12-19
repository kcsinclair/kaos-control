// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
)

// Re-export shared milestone types and helpers from internal/artifact so
// callers in internal/agent and internal/workflow share one parser with no
// import cycle.
type (
	Milestone        = artifact.Milestone
	ParsedMilestones = artifact.ParsedMilestones
)

// ParsePlanMilestones parses plan milestone headings from raw markdown bytes.
func ParsePlanMilestones(raw []byte, relPath string) ParsedMilestones {
	return artifact.ParsePlanMilestones(raw, relPath)
}

// BuildResumePrompt formats the canonical FR-4.2 resume instruction preamble.
func BuildResumePrompt(completed, remaining []string) string {
	return artifact.BuildResumePrompt(completed, remaining)
}

// CompletionMarker holds the parsed KAOS-STATUS directive emitted by an agent.
type CompletionMarker struct {
	Found   bool   `json:"found"`
	Status  string `json:"status,omitempty"` // "complete" | "partial"
	Next    string `json:"next,omitempty"`
	Reason  string `json:"reason,omitempty"`
	RawLine string `json:"raw_line,omitempty"`
}

// DoDEvaluation is the deterministic outcome of evaluating Definition of Done
// criteria after a clean agent exit.
type DoDEvaluation struct {
	CompletionStatus    string           `json:"completion_status"` // "complete" | "partial" | "exempt"
	ShouldMarkDone      bool             `json:"should_mark_done"`
	PreserveBlocked     bool             `json:"preserve_blocked"`
	MilestonesTotal     int              `json:"milestones_total"`
	MilestonesCompleted []string         `json:"milestones_completed,omitempty"`
	MilestonesRemaining []string         `json:"milestones_remaining,omitempty"`
	MilestonesManual    []string         `json:"milestones_manual,omitempty"`
	Marker              CompletionMarker `json:"marker"`
	MarkerMismatch      bool             `json:"marker_mismatch"`
	NextMilestone       string           `json:"next_milestone,omitempty"`
	Reason              string           `json:"reason,omitempty"`
}

// DoDEvalInput gathers all inputs needed by EvaluateDoD.
type DoDEvalInput struct {
	TargetPath    string
	TargetAbsPath string
	TargetRaw     []byte // optional; when nil, TargetAbsPath is read from disk
	AgentRole     string
	AgentRoles    []string
	AllowedPaths  []string
	DoneOnSuccess bool
	DoDConfig     config.ResolvedDefinitionOfDone
	RequiredPlans config.RequiredPlans
	Commits       []*kgit.CommitInfo
	LogContent    string
	RunResult     *RunResult
	ProducedFiles []string
	Index         *index.Index
}

var (
	kaosCompleteRe = regexp.MustCompile(`(?i)^KAOS-STATUS:\s*complete\b`)
	kaosPartialRe  = regexp.MustCompile(`(?i)^KAOS-STATUS:\s*partial(?:\s+next=([^\s]+))?(?:\s+reason=(?:"([^"]*)"|'([^']*)'|(.+)))?\s*$`)
)

// ParseCompletionMarker scans both the raw run log (supporting Claude
// stream-json, gemini-cli/agy NDJSON, openai-compatible assistant events, and
// plain text logs) and the parsed terminal RunResult.Result for KAOS-STATUS
// directives. It returns the last matching directive outside prompt echo lines,
// with secrets redacted.
func ParseCompletionMarker(logContent string, runResult *RunResult) CompletionMarker {
	var best CompletionMarker

	scanBlock := func(text string) {
		if text == "" {
			return
		}
		for _, line := range strings.Split(text, "\n") {
			if m, ok := parseCompletionMarkerLine(line); ok {
				best = m
			}
		}
	}

	// Scan log lines, decoding JSON event payloads while ignoring header comments
	// and user/system prompt echo lines.
	for _, rawLine := range strings.Split(logContent, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			if extracted, handled := extractTextFromJSONLogLine(trimmed); handled {
				for _, block := range extracted {
					scanBlock(block)
				}
				continue
			}
		}
		// Plain-text log line (e.g. shell-stub or raw stdout).
		scanBlock(trimmed)
	}

	// Terminal result text takes final precedence if it contains a marker.
	if runResult != nil && runResult.Result != "" {
		scanBlock(runResult.Result)
	}

	if best.Found {
		best.Reason = maskSecretsInText(best.Reason)
		best.RawLine = maskSecretsInText(best.RawLine)
	}
	return best
}

// extractTextFromJSONLogLine inspects one NDJSON stream line from Claude,
// gemini-cli (agy), or openai-compatible drivers and returns any assistant or
// result text blocks. Returns handled=true for any valid JSON object line
// (including user/system lines that should be skipped so prompt echoes are
// never mistaken for agent output).
func extractTextFromJSONLogLine(line string) ([]string, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return nil, false
	}

	var typ, event, role string
	if v, ok := obj["type"]; ok {
		_ = json.Unmarshal(v, &typ)
	}
	if v, ok := obj["event"]; ok {
		_ = json.Unmarshal(v, &event)
	}
	if v, ok := obj["role"]; ok {
		_ = json.Unmarshal(v, &role)
	}

	// Skip prompt/system echo frames.
	if typ == "user" || typ == "system" || role == "user" || role == "system" {
		return nil, true
	}

	var blocks []string

	// Claude / openai-compatible result frame: {"type":"result","result":"..."}
	// Agy result frame: {"event":"result","result":{"response":"..."}} or {"event":"result","result":"..."}
	if typ == "result" || event == "result" {
		for _, field := range []string{"result", "content", "text", "response"} {
			if raw, ok := obj[field]; ok {
				var s string
				if err := json.Unmarshal(raw, &s); err == nil && s != "" {
					blocks = append(blocks, s)
					continue
				}
				// Handle nested agy result object: {"result":{"response":"..."}}
				var nested struct {
					Response string `json:"response"`
					Text     string `json:"text"`
					Content  string `json:"content"`
				}
				if err := json.Unmarshal(raw, &nested); err == nil {
					if nested.Response != "" {
						blocks = append(blocks, nested.Response)
					}
					if nested.Text != "" {
						blocks = append(blocks, nested.Text)
					}
					if nested.Content != "" {
						blocks = append(blocks, nested.Content)
					}
				}
			}
		}
		return blocks, true
	}

	// Claude / openai-compatible assistant frame: {"type":"assistant","message":{"content":[{"type":"text","text":"..."}]}}
	if typ == "assistant" {
		if msgRaw, ok := obj["message"]; ok {
			var msg struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(msgRaw, &msg); err == nil {
				for _, c := range msg.Content {
					if c.Type == "text" && c.Text != "" {
						blocks = append(blocks, c.Text)
					}
				}
			}
		}
		// Some simplified assistant events emit top-level text/content.
		for _, field := range []string{"text", "content"} {
			if raw, ok := obj[field]; ok {
				var s string
				if err := json.Unmarshal(raw, &s); err == nil && s != "" {
					blocks = append(blocks, s)
				}
			}
		}
		return blocks, true
	}

	// Agy / gemini-cli message or content events (non-user/non-system).
	if event != "" || typ == "message" || typ == "content" || typ == "text" {
		for _, field := range []string{"content", "text", "delta", "message"} {
			if raw, ok := obj[field]; ok {
				var s string
				if err := json.Unmarshal(raw, &s); err == nil && s != "" {
					blocks = append(blocks, s)
				}
			}
		}
		return blocks, true
	}

	return nil, true
}

// parseCompletionMarkerLine parses a single line for a KAOS-STATUS directive.
// Optional markdown wrappers (leading/trailing backticks, asterisks, quote
// prefixes) are stripped before matching. Template placeholders such as
// next=<milestone-id> are ignored so quoted protocol instructions do not match.
func parseCompletionMarkerLine(line string) (CompletionMarker, bool) {
	cleaned := strings.TrimSpace(line)
	if cleaned == "" {
		return CompletionMarker{}, false
	}
	// Strip lightweight markdown formatting wrappers around a standalone line.
	cleaned = strings.TrimLeft(cleaned, "> \t")
	cleaned = strings.Trim(cleaned, "`*")
	cleaned = strings.TrimSpace(cleaned)

	if kaosCompleteRe.MatchString(cleaned) {
		// Reject instructional lines that mention both complete and partial.
		if strings.Contains(strings.ToLower(cleaned), "kaos-status: partial") {
			return CompletionMarker{}, false
		}
		return CompletionMarker{
			Found:   true,
			Status:  "complete",
			RawLine: cleaned,
		}, true
	}

	if m := kaosPartialRe.FindStringSubmatch(cleaned); m != nil {
		next := strings.TrimSpace(m[1])
		reason := m[2]
		if reason == "" {
			reason = m[3]
		}
		if reason == "" {
			reason = strings.TrimSpace(m[4])
		}
		// Ignore template placeholder echoes like next=<milestone-id>.
		if strings.HasPrefix(next, "<") && strings.HasSuffix(next, ">") {
			return CompletionMarker{}, false
		}
		if strings.HasPrefix(reason, "<") && strings.HasSuffix(reason, ">") {
			return CompletionMarker{}, false
		}
		return CompletionMarker{
			Found:   true,
			Status:  "partial",
			Next:    next,
			Reason:  reason,
			RawLine: cleaned,
		}, true
	}

	return CompletionMarker{}, false
}

// MatchMilestoneCommits checks each non-manual milestone ID against commit
// messages using word boundaries so "BE-1" never matches "BE-10", while
// matching "BE-1", "[BE-1]", "BE-1.", and "BE-1:".
func MatchMilestoneCommits(milestones []Milestone, commits []*kgit.CommitInfo) (completed, remaining []string) {
	for _, ms := range milestones {
		if ms.Manual {
			continue
		}
		re := regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])` + regexp.QuoteMeta(ms.ID) + `(?:[^A-Z0-9]|$)`)
		matched := false
		for _, c := range commits {
			if c != nil && re.MatchString(c.Message) {
				matched = true
				break
			}
		}
		if matched {
			completed = append(completed, ms.ID)
		} else {
			remaining = append(remaining, ms.ID)
		}
	}
	return completed, remaining
}

// EnsureCompletionMarkerDirective appends a concise KAOS-STATUS completion
// protocol footer to prompt when it does not already contain "KAOS-STATUS:".
func EnsureCompletionMarkerDirective(prompt string) string {
	if strings.Contains(prompt, "KAOS-STATUS:") {
		return prompt
	}
	return strings.TrimRight(prompt, "\n") + `

## Completion Status Protocol
When you finish, end your final response with one of these exact lines:
- KAOS-STATUS: complete (when all required tasks/milestones are finished)
- KAOS-STATUS: partial next=<milestone-id> reason="<short explanation>" (when stopping at an intermediate checkpoint with work remaining)`
}

// EvaluateDoD deterministically evaluates Definition of Done criteria for a
// cleanly exited agent run across milestone-bearing plans, QA runs, and
// non-milestone lifecycle artifacts.
func EvaluateDoD(in DoDEvalInput) DoDEvaluation {
	marker := ParseCompletionMarker(in.LogContent, in.RunResult)

	raw := in.TargetRaw
	if raw == nil && in.TargetAbsPath != "" {
		var err error
		raw, err = os.ReadFile(in.TargetAbsPath)
		if err != nil {
			return DoDEvaluation{
				CompletionStatus: "partial",
				ShouldMarkDone:   false,
				Marker:           marker,
				Reason:           fmt.Sprintf("failed to read target artifact: %v", err),
			}
		}
	}

	art := artifact.Parse(raw, in.TargetPath, time.Time{})

	// Self-blocked guard: never clobber an artifact that the agent explicitly
	// moved to status: blocked (e.g. after appending ## Open Questions).
	if art.FM.Status == "blocked" {
		return DoDEvaluation{
			CompletionStatus: "exempt",
			ShouldMarkDone:   false,
			PreserveBlocked:  true,
			Marker:           marker,
			Reason:           "artifact self-blocked",
		}
	}

	switch art.FM.Type {
	case "plan-backend", "plan-frontend", "plan-test":
		return evaluateMilestonePlanDoD(in, raw, marker)
	case "test":
		return evaluateQADoD(in, marker)
	default:
		if isQARole(in.AgentRole, in.AgentRoles) {
			return evaluateQADoD(in, marker)
		}
		return evaluateNonMilestoneDoD(in, art, marker)
	}
}

func evaluateMilestonePlanDoD(in DoDEvalInput, raw []byte, marker CompletionMarker) DoDEvaluation {
	pm := artifact.ParsePlanMilestones(raw, in.TargetPath)
	if pm.ParseFailed {
		return DoDEvaluation{
			CompletionStatus: "partial",
			ShouldMarkDone:   false,
			Marker:           marker,
			Reason:           "unparseable plan markdown: " + pm.ParseError,
		}
	}

	manualIDs := make([]string, 0, len(pm.Manual))
	for _, m := range pm.Manual {
		manualIDs = append(manualIDs, m.ID)
	}

	// No automated milestones present.
	if len(pm.Automated) == 0 {
		if in.DoDConfig.CompletionMarker && marker.Found && marker.Status == "partial" {
			return DoDEvaluation{
				CompletionStatus: "partial",
				ShouldMarkDone:   false,
				MilestonesManual: manualIDs,
				Marker:           marker,
				NextMilestone:    marker.Next,
				Reason:           markerReasonOrDefault(marker.Reason, "agent reported KAOS-STATUS: partial"),
			}
		}
		if len(pm.All) == 0 {
			// NFR-3 backward-compatibility fallback when DoD is not configured
			// and no marker was emitted.
			if !in.DoDConfig.Configured && !marker.Found {
				return DoDEvaluation{
					CompletionStatus: "exempt",
					ShouldMarkDone:   in.DoneOnSuccess,
					Marker:           marker,
					Reason:           "no milestones defined; preserving legacy done_on_success",
				}
			}
			// FR-2.3: when DoD milestone checking is configured and milestones
			// are absent/ambiguous, default to partial.
			if in.DoDConfig.Configured && in.DoDConfig.Milestones {
				return DoDEvaluation{
					CompletionStatus: "partial",
					ShouldMarkDone:   false,
					Marker:           marker,
					Reason:           "no milestones found in plan",
				}
			}
			return DoDEvaluation{
				CompletionStatus: "complete",
				ShouldMarkDone:   in.DoneOnSuccess,
				Marker:           marker,
			}
		}
		// Only manual milestones exist — automated developer work is complete.
		return DoDEvaluation{
			CompletionStatus: "complete",
			ShouldMarkDone:   in.DoneOnSuccess,
			MilestonesManual: manualIDs,
			Marker:           marker,
		}
	}

	eval := DoDEvaluation{
		MilestonesTotal:  len(pm.Automated),
		MilestonesManual: manualIDs,
		Marker:           marker,
	}

	if in.DoDConfig.Milestones {
		completed, remaining := MatchMilestoneCommits(pm.Automated, in.Commits)
		eval.MilestonesCompleted = completed
		eval.MilestonesRemaining = remaining

		if len(remaining) > 0 {
			eval.CompletionStatus = "partial"
			eval.ShouldMarkDone = false
			eval.NextMilestone = remaining[0]
			if marker.Found && marker.Status == "complete" {
				eval.MarkerMismatch = true
				eval.Reason = fmt.Sprintf(
					"agent reported KAOS-STATUS: complete but uncommitted milestones remain: %s",
					strings.Join(remaining, ", "),
				)
			} else {
				eval.Reason = fmt.Sprintf("uncommitted milestones remain: %s", strings.Join(remaining, ", "))
			}
			return eval
		}
	}

	// All automated milestones satisfied (or milestone commit check disabled).
	// Respect explicit agent partial signal (FR-2.3).
	if in.DoDConfig.CompletionMarker && marker.Found && marker.Status == "partial" {
		eval.CompletionStatus = "partial"
		eval.ShouldMarkDone = false
		eval.NextMilestone = marker.Next
		eval.Reason = markerReasonOrDefault(marker.Reason, "agent reported KAOS-STATUS: partial")
		return eval
	}

	eval.CompletionStatus = "complete"
	eval.ShouldMarkDone = in.DoneOnSuccess
	return eval
}

func evaluateQADoD(in DoDEvalInput, marker CompletionMarker) DoDEvaluation {
	if in.DoDConfig.CompletionMarker && marker.Found && marker.Status == "partial" {
		return DoDEvaluation{
			CompletionStatus: "partial",
			ShouldMarkDone:   false,
			Marker:           marker,
			NextMilestone:    marker.Next,
			Reason:           markerReasonOrDefault(marker.Reason, "agent reported partial QA run"),
		}
	}

	testRan := logHasTestCommandExecution(in.LogContent)
	defectProduced := hasProducedPrefix(in.ProducedFiles, "lifecycle/defects/")
	cleanResult := in.RunResult != nil && !in.RunResult.IsError && strings.TrimSpace(in.RunResult.Result) != ""
	outcomeRecorded := defectProduced || (testRan && cleanResult)

	if !testRan || !outcomeRecorded {
		// NFR-3: preserve legacy behaviour for unconfigured QA runs when no
		// marker was emitted and no structured log was produced (e.g. stubs).
		if !in.DoDConfig.Configured && !marker.Found && strings.TrimSpace(in.LogContent) == "" {
			return DoDEvaluation{
				CompletionStatus: "exempt",
				ShouldMarkDone:   in.DoneOnSuccess,
				Marker:           marker,
			}
		}
		eval := DoDEvaluation{
			CompletionStatus: "partial",
			ShouldMarkDone:   false,
			Marker:           marker,
		}
		if !testRan {
			eval.Reason = "QA run did not execute any test command"
		} else {
			eval.Reason = "QA run did not record a pass outcome or defect artifact"
		}
		if marker.Found && marker.Status == "complete" {
			eval.MarkerMismatch = true
		}
		return eval
	}

	return DoDEvaluation{
		CompletionStatus: "complete",
		ShouldMarkDone:   in.DoneOnSuccess,
		Marker:           marker,
	}
}

func evaluateNonMilestoneDoD(in DoDEvalInput, art *artifact.Artifact, marker CompletionMarker) DoDEvaluation {
	if in.DoDConfig.CompletionMarker && marker.Found && marker.Status == "partial" {
		return DoDEvaluation{
			CompletionStatus: "partial",
			ShouldMarkDone:   false,
			Marker:           marker,
			NextMilestone:    marker.Next,
			Reason:           markerReasonOrDefault(marker.Reason, "agent reported KAOS-STATUS: partial"),
		}
	}

	var missingReason string
	switch art.FM.Type {
	case "idea":
		missingReason = verifyLineageArtifactType(in.Index, art.FM.Lineage, []string{"requirement"})
	case "requirement":
		reqTypes := in.RequiredPlans["requirement"]
		if len(reqTypes) == 0 {
			reqTypes = []string{"plan-backend", "plan-frontend", "plan-test"}
		}
		missingReason = verifyLineageArtifactType(in.Index, art.FM.Lineage, reqTypes)
	case "doc":
		missingReason = verifyDocOutput(in.ProducedFiles, in.AllowedPaths, in.Index)
	default:
		// Other non-milestone types (defect, prototype, feature, adr, release, etc.)
		// have no fixed output-artifact schema beyond marker compliance.
		return DoDEvaluation{
			CompletionStatus: "complete",
			ShouldMarkDone:   in.DoneOnSuccess,
			Marker:           marker,
		}
	}

	if missingReason != "" {
		eval := DoDEvaluation{
			CompletionStatus: "partial",
			ShouldMarkDone:   false,
			Marker:           marker,
			Reason:           missingReason,
		}
		if marker.Found && marker.Status == "complete" {
			eval.MarkerMismatch = true
		}
		return eval
	}

	return DoDEvaluation{
		CompletionStatus: "complete",
		ShouldMarkDone:   in.DoneOnSuccess,
		Marker:           marker,
	}
}

func verifyLineageArtifactType(idx *index.Index, lineage string, wantTypes []string) string {
	if idx == nil || lineage == "" {
		return ""
	}
	rows, err := idx.ListByLineage(lineage)
	if err != nil {
		return fmt.Sprintf("unable to verify lineage %q artifacts: %v", lineage, err)
	}
	parseErrPaths := indexParseErrSet(idx)

	present := make(map[string]bool)
	var errored []string
	for _, r := range rows {
		if parseErrPaths[r.Path] {
			errored = append(errored, r.Path)
			continue
		}
		present[r.Type] = true
	}

	var missing []string
	for _, wt := range wantTypes {
		if !present[wt] {
			missing = append(missing, wt)
		}
	}
	if len(missing) > 0 {
		msg := fmt.Sprintf("expected output artifact(s) missing in lineage %q: %s", lineage, strings.Join(missing, ", "))
		if len(errored) > 0 {
			msg += fmt.Sprintf(" (parse errors in: %s)", strings.Join(errored, ", "))
		}
		return msg
	}
	return ""
}

func verifyDocOutput(produced, allowedPaths []string, idx *index.Index) string {
	if len(produced) == 0 {
		return "no documentation files produced within allowed_write_paths"
	}
	parseErrPaths := indexParseErrSet(idx)
	matched := 0
	var errored []string
	for _, p := range produced {
		norm := filepath.ToSlash(strings.TrimLeft(p, "/"))
		if len(allowedPaths) > 0 && !pathWithinAllowed(norm, allowedPaths) {
			continue
		}
		if parseErrPaths[norm] {
			errored = append(errored, norm)
			continue
		}
		matched++
	}
	if len(errored) > 0 {
		return fmt.Sprintf("produced documentation has parse errors: %s", strings.Join(errored, ", "))
	}
	if matched == 0 {
		return "no documentation files produced within allowed_write_paths"
	}
	return ""
}

func indexParseErrSet(idx *index.Index) map[string]bool {
	out := make(map[string]bool)
	if idx == nil {
		return out
	}
	errs, err := idx.ParseErrors()
	if err != nil {
		return out
	}
	for _, e := range errs {
		out[e.Path] = true
	}
	return out
}

func pathWithinAllowed(rel string, allowed []string) bool {
	for _, ap := range allowed {
		apClean := strings.TrimSuffix(filepath.ToSlash(ap), "/")
		if apClean == "" {
			continue
		}
		if rel == apClean || strings.HasPrefix(rel, apClean+"/") {
			return true
		}
	}
	return false
}

func hasProducedPrefix(produced []string, prefix string) bool {
	for _, p := range produced {
		if strings.HasPrefix(filepath.ToSlash(strings.TrimLeft(p, "/")), prefix) {
			return true
		}
	}
	return false
}

func isQARole(role string, roles []string) bool {
	if strings.EqualFold(role, "qa") {
		return true
	}
	for _, r := range roles {
		if strings.EqualFold(r, "qa") {
			return true
		}
	}
	return false
}

var qaBashTools = map[string]bool{
	"Bash":        true,
	"bash":        true,
	"run_command": true,
	"shell":       true,
}

func logHasTestCommandExecution(logContent string) bool {
	if strings.TrimSpace(logContent) == "" {
		return false
	}
	for _, line := range strings.Split(logContent, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			var ev struct {
				Type    string `json:"type"`
				Event   string `json:"event"`
				Name    string `json:"name"`
				Tool    string `json:"tool"`
				Message struct {
					Content []struct {
						Type string `json:"type"`
						Name string `json:"name"`
					} `json:"content"`
				} `json:"message"`
			}
			if err := json.Unmarshal([]byte(trimmed), &ev); err == nil {
				if qaBashTools[ev.Name] || qaBashTools[ev.Tool] {
					return true
				}
				for _, c := range ev.Message.Content {
					if c.Type == "tool_use" && qaBashTools[c.Name] {
						return true
					}
				}
			}
		}
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "testrunner") ||
			strings.Contains(lower, "go test") ||
			strings.Contains(lower, "pnpm test") ||
			strings.Contains(lower, "npm test") ||
			strings.Contains(lower, "vitest") ||
			strings.Contains(lower, "pytest") ||
			strings.Contains(lower, "playwright") {
			return true
		}
	}
	return false
}

func markerReasonOrDefault(reason, fallback string) string {
	if strings.TrimSpace(reason) != "" {
		return reason
	}
	return fallback
}
