// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/initcmd"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/release"
	"github.com/kaos-control/kaos-control/internal/workflow"
)

func TestCreateProject_RequireInitialised(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newSrv := func() *Server {
		return &Server{
			projects:       make(map[string]*project.Project),
			projectCancels: make(map[string]context.CancelFunc),
			servCtx:        ctx,
			projectsDir:    t.TempDir(),
			dataDir:        t.TempDir(),
		}
	}

	t.Run("rejects uninitialised directory with 400", func(t *testing.T) {
		s := newSrv()
		emptyDir := t.TempDir()
		body, _ := json.Marshal(map[string]any{
			"name":                "uninit-proj",
			"mode":                "existing",
			"path":                emptyDir,
			"require_initialised": true,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(string(body)))
		r = r.WithContext(context.WithValue(r.Context(), userContextKey, &auth.User{Email: "owner@test"}))
		w := httptest.NewRecorder()
		s.handleCreateProject(w, r)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
		}
		if config.IsInitialised(emptyDir) {
			t.Fatal("directory must not be scaffolded when require_initialised=true fails")
		}
	})

	t.Run("rejects malformed lifecycle/config.yaml with 400", func(t *testing.T) {
		s := newSrv()
		badDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(badDir, "lifecycle"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badDir, "lifecycle", "config.yaml"), []byte(":::bad yaml [[["), 0o644); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{
			"name":                "bad-cfg-proj",
			"mode":                "existing",
			"path":                badDir,
			"require_initialised": true,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(string(body)))
		r = r.WithContext(context.WithValue(r.Context(), userContextKey, &auth.User{Email: "owner@test"}))
		w := httptest.NewRecorder()
		s.handleCreateProject(w, r)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("registers valid existing project without scaffolding", func(t *testing.T) {
		s := newSrv()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "lifecycle", "ideas"), 0o755); err != nil {
			t.Fatal(err)
		}
		minCfg := "project: valid-proj\nusers:\n  - email: owner@test\n    roles: [product-owner]\n"
		if err := os.WriteFile(filepath.Join(dir, "lifecycle", "config.yaml"), []byte(minCfg), 0o644); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.UnregisterProject("valid-proj") }()

		body, _ := json.Marshal(map[string]any{
			"name":                "valid-proj",
			"mode":                "existing",
			"path":                dir,
			"require_initialised": true,
		})
		r := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(string(body)))
		r = r.WithContext(context.WithValue(r.Context(), userContextKey, &auth.User{Email: "owner@test"}))
		w := httptest.NewRecorder()
		s.handleCreateProject(w, r)

		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body: %s", w.Code, w.Body.String())
		}
		// Ensure ScaffoldProject was skipped (e.g. AGENTS.md not created).
		if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err == nil {
			t.Fatal("expected ScaffoldProject to be skipped when require_initialised=true")
		}
		if _, ok := s.getProject("valid-proj"); !ok {
			t.Fatal("expected project to be registered in live server")
		}
	})
}

