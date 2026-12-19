// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/queue"
)

// handleEnqueue adds a job to the app-level queue.
// POST /api/queue
// Request:  {"project": "kaos-control", "artifact_path": "lifecycle/ideas/foo.md", "agent": "requirements-analyst"}
// Response: 201 {"id": "...", "position": 3}
func (s *Server) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("not_configured", "queue not available"))
		return
	}
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}

	var req struct {
		Project      string `json:"project"`
		ArtifactPath string `json:"artifact_path"`
		Agent        string `json:"agent"`
		ResumePrompt string `json:"resume_prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON: "+err.Error()))
		return
	}
	if req.Project == "" || req.ArtifactPath == "" || req.Agent == "" {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "project, artifact_path, and agent are required"))
		return
	}

	// Look up the project to validate and check role.
	// An unrecognised project name is treated as a bad request (400) because
	// the client supplied an invalid value for the `project` field.
	p, ok := s.GetProject(req.Project)
	if !ok {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "unknown project: "+req.Project))
		return
	}

	// Find the agent config so we can check the required roles.
	cfg := p.Config()
	var agentCfg *config.AgentConfig
	for i := range cfg.Agents {
		if cfg.Agents[i].Name == req.Agent {
			agentCfg = &cfg.Agents[i]
			break
		}
	}
	if agentCfg == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "agent not configured: "+req.Agent))
		return
	}

	// product-owner may always enqueue; otherwise the user must hold one of
	// the agent's configured roles (same logic as handleStartAgentRun).
	allowed := append([]string{RoleProductOwner}, agentCfg.Roles...)
	userRoles := cfg.RolesFor(user.Email)
	if !hasAnyRole(userRoles, allowed...) {
		writeJSON(w, http.StatusForbidden, apiError("forbidden", "role required: "+strings.Join(allowed, ",")))
		return
	}

	job := queue.Job{
		Project:      req.Project,
		ArtifactPath: req.ArtifactPath,
		AgentName:    req.Agent,
		EnqueuedBy:   user.Email,
		ResumePrompt: req.ResumePrompt,
	}
	if err := s.queue.Enqueue(job); err != nil {
		if err == queue.ErrDuplicateActive {
			writeJSON(w, http.StatusConflict, apiError("duplicate", "an active job for this artifact already exists"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("queue_error", err.Error()))
		return
	}

	// Retrieve the assigned position from the store.
	active, findErr := s.queue.FindActiveByPath(req.Project, req.ArtifactPath)
	pos := int64(0)
	id := ""
	if findErr == nil && active != nil {
		pos = active.Position
		id = active.ID
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":       id,
		"position": pos,
	})
}

// handleListQueue returns the current queue state.
// GET /api/queue
func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"running": nil, "pending": []any{}, "recent": []any{},
			"paused": false, "paused_until": nil, "pause_reason": "",
		})
		return
	}
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}

	snap, err := s.queue.StateSnapshot()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("queue_error", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// handleListQueueJobs returns a filtered list of queue jobs.
// GET /api/queue/jobs?project=&state=&limit=
func (s *Server) handleListQueueJobs(w http.ResponseWriter, r *http.Request) {
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}

	project := r.URL.Query().Get("project")
	stateStr := r.URL.Query().Get("state")
	if stateStr != "" && !queue.IsValidState(queue.JobState(stateStr)) {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid state: "+stateStr))
		return
	}

	limit := 0
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		v, err := strconv.Atoi(limitStr)
		if err != nil || v < 0 {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid limit: must be a non-negative integer"))
			return
		}
		limit = v
	}

	if s.queue == nil {
		writeJSON(w, http.StatusOK, map[string]any{"jobs": []*queue.Job{}})
		return
	}

	jobs, err := s.queue.ListJobs(project, queue.JobState(stateStr), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("queue_error", err.Error()))
		return
	}
	if jobs == nil {
		jobs = []*queue.Job{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

// handleCancelQueue cancels a pending queue job.
// DELETE /api/queue/{id}
func (s *Server) handleCancelQueue(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("not_configured", "queue not available"))
		return
	}
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}

	id := chi.URLParam(r, "id")
	job, err := s.queue.GetByID(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("queue_error", err.Error()))
		return
	}
	if job == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "queue job not found"))
		return
	}

	// Only the enqueuer or a product-owner may cancel.
	if job.EnqueuedBy != user.Email && !s.appUserHasRole(user, RoleProductOwner) {
		writeJSON(w, http.StatusForbidden, apiError("forbidden", "only the enqueuer or product-owner may cancel"))
		return
	}

	if err := s.queue.Cancel(id); err != nil {
		if err == queue.ErrCannotCancelRunning {
			writeJSON(w, http.StatusConflict, apiError("running", "cannot cancel a running job"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("queue_error", err.Error()))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handlePauseQueue manually pauses the queue.
// POST /api/queue/pause
// Optional JSON body: {"reason": "..."} (defaults to "manual" when omitted or blank).
func (s *Server) handlePauseQueue(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("not_configured", "queue not available"))
		return
	}
	if !s.requireAppRole(w, r, RoleProductOwner, RoleDevops) {
		return
	}
	reason := "manual"
	if r.Body != nil {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON: "+err.Error()))
			return
		}
		if trimmed := strings.TrimSpace(req.Reason); trimmed != "" {
			reason = trimmed
		}
	}
	s.queue.Pause(reason)
	w.WriteHeader(http.StatusNoContent)
}

// handleResumeQueue manually resumes the queue.
// POST /api/queue/resume
func (s *Server) handleResumeQueue(w http.ResponseWriter, r *http.Request) {
	if s.queue == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError("not_configured", "queue not available"))
		return
	}
	if !s.requireAppRole(w, r, RoleProductOwner, RoleDevops) {
		return
	}
	s.queue.Resume()
	w.WriteHeader(http.StatusNoContent)
}

