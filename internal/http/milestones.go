// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/sandbox"
)

// parseManualMilestoneApprovePath extracts (relPath, milestoneID, ok) from a
// wildcard POST /artifacts/* param of the form
// "<relPath>/manual-milestones/<milestoneID>/approve".
func parseManualMilestoneApprovePath(param string) (relPath, milestoneID string, ok bool) {
	const marker = "/manual-milestones/"
	const suffix = "/approve"
	if !strings.HasSuffix(param, suffix) {
		return "", "", false
	}
	withoutSuffix := strings.TrimSuffix(param, suffix)
	idx := strings.LastIndex(withoutSuffix, marker)
	if idx <= 0 {
		return "", "", false
	}
	relPath = withoutSuffix[:idx]
	rawID := withoutSuffix[idx+len(marker):]
	if rawID == "" || strings.Contains(rawID, "/") {
		return "", "", false
	}
	if unescaped, err := url.PathUnescape(rawID); err == nil {
		rawID = unescaped
	}
	milestoneID = strings.TrimSpace(rawID)
	if milestoneID == "" {
		return "", "", false
	}
	return relPath, milestoneID, true
}

// handleApproveManualMilestone handles
// POST /api/p/{project}/artifacts/*path/manual-milestones/{milestone_id}/approve
//
// Requires approver or product-owner role. Appends the milestone ID idempotently
// to frontmatter manual_milestones_approved on disk, re-indexes synchronously,
// commits to git, and broadcasts artifact.indexed + feed.new.
func (s *Server) handleApproveManualMilestone(w http.ResponseWriter, r *http.Request, relPath, milestoneID string) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusInternalServerError, apiError("no_project", "no project in context"))
		return
	}
	user := userFromCtx(r.Context())
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, apiError("unauthorized", "authentication required"))
		return
	}
	if !requireRole(w, r, p, RoleProductOwner, "approver") {
		return
	}

	absPath, err := sandbox.Resolve(p.Entry.Path, relPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError("invalid_path", err.Error()))
		return
	}

	row, err := p.Idx.Get(relPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("db_error", err.Error()))
		return
	}
	if row == nil {
		writeJSON(w, http.StatusNotFound, apiError("not_found", "artifact not found"))
		return
	}

	mu := transitionLockFor(absPath)
	mu.Lock()
	defer mu.Unlock()

	raw, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusNotFound, apiError("not_found", "artifact file not found"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError("read_error", err.Error()))
		return
	}

	normID := strings.ToUpper(strings.TrimSpace(milestoneID))
	pm := artifact.ParsePlanMilestones(raw, relPath)
	if pm.ParseFailed {
		writeJSON(w, http.StatusUnprocessableEntity, apiError("parse_error", pm.ParseError))
		return
	}
	parsed := artifact.Parse(raw, relPath, time.Time{})

	// Verify the requested milestone ID is declared as a manual milestone on this plan.
	isManual := false
	for _, m := range pm.Manual {
		if strings.EqualFold(m.ID, normID) {
			isManual = true
			normID = m.ID
			break
		}
	}
	if !isManual {
		for _, id := range parsed.FM.ManualMilestones {
			if strings.EqualFold(strings.TrimSpace(id), normID) {
				isManual = true
				break
			}
		}
	}
	if !isManual {
		writeJSON(w, http.StatusNotFound, apiError("manual_milestone_not_found",
			fmt.Sprintf("manual milestone %q not found on %s", milestoneID, relPath)))
		return
	}

	patched, added, err := artifact.AddFrontmatterListValue(raw, "manual_milestones_approved", normID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError("frontmatter_error", err.Error()))
		return
	}

	if added {
		if err := os.WriteFile(absPath, patched, 0o644); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("write_error", err.Error()))
			return
		}
		if err := p.Idx.IndexFile(absPath); err != nil {
			writeJSON(w, http.StatusInternalServerError, apiError("index_error", err.Error()))
			return
		}
		if p.Git != nil {
			authorName, authorEmail := p.Git.ResolveIdentity()
			msg := fmt.Sprintf("approve-milestone(%s): %s signed off by %s", row.FM.Lineage, normID, user.Email)
			if _, gitErr := p.Git.AddAndCommit([]string{relPath}, msg, authorName, authorEmail); gitErr == nil {
				if summary, err := p.Git.Status(); err == nil {
					p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
				}
			}
		}
		p.Hub.Broadcast(hub.Event{
			Type: "artifact.indexed",
			Payload: map[string]any{
				"path":         relPath,
				"action":       "manual_milestone_approved",
				"milestone_id": normID,
				"approved_by":  user.Email,
			},
		})
		ap := relPath
		feedEv := &index.EventRow{
			EventType:    "manual_milestone_approved",
			Timestamp:    time.Now().Unix(),
			Actor:        user.Email,
			ArtifactPath: &ap,
			Summary:      fmt.Sprintf("Manual milestone %s on %q signed off by %s", normID, row.FM.Title, user.Email),
		}
		if err := p.Idx.InsertEvent(feedEv); err == nil {
			p.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: feedEv})
		}
	}

	updated, _ := p.Idx.Get(relPath)
	if updated == nil {
		updated = row
	}
	reParsed := artifact.Parse(patched, relPath, time.Time{})
	updated.FM.ManualMilestones = reParsed.FM.ManualMilestones
	updated.FM.ManualMilestonesApproved = reParsed.FM.ManualMilestonesApproved
	if mp, err := p.Idx.LatestMilestoneProgressForTargetPath(relPath); err == nil && mp != nil {
		updated.MilestoneProgress = mp
	}

	approvedList := updated.FM.ManualMilestonesApproved
	if approvedList == nil {
		approvedList = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"artifact":                   updated,
		"manual_milestones_approved": approvedList,
	})
}