func TestListProjects_Status(t *testing.T) {
	readyDir := t.TempDir()
	if _, err := initcmd.ScaffoldProject(initcmd.ScaffoldOptions{
		ProjectRoot: readyDir,
		ProjectName: "ready-p",
		OwnerEmail:  "owner@test",
	}); err != nil {
		t.Fatal(err)
	}
	uninitDir := t.TempDir()
	degradedDir := t.TempDir()
	if _, err := initcmd.ScaffoldProject(initcmd.ScaffoldOptions{
		ProjectRoot: degradedDir,
		ProjectName: "degraded-p",
		OwnerEmail:  "owner@test",
	}); err != nil {
		t.Fatal(err)
	}

	s := &Server{
		projects: map[string]*project.Project{
			"ready-p": {
				Entry: &config.ProjectEntry{Name: "ready-p", Path: readyDir},
				Cfg:   &config.Project{},
			},
			"uninit-p": {
				Entry: &config.ProjectEntry{Name: "uninit-p", Path: uninitDir},
				Cfg:   &config.Project{},
			},
			"degraded-p": {
				Entry: &config.ProjectEntry{Name: "degraded-p", Path: degradedDir},
				Cfg: &config.Project{
					RepairNotes: []config.RepairNote{{Agent: "idea-capture", Reason: "repaired"}},
				},
			},
		},
	}

	r := httptest.NewRequest(http.MethodGet, "/api/projects", nil)
	w := httptest.NewRecorder()
	s.handleListProjects(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var resp struct {
		Projects []projectSummary `json:"projects"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]string)
	for _, p := range resp.Projects {
		byName[p.Name] = p.Status
	}
	if byName["ready-p"] != "ready" || byName["uninit-p"] != "uninitialised" || byName["degraded-p"] != "degraded" {
		t.Fatalf("unexpected project statuses: %+v", byName)
	}
}

func TestHandleReloadProject(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lifecycle", "ideas"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "lifecycle", "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `project: reload-test
roles:
  - product-owner
  - devops
  - analyst
users:
  - email: devops@test
    roles: [devops]
  - email: analyst@test
    roles: [analyst]
`
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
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
		Entry:    &config.ProjectEntry{Name: "reload-test", Path: dir},
		Cfg:      cfg,
		Idx:      idx,
		Hub:      hub.New(),
		Workflow: workflow.New(nil),
	}
	s := &Server{}

	// Non-devops/non-admin caller gets 403.
	req := httptest.NewRequest(http.MethodPost, "/api/p/reload-test/reload", nil)
	req = withProjectAndUser(req, p, "analyst@test")
	w := httptest.NewRecorder()
	s.handleReloadProject(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("analyst reload status = %d, want 403; body: %s", w.Code, w.Body.String())
	}

	// Write a new artifact and release directly to disk, then reload as devops.
	ideaMD := "---\ntitle: Disk Idea\ntype: idea\nstatus: draft\nlineage: disk-idea\n---\n\n# Disk Idea\n"
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "ideas", "disk-idea.md"), []byte(ideaMD), 0o644); err != nil {
		t.Fatal(err)
	}
	relMD := "---\ntitle: Rel One\ntype: release\nstatus: active\nlineage: rel-one\nname: Rel One\n---\n\n# Rel One\n"
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "releases", "rel-one.md"), []byte(relMD), 0o644); err != nil {
		t.Fatal(err)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/p/reload-test/reload", nil)
	req = withProjectAndUser(req, p, "devops@test")
	w = httptest.NewRecorder()
	s.handleReloadProject(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("devops reload status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	var resp struct {
		OK        bool   `json:"ok"`
		Project   string `json:"project"`
		Reindexed bool   `json:"reindexed"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Project != "reload-test" || !resp.Reindexed {
		t.Fatalf("unexpected reload response: %+v", resp)
	}

	row, err := p.Idx.Get("lifecycle/ideas/disk-idea.md")
	if err != nil || row == nil {
		t.Fatalf("expected disk-idea.md to be indexed after reload, got row=%v err=%v", row, err)
	}
	rel, err := release.NewStore(p.Idx.DB()).GetBySlug("reload-test", "rel-one")
	if err != nil || rel == nil {
		t.Fatalf("expected rel-one to be rehydrated after reload, got rel=%v err=%v", rel, err)
	}
}

func TestTransitionArtifact_Aliases(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lifecycle", "ideas"), 0o755); err != nil {
		t.Fatal(err)
	}
	ideaPath := filepath.Join(dir, "lifecycle", "ideas", "alias-test.md")
	ideaMD := "---\ntitle: Alias Test\ntype: idea\nstatus: draft\nlineage: alias-test\n---\n\n# Alias Test\n"
	if err := os.WriteFile(ideaPath, []byte(ideaMD), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Project{
		Users: []config.UserBinding{
			{Email: "po@test", Roles: []string{"product-owner"}},
		},
	}
	idx, err := index.Open(filepath.Join(t.TempDir(), "idx.db"), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := idx.IndexFile(ideaPath); err != nil {
		t.Fatal(err)
	}

	p := &project.Project{
		Entry:    &config.ProjectEntry{Name: "alias-proj", Path: dir},
		Cfg:      cfg,
		Idx:      idx,
		Hub:      hub.New(),
		Workflow: workflow.New(nil),
	}
	s := &Server{}

	req := httptest.NewRequest(http.MethodPost, "/api/p/alias-proj/artifacts/lifecycle/ideas/alias-test.md/transition",
		strings.NewReader(`{"target_status":"approved","note":"looks good"}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("*", "lifecycle/ideas/alias-test.md/transition")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	req = withProjectAndUser(req, p, "po@test")

	w := httptest.NewRecorder()
	s.handleTransitionArtifact(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("transition with target_status alias got %d: %s", w.Code, w.Body.String())
	}
	row, _ := idx.Get("lifecycle/ideas/alias-test.md")
	if row == nil || row.Status != "approved" {
		t.Fatalf("expected status=approved, got %+v", row)
	}
}
