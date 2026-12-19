// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kaos-control/kaos-control/internal/artifact"
	git "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/sandbox"
)

// handleListArtifacts handles GET /api/p/:project/artifacts
func (s *Server) handleListArtifacts(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	f := index.Filter{
		Stage:           r.URL.Query().Get("stage"),
		Status:          r.URL.Query().Get("status"),
		Label:           r.URL.Query().Get("label"),
		Lineage:         r.URL.Query().Get("lineage"),
		Type:            r.URL.Query().Get("type"),
		Priority:        r.URL.Query().Get("priority"),
		Q:               r.URL.Query().Get("q"),
		Release:         r.URL.Query().Get("release"),
		Sort:            r.URL.Query().Get("sort"),
		AwaitingAnswers: r.URL.Query().Get("awaiting_answers") == "true",
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, _ := strconv.Atoi(v)
		if n <= 0 {
			f.Unlimited = true
		} else {
			f.Limit = n
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		f.Offset, _ = strconv.Atoi(v)
	}

	// count_only=true: return just the count without fetching full artifact rows.
	if r.URL.Query().Get("count_only") == "true" {
		count, err := p.Idx.Count(f)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"count": count})
		return
	}

	items, total, err := p.Idx.List(f)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}

	counts, err := p.Idx.AgentRunCountsByTargetPath()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	activeStatuses, err := p.Idx.ActiveAgentStatusByTargetPath()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	// Queued jobs have no agent_runs row (those exist only once a run starts),
	// so ActiveAgentStatusByTargetPath never reports "queued". Overlay the live
	// queue's pending jobs for this project so the list matches the detail view
	// (which reads the queue directly). Never override a running status.
	if s.queue != nil {
		if pending, perr := s.queue.PendingJobs(); perr == nil {
			for _, j := range pending {
				if j.Project == p.Entry.Name && j.ArtifactPath != "" && activeStatuses[j.ArtifactPath] == "" {
					activeStatuses[j.ArtifactPath] = "queued"
				}
			}
		}
	}
	milestoneProgress, err := p.Idx.LatestMilestoneProgressByTargetPath()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	for _, item := range items {
		item.AgentRunCount = counts[item.Path]
		item.ActiveAgentStatus = activeStatuses[item.Path]
		item.MilestoneProgress = milestoneProgress[item.Path]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"artifacts": items,
		"total":     total,
	})
}

// handleGetArtifact handles GET /api/p/:project/artifacts/*path
func (s *Server) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	relPath := chi.URLParam(r, "*")
	row, err := p.Idx.Get(relPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if row == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "artifact not found"))
		return
	}

	// Read the raw file for body + HTML rendering.
	absPath, err := sandbox.Resolve(p.Entry.Path, relPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("invalid_path", err.Error()))
		return
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("read_error", err.Error()))
		return
	}

	parsed := artifact.Parse(raw, relPath, row.Mtime)
	body := parsed.Body
	bodyHTML := artifact.RenderHTML(body)
	sum := sha256.Sum256(raw)
	fileSHA := hex.EncodeToString(sum[:])

	// Enrich with live manual milestone sign-off state from disk and latest
	// terminal run milestone progress from the index.
	row.FM.ManualMilestones = parsed.FM.ManualMilestones
	row.FM.ManualMilestonesApproved = parsed.FM.ManualMilestonesApproved
	if mp, err := p.Idx.LatestMilestoneProgressForTargetPath(relPath); err == nil && mp != nil {
		row.MilestoneProgress = mp
	}
	if row.MilestoneProgress != nil && len(row.MilestoneProgress.MilestonesManual) == 0 {
		if pm := artifact.ParsePlanMilestones(raw, relPath); !pm.ParseFailed && len(pm.Manual) > 0 {
			for _, m := range pm.Manual {
				row.MilestoneProgress.MilestonesManual = append(row.MilestoneProgress.MilestonesManual, m.ID)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"artifact":  row,
		"body":      body,
		"body_html": bodyHTML,
		"file_sha":  fileSHA,
	})
}

// handleGetArtifactHistory handles GET /api/p/:project/artifacts/*path/history
func (s *Server) handleGetArtifactHistory(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	param := chi.URLParam(r, "*")
	relPath := filepath.ToSlash(strings.TrimSuffix(param, "/history"))

	if p.Git == nil {
		writeJSON(w, http.StatusOK, map[string]any{"commits": []any{}, "note": "project is not a git repository"})
		return
	}

	limit := 20
	commits, err := p.Git.Log(relPath, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("git_error", err.Error()))
		return
	}
	if commits == nil {
		commits = []*git.CommitInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"commits": commits})
}
