// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
)

// handleListAgents returns all configured agents for the current project.
func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p.Agents == nil {
		writeJSON(w, http.StatusOK, map[string]any{"agents": []any{}})
		return
	}
	// agentSummary mirrors every field of config.AgentConfig except secrets.
	// The only intentionally-omitted field is AuthToken (yaml: auth_token) —
	// it must never be added here. Any other field added to AgentConfig is a
	// visible decision: add it below or note why it's excluded.
	type agentGitIdentity struct {
		Name  string `json:"name,omitempty"`
		Email string `json:"email,omitempty"`
	}
	type agentSummary struct {
		Name              string            `json:"name"`
		Roles             []string          `json:"roles"`
		Driver            string            `json:"driver"`
		Provider          string            `json:"provider,omitempty"`
		Model             string            `json:"model,omitempty"`
		MaxToolIterations int               `json:"max_tool_iterations,omitempty"`
		Endpoint          string            `json:"endpoint,omitempty"`
		ActiveStatus      string            `json:"active_status,omitempty"`
		AllowedPaths      []string          `json:"allowed_write_paths,omitempty"`
		TimeoutMinutes    int               `json:"timeout_minutes"` // 0 = unlimited, always emitted
		GitIdentity       *agentGitIdentity `json:"git_identity,omitempty"`
		PromptTemplates   map[string]string `json:"prompt_templates,omitempty"`
		DoneOnSuccess     bool              `json:"done_on_success,omitempty"`
		SourceTypes       []string          `json:"source_types,omitempty"`
		BashAllowlist     []string          `json:"bash_allowlist,omitempty"`
		BashDenylist      []string          `json:"bash_denylist,omitempty"`
		OnDenial          string            `json:"on_denial,omitempty"`
		ObserveOnly       bool              `json:"observe_only,omitempty"`
		ShellCommand      string            `json:"shell_command,omitempty"`
		BaseURL           string            `json:"base_url,omitempty"` // claude-env: endpoint base URL (non-secret)
		Configured        bool              `json:"configured"`
		ReadyCount        int               `json:"ready_count"`
		FallbackProvider  string            `json:"fallback_provider,omitempty"`
		FallbackModel     string            `json:"fallback_model,omitempty"`
		PrimaryProvider   string            `json:"primary_provider,omitempty"`
		PrimaryModel      string            `json:"primary_model,omitempty"`
		IsFailover        bool              `json:"is_failover,omitempty"`
		MCPAllowedTools   []string                       `json:"mcp_allowed_tools,omitempty"`
		DefinitionOfDone  *config.DefinitionOfDoneConfig `json:"definition_of_done,omitempty"`
	}
	var out []agentSummary
	for _, ag := range p.Agents.Agents() {
		driver := ag.Driver
		configured := true

		if ag.Provider != "" {
			var foundProv *config.Provider
			if s.appCfg != nil {
				s.appCfgMu.RLock()
				idx := findProvider(s.appCfg.Providers, ag.Provider)
				if idx >= 0 {
					pCopy := s.appCfg.Providers[idx]
					foundProv = &pCopy
				}
				s.appCfgMu.RUnlock()
			}
			if foundProv == nil {
				configured = false
			} else if driver == "" {
				driver = foundProv.Driver
			}
		}

		rc := 0
		if configured {
			var err error
			rc, err = agentReadyCount(p.Idx, ag)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
				return
			}
		}

		var gitIdentity *agentGitIdentity
		if ag.GitIdentity.Name != "" || ag.GitIdentity.Email != "" {
			gitIdentity = &agentGitIdentity{Name: ag.GitIdentity.Name, Email: ag.GitIdentity.Email}
		}
		out = append(out, agentSummary{
			Name:              ag.Name,
			Roles:             ag.Roles,
			Driver:            driver,
			Provider:          ag.Provider,
			Model:             ag.Model,
			MaxToolIterations: ag.MaxToolIterations,
			Endpoint:          ag.Endpoint,
			ActiveStatus:      ag.ActiveStatus,
			AllowedPaths:      ag.AllowedPaths,
			TimeoutMinutes:    ag.TimeoutMinutes,
			GitIdentity:       gitIdentity,
			PromptTemplates:   ag.PromptTemplates,
			DoneOnSuccess:     ag.DoneOnSuccess,
			SourceTypes:       ag.SourceTypes,
			BashAllowlist:     ag.BashAllowlist,
			BashDenylist:      ag.BashDenylist,
			OnDenial:          ag.OnDenial,
			ObserveOnly:       ag.ObserveOnly,
			ShellCommand:      ag.ShellCommand,
			BaseURL:           ag.BaseURL,
			Configured:        configured,
			ReadyCount:        rc,
			FallbackProvider:  ag.FallbackProvider,
			FallbackModel:     ag.FallbackModel,
			PrimaryProvider:   ag.PrimaryProvider,
			PrimaryModel:      ag.PrimaryModel,
			IsFailover:        ag.PrimaryProvider != "",
			MCPAllowedTools:   ag.MCPAllowedTools,
			DefinitionOfDone:  ag.DefinitionOfDone,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": out})
}

// handleStartAgentRun triggers a new agent run.
// POST /api/p/:project/agents/:name/run  body: {target_path, role?}
func (s *Server) handleStartAgentRun(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}
	if p.Agents == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("not_configured", "agents not configured for this project"))
		return
	}

	name := chi.URLParam(r, "name")

	// Derive allowed roles: product-owner always permitted, plus the agent's own configured roles.
	cfg := p.Config()
	var agentCfg *config.AgentConfig
	for i := range cfg.Agents {
		if cfg.Agents[i].Name == name {
			agentCfg = &cfg.Agents[i]
			break
		}
	}
	if agentCfg == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "agent "+name+" not configured"))
		return
	}
	allowed := append([]string{RoleProductOwner}, agentCfg.Roles...)
	if !requireRole(w, r, p, allowed...) {
		return
	}

	var req struct {
		TargetPath   string `json:"target_path"`
		Role         string `json:"role"`
		ResumePrompt string `json:"resume_prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON: "+err.Error()))
		return
	}

	runID, err := p.Agents.StartRunWithOptions(r.Context(), name, req.TargetPath, agent.StartRunOptions{
		Role:         req.Role,
		ResumePrompt: req.ResumePrompt,
	}, user)
	if err != nil {
		switch err {
		case agent.ErrNotFound:
			writeJSON(w, http.StatusNotFound, apiError("not_found", "agent "+name+" not configured"))
		case agent.ErrBusy:
			writeJSON(w, http.StatusServiceUnavailable, apiError("busy", "agent concurrency limit reached"))
		default:
			writeJSON(w, http.StatusConflict, apiError("run_error", err.Error()))
		}
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"run_id": runID})
}

// handleListAgentRuns lists run records, filtered by optional ?status=, ?target_path=, and ?limit= query params.
func (s *Server) handleListAgentRuns(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p.Agents == nil {
		writeJSON(w, http.StatusOK, map[string]any{"runs": []any{}})
		return
	}
	agentName := r.URL.Query().Get("agent")
	status := r.URL.Query().Get("status")
	targetPath := r.URL.Query().Get("target_path")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	runs, err := p.Agents.ListRunsFiltered(agentName, status, targetPath, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if runs == nil {
		runs = []*index.AgentRunRow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// handleGetAgentRun returns detail for a single run, including associated git commits.
func (s *Server) handleGetAgentRun(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p.Agents == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "agents not configured"))
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := p.Agents.GetRun(runID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if run == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "run not found"))
		return
	}

	commits := make([]*kgit.CommitInfo, 0)
	if p.Git != nil && !run.StartedAt.IsZero() {
		until := time.Now()
		if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
			until = *run.FinishedAt
		}
		authorEmail := ""
		if ag, ok := p.Agents.GetAgent(run.AgentName); ok && ag != nil {
			authorEmail = ag.GitIdentity.Email
		}
		if found, err := p.Git.CommitsBetween(run.StartedAt, until, authorEmail); err == nil && found != nil {
			commits = found
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"run": run, "commits": commits})
}

// handleKillAgentRun sends SIGTERM to a running agent.
func (s *Server) handleKillAgentRun(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}
	if p.Agents == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "agents not configured"))
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := p.Agents.GetRun(runID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if run == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "run not found"))
		return
	}

	allowed := []string{RoleProductOwner}
	cfg := p.Config()
	for i := range cfg.Agents {
		if cfg.Agents[i].Name == run.AgentName {
			allowed = append(allowed, cfg.Agents[i].Roles...)
			break
		}
	}
	if !requireRole(w, r, p, allowed...) {
		return
	}

	if err := p.Agents.Kill(runID); err != nil {
		writeJSON(w, http.StatusConflict, apiError("kill_error", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": runID})
}

// readyInputStatus is the artifact status that signals "ready for an agent to
// pick up". The agent runner transitions the artifact out of this state and
// into its configured ActiveStatus on run start, so ActiveStatus is the
// *during-run* status — the wrong column to count for a "ready" badge.
const readyInputStatus = "approved"

// lifecycleStageTypes maps lifecycle stage directory names to their canonical
// artifact type. Only stage dirs with unambiguous, distinct types are listed;
// this map is used to infer source types from allowed_write_paths when an agent
// has no explicit source_types configured.
var lifecycleStageTypes = map[string]string{
	"ideas":          "idea",
	"requirements":   "requirement",
	"backend-plans":  "plan-backend",
	"frontend-plans": "plan-frontend",
	"test-plans":     "plan-test",
	"tests":          "test",
	"prototypes":     "prototype",
	"defects":        "defect",
	"docs":           "doc",
}

// effectiveSourceTypes returns the artifact types an agent should be counted
// against for ready-count purposes. When ag.SourceTypes is set it is returned
// directly. Otherwise types are inferred from lifecycle/ paths in
// ag.AllowedPaths using lifecycleStageTypes. Returns nil when nothing can be
// inferred — the caller should report ready_count 0 rather than count all
// artifacts.
func effectiveSourceTypes(ag config.AgentConfig) []string {
	if len(ag.SourceTypes) > 0 {
		return ag.SourceTypes
	}
	var types []string
	seen := make(map[string]bool)
	for _, p := range ag.AllowedPaths {
		if !strings.HasPrefix(p, "lifecycle/") {
			continue
		}
		rest := strings.TrimPrefix(p, "lifecycle/")
		dir := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			dir = rest[:i]
		}
		if t, ok := lifecycleStageTypes[dir]; ok && !seen[t] {
			types = append(types, t)
			seen[t] = true
		}
	}
	return types
}

// hasDeveloperSourceType reports whether any of the given source types is a
// plan-* type, identifying a developer agent that also picks up assigned
// defects (matching the AgentLaunchModal's plan-* branch).
func hasDeveloperSourceType(types []string) bool {
	for _, t := range types {
		if strings.HasPrefix(t, "plan-") {
			return true
		}
	}
	return false
}

// hasDocSourceType reports whether any of the given source types is "doc",
// identifying a tech-writer agent that also picks up defects assigned to it.
func hasDocSourceType(types []string) bool {
	for _, t := range types {
		if t == "doc" {
			return true
		}
	}
	return false
}

// agentReadyCount returns the number of approved artifacts ready for ag.
// It uses effectiveSourceTypes to determine which artifact types to count, and
// returns 0 without a DB query when no types can be determined. For agents
// whose effective types include plan-* or doc, approved defects assigned to
// the agent's roles are added — mirroring the AgentLaunchModal filter so that
// the badge count matches the dialog's list size.
func agentReadyCount(idx *index.Index, ag config.AgentConfig) (int, error) {
	types := effectiveSourceTypes(ag)
	if len(types) == 0 {
		return 0, nil
	}
	var total int
	for _, t := range types {
		n, err := idx.Count(index.Filter{Status: readyInputStatus, Type: t})
		if err != nil {
			return 0, err
		}
		total += n
	}
	if hasDeveloperSourceType(types) || hasDocSourceType(types) {
		n, err := countAssignedDefects(idx, ag.Roles)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// countAssignedDefects returns the number of approved defect artifacts whose
// frontmatter assignees include at least one of the given agent roles. Mirrors
// the JS-side filter in web/src/components/agent/AgentLaunchModal.vue so the
// badge count agrees with the dialog's list size.
func countAssignedDefects(idx *index.Index, agentRoles []string) (int, error) {
	if len(agentRoles) == 0 {
		return 0, nil
	}
	defects, _, err := idx.List(index.Filter{
		Status:    readyInputStatus,
		Type:      "defect",
		Unlimited: true,
	})
	if err != nil {
		return 0, err
	}
	want := make(map[string]struct{}, len(agentRoles))
	for _, r := range agentRoles {
		want[r] = struct{}{}
	}
	var n int
	for _, d := range defects {
		for _, a := range d.FM.Assignees {
			if _, ok := want[a.Role]; ok {
				n++
				break
			}
		}
	}
	return n, nil
}

// handleGetReadyCounts returns per-agent counts of artifacts whose status is
// the ready-for-pickup status ("approved"), filtered by each agent's
// source_types when set. For developer agents (any plan-* source type), the
// count also includes approved defect artifacts whose assignees match the
// agent's roles — matching the AgentLaunchModal's plan-* branch so the badge
// agrees with the launch dialog.
// Agents with no ActiveStatus are omitted; they are not part of the run
// lifecycle and have no active-status transition to drive.
// GET /api/p/:project/agents/ready-counts
func (s *Server) handleGetReadyCounts(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p.Agents == nil {
		writeJSON(w, http.StatusOK, map[string]any{"counts": map[string]int{}})
		return
	}
	counts := make(map[string]int)
	for _, ag := range p.Agents.Agents() {
		// Agents with no ActiveStatus are not part of the run lifecycle; skip
		// them so we don't add spurious badge counts for misconfigured agents.
		if ag.ActiveStatus == "" {
			continue
		}
		rc, err := agentReadyCount(p.Idx, ag)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
			return
		}
		counts[ag.Name] = rc
	}
	writeJSON(w, http.StatusOK, map[string]any{"counts": counts})
}

// handleGetAgentRunResult reads the run log, parses the type:result JSON line,
// and returns the structured summary.
// GET /api/p/:project/agents/runs/{run_id}/result
func (s *Server) handleGetAgentRunResult(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p.Agents == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "agents not configured"))
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := p.Agents.GetRun(runID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if run == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "run not found"))
		return
	}
	if run.Status == "running" {
		writeJSON(w, http.StatusConflict, apiError("run_in_progress", "run is still in progress"))
		return
	}

	logPath := p.Agents.LogPath(runID)
	if logPath == "" {
		writeJSON(w, http.StatusOK, map[string]any{"result": nil, "reason": "log files are not enabled for this project"})
		return
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{"result": nil, "reason": "no log file for this run"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("read_error", err.Error()))
		return
	}

	// Resolve the run's driver so agy (gemini-cli) NDJSON is parsed with its
	// own result shape rather than Claude's. If the agent config is gone
	// (renamed/removed since the run), fall back to the Claude parser —
	// preserves today's behaviour for the common case.
	driver := ""
	if ag, ok := p.Agents.GetAgent(run.AgentName); ok {
		driver = ag.Driver
	}

	result, err := agent.ParseRunResult(driver, string(data))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"result": nil, "reason": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": result})
}

// handleGetAgentRunLog streams the per-run log file as text/plain.
func (s *Server) handleGetAgentRunLog(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p.Agents == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "agents not configured"))
		return
	}
	runID := chi.URLParam(r, "run_id")
	// run_id becomes a filename under the logs dir. Agent run IDs come from
	// randomHex(8), the same 16-hex shape as devops runs.
	if !runIDRe.MatchString(runID) {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "run not found"))
		return
	}
	logPath := p.Agents.LogPath(runID)
	if logPath == "" {
		writeJSON(w, http.StatusNotFound, apiError("no_log", "log files are not enabled for this project"))
		return
	}
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusNotFound, apiError("no_log", "no log file for this run yet"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("read_error", err.Error()))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}
