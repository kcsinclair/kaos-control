// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lint"
	"github.com/kaos-control/kaos-control/internal/project"
)

func TestHandleLintAndLintFix(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lifecycle", "ideas"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `project: http-lint
users:
  - email: po@test
    roles: [product-owner]
  - email: dev@test
    roles: [backend-developer]
`
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	// Write a misplaced requirement under lifecycle/ideas/.
	misplaced := "---\ntitle: Misplaced\ntype: requirement\nstatus: draft\nlineage: mis\ncreated: \"2026-12-01T00:00:00Z\"\n---\n\nBody\n"
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "ideas", "mis-2.md"), []byte(misplaced), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := index.Open(filepath.Join(t.TempDir(), "idx.db"), dir, cfg.Stages)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	p := &project.Project{
		Entry: &config.ProjectEntry{Name: "http-lint", Path: dir},
		Cfg:   cfg,
		Idx:   idx,
		Hub:   hub.New(),
	}
	s := &Server{}

	// Any authenticated user can run GET /lint.
	req := httptest.NewRequest(http.MethodGet, "/api/p/http-lint/lint", nil)
	req = withProjectAndUser(req, p, "dev@test")
	w := httptest.NewRecorder()
	s.handleLintProject(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /lint status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	var rep lint.Report
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.WarningCount == 0 {
		t.Fatalf("expected misplaced-artifact warning, got %+v", rep)
	}

	// Non-admin user receives 403 on POST /lint/fix.
	reqFixDenied := httptest.NewRequest(http.MethodPost, "/api/p/http-lint/lint/fix", nil)
	reqFixDenied = withProjectAndUser(reqFixDenied, p, "dev@test")
	wDenied := httptest.NewRecorder()
	s.handleLintFixProject(wDenied, reqFixDenied)
	if wDenied.Code != http.StatusForbidden {
		t.Fatalf("POST /lint/fix as dev status = %d, want 403; body: %s", wDenied.Code, wDenied.Body.String())
	}

	// Product-owner succeeds on POST /lint/fix.
	reqFix := httptest.NewRequest(http.MethodPost, "/api/p/http-lint/lint/fix", nil)
	reqFix = withProjectAndUser(reqFix, p, "po@test")
	wFix := httptest.NewRecorder()
	s.handleLintFixProject(wFix, reqFix)
	if wFix.Code != http.StatusOK {
		t.Fatalf("POST /lint/fix as po status = %d, want 200; body: %s", wFix.Code, wFix.Body.String())
	}
	var fixed lint.Report
	if err := json.Unmarshal(wFix.Body.Bytes(), &fixed); err != nil {
		t.Fatal(err)
	}
	if len(fixed.FixesApplied) == 0 || !fixed.FixesApplied[0].Applied {
		t.Fatalf("expected applied fix action, got %+v", fixed.FixesApplied)
	}
	if fixed.WarningCount != 0 || fixed.ErrorCount != 0 {
		t.Fatalf("expected clean report after fix, got %+v", fixed)
	}
}
