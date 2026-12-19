// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/index"
)

func manualGateSeeds(lineage, releaseName string) []seedArtifact {
	relLine := ""
	if releaseName != "" {
		relLine = "release: " + releaseName + "\n"
	}
	reqRel := fmt.Sprintf("lifecycle/requirements/%s-2.md", lineage)
	planRel := fmt.Sprintf("lifecycle/backend-plans/%s-3-be.md", lineage)

	return []seedArtifact{
		{
			relPath: reqRel,
			content: fmt.Sprintf(`---
title: Manual Gate Requirement
type: requirement
status: in-development
lineage: %s
%s---

# Manual Gate Requirement
`, lineage, relLine),
		},
		{
			relPath: planRel,
			content: fmt.Sprintf(`---
title: Manual Gate Backend Plan
type: plan-backend
status: done
lineage: %s
parent: %s
%s---

# Backend Plan

### BE-1. Core logic
### BE-2. API wiring
### BE-3. Deploy on sif [manual]
`, lineage, reqRel, relLine),
		},
	}
}

func createReleaseViaAPI(t *testing.T, env *testEnv, name string) int64 {
	t.Helper()
	resp := env.doRequest("POST", "/api/p/testproject/releases", map[string]any{
		"name":   name,
		"status": "active",
	})
	requireStatus(t, resp, http.StatusCreated)
	data := readJSON(t, resp)
	relObj, _ := data["release"].(map[string]any)
	if relObj == nil {
		// Handle flat response shape if returned directly.
		relObj = data
	}
	idF, ok := relObj["id"].(float64)
	if !ok || idF <= 0 {
		t.Fatalf("expected positive release id in response: %+v", data)
	}
	return int64(idF)
}

func TestManualMilestoneGate_BlocksParentRequirementDone(t *testing.T) {
	env := newTestEnv(t, manualGateSeeds("mgreq", ""))
	env.login("admin@test.local", "admin-pass-123")

	reqRel := "lifecycle/requirements/mgreq-2.md"

	// 1. POST .../transition -> done must return 409 Conflict with code=manual_milestones_pending and BE-3.
	resp := env.doRequest("POST", "/api/p/testproject/artifacts/"+reqRel+"/transition", map[string]any{
		"to": "done",
	})
	requireStatus(t, resp, http.StatusConflict)
	body := readJSON(t, resp)
	errObj, _ := body["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "manual_milestones_pending" {
		t.Fatalf("expected error.code=manual_milestones_pending, got %+v", body)
	}
	pending, _ := body["pending_manual_milestones"].([]any)
	foundBE3 := false
	for _, raw := range pending {
		m, _ := raw.(map[string]any)
		if m["milestone_id"] == "BE-3" {
			foundBE3 = true
		}
	}
	if !foundBE3 {
		t.Fatalf("expected pending_manual_milestones to contain BE-3, got %+v", pending)
	}

	// 2. GET /api/p/testproject/status-check?lineage=mgreq -> can_advance=false & blocked_reason mentions BE-3.
	scResp := env.doRequest("GET", "/api/p/testproject/status-check?lineage=mgreq", nil)
	requireStatus(t, scResp, http.StatusOK)
	scData := readJSON(t, scResp)
	stale, _ := scData["stale"].([]any)
	foundStale := false
	for _, raw := range stale {
		item, _ := raw.(map[string]any)
		if item["path"] == reqRel {
			foundStale = true
			if item["can_advance"] != false {
				t.Fatalf("expected can_advance=false while BE-3 is pending, got %+v", item)
			}
			reason, _ := item["blocked_reason"].(string)
			if !strings.Contains(reason, "BE-3") {
				t.Fatalf("expected blocked_reason to mention BE-3, got %q", reason)
			}
		}
	}
	if !foundStale {
		t.Fatalf("expected %s in status-check stale list, got %+v", reqRel, stale)
	}
}

func TestManualMilestoneGate_BlocksReleasePackaging(t *testing.T) {
	env := newTestEnv(t, manualGateSeeds("mgrel", "R-Gate"))
	env.login("admin@test.local", "admin-pass-123")

	relID := createReleaseViaAPI(t, env, "R-Gate")

	// Attempt to ship the release while BE-3 is unapproved -> 409 Conflict (manual_milestones_pending).
	resp := env.doRequest("PUT", fmt.Sprintf("/api/p/testproject/releases/%d", relID), map[string]any{
		"name":   "R-Gate",
		"status": "shipped",
	})
	requireStatus(t, resp, http.StatusConflict)
	body := readJSON(t, resp)
	errObj, _ := body["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "manual_milestones_pending" {
		t.Fatalf("expected error.code=manual_milestones_pending on release ship, got %+v", body)
	}
	pending, _ := body["pending_manual_milestones"].([]any)
	if len(pending) == 0 {
		t.Fatalf("expected non-empty pending_manual_milestones, got %+v", body)
	}
}

