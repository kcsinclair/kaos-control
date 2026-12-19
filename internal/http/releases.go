// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/release"
	"github.com/kaos-control/kaos-control/internal/workflow"
)

// handleListReleases handles GET /api/p/:project/releases
func (s *Server) handleListReleases(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	store := release.NewStore(p.Idx.DB())
	releases, err := store.List(p.Entry.Name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if releases == nil {
		releases = []*release.Release{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"releases": releases})
}

// createReleaseRequest is the JSON body for POST /releases.
type createReleaseRequest struct {
	Name        string  `json:"name"`
	Status      string  `json:"status"`
	Goal        *string `json:"goal"`
	Description *string `json:"description"`
	StartDate   *string `json:"start_date"`
	EndDate     *string `json:"end_date"`
	Duration    *string `json:"duration"` // e.g. "14d" or "2w"
}

// handleCreateRelease handles POST /api/p/:project/releases
func (s *Server) handleCreateRelease(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}
	if !requireRole(w, r, p, RolesAdminOnly...) {
		return
	}

	var req createReleaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON: "+err.Error()))
		return
	}

	if req.Status == "" {
		req.Status = "planned"
	}

	rel := &release.Release{
		ProjectID: p.Entry.Name,
		Name:      req.Name,
		Status:    req.Status,
	}

	if req.Goal != nil {
		rel.Goal = *req.Goal
	}
	if req.Description != nil {
		rel.Description = *req.Description
	}

	if req.StartDate != nil {
		t, err := time.Parse("2006-01-02", *req.StartDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid start_date: "+err.Error()))
			return
		}
		rel.StartDate = &t
	}

	if req.EndDate != nil {
		t, err := time.Parse("2006-01-02", *req.EndDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid end_date: "+err.Error()))
			return
		}
		rel.EndDate = &t
	} else if req.Duration != nil && rel.StartDate != nil {
		dur, err := parseDuration(*req.Duration)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid duration: "+err.Error()))
			return
		}
		end := rel.StartDate.Add(dur)
		rel.EndDate = &end
	}

	if err := rel.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("validation_error", err.Error()))
		return
	}

	store := release.NewStore(p.Idx.DB())
	if err := store.Create(rel, p.ReleaseSync, p.Entry.Path); err != nil {
		if isDuplicateError(err) {
			writeJSON(w, http.StatusConflict, apiError("conflict", "release slug already in use"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}

	if p.Git != nil {
		authorName, authorEmail := p.Git.ResolveIdentity()
		msg := fmt.Sprintf("create(releases): %s", rel.FilePath)
		if _, err := p.Git.AddAndCommit([]string{rel.FilePath}, msg, authorName, authorEmail); err == nil {
			if summary, err := p.Git.Status(); err == nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		}
	}

	p.Hub.Broadcast(hub.Event{Type: "release.created", Payload: map[string]any{"release": rel}})
	p.Hub.Broadcast(hub.Event{Type: "release.changed", Payload: map[string]any{"release": rel}})
	writeJSON(w, http.StatusCreated, map[string]any{"release": rel})
}

// handleGetRelease handles GET /api/p/:project/releases/{releaseID}
func (s *Server) handleGetRelease(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	store := release.NewStore(p.Idx.DB())
	id, ok, err := resolveReleaseID(store, p.Entry.Name, chi.URLParam(r, "releaseID"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}
	rel, err := store.Get(p.Entry.Name, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if rel == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"release": rel})
}

// updateReleaseRequest is the JSON body for PUT /releases/{releaseID}.
type updateReleaseRequest struct {
	Name        string  `json:"name"`
	Status      string  `json:"status"`
	Goal        *string `json:"goal"`
	Description *string `json:"description"`
	StartDate   *string `json:"start_date"`
	EndDate     *string `json:"end_date"`
	Duration    *string `json:"duration"`
	UpdatedAt   *string `json:"updated_at"` // optional; when present used for conflict detection
}

// handleUpdateRelease handles PUT /api/p/:project/releases/{releaseID}
func (s *Server) handleUpdateRelease(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}
	if !requireRole(w, r, p, RolesAdminOnly...) {
		return
	}

	store := release.NewStore(p.Idx.DB())
	id, ok, err := resolveReleaseID(store, p.Entry.Name, chi.URLParam(r, "releaseID"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}

	current, err := store.Get(p.Entry.Name, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if current == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}
	oldSlug := current.Slug
	oldFilePath := "lifecycle/releases/" + oldSlug + ".md"

	var req updateReleaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid JSON: "+err.Error()))
		return
	}

	rel := &release.Release{
		ID:        id,
		ProjectID: p.Entry.Name,
		Name:      req.Name,
		Status:    req.Status,
	}

	if req.Goal != nil {
		rel.Goal = *req.Goal
	} else {
		rel.Goal = current.Goal
	}
	if req.Description != nil {
		rel.Description = *req.Description
	} else {
		rel.Description = current.Description
	}

	if req.StartDate != nil {
		t, err := time.Parse("2006-01-02", *req.StartDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid start_date: "+err.Error()))
			return
		}
		rel.StartDate = &t
	}

	if req.EndDate != nil {
		t, err := time.Parse("2006-01-02", *req.EndDate)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid end_date: "+err.Error()))
			return
		}
		rel.EndDate = &t
	} else if req.Duration != nil && rel.StartDate != nil {
		dur, err := parseDuration(*req.Duration)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid duration: "+err.Error()))
			return
		}
		end := rel.StartDate.Add(dur)
		rel.EndDate = &end
	}

	if err := rel.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("validation_error", err.Error()))
		return
	}

	// Conflict detection: if the caller supplied an updated_at, verify it is
	// not stale against the current DB row.
	if req.UpdatedAt != nil {
		clientUpdatedAt, err := time.Parse(time.RFC3339, *req.UpdatedAt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError("bad_request", "invalid updated_at: "+err.Error()))
			return
		}
		if clientUpdatedAt.Before(current.UpdatedAt) {
			writeJSON(w, http.StatusConflict, apiError("conflict", "release was modified"))
			return
		}
	}

	// Manual-milestone gate (Resolved Question 2): a release cannot transition
	// to "shipped" (or "released") while any member lineage has unchecked manual milestones.
	if rel.Status == "shipped" || rel.Status == "released" {
		artifacts, _, err := p.Idx.List(index.Filter{Release: current.Name, Unlimited: true})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
			return
		}
		seenLineage := make(map[string]bool)
		var allPending []workflow.PendingManualMilestone
		for _, a := range artifacts {
			if a.Lineage == "" || seenLineage[a.Lineage] {
				continue
			}
			seenLineage[a.Lineage] = true
			ready, pending, mErr := workflow.ManualMilestonesReady(p.Idx, p.Entry.Path, a.Lineage)
			if mErr != nil {
				writeJSON(w, http.StatusInternalServerError, apiError("milestone_check_error", mErr.Error()))
				return
			}
			if !ready {
				allPending = append(allPending, pending...)
			}
		}
		if len(allPending) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": map[string]any{
					"code":    "manual_milestones_pending",
					"message": "release cannot be marked released while manual milestones are pending: " + workflow.FormatPendingManualMilestones(allPending),
				},
				"pending_manual_milestones": allPending,
			})
			return
		}
	}

	oldName, err := store.Update(rel, p.ReleaseSync, p.Entry.Path)
	if err != nil {
		if err == release.ErrNotFound {
			writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
			return
		}
		if isDuplicateError(err) {
			writeJSON(w, http.StatusConflict, apiError("conflict", "release slug already in use"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}

	// If the name changed, propagate the rename to all assigned artifacts.
	renamed := 0
	if oldName != rel.Name {
		if p.Git != nil {
			extraPaths := []string{rel.FilePath}
			if oldSlug != rel.Slug {
				extraPaths = append(extraPaths, oldFilePath)
			}
			n, propErr := release.PropagateRename(p.Entry.Path, oldName, rel.Name, p.Idx, p.Git, p.Hub, extraPaths...)
			if propErr != nil {
				// Log but do not fail the request; the DB update succeeded.
				_ = propErr
			}
			renamed = n
			if summary, err := p.Git.Status(); err == nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		} else {
			_ = rewriteReleaseField(p.Entry.Path, oldName, rel.Name, p.Idx, p.Hub)
		}
	} else if p.Git != nil {
		authorName, authorEmail := p.Git.ResolveIdentity()
		msg := fmt.Sprintf("update: %s", rel.FilePath)
		if _, err := p.Git.AddAndCommit([]string{rel.FilePath}, msg, authorName, authorEmail); err == nil {
			if summary, err := p.Git.Status(); err == nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		}
	}

	p.Hub.Broadcast(hub.Event{Type: "release.updated", Payload: map[string]any{
		"release":           rel,
		"old_name":          oldName,
		"artifacts_renamed": renamed,
	}})
	p.Hub.Broadcast(hub.Event{Type: "release.changed", Payload: map[string]any{
		"release":           rel,
		"old_name":          oldName,
		"artifacts_renamed": renamed,
	}})
	writeJSON(w, http.StatusOK, map[string]any{"release": rel, "artifacts_renamed": renamed})
}

// handleDeleteRelease handles DELETE /api/p/:project/releases/{releaseID}
func (s *Server) handleDeleteRelease(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}
	if !requireRole(w, r, p, RolesAdminOnly...) {
		return
	}

	store := release.NewStore(p.Idx.DB())
	id, ok, err := resolveReleaseID(store, p.Entry.Name, chi.URLParam(r, "releaseID"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}

	current, err := store.Get(p.Entry.Name, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if current == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}
	relFilePath := "lifecycle/releases/" + current.Slug + ".md"

	// Optional: reassign artifacts to another release before deleting.
	reassignTo := r.URL.Query().Get("reassign_to")
	if reassignTo != "" {
		reassignID, rok, rerr := resolveReleaseID(store, p.Entry.Name, reassignTo)
		if rerr != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("db_error", rerr.Error()))
			return
		}
		if !rok {
			writeJSON(w, http.StatusNotFound, apiError("not_found", "reassign_to release not found"))
			return
		}
		target, err := store.Get(p.Entry.Name, reassignID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
			return
		}
		if target == nil {
			writeJSON(w, http.StatusNotFound, apiError("not_found", "reassign_to release not found"))
			return
		}

		// Propagate the rename from current.Name → target.Name on disk.
		if p.Git != nil {
			_, _ = release.PropagateRename(p.Entry.Path, current.Name, target.Name, p.Idx, p.Git, p.Hub)
		} else {
			// No git: update files in place without a commit.
			_ = rewriteReleaseField(p.Entry.Path, current.Name, target.Name, p.Idx, p.Hub)
		}
	}

	deletedName, orphaned, err := store.Delete(p.Entry.Name, id, p.ReleaseSync, p.Entry.Path)
	if err != nil {
		if err == release.ErrNotFound {
			writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}

	if p.Git != nil {
		authorName, authorEmail := p.Git.ResolveIdentity()
		msg := fmt.Sprintf("delete: %s", relFilePath)
		if _, err := p.Git.AddAndCommit([]string{relFilePath}, msg, authorName, authorEmail); err == nil {
			if summary, err := p.Git.Status(); err == nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		}
	}

	p.Hub.Broadcast(hub.Event{Type: "release.deleted", Payload: map[string]any{
		"id":   id,
		"name": deletedName,
	}})
	writeJSON(w, http.StatusOK, map[string]any{"orphaned_artifact_count": orphaned})
}

// handleListReleaseArtifacts handles GET /api/p/:project/releases/{releaseID}/artifacts
func (s *Server) handleListReleaseArtifacts(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	store := release.NewStore(p.Idx.DB())
	id, ok, err := resolveReleaseID(store, p.Entry.Name, chi.URLParam(r, "releaseID"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "release not found"))
		return
	}
	items, err := store.ListArtifacts(p.Entry.Name, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if items == nil {
		items = []*index.ArtifactRow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

// handleRehydrateReleases handles POST /api/p/:project/releases/rehydrate
func (s *Server) handleRehydrateReleases(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}
	if !requireRole(w, r, p, RolesAdminOnly...) {
		return
	}

	store := release.NewStore(p.Idx.DB())
	result, err := release.Rehydrate(r.Context(), store, p.Entry.Name, p.Entry.Path)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("rehydrate_error", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleRoadmapGraph handles GET /api/p/:project/releases/graph
func (s *Server) handleRoadmapGraph(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}

	data, err := buildRoadmapGraph(p)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, data)
}

// buildRoadmapGraph constructs the release overlay graph for the given project.
//
// The graph contains:
//   - A synthetic "Backlog" node (release:backlog) that anchors the timeline
//     chain and collects unassigned ideas/defects.
//   - One node per release, ordered start_date ASC, name ASC (NULLs last) —
//     the store.List ordering already satisfies this (Milestone 4 verified).
//   - A synthetic "Unscheduled" node (release:unscheduled) when at least one
//     release has no start_date; each such release emits a timeline edge to it.
//   - "assigned" edges from release nodes to their idea/defect artifacts.
//   - "timeline" edges forming the spine: Backlog → dated[0] → … → dated[n]
//     → Unscheduled (when present).
//   - Cross-artifact depends_on / blocks edges for all included artifact nodes.
func buildRoadmapGraph(p *project.Project) (*index.GraphData, error) {
	store := release.NewStore(p.Idx.DB())
	releases, err := store.List(p.Entry.Name)
	if err != nil {
		return nil, err
	}

	var nodes []*index.GraphNode
	var edges []*index.GraphEdge

	// Synthetic Backlog node — always present as the timeline chain root.
	// status "planned" signals it is a meta-node, not a real release.
	const backlogID = "release:backlog"
	nodes = append(nodes, &index.GraphNode{
		ID:        backlogID,
		Title:     "Backlog",
		Type:      "release",
		Status:    "planned",
		Labels:    []string{},
		Synthetic: true,
	})

	// Partition releases into scheduled (have a start_date) and unscheduled.
	// Milestone 4 verification: release.Store.List orders rows by
	//   CASE WHEN start_date IS NULL THEN 1 ELSE 0 END, start_date ASC, name ASC
	// so scheduled releases are already sorted by start_date ascending with a
	// stable secondary sort by name.  No additional sorting is required here.
	var scheduled, unscheduled []*release.Release
	for _, rel := range releases {
		if rel.StartDate != nil {
			scheduled = append(scheduled, rel)
		} else {
			unscheduled = append(unscheduled, rel)
		}
	}

	// Track artifact paths already added to avoid duplicate nodes.
	artifactNodeSet := map[string]bool{}

	// addReleaseNode appends a typed release node plus its assigned idea/defect
	// artifact nodes and "assigned" edges.
	addReleaseNode := func(rel *release.Release) error {
		releaseNodeID := fmt.Sprintf("release:%d", rel.ID)
		nodes = append(nodes, &index.GraphNode{
			ID:        releaseNodeID,
			Title:     rel.Name,
			Type:      "release",
			Status:    rel.Status,
			Labels:    []string{},
			StartDate: rel.StartDate,
			EndDate:   rel.EndDate,
		})
		artifacts, _, err := p.Idx.List(index.Filter{Release: rel.Name, Unlimited: true})
		if err != nil {
			return err
		}
		for _, a := range artifacts {
			if a.Type != "idea" && a.Type != "defect" {
				continue
			}
			if artifactNodeSet[a.Path] {
				continue // deduplicate
			}
			artifactNodeSet[a.Path] = true
			labels := a.FM.Labels
			if labels == nil {
				labels = []string{}
			}
			nodes = append(nodes, &index.GraphNode{
				ID:      a.Path,
				Title:   a.Title,
				Type:    a.Type,
				Status:  a.Status,
				Stage:   a.Stage,
				Lineage: a.Lineage,
				Slug:    a.Slug,
				Index:   a.Index,
				Labels:  labels,
			})
			edges = append(edges, &index.GraphEdge{
				Source: releaseNodeID,
				Target: a.Path,
				Kind:   artifact.EdgeKindAssigned,
			})
		}
		return nil
	}

	// Build directed timeline chain: Backlog → scheduled[0] → … → scheduled[n].
	// store.List guarantees start_date ASC, name ASC ordering for scheduled releases.
	prevID := backlogID
	for i, rel := range scheduled {
		nodeID := fmt.Sprintf("release:%d", rel.ID)
		if err := addReleaseNode(rel); err != nil {
			return nil, err
		}
		label := ""
		if i > 0 {
			label = humanDuration(*scheduled[i-1].StartDate, *rel.StartDate)
		}
		edges = append(edges, &index.GraphEdge{
			Source: prevID,
			Target: nodeID,
			Kind:   artifact.EdgeKindTimeline,
			Label:  label,
		})
		prevID = nodeID
	}

	// Unscheduled releases each get their own node and a timeline edge to a
	// synthetic "release:unscheduled" terminus. They do NOT chain to each other,
	// and the terminus has no outgoing timeline edges — it is purely a sink for
	// undated releases on the roadmap.
	if len(unscheduled) > 0 {
		sort.Slice(unscheduled, func(i, j int) bool {
			return unscheduled[i].Name < unscheduled[j].Name
		})
		const unschedID = "release:unscheduled"
		nodes = append(nodes, &index.GraphNode{
			ID:        unschedID,
			Title:     "Unscheduled",
			Type:      "release",
			Status:    "planned",
			Labels:    []string{},
			Synthetic: true,
		})
		for _, rel := range unscheduled {
			nodeID := fmt.Sprintf("release:%d", rel.ID)
			if err := addReleaseNode(rel); err != nil {
				return nil, err
			}
			edges = append(edges, &index.GraphEdge{
				Source: nodeID,
				Target: unschedID,
				Kind:   artifact.EdgeKindTimeline,
			})
		}
	}

	// Unassigned ideas/defects (no release field) attach to the Backlog node.
	unassigned, _, err := p.Idx.List(index.Filter{Release: "__unassigned__", Unlimited: true})
	if err != nil {
		return nil, err
	}
	for _, a := range unassigned {
		if a.Type != "idea" && a.Type != "defect" {
			continue
		}
		if artifactNodeSet[a.Path] {
			continue
		}
		artifactNodeSet[a.Path] = true
		labels := a.FM.Labels
		if labels == nil {
			labels = []string{}
		}
		nodes = append(nodes, &index.GraphNode{
			ID:      a.Path,
			Title:   a.Title,
			Type:    a.Type,
			Status:  a.Status,
			Stage:   a.Stage,
			Lineage: a.Lineage,
			Slug:    a.Slug,
			Index:   a.Index,
			Labels:  labels,
		})
		edges = append(edges, &index.GraphEdge{
			Source: backlogID,
			Target: a.Path,
			Kind:   artifact.EdgeKindAssigned,
		})
	}

	// Add cross-artifact depends_on / blocks edges between nodes that are
	// already included in this graph.
	allEdges, err := p.Idx.Graph(index.Filter{Unlimited: true})
	if err != nil {
		return nil, err
	}
	for _, e := range allEdges.Edges {
		if artifactNodeSet[e.Source] && artifactNodeSet[e.Target] {
			edges = append(edges, e)
		}
	}

	if nodes == nil {
		nodes = []*index.GraphNode{}
	}
	if edges == nil {
		edges = []*index.GraphEdge{}
	}
	return &index.GraphData{Nodes: nodes, Edges: edges}, nil
}

// ----- helpers -----

// parseDuration parses a simple duration string like "14d" or "2w" into a time.Duration.
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return 0, fmt.Errorf("duration %q too short", s)
	}
	unit := s[len(s)-1]
	numStr := s[:len(s)-1]
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid duration number in %q", s)
	}
	switch unit {
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unknown duration unit %q; use 'd' (days) or 'w' (weeks)", string(unit))
	}
}

