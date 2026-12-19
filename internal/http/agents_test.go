// SPDX-License-Identifier: AGPL-3.0-or-later

package http

// T-5 (API surface) — secret hygiene for GET /api/p/:project/agents.
// Verifies that the response includes driver, model, and base_url for a
// claude-env agent, and that the auth_token never appears in the JSON body.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/workflow"
)

// newTestProjectWithClaudeEnvAgent creates a minimal project backed by a real
// SQLite index and an agent.Manager configured with one claude-env agent.
func newTestProjectWithClaudeEnvAgent(t *testing.T, ag config.AgentConfig) (*project.Project, func()) {
	t.Helper()
	dir := t.TempDir()

	h := hub.New()
	wf := workflow.New(nil)
	idx, err := index.Open(filepath.Join(dir, "agents-test.db"), dir, nil,
		index.WithHub(h),
		index.WithWorkflow(wf),
	)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}

	locks := lock.New(idx, h)
	cfg := &config.Project{
		Roles:  []string{"analyst", "product-owner"},
		Agents: []config.AgentConfig{ag},
		Users: []config.UserBinding{
			{Email: "po@test", Roles: []string{"product-owner"}},
		},
	}
	entry := &config.ProjectEntry{Name: "test", Path: dir}

	mgr := agent.New(
		[]config.AgentConfig{ag},
		4,
		idx,
		nil,
		h,
		locks,
		nil,
		dir,
		"",
		nil,
		config.AppAgentConfig{},
	)

	p := &project.Project{
		Entry:    entry,
		Cfg:      cfg,
		Idx:      idx,
		Hub:      h,
		Workflow: wf,
		Agents:   mgr,
	}
	return p, func() { idx.Close() }
}

