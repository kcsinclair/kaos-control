// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/release"
)

func TestManualMilestoneApprovalAndGates(t *testing.T) {
	p, cleanup := newTestProject(t)
	defer cleanup()

	// Add an approver user alongside po@test and analyst@test.
	p.Cfg.Users = append(p.Cfg.Users, config.UserBinding{
		Email: "approver@test", Roles: []string{"approver"},
	})

	dir := p.Entry.Path
	for _, sub := range []string{"backend-plans", "releases"} {
		if err := os.MkdirAll(filepath.Join(dir, "lifecycle", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Create a release in DB.
	relStore := release.NewStore(p.Idx.DB())
	relObj := &release.Release{
		ProjectID: p.Entry.Name,
		Name:      "R1",
		Status:    "active",
	}
	if err := relStore.Create(relObj, nil, ""); err != nil {
		t.Fatalf("relStore.Create: %v", err)
	}

	// Write parent requirement (in-development, assigned to R1) + child plan (done, with [manual] BE-14).
	reqRel := "lifecycle/requirements/demo-2.md"
	reqAbs := filepath.Join(dir, reqRel)
	reqBody := `---
title: Demo Requirement
type: requirement
status: in-development
lineage: demo
release: R1
---

# Demo Requirement
`
	if err := os.WriteFile(reqAbs, []byte(reqBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.Idx.IndexFile(reqAbs); err != nil {
		t.Fatal(err)
	}

	planRel := "lifecycle/backend-plans/demo-3-be.md"
	planAbs := filepath.Join(dir, planRel)
	planBody := `---
title: Demo Backend Plan
type: plan-backend
status: done
lineage: demo
parent: lifecycle/requirements/demo-2.md
release: R1
---

### BE-1. Auto step
### BE-14. Deploy on sif [manual]
`
	if err := os.WriteFile(planAbs, []byte(planBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.Idx.IndexFile(planAbs); err != nil {
		t.Fatal(err)
	}

	srv := &Server{}
	withCtx := func(r *http.Request, email string, wildcard string) *http.Request {
		r = withProjectAndUser(r, p, email)
		if wildcard != "" {
			r = withChiWildcard(r, wildcard)
		}
		return r
	}

	// 1. Transitioning requirement to done MUST return 409 manual_milestones_pending.
	{
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"to":"done"}`))
		req = withCtx(req, "po@test", reqRel+"/transition")
		rec := httptest.NewRecorder()
		srv.handleTransitionArtifact(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 Conflict for requirement -> done, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "manual_milestones_pending") || !strings.Contains(rec.Body.String(), "BE-14") {
			t.Fatalf("unexpected 409 body: %s", rec.Body.String())
		}
	}

	// 2. Status-check marks can_advance=false with blocked_reason mentioning BE-14.
	{
		req := httptest.NewRequest(http.MethodGet, "/?lineage=demo", nil)
		req = withCtx(req, "po@test", "")
		rec := httptest.NewRecorder()
		srv.handleStatusCheck(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status-check status = %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Stale []struct {
				Path            string `json:"path"`
				SuggestedStatus string `json:"suggested_status"`
				CanAdvance      bool   `json:"can_advance"`
				BlockedReason   string `json:"blocked_reason"`
			} `json:"stale"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range resp.Stale {
			if item.Path == reqRel {
				found = true
				if item.CanAdvance {
					t.Fatal("expected can_advance=false while BE-14 is pending")
				}
				if !strings.Contains(item.BlockedReason, "BE-14") {
					t.Fatalf("blocked_reason = %q, want mention of BE-14", item.BlockedReason)
				}
			}
		}
		if !found {
			t.Fatalf("expected %s in status-check stale list, got %+v", reqRel, resp.Stale)
		}
	}

	// 3. Marking release R1 "shipped" MUST return 409 manual_milestones_pending.
	{
		body, _ := json.Marshal(map[string]any{"name": "R1", "status": "shipped"})
		req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
		req = withProjectAndUser(req, p, "po@test")
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("releaseID", strconv.FormatInt(relObj.ID, 10))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		srv.handleUpdateRelease(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409 for release -> released, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "manual_milestones_pending") {
			t.Fatalf("unexpected release 409 body: %s", rec.Body.String())
		}
	}

	// 4. Non-approver (analyst) gets 403 on manual-milestones approve endpoint.
	{
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req = withCtx(req, "analyst@test", "")
		rec := httptest.NewRecorder()
		srv.handleApproveManualMilestone(rec, req, planRel, "BE-14")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for analyst approving manual milestone, got %d: %s", rec.Code, rec.Body.String())
		}
	}

	// 5. Approver signs off BE-14 -> 200 OK, frontmatter updated on disk.
	{
		param := planRel + "/manual-milestones/BE-14/approve"
		gotPath, gotID, ok := parseManualMilestoneApprovePath(param)
		if !ok || gotPath != planRel || gotID != "BE-14" {
			t.Fatalf("parseManualMilestoneApprovePath(%q) = (%q, %q, %v)", param, gotPath, gotID, ok)
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req = withCtx(req, "approver@test", "")
		rec := httptest.NewRecorder()
		srv.handleApproveManualMilestone(rec, req, gotPath, gotID)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for approver sign-off, got %d: %s", rec.Code, rec.Body.String())
		}
		disk, _ := os.ReadFile(planAbs)
		if !strings.Contains(string(disk), "manual_milestones_approved:") || !strings.Contains(string(disk), "BE-14") {
			t.Fatalf("disk plan missing manual_milestones_approved:\n%s", string(disk))
		}
	}

	// 6. Now transitioning requirement to done succeeds!
	{
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"to":"done"}`))
		req = withCtx(req, "po@test", reqRel+"/transition")
		rec := httptest.NewRecorder()
		srv.handleTransitionArtifact(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for requirement -> done after sign-off, got %d: %s", rec.Code, rec.Body.String())
		}
	}

	// 7. And marking release R1 "shipped" now succeeds!
	{
		body, _ := json.Marshal(map[string]any{"name": "R1", "status": "shipped"})
		req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
		req = withProjectAndUser(req, p, "po@test")
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("releaseID", strconv.FormatInt(relObj.ID, 10))
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rec := httptest.NewRecorder()
		srv.handleUpdateRelease(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for release -> released after sign-off, got %d: %s", rec.Code, rec.Body.String())
		}
	}
}