// humanDuration returns a human-readable string for the duration between two dates.
// Uses the largest appropriate unit: days (< 8), weeks (< 5), months (< 13), years.
func humanDuration(from, to time.Time) string {
	days := int(to.Sub(from).Hours() / 24)
	if days < 0 {
		days = -days
	}
	if days < 7 {
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	weeks := days / 7
	if weeks < 5 {
		if weeks == 1 {
			return "1 week"
		}
		return fmt.Sprintf("%d weeks", weeks)
	}
	months := days / 30
	if months < 13 {
		if months == 1 {
			return "1 month"
		}
		return fmt.Sprintf("%d months", months)
	}
	years := days / 365
	if years == 1 {
		return "1 year"
	}
	return fmt.Sprintf("%d years", years)
}

// isDuplicateError returns true when err is a SQLite unique constraint violation.
// resolveReleaseID resolves a release URL ref to its current autoincrement id.
// The slug is the durable, disk-derived key (from lifecycle/releases/<slug>.md),
// so it is preferred: a request keyed by slug survives an index rebuild that
// reassigns the cache-local autoincrement ids (release-artefacts-9 DR-5). A
// purely numeric ref that matches no slug falls back to an id lookup, so older
// links/clients that still address releases by id keep working.
// Returns (id, true, nil) on success, (0, false, nil) when not found.
func resolveReleaseID(store *release.Store, projectID, ref string) (int64, bool, error) {
	rel, err := store.GetBySlug(projectID, ref)
	if err != nil {
		return 0, false, err
	}
	if rel != nil {
		return rel.ID, true, nil
	}
	if slug := release.Slugify(ref); slug != "" && slug != ref {
		bySlug, err := store.GetBySlug(projectID, slug)
		if err != nil {
			return 0, false, err
		}
		if bySlug != nil {
			return bySlug.ID, true, nil
		}
	}
	if id, perr := strconv.ParseInt(ref, 10, 64); perr == nil {
		byID, err := store.Get(projectID, id)
		if err != nil {
			return 0, false, err
		}
		if byID != nil {
			return byID.ID, true, nil
		}
	}
	return 0, false, nil
}

func isDuplicateError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, release.ErrConflict) {
		return true
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// rewriteReleaseField updates the release frontmatter field on all artifact
// files assigned to oldName, writing them to disk and re-indexing.
// Used when git is unavailable (no commit is created).
// h may be nil; when non-nil an "artifact.indexed" hub event is broadcast for
// each successfully re-indexed artifact.
func rewriteReleaseField(projectRoot, oldName, newName string, idx *index.Index, h *hub.Hub) error {
	rows, _, err := idx.List(index.Filter{Release: oldName, Unlimited: true})
	if err != nil {
		return err
	}
	for _, row := range rows {
		absPath := filepath.Join(projectRoot, row.Path)
		raw, err := os.ReadFile(absPath)
		if err != nil {
			continue
		}
		patched, ok := artifact.PatchFrontmatterField(raw, "release", newName)
		if !ok {
			continue
		}
		_ = os.WriteFile(absPath, patched, 0o644)
		if err := idx.IndexFile(absPath); err != nil {
			continue
		}
		if h != nil {
			h.Broadcast(hub.Event{
				Type:    "artifact.indexed",
				Payload: map[string]string{"path": row.Path, "action": "updated"},
			})
		}
	}
	return nil
}