// TestHandleListAgents_ClaudeEnvSecretHygiene verifies that GET /agents for a
// project with a claude-env agent returns driver/model/base_url but never
// exposes auth_token or its value in the JSON response (T-5 NFR-1).
func TestHandleListAgents_ClaudeEnvSecretHygiene(t *testing.T) {
	const token = "s3cr3t-token-must-not-appear"

	ag := config.AgentConfig{
		Name:      "claude-env-agent",
		Roles:     []string{"analyst"},
		Driver:    "claude-env",
		Model:     "claude-opus-4-6",
		BaseURL:   "http://localhost:11434",
		AuthToken: token,
		PromptTemplates: map[string]string{
			"analyst": "analyse {target_path}",
		},
	}

	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()

	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withProjectAndUser(req, p, "po@test")

	w := httptest.NewRecorder()
	s.handleListAgents(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	body := w.Body.String()

	// Token literal must not appear anywhere in the response body.
	if strings.Contains(body, token) {
		t.Errorf("auth_token literal %q found in response body:\n%s", token, body)
	}
	// auth_token field must not be present at all.
	if strings.Contains(body, "auth_token") {
		t.Errorf(`"auth_token" field found in response body:\n%s`, body)
	}

	// Parse the response and verify driver, model, base_url are present.
	var resp struct {
		Agents []struct {
			Name    string `json:"name"`
			Driver  string `json:"driver"`
			Model   string `json:"model"`
			BaseURL string `json:"base_url"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(resp.Agents))
	}
	got := resp.Agents[0]
	if got.Driver != "claude-env" {
		t.Errorf("driver: got %q, want claude-env", got.Driver)
	}
	if got.Model != "claude-opus-4-6" {
		t.Errorf("model: got %q, want claude-opus-4-6", got.Model)
	}
	if got.BaseURL != "http://localhost:11434" {
		t.Errorf("base_url: got %q, want http://localhost:11434", got.BaseURL)
	}
}

// TestListAgents_ReturnsFullNonSecretConfig is the backend leg of T-5
// (NFR-2 / NFR-3): GET /agents must return every non-secret AgentConfig
// field (Milestone 1's expanded agentSummary) and must never leak
// auth_token. Configures a claude-env agent exercising every field in the
// -3-be plan's Milestone 1 table.
func TestListAgents_ReturnsFullNonSecretConfig(t *testing.T) {
	const token = "s3cr3t-token-must-not-appear"

	ag := config.AgentConfig{
		Name:           "full-config-agent",
		Roles:          []string{"analyst"},
		Driver:         "claude-env",
		Model:          "claude-opus-4-6",
		Endpoint:       "https://legacy.example.com/endpoint",
		AllowedPaths:   []string{"lifecycle/requirements/"},
		TimeoutMinutes: 45,
		GitIdentity: config.GitIdentity{
			Name:  "Full Config Agent",
			Email: "full-config-agent@example.com",
		},
		PromptTemplates: map[string]string{
			"analyst": "analyse {target_path}",
		},
		ActiveStatus:    "in-development",
		DoneOnSuccess:   true,
		SourceTypes:     []string{"requirement"},
		BashAllowlist:   []string{"go test *"},
		BashDenylist:    []string{"rm *"},
		OnDenial:        "abort",
		ObserveOnly:     true,
		ShellCommand:    "./run-agent.sh",
		BaseURL:         "http://localhost:11434",
		AuthToken:       token,
	}

	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()

	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withProjectAndUser(req, p, "po@test")

	w := httptest.NewRecorder()
	s.handleListAgents(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	body := w.Body.String()

	if strings.Contains(body, token) {
		t.Errorf("auth_token literal %q found in response body:\n%s", token, body)
	}
	if strings.Contains(body, "auth_token") {
		t.Errorf(`"auth_token" field found in response body:\n%s`, body)
	}
	if strings.Contains(body, "ollama_instance") {
		t.Errorf(`"ollama_instance" field found in response body:\n%s`, body)
	}

	var resp struct {
		Agents []struct {
			Name           string   `json:"name"`
			Roles          []string `json:"roles"`
			Driver         string   `json:"driver"`
			Model          string   `json:"model"`
			Endpoint       string   `json:"endpoint"`
			ActiveStatus   string   `json:"active_status"`
			AllowedPaths   []string `json:"allowed_write_paths"`
			TimeoutMinutes int      `json:"timeout_minutes"`
			GitIdentity    *struct {
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"git_identity"`
			PromptTemplates map[string]string `json:"prompt_templates"`
			DoneOnSuccess   bool              `json:"done_on_success"`
			SourceTypes     []string          `json:"source_types"`
			BashAllowlist   []string          `json:"bash_allowlist"`
			BashDenylist    []string          `json:"bash_denylist"`
			OnDenial        string            `json:"on_denial"`
			ObserveOnly     bool              `json:"observe_only"`
			ShellCommand    string            `json:"shell_command"`
			BaseURL         string            `json:"base_url"`
			Configured      bool              `json:"configured"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(resp.Agents))
	}
	got := resp.Agents[0]

	if got.Name != ag.Name {
		t.Errorf("name: got %q, want %q", got.Name, ag.Name)
	}
	if len(got.Roles) != 1 || got.Roles[0] != "analyst" {
		t.Errorf("roles: got %v, want [analyst]", got.Roles)
	}
	if got.Driver != ag.Driver {
		t.Errorf("driver: got %q, want %q", got.Driver, ag.Driver)
	}
	if got.Model != ag.Model {
		t.Errorf("model: got %q, want %q", got.Model, ag.Model)
	}
	if got.Endpoint != ag.Endpoint {
		t.Errorf("endpoint: got %q, want %q", got.Endpoint, ag.Endpoint)
	}
	if got.ActiveStatus != ag.ActiveStatus {
		t.Errorf("active_status: got %q, want %q", got.ActiveStatus, ag.ActiveStatus)
	}
	if len(got.AllowedPaths) != 1 || got.AllowedPaths[0] != ag.AllowedPaths[0] {
		t.Errorf("allowed_write_paths: got %v, want %v", got.AllowedPaths, ag.AllowedPaths)
	}
	if got.TimeoutMinutes != ag.TimeoutMinutes {
		t.Errorf("timeout_minutes: got %d, want %d", got.TimeoutMinutes, ag.TimeoutMinutes)
	}
	if got.GitIdentity == nil {
		t.Fatal("git_identity: got nil, want non-nil")
	}
	if got.GitIdentity.Name != ag.GitIdentity.Name || got.GitIdentity.Email != ag.GitIdentity.Email {
		t.Errorf("git_identity: got %+v, want %+v", got.GitIdentity, ag.GitIdentity)
	}
	if got.PromptTemplates["analyst"] != ag.PromptTemplates["analyst"] {
		t.Errorf("prompt_templates[analyst]: got %q, want %q", got.PromptTemplates["analyst"], ag.PromptTemplates["analyst"])
	}
	if got.DoneOnSuccess != ag.DoneOnSuccess {
		t.Errorf("done_on_success: got %v, want %v", got.DoneOnSuccess, ag.DoneOnSuccess)
	}
	if len(got.SourceTypes) != 1 || got.SourceTypes[0] != ag.SourceTypes[0] {
		t.Errorf("source_types: got %v, want %v", got.SourceTypes, ag.SourceTypes)
	}
	if len(got.BashAllowlist) != 1 || got.BashAllowlist[0] != ag.BashAllowlist[0] {
		t.Errorf("bash_allowlist: got %v, want %v", got.BashAllowlist, ag.BashAllowlist)
	}
	if len(got.BashDenylist) != 1 || got.BashDenylist[0] != ag.BashDenylist[0] {
		t.Errorf("bash_denylist: got %v, want %v", got.BashDenylist, ag.BashDenylist)
	}
	if got.OnDenial != ag.OnDenial {
		t.Errorf("on_denial: got %q, want %q", got.OnDenial, ag.OnDenial)
	}
	if got.ObserveOnly != ag.ObserveOnly {
		t.Errorf("observe_only: got %v, want %v", got.ObserveOnly, ag.ObserveOnly)
	}
	if got.ShellCommand != ag.ShellCommand {
		t.Errorf("shell_command: got %q, want %q", got.ShellCommand, ag.ShellCommand)
	}
	if got.BaseURL != ag.BaseURL {
		t.Errorf("base_url: got %q, want %q", got.BaseURL, ag.BaseURL)
	}
	if !got.Configured {
		t.Errorf("configured: got false, want true")
	}
}

func TestHandleListAgents_ProviderConfigured(t *testing.T) {
	ag := config.AgentConfig{
		Name:     "provider-agent",
		Roles:    []string{"analyst"},
		Driver:   "openai-compatible",
		Provider: "openrouter",
		Model:    "anthropic/claude-3.5-sonnet",
	}

	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()

	s := &Server{
		appCfg: &config.App{
			Providers: []config.Provider{
				{
					Name:    "openrouter",
					BaseURL: "https://openrouter.ai/api",
					Driver:  "openai-compatible",
				},
			},
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withProjectAndUser(req, p, "po@test")

	w := httptest.NewRecorder()
	s.handleListAgents(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Agents []struct {
			Name       string `json:"name"`
			Provider   string `json:"provider"`
			Model      string `json:"model"`
			Configured bool   `json:"configured"`
			ReadyCount int    `json:"ready_count"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(resp.Agents))
	}
	got := resp.Agents[0]
	if got.Provider != "openrouter" || got.Model != "anthropic/claude-3.5-sonnet" {
		t.Errorf("provider/model mismatch: %+v", got)
	}
	if !got.Configured {
		t.Errorf("expected configured: true, got false")
	}
}

func TestHandleListAgents_UnconfiguredProvider(t *testing.T) {
	ag := config.AgentConfig{
		Name:     "unconfigured-agent",
		Roles:    []string{"analyst"},
		Driver:   "openai-compatible",
		Provider: "non-existent-provider",
		Model:    "anthropic/claude-3.5-sonnet",
	}

	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()

	s := &Server{
		appCfg: &config.App{
			Providers: []config.Provider{}, // no providers registered
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withProjectAndUser(req, p, "po@test")

	w := httptest.NewRecorder()
	s.handleListAgents(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d; body: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Agents []struct {
			Name       string `json:"name"`
			Provider   string `json:"provider"`
			Model      string `json:"model"`
			Configured bool   `json:"configured"`
			ReadyCount int    `json:"ready_count"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(resp.Agents))
	}
	got := resp.Agents[0]
	if got.Configured {
		t.Errorf("expected configured: false, got true")
	}
	if got.ReadyCount != 0 {
		t.Errorf("expected ready_count: 0, got %d", got.ReadyCount)
	}
}

func withChiRunID(r *http.Request, runID string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("run_id", runID)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
}

func TestHandleListAgentRuns_CombinedFiltersAndNonNilEmpty(t *testing.T) {
	ag := config.AgentConfig{
		Name:   "analyst-agent",
		Roles:  []string{"analyst"},
		Driver: "shell-stub",
	}
	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()

	s := &Server{}

	// Empty list must encode as [] rather than null.
	req := withProjectAndUser(httptest.NewRequest(http.MethodGet, "/api/p/test/agents/runs", nil), p, "po@test")
	w := httptest.NewRecorder()
	s.handleListAgentRuns(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"runs":null`) {
		t.Fatalf("expected non-nil empty runs array, got %s", w.Body.String())
	}

	// Insert runs with different statuses and target paths.
	now := time.Now()
	seed := []*index.AgentRunRow{
		{RunID: "r1", AgentName: "analyst-agent", Role: "analyst", TargetPath: "lifecycle/ideas/a.md", StartedAt: now.Add(-3 * time.Minute), Status: "done"},
		{RunID: "r2", AgentName: "analyst-agent", Role: "analyst", TargetPath: "lifecycle/ideas/a.md", StartedAt: now.Add(-2 * time.Minute), Status: "failed"},
		{RunID: "r3", AgentName: "analyst-agent", Role: "analyst", TargetPath: "lifecycle/ideas/a.md", StartedAt: now.Add(-1 * time.Minute), Status: "done"},
		{RunID: "r4", AgentName: "analyst-agent", Role: "analyst", TargetPath: "lifecycle/ideas/b.md", StartedAt: now, Status: "done"},
	}
	for _, r := range seed {
		if err := p.Idx.InsertAgentRun(r); err != nil {
			t.Fatalf("InsertAgentRun %s: %v", r.RunID, err)
		}
	}

	// Combine status=done + target_path=lifecycle/ideas/a.md + limit=1 -> only r3.
	req = withProjectAndUser(httptest.NewRequest(http.MethodGet, "/api/p/test/agents/runs?status=done&target_path=lifecycle/ideas/a.md&limit=1", nil), p, "po@test")
	w = httptest.NewRecorder()
	s.handleListAgentRuns(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Runs []*index.AgentRunRow `json:"runs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Runs) != 1 || resp.Runs[0].RunID != "r3" {
		t.Fatalf("expected [r3], got %+v", resp.Runs)
	}
}

func TestHandleGetAgentRun_IncludesCommits(t *testing.T) {
	ag := config.AgentConfig{
		Name:   "dev-agent",
		Roles:  []string{"backend-developer"},
		Driver: "shell-stub",
		GitIdentity: config.GitIdentity{
			Name:  "Dev Agent",
			Email: "dev-agent@test.local",
		},
	}
	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()

	// Initialize a real git repo in p.Entry.Path.
	gr, err := gogit.PlainInit(p.Entry.Path, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	wt, err := gr.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().Truncate(time.Second).Add(-5 * time.Minute)
	makeCommit := func(file, msg, email string, when time.Time) {
		if err := os.WriteFile(filepath.Join(p.Entry.Path, file), []byte(msg), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(file); err != nil {
			t.Fatal(err)
		}
		sig := &object.Signature{Name: "Author", Email: email, When: when}
		if _, err := wt.Commit(msg, &gogit.CommitOptions{Author: sig, Committer: sig}); err != nil {
			t.Fatal(err)
		}
	}
	makeCommit("outside.txt", "before run", "dev-agent@test.local", base.Add(-2*time.Minute))
	makeCommit("inside.txt", "agent(dev-agent): work", "dev-agent@test.local", base.Add(30*time.Second))
	makeCommit("other.txt", "other author", "someone-else@test.local", base.Add(40*time.Second))

	repo, err := kgit.Open(p.Entry.Path)
	if err != nil {
		t.Fatalf("kgit.Open: %v", err)
	}
	p.Git = repo

	finished := base.Add(1 * time.Minute)
	runRow := &index.AgentRunRow{
		RunID:      "run1234567890abc",
		AgentName:  "dev-agent",
		Role:       "backend-developer",
		TargetPath: "lifecycle/backend-plans/x.md",
		StartedAt:  base,
		FinishedAt: &finished,
		Status:     "done",
	}
	if err := p.Idx.InsertAgentRun(runRow); err != nil {
		t.Fatal(err)
	}
	if err := p.Idx.UpdateAgentRun(runRow); err != nil {
		t.Fatal(err)
	}

	s := &Server{}
	req := withChiRunID(withProjectAndUser(httptest.NewRequest(http.MethodGet, "/", nil), p, "po@test"), runRow.RunID)
	w := httptest.NewRecorder()
	s.handleGetAgentRun(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Run     *index.AgentRunRow `json:"run"`
		Commits []*kgit.CommitInfo `json:"commits"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Run == nil || resp.Run.RunID != runRow.RunID {
		t.Fatalf("unexpected run: %+v", resp.Run)
	}
	if len(resp.Commits) != 1 || resp.Commits[0].Message != "agent(dev-agent): work" {
		t.Fatalf("expected 1 matching commit, got %+v", resp.Commits)
	}

	// Non-git project still returns empty [] commits.
	p.Git = nil
	w2 := httptest.NewRecorder()
	s.handleGetAgentRun(w2, req)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"commits":[]`) {
		t.Errorf("non-git commits: status=%d body=%s", w2.Code, w2.Body.String())
	}
}

func TestHandleKillAgentRun_RoleEnforcementAndNotFound(t *testing.T) {
	ag := config.AgentConfig{
		Name:         "dev-agent",
		Roles:        []string{"backend-developer"},
		Driver:       "shell-stub",
		ShellCommand: "exec sleep 30",
		PromptTemplates: map[string]string{
			"backend-developer": "work on {target_path}",
		},
	}
	p, cleanup := newTestProjectWithClaudeEnvAgent(t, ag)
	defer cleanup()
	p.Cfg.Roles = []string{"product-owner", "backend-developer", "qa"}
	p.Cfg.Users = []config.UserBinding{
		{Email: "po@test", Roles: []string{"product-owner"}},
		{Email: "dev@test", Roles: []string{"backend-developer"}},
		{Email: "qa@test", Roles: []string{"qa"}},
	}

	s := &Server{}

	// Unknown run -> 404.
	req404 := withChiRunID(withProjectAndUser(httptest.NewRequest(http.MethodPost, "/", nil), p, "po@test"), "doesnotexist")
	w404 := httptest.NewRecorder()
	s.handleKillAgentRun(w404, req404)
	if w404.Code != http.StatusNotFound {
		t.Fatalf("unknown run: expected 404, got %d body=%s", w404.Code, w404.Body.String())
	}

	// Start a real stub run.
	runID, err := p.Agents.StartRun(context.Background(), "dev-agent", "lifecycle/backend-plans/x.md", "backend-developer", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// QA user lacks product-owner and backend-developer -> 403 with required roles.
	req403 := withChiRunID(withProjectAndUser(httptest.NewRequest(http.MethodPost, "/", nil), p, "qa@test"), runID)
	w403 := httptest.NewRecorder()
	s.handleKillAgentRun(w403, req403)
	if w403.Code != http.StatusForbidden {
		t.Fatalf("unauthorized kill: expected 403, got %d body=%s", w403.Code, w403.Body.String())
	}
	if !strings.Contains(w403.Body.String(), "role required: product-owner,backend-developer") {
		t.Errorf("expected required roles in 403 body, got %s", w403.Body.String())
	}

	// Authorized backend-developer -> 200 and run transitions to killed.
	req200 := withChiRunID(withProjectAndUser(httptest.NewRequest(http.MethodPost, "/", nil), p, "dev@test"), runID)
	w200 := httptest.NewRecorder()
	s.handleKillAgentRun(w200, req200)
	if w200.Code != http.StatusOK {
		t.Fatalf("authorized kill: expected 200, got %d body=%s", w200.Code, w200.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		row, _ := p.Agents.GetRun(runID)
		if row != nil && row.Status != "running" {
			if row.Status != "killed" {
				t.Fatalf("expected status killed, got %q", row.Status)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("killed run did not reach terminal status within 5s")
}
