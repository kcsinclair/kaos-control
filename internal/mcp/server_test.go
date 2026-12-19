// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// mockBackend is an in-memory Backend implementation shared by unit tests in
// this package.
type mockBackend struct {
	mu           sync.Mutex
	files        map[string]map[string][]byte // project -> relPath -> bytes
	resources    map[string][]Resource
	auditEvents  []AuditEntry
	auditProject []string

	projects      []ProjectInfo
	artifacts     map[string][]ArtifactSummary
	artifactDet   map[string]map[string]*ArtifactDetail
	lineages      map[string]map[string]*LineageResult
	questions     map[string][]ArtifactQuestions
	releases      map[string]map[string]*ReleaseStatusResult
	queueSnap     *QueueStatusResult
	runs          map[string][]RunSummary
	runDetails    map[string]*RunDetail
	readErr       error
	listRunsCalls []struct {
		project, agent string
		limit          int
	}

	createIdeaFn     func(ctx context.Context, caller CallerContext, project string, req CreateIdeaRequest) (*CreateIdeaResult, error)
	answerQuestionFn func(ctx context.Context, caller CallerContext, project string, req AnswerQuestionRequest) (*AnswerQuestionResult, error)
	setStatusFn      func(ctx context.Context, caller CallerContext, project string, req SetStatusRequest) (*SetStatusResult, error)
	queueWorkFn      func(ctx context.Context, caller CallerContext, project string, req QueueWorkRequest) (*QueueWorkResult, error)
	startRunFn       func(ctx context.Context, caller CallerContext, project string, req StartRunRequest) (*StartRunResult, error)
	killRunFn        func(ctx context.Context, caller CallerContext, project string, req KillRunRequest) (*KillRunResult, error)
	raiseDefectFn    func(ctx context.Context, caller CallerContext, project string, req RaiseDefectRequest) (*RaiseDefectResult, error)
	reportProgressFn func(ctx context.Context, caller CallerContext, req ReportProgressRequest) (*ReportProgressResult, error)
}

func newMockBackend() *mockBackend {
	return &mockBackend{
		files:       map[string]map[string][]byte{},
		resources:   map[string][]Resource{},
		artifacts:   map[string][]ArtifactSummary{},
		artifactDet: map[string]map[string]*ArtifactDetail{},
		lineages:    map[string]map[string]*LineageResult{},
		questions:   map[string][]ArtifactQuestions{},
		releases:    map[string]map[string]*ReleaseStatusResult{},
		runs:        map[string][]RunSummary{},
		runDetails:  map[string]*RunDetail{},
	}
}

func (m *mockBackend) ReadArtifactRaw(_ context.Context, project, relPath string) ([]byte, error) {
	if m.readErr != nil {
		return nil, m.readErr
	}
	if strings.Contains(relPath, "..") {
		return nil, fmt.Errorf("%w: traversal rejected", ErrPathSecurity)
	}
	projFiles, ok := m.files[project]
	if !ok {
		return nil, fmt.Errorf("%w: project %q not found", ErrNotFound, project)
	}
	data, ok := projFiles[relPath]
	if !ok {
		return nil, fmt.Errorf("%w: artifact %q not found", ErrNotFound, relPath)
	}
	return data, nil
}