func TestApproveManualMilestone_RoleEnforcementAndSandbox(t *testing.T) {
	env := newTestEnv(t, manualGateSeeds("mgrbac", ""))
	planRel := "lifecycle/backend-plans/mgrbac-3-be.md"

	// 1. Non-approver (backend-developer) -> 403 Forbidden.
	env.login("dev@test.local", "dev-pass-123")
	resp := env.doRequest("POST", "/api/p/testproject/artifacts/"+planRel+"/manual-milestones/BE-3/approve", nil)
	requireStatus(t, resp, http.StatusForbidden)
	resp.Body.Close()

	// 2. Approver attempting path traversal (../../etc/passwd) -> rejected (400 or 404, never 200).
	env.login("admin@test.local", "admin-pass-123")
	for _, travPath := range []string{
		"/api/p/testproject/artifacts/../../etc/passwd/manual-milestones/BE-3/approve",
		"/api/p/testproject/artifacts/%2e%2e/%2e%2e/etc/passwd/manual-milestones/BE-3/approve",
	} {
		travResp := env.doRequest("POST", travPath, nil)
		if travResp.StatusCode != http.StatusBadRequest && travResp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %q: expected 400 or 404 for path traversal, got %d", travPath, travResp.StatusCode)
		}
		travResp.Body.Close()
	}

	// 3. Escaping symlink inside lifecycle/backend-plans/ hits sandbox.Resolve and returns 400 invalid_path.
	outsideFile := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outsideFile, []byte("---\ntitle: Outside\ntype: plan-backend\nstatus: done\nlineage: ext\n---\n### BE-3. Manual [manual]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkRel := "lifecycle/backend-plans/escape-3-be.md"
	if err := os.Symlink(outsideFile, filepath.Join(env.projectRoot, symlinkRel)); err != nil {
		t.Fatal(err)
	}
	symResp := env.doRequest("POST", "/api/p/testproject/artifacts/"+symlinkRel+"/manual-milestones/BE-3/approve", nil)
	requireStatus(t, symResp, http.StatusBadRequest)
	symBody := readJSON(t, symResp)
	symErr, _ := symBody["error"].(map[string]any)
	if symErr == nil || symErr["code"] != "invalid_path" {
		t.Fatalf("expected error.code=invalid_path for symlink escape, got %+v", symBody)
	}
}

func TestApproveManualMilestone_UnblocksRequirementAndRelease(t *testing.T) {
	env := newTestEnv(t, manualGateSeeds("mgunblock", "R-Unblock"))
	env.login("admin@test.local", "admin-pass-123")

	reqRel := "lifecycle/requirements/mgunblock-2.md"
	planRel := "lifecycle/backend-plans/mgunblock-3-be.md"
	relID := createReleaseViaAPI(t, env, "R-Unblock")

	// Confirm both requirement transition and release ship are initially blocked.
	preReqResp := env.doRequest("POST", "/api/p/testproject/artifacts/"+reqRel+"/transition", map[string]any{"to": "done"})
	requireStatus(t, preReqResp, http.StatusConflict)
	preReqResp.Body.Close()

	preRelResp := env.doRequest("PUT", fmt.Sprintf("/api/p/testproject/releases/%d", relID), map[string]any{
		"name":   "R-Unblock",
		"status": "shipped",
	})
	requireStatus(t, preRelResp, http.StatusConflict)
	preRelResp.Body.Close()

	// Approver signs off BE-3 -> 200 OK.
	appResp := env.doRequest("POST", "/api/p/testproject/artifacts/"+planRel+"/manual-milestones/BE-3/approve", nil)
	requireStatus(t, appResp, http.StatusOK)
	appData := readJSON(t, appResp)
	approved := toStringSlice(appData["manual_milestones_approved"])
	if len(approved) != 1 || approved[0] != "BE-3" {
		t.Fatalf("manual_milestones_approved = %v, want [BE-3]", approved)
	}

	// Verify disk frontmatter contains manual_milestones_approved with BE-3.
	diskRaw, err := os.ReadFile(filepath.Join(env.projectRoot, planRel))
	if err != nil {
		t.Fatalf("read plan on disk: %v", err)
	}
	if !strings.Contains(string(diskRaw), "manual_milestones_approved:") || !strings.Contains(string(diskRaw), "BE-3") {
		t.Fatalf("disk frontmatter missing manual_milestones_approved BE-3:\n%s", string(diskRaw))
	}

	// Verify git commit recorded for the sign-off.
	gitStatus, err := env.proj.Git.Status()
	if err != nil {
		t.Fatalf("Git.Status: %v", err)
	}
	if !strings.Contains(gitStatus.HeadMessage, "approve-milestone(mgunblock): BE-3") {
		t.Fatalf("expected git commit recording BE-3 sign-off, got HeadMessage=%q", gitStatus.HeadMessage)
	}

	// Verify a fresh index rebuilt from scratch on disk preserves the sign-off (index-is-a-cache standard).
	rebuilt, err := index.Open(filepath.Join(t.TempDir(), "rebuilt.db"), env.projectRoot, env.proj.Config().Stages)
	if err != nil {
		t.Fatalf("rebuild index.Open: %v", err)
	}
	defer rebuilt.Close()
	artRow, err := rebuilt.Get(planRel)
	if err != nil || artRow == nil {
		t.Fatalf("rebuilt.Get: %v, %v", artRow, err)
	}
	if len(artRow.FM.ManualMilestonesApproved) != 1 || artRow.FM.ManualMilestonesApproved[0] != "BE-3" {
		t.Fatalf("ManualMilestonesApproved after rebuild = %v, want [BE-3]", artRow.FM.ManualMilestonesApproved)
	}

	// Retry requirement transition to done -> 200 OK.
	postReqResp := env.doRequest("POST", "/api/p/testproject/artifacts/"+reqRel+"/transition", map[string]any{"to": "done"})
	requireStatus(t, postReqResp, http.StatusOK)
	postReqResp.Body.Close()

	// Retry release transition to shipped -> 200 OK.
	postRelResp := env.doRequest("PUT", fmt.Sprintf("/api/p/testproject/releases/%d", relID), map[string]any{
		"name":   "R-Unblock",
		"status": "shipped",
	})
	requireStatus(t, postRelResp, http.StatusOK)
	postRelResp.Body.Close()
}