func (m *mockBackend) ListArtifactResources(_ context.Context, project string, limit int) ([]Resource, error) {
	list := m.resources[project]
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (m *mockBackend) RecordAuditEvent(_ context.Context, project string, entry AuditEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.auditProject = append(m.auditProject, project)
	m.auditEvents = append(m.auditEvents, entry)
	return nil
}

func (m *mockBackend) ListProjects(_ context.Context) ([]ProjectInfo, error) {
	return m.projects, nil
}

func (m *mockBackend) ListArtifacts(_ context.Context, project string, filter ArtifactFilter) ([]ArtifactSummary, error) {
	all, ok := m.artifacts[project]
	if !ok {
		return nil, fmt.Errorf("%w: project %q not found", ErrNotFound, project)
	}
	out := make([]ArtifactSummary, 0)
	for _, a := range all {
		if filter.Type != "" && a.Type != filter.Type {
			continue
		}
		if filter.Status != "" && a.Status != filter.Status {
			continue
		}
		if filter.Release != "" && a.Release != filter.Release {
			continue
		}
		if filter.Lineage != "" && a.Lineage != filter.Lineage {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (m *mockBackend) GetArtifact(_ context.Context, project, relPath string) (*ArtifactDetail, error) {
	if strings.Contains(relPath, "..") || strings.HasPrefix(relPath, "/") {
		return nil, fmt.Errorf("%w: path %q escapes project root", ErrPathSecurity, relPath)
	}
	pm, ok := m.artifactDet[project]
	if !ok {
		return nil, fmt.Errorf("%w: project %q not found", ErrNotFound, project)
	}
	det, ok := pm[relPath]
	if !ok {
		return nil, fmt.Errorf("%w: artifact %q not found", ErrNotFound, relPath)
	}
	return det, nil
}

func (m *mockBackend) GetLineage(_ context.Context, project, slug string) (*LineageResult, error) {
	pm, ok := m.lineages[project]
	if !ok {
		return nil, fmt.Errorf("%w: project %q not found", ErrNotFound, project)
	}
	res, ok := pm[slug]
	if !ok {
		return &LineageResult{Slug: slug, Artifacts: []LineageArtifact{}}, nil
	}
	return res, nil
}

func (m *mockBackend) ListQuestions(_ context.Context, project string) ([]ArtifactQuestions, error) {
	q, ok := m.questions[project]
	if !ok {
		return []ArtifactQuestions{}, nil
	}
	return q, nil
}

func (m *mockBackend) ReleaseStatus(_ context.Context, project, releaseRef string) (*ReleaseStatusResult, error) {
	pm, ok := m.releases[project]
	if !ok {
		return nil, fmt.Errorf("%w: project %q not found", ErrNotFound, project)
	}
	res, ok := pm[releaseRef]
	if !ok {
		return nil, fmt.Errorf("%w: release %q not found", ErrNotFound, releaseRef)
	}
	return res, nil
}

func (m *mockBackend) QueueStatus(_ context.Context) (*QueueStatusResult, error) {
	if m.queueSnap == nil {
		return &QueueStatusResult{Pending: []QueueJobSummary{}}, nil
	}
	return m.queueSnap, nil
}

func (m *mockBackend) ListRuns(_ context.Context, project, agentName string, limit int) ([]RunSummary, error) {
	m.mu.Lock()
	m.listRunsCalls = append(m.listRunsCalls, struct {
		project, agent string
		limit          int
	}{project: project, agent: agentName, limit: limit})
	m.mu.Unlock()
	all := m.runs[project]
	out := make([]RunSummary, 0)
	for _, r := range all {
		if agentName != "" && r.Agent != agentName {
			continue
		}
		out = append(out, r)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *mockBackend) GetRun(_ context.Context, _ string, runID string) (*RunDetail, error) {
	det, ok := m.runDetails[runID]
	if !ok {
		return nil, fmt.Errorf("%w: run %q not found", ErrNotFound, runID)
	}
	return det, nil
}

func (m *mockBackend) CreateIdea(ctx context.Context, caller CallerContext, project string, req CreateIdeaRequest) (*CreateIdeaResult, error) {
	if m.createIdeaFn != nil {
		return m.createIdeaFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) AnswerQuestion(ctx context.Context, caller CallerContext, project string, req AnswerQuestionRequest) (*AnswerQuestionResult, error) {
	if m.answerQuestionFn != nil {
		return m.answerQuestionFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) SetStatus(ctx context.Context, caller CallerContext, project string, req SetStatusRequest) (*SetStatusResult, error) {
	if m.setStatusFn != nil {
		return m.setStatusFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) QueueWork(ctx context.Context, caller CallerContext, project string, req QueueWorkRequest) (*QueueWorkResult, error) {
	if m.queueWorkFn != nil {
		return m.queueWorkFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) StartRun(ctx context.Context, caller CallerContext, project string, req StartRunRequest) (*StartRunResult, error) {
	if m.startRunFn != nil {
		return m.startRunFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) KillRun(ctx context.Context, caller CallerContext, project string, req KillRunRequest) (*KillRunResult, error) {
	if m.killRunFn != nil {
		return m.killRunFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) RaiseDefect(ctx context.Context, caller CallerContext, project string, req RaiseDefectRequest) (*RaiseDefectResult, error) {
	if m.raiseDefectFn != nil {
		return m.raiseDefectFn(ctx, caller, project, req)
	}
	return nil, errors.New("not implemented")
}

func (m *mockBackend) ReportProgress(ctx context.Context, caller CallerContext, req ReportProgressRequest) (*ReportProgressResult, error) {
	if m.reportProgressFn != nil {
		return m.reportProgressFn(ctx, caller, req)
	}
	return nil, errors.New("not implemented")
}

func TestInitialize_ServerInfoAndInstructions(t *testing.T) {
	srv := NewServer("1.2.3", newMockBackend())

	req := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test"}}}`
	resp, ok := srv.HandleMessage(context.Background(), CallerContext{Email: "alice@example.com"}, []byte(req))
	if !ok || resp == nil {
		t.Fatal("expected initialize response")
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}

	b, _ := json.Marshal(resp.Result)
	var initRes InitializeResult
	if err := json.Unmarshal(b, &initRes); err != nil {
		t.Fatalf("unmarshal initialize result: %v", err)
	}
	if initRes.ProtocolVersion != ProtocolVersion {
		t.Errorf("protocolVersion = %q, want %q", initRes.ProtocolVersion, ProtocolVersion)
	}
	if initRes.ServerInfo.Name != "kaos-control" || initRes.ServerInfo.Version != "1.2.3" {
		t.Errorf("serverInfo = %+v, want kaos-control/1.2.3", initRes.ServerInfo)
	}
	if initRes.Capabilities.Tools == nil || initRes.Capabilities.Resources == nil {
		t.Errorf("expected tools and resources capabilities, got %+v", initRes.Capabilities)
	}
	for _, want := range []string{
		"in-development",
		"login-3-be.md",
		"lifecycle/architecture/",
		"frontmatter",
		"## Open Questions",
		"## Resolved Questions",
	} {
		if !strings.Contains(initRes.Instructions, want) {
			t.Errorf("instructions missing %q", want)
		}
	}

	// Legacy protocol version 2024-11-05 is accepted.
	legacyReq := `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`
	legacyResp, ok := srv.HandleMessage(context.Background(), CallerContext{}, []byte(legacyReq))
	if !ok || legacyResp.Error != nil {
		t.Fatalf("legacy initialize failed: %+v", legacyResp)
	}
	lb, _ := json.Marshal(legacyResp.Result)
	var legacyRes InitializeResult
	_ = json.Unmarshal(lb, &legacyRes)
	if legacyRes.ProtocolVersion != LegacyProtocolVersion {
		t.Errorf("legacy protocolVersion = %q, want %q", legacyRes.ProtocolVersion, LegacyProtocolVersion)
	}
}

func TestJSONRPCFramingAndNotifications(t *testing.T) {
	srv := NewServer("dev", newMockBackend())

	// Parse error (-32700)
	resp, ok := srv.HandleMessage(context.Background(), CallerContext{}, []byte("{not-json"))
	if !ok || resp.Error == nil || resp.Error.Code != ErrCodeParse {
		t.Errorf("expected -32700 parse error, got %+v", resp)
	}

	// Invalid jsonrpc version (-32600)
	resp, ok = srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"1.0","id":1,"method":"ping"}`))
	if !ok || resp.Error == nil || resp.Error.Code != ErrCodeInvalidRequest {
		t.Errorf("expected -32600 invalid request, got %+v", resp)
	}

	// Unknown method (-32601)
	resp, ok = srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"2.0","id":2,"method":"nope/method"}`))
	if !ok || resp.Error == nil || resp.Error.Code != ErrCodeMethodNotFound {
		t.Errorf("expected -32601 method not found, got %+v", resp)
	}

	// Notification produces no response
	resp, ok = srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if ok || resp != nil {
		t.Errorf("expected no response for notification, got ok=%v resp=%+v", ok, resp)
	}

	// Unknown tool returns JSON-RPC error (-32602)
	resp, ok = srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"does_not_exist"}}`))
	if !ok || resp.Error == nil || resp.Error.Code != ErrCodeInvalidParams {
		t.Errorf("expected -32602 for unknown tool, got %+v", resp)
	}
}

func TestResources_TemplatesListAndReadSecurity(t *testing.T) {
	mb := newMockBackend()
	wantContent := "---\ntitle: Login\ntype: idea\nstatus: draft\nlineage: login\n---\n\n# Login\n"
	mb.files["demo"] = map[string][]byte{
		"lifecycle/ideas/login.md": []byte(wantContent),
	}
	mb.resources["demo"] = []Resource{
		{URI: "kaos-control://demo/artifact/lifecycle/ideas/login.md", Name: "Login", MimeType: "text/markdown"},
	}
	srv := NewServer("dev", mb)

	// resources/templates/list
	resp, ok := srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"2.0","id":1,"method":"resources/templates/list"}`))
	if !ok || resp.Error != nil {
		t.Fatalf("resources/templates/list failed: %+v", resp)
	}
	raw, _ := json.Marshal(resp.Result)
	if !strings.Contains(string(raw), ArtifactResourceTemplateURI) || !strings.Contains(string(raw), "text/markdown") {
		t.Errorf("unexpected resourceTemplates payload: %s", string(raw))
	}

	// resources/list bound vs unbound
	unboundResp, _ := srv.HandleMessage(context.Background(), CallerContext{}, []byte(`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`))
	ub, _ := json.Marshal(unboundResp.Result)
	if string(ub) != `{"resources":[]}` {
		t.Errorf("unbound resources/list = %s, want empty array", string(ub))
	}
	boundResp, _ := srv.HandleMessage(context.Background(), CallerContext{BoundProject: "demo"}, []byte(`{"jsonrpc":"2.0","id":3,"method":"resources/list"}`))
	bb, _ := json.Marshal(boundResp.Result)
	if !strings.Contains(string(bb), "kaos-control://demo/artifact/lifecycle/ideas/login.md") {
		t.Errorf("bound resources/list missing artifact: %s", string(bb))
	}

	// resources/read valid
	readReq := `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"kaos-control://demo/artifact/lifecycle/ideas/login.md"}}`
	readResp, _ := srv.HandleMessage(context.Background(), CallerContext{}, []byte(readReq))
	if readResp.Error != nil {
		t.Fatalf("resources/read valid failed: %+v", readResp.Error)
	}
	rb, _ := json.Marshal(readResp.Result)
	var out struct {
		Contents []ResourceContents `json:"contents"`
	}
	if err := json.Unmarshal(rb, &out); err != nil || len(out.Contents) != 1 {
		t.Fatalf("unexpected contents: %s", string(rb))
	}
	if out.Contents[0].Text != wantContent || out.Contents[0].MimeType != "text/markdown" {
		t.Errorf("got contents %+v", out.Contents[0])
	}

	// resources/read traversal rejection
	for _, badURI := range []string{
		"kaos-control://demo/artifact/../../etc/passwd",
		"kaos-control://demo/artifact/lifecycle/%2e%2e/%2e%2e/etc/passwd",
		"file:///etc/passwd",
		"kaos-control://demo/other/file.md",
		"kaos-control://demo/artifact/",
	} {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":%q}}`, badURI)
		badResp, _ := srv.HandleMessage(context.Background(), CallerContext{}, []byte(req))
		if badResp.Error == nil {
			t.Errorf("expected error for bad URI %q, got success %+v", badURI, badResp.Result)
		}
	}
}

func TestAuthorizeTool_FR23PolicyMatrix(t *testing.T) {
	agent := CallerContext{
		IsAgent:   true,
		AgentName: "backend-developer",
		RunID:     "run-1",
	}

	// Read tools, report_progress, and raise_defect are always allowed for active agents.
	for _, tool := range []string{
		"list_projects", "list_artifacts", "get_artifact", "get_lineage",
		"list_questions", "release_status", "queue_status", "list_runs", "get_run",
		"report_progress", "raise_defect",
	} {
		if err := AuthorizeTool(agent, tool, map[string]any{}); err != nil {
			t.Errorf("agent should be allowed to call %s: %v", tool, err)
		}
	}

	// set_status: non-terminal allowed; approved/done denied by default.
	if err := AuthorizeTool(agent, "set_status", map[string]any{"status": "in-qa"}); err != nil {
		t.Errorf("agent set_status in-qa should be allowed: %v", err)
	}
	for _, forbiddenStatus := range []string{"approved", "done"} {
		if err := AuthorizeTool(agent, "set_status", map[string]any{"status": forbiddenStatus}); !errors.Is(err, ErrForbidden) {
			t.Errorf("agent set_status %q should be ErrForbidden, got %v", forbiddenStatus, err)
		}
	}

	// Explicit mcp_allowed_tools override permits set_status:done.
	overrideAgent := agent
	overrideAgent.MCPAllowedTools = []string{"set_status:done", "create_idea"}
	if err := AuthorizeTool(overrideAgent, "set_status", map[string]any{"status": "done"}); err != nil {
		t.Errorf("override set_status:done should be allowed: %v", err)
	}
	if err := AuthorizeTool(overrideAgent, "set_status", map[string]any{"status": "approved"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("non-overridden set_status:approved should still be denied: %v", err)
	}
	if err := AuthorizeTool(overrideAgent, "create_idea", map[string]any{}); err != nil {
		t.Errorf("override create_idea should be allowed: %v", err)
	}

	// Restricted write tools denied for in-run agents by default.
	for _, tool := range []string{"kill_run", "start_run", "answer_question", "create_idea"} {
		if err := AuthorizeTool(agent, tool, map[string]any{}); !errors.Is(err, ErrForbidden) {
			t.Errorf("agent %s should be denied, got %v", tool, err)
		}
	}

	// queue_work: denied for another agent or unspecified agent, allowed for self or with override.
	if err := AuthorizeTool(agent, "queue_work", map[string]any{"agent": "qa"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("agent queue_work for qa should be denied, got %v", err)
	}
	if err := AuthorizeTool(agent, "queue_work", map[string]any{}); !errors.Is(err, ErrForbidden) {
		t.Errorf("agent queue_work without explicit self agent should be denied, got %v", err)
	}
	if err := AuthorizeTool(agent, "queue_work", map[string]any{"agent": "backend-developer"}); err != nil {
		t.Errorf("agent queue_work for self should be allowed, got %v", err)
	}

	// Human caller: report_progress denied, other tools deferred to backend.
	human := CallerContext{Email: "po@example.com", IsAgent: false}
	if err := AuthorizeTool(human, "report_progress", map[string]any{"milestone": "BE-1"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("human report_progress should be denied, got %v", err)
	}
	if err := AuthorizeTool(human, "kill_run", map[string]any{"run_id": "r1"}); err != nil {
		t.Errorf("human kill_run should defer to backend, got %v", err)
	}
}

func TestRedactArgsAndAuditLogging(t *testing.T) {
	orig := map[string]any{
		"project":       "demo",
		"title":         "Safe title",
		"auth_token":    "super-secret-token",
		"api_key":       "sk-12345",
		"password":      "hunter2",
		"Authorization": "Bearer xyz",
		"nested": map[string]any{
			"run_secret": "abcdef",
			"safe":       "ok",
		},
		"items": []any{
			map[string]any{"my_token": "nested-secret-val-99", "label": "v1"},
		},
	}

	redacted := RedactArgs(orig)

	// Original must not be mutated.
	if orig["auth_token"] != "super-secret-token" {
		t.Fatal("RedactArgs mutated original args")
	}

	raw, _ := json.Marshal(redacted)
	s := string(raw)
	for _, secret := range []string{"super-secret-token", "sk-12345", "hunter2", "Bearer xyz", "abcdef", "nested-secret-val-99"} {
		if strings.Contains(s, secret) {
			t.Errorf("redacted audit output leaked secret %q: %s", secret, s)
		}
	}
	if redacted["title"] != "Safe title" {
		t.Errorf("safe field altered: %v", redacted["title"])
	}

	// Verify Server.HandleMessage emits redacted FR-24 audit event on write tool calls.
	mb := newMockBackend()
	srv := NewServer("dev", mb)
	srv.RegisterTool(ToolDefinition{Name: "create_idea", Description: "test", InputSchema: map[string]any{"type": "object"}}, true,
		func(_ context.Context, _ CallerContext, _ map[string]any) (any, error) {
			return map[string]any{"ok": true}, nil
		})

	caller := CallerContext{Email: "alice@example.com", BoundProject: "demo", Transport: "stdio"}
	callReq := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"create_idea","arguments":{"title":"Idea","secret_note":"do-not-log"}}}`
	resp, ok := srv.HandleMessage(context.Background(), caller, []byte(callReq))
	if !ok || resp.Error != nil {
		t.Fatalf("tools/call failed: %+v", resp)
	}
	if len(mb.auditEvents) != 1 {
		t.Fatalf("expected 1 audit event, got %d", len(mb.auditEvents))
	}
	ev := mb.auditEvents[0]
	if ev.Caller != "alice@example.com" || ev.Transport != "stdio" || ev.Tool != "create_idea" || ev.Outcome != "success" {
		t.Errorf("unexpected audit entry: %+v", ev)
	}
	if ev.Arguments["secret_note"] != RedactedPlaceholder {
		t.Errorf("secret_note was not redacted in audit entry: %+v", ev.Arguments)
	}
}
