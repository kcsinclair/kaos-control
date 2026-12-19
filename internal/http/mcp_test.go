// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/mcp"
	"github.com/kaos-control/kaos-control/internal/project"
)

type mcpTestEnv struct {
	srv      *Server
	proj     *project.Project
	store    *auth.Store
	poToken  string
	devToken string
	poCookie string
	envDump  string
	gateFile string
}

func setupMCPTestEnv(t *testing.T) *mcpTestEnv {
	t.Helper()
	tmpDir := t.TempDir()
	projDir := filepath.Join(tmpDir, "demo-proj")
	dbDir := filepath.Join(tmpDir, "data")
	envDump := filepath.Join(tmpDir, "agent-env.txt")
	gateFile := filepath.Join(tmpDir, "agent-gate")

	if err := os.MkdirAll(filepath.Join(projDir, "lifecycle", "ideas"), 0o755); err != nil {
		t.Fatalf("mkdir ideas: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "lifecycle", "requirements"), 0o755); err != nil {
		t.Fatalf("mkdir requirements: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "lifecycle", "backend-plans"), 0o755); err != nil {
		t.Fatalf("mkdir backend-plans: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "lifecycle", "defects"), 0o755); err != nil {
		t.Fatalf("mkdir defects: %v", err)
	}

	cfgYAML := `roles:
  - product-owner
  - analyst
  - backend-developer
  - reviewer
  - approver
users:
  - email: po@test.local
    linux_user: alice
    roles:
      - product-owner
      - approver
  - email: dev@test.local
    linux_user: bob
    roles:
      - backend-developer
required_plans:
  requirement:
    - plan-backend
    - plan-frontend
agents:
  - name: backend-developer
    role:
      - backend-developer
    driver: shell-stub
    shell_command: 'env > ` + envDump + `; while [ ! -f ` + gateFile + ` ]; do sleep 0.02; done; printf "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false}\n"'
    prompt_templates:
      backend-developer: "implement {target_path}"
`
	if err := os.WriteFile(filepath.Join(projDir, "lifecycle", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	// Seed a requirement in planning (for gate test) and a blocked artifact (for answer_question test).
	reqMD := "---\ntitle: Auth Feature\ntype: requirement\nstatus: planning\nlineage: auth-feat\n---\n\n# Auth Feature\n"
	if err := os.WriteFile(filepath.Join(projDir, "lifecycle", "requirements", "auth-feat-2.md"), []byte(reqMD), 0o644); err != nil {
		t.Fatalf("write req: %v", err)
	}
	blockedMD := "---\ntitle: Blocked Spec\ntype: requirement\nstatus: blocked\nlineage: blocked-spec\nassignees:\n  - role: product-owner\n    who: agent\n---\n\n# Blocked Spec\n\n## Open Questions\n\n1. Support bearer auth?\n"
	if err := os.WriteFile(filepath.Join(projDir, "lifecycle", "requirements", "blocked-spec-2.md"), []byte(blockedMD), 0o644); err != nil {
		t.Fatalf("write blocked: %v", err)
	}
	planMD := "---\ntitle: Demo Plan\ntype: plan-backend\nstatus: in-development\nlineage: demo-plan\n---\n\n## BE-1. First\n\n## BE-2. Second\n"
	if err := os.WriteFile(filepath.Join(projDir, "lifecycle", "backend-plans", "demo-plan-3-be.md"), []byte(planMD), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}

	entry := &config.ProjectEntry{Name: "demo", Path: projDir}
	proj, err := project.Open(entry, dbDir, project.OpenOptions{HookServerAddr: "127.0.0.1:9600"})
	if err != nil {
		t.Fatalf("project.Open: %v", err)
	}
	t.Cleanup(func() { proj.Close() })

	store, err := auth.Open(filepath.Join(tmpDir, "auth.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.CreateUser("po@test.local", "PO", "pass123", false); err != nil {
		t.Fatalf("CreateUser po: %v", err)
	}
	if err := store.CreateUser("dev@test.local", "Dev", "pass123", false); err != nil {
		t.Fatalf("CreateUser dev: %v", err)
	}
	poToken, err := store.CreateToken("po@test.local", nil)
	if err != nil {
		t.Fatalf("CreateToken po: %v", err)
	}
	devToken, err := store.CreateToken("dev@test.local", nil)
	if err != nil {
		t.Fatalf("CreateToken dev: %v", err)
	}
	poCookie, err := store.CreateSession("po@test.local")
	if err != nil {
		t.Fatalf("CreateSession po: %v", err)
	}

	srv := New(ServerConfig{Auth: store}, map[string]*project.Project{"demo": proj})
	return &mcpTestEnv{
		srv:      srv,
		proj:     proj,
		store:    store,
		poToken:  poToken,
		devToken: devToken,
		poCookie: poCookie,
		envDump:  envDump,
		gateFile: gateFile,
	}
}

func doMCPPost(t *testing.T, srv *Server, path string, body string, headers map[string]string, remoteAddr string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	srv.router.ServeHTTP(rr, req)
	return rr
}

func TestMCPAuth_RejectsUnauthCookieOnlyAndSpoofedHeaders(t *testing.T) {
	env := setupMCPTestEnv(t)
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`

	// 1. Unauthenticated requests to root & project MCP + SSE return 401.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/mcp"},
		{http.MethodGet, "/mcp/sse"},
		{http.MethodPost, "/api/p/demo/mcp"},
		{http.MethodGet, "/api/p/demo/mcp/sse"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(initBody))
		rr := httptest.NewRecorder()
		env.srv.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	// 2. Cookie-only requests to /mcp and /api/p/demo/mcp MUST return 401 (FR-1).
	cookie := &http.Cookie{Name: sessionCookieName, Value: env.poCookie}
	for _, p := range []string{"/mcp", "/api/p/demo/mcp"} {
		rr := doMCPPost(t, env.srv, p, initBody, nil, "127.0.0.1:12345", cookie)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("POST %s with cookie only = %d, want 401 (body=%s)", p, rr.Code, rr.Body.String())
		}
	}

	// 3. Spoofed X-Forwarded-For + X-Kaos-Local-User from non-loopback peer MUST return 401 (ADR-0001).
	rr := doMCPPost(t, env.srv, "/mcp", initBody, map[string]string{
		"X-Forwarded-For":   "127.0.0.1",
		"X-Real-IP":         "127.0.0.1",
		"X-Kaos-Local-User": "po@test.local",
	}, "203.0.113.55:44444")
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("spoofed non-loopback local-user = %d, want 401", rr.Code)
	}

	// 4. Legitimate loopback X-Kaos-Local-User succeeds.
	rr = doMCPPost(t, env.srv, "/mcp", initBody, map[string]string{
		"X-Kaos-Local-User": "po@test.local",
	}, "127.0.0.1:44444")
	if rr.Code != http.StatusOK {
		t.Errorf("loopback local-user = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	// 5. Valid Bearer token succeeds.
	rr = doMCPPost(t, env.srv, "/mcp", initBody, map[string]string{
		"Authorization": "Bearer " + env.poToken,
	}, "203.0.113.55:44444")
	if rr.Code != http.StatusOK {
		t.Errorf("bearer auth = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
}

func TestMCPHTTP_EndToEndToolsResourcesAndProjectScoping(t *testing.T) {
	env := setupMCPTestEnv(t)
	poHdr := map[string]string{"Authorization": "Bearer " + env.poToken}
	devHdr := map[string]string{"Authorization": "Bearer " + env.devToken}

	callProjectTool := func(hdr map[string]string, name string, args map[string]any) mcp.ToolCallResult {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		rr := doMCPPost(t, env.srv, "/api/p/demo/mcp", string(payload), hdr, "127.0.0.1:12345")
		if rr.Code != http.StatusOK {
			t.Fatalf("POST /api/p/demo/mcp (%s) status=%d body=%s", name, rr.Code, rr.Body.String())
		}
		var resp mcp.Response
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.Error != nil {
			t.Fatalf("unexpected RPC error for %s: %+v", name, resp.Error)
		}
		b, _ := json.Marshal(resp.Result)
		var tc mcp.ToolCallResult
		_ = json.Unmarshal(b, &tc)
		return tc
	}

	// 1. Project-scoped list_artifacts requires no project argument.
	tc := callProjectTool(poHdr, "list_artifacts", map[string]any{})
	if tc.IsError || !strings.Contains(tc.Content[0].Text, "auth-feat-2.md") {
		t.Fatalf("list_artifacts via /api/p/demo/mcp failed: %+v", tc)
	}

	// 2. create_idea writes disk + index + avoids slug collisions.
	tc = callProjectTool(poHdr, "create_idea", map[string]any{"title": "New Dashboard", "body": "Build widgets"})
	if tc.IsError {
		t.Fatalf("create_idea #1 failed: %+v", tc)
	}
	var idea1 mcp.CreateIdeaResult
	_ = json.Unmarshal([]byte(tc.Content[0].Text), &idea1)
	if idea1.Path != "lifecycle/ideas/new-dashboard.md" {
		t.Errorf("idea1.Path = %q, want lifecycle/ideas/new-dashboard.md", idea1.Path)
	}

	tc = callProjectTool(poHdr, "create_idea", map[string]any{"title": "New Dashboard", "body": "Second idea"})
	if tc.IsError {
		t.Fatalf("create_idea #2 failed: %+v", tc)
	}
	var idea2 mcp.CreateIdeaResult
	_ = json.Unmarshal([]byte(tc.Content[0].Text), &idea2)
	if idea2.Path != "lifecycle/ideas/new-dashboard-2.md" {
		t.Errorf("idea2.Path = %q, want lifecycle/ideas/new-dashboard-2.md", idea2.Path)
	}

	// 3. get_artifact rejects traversal via sandbox.Resolve.
	tc = callProjectTool(poHdr, "get_artifact", map[string]any{"path": "../../etc/passwd"})
	if !tc.IsError {
		t.Fatalf("expected traversal error, got %+v", tc)
	}

	// 4. set_status enforces required-plans gate for non-PO callers.
	tc = callProjectTool(devHdr, "set_status", map[string]any{
		"path":   "lifecycle/requirements/auth-feat-2.md",
		"status": "in-development",
	})
	if !tc.IsError {
		t.Fatalf("expected gate/role rejection for dev set_status in-development, got %+v", tc)
	}

	// 5. answer_question answers Q1 -> renames ## Open Questions to ## Resolved Questions -> auto-unblocks to draft!
	tc = callProjectTool(poHdr, "answer_question", map[string]any{
		"path":            "lifecycle/requirements/blocked-spec-2.md",
		"question_number": 1,
		"answer":          "Yes, use bearer tokens.",
	})
	if tc.IsError {
		t.Fatalf("answer_question failed: %+v", tc)
	}
	var ansRes mcp.AnswerQuestionResult
	_ = json.Unmarshal([]byte(tc.Content[0].Text), &ansRes)
	if !ansRes.Resolved || ansRes.Status != "draft" {
		t.Errorf("answer_question = %+v, want resolved=true status=draft", ansRes)
	}
	diskData, err := os.ReadFile(filepath.Join(env.proj.Entry.Path, "lifecycle/requirements/blocked-spec-2.md"))
	if err != nil {
		t.Fatalf("read unblocked file: %v", err)
	}
	if !strings.Contains(string(diskData), "## Resolved Questions") || !strings.Contains(string(diskData), "> Yes, use bearer tokens.") {
		t.Errorf("disk file missing resolved heading or blockquote answer:\n%s", string(diskData))
	}

	// 6. resources/read returns exact disk content.
	readReq := `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"kaos-control://demo/artifact/lifecycle/ideas/new-dashboard.md"}}`
	rr := doMCPPost(t, env.srv, "/mcp", readReq, poHdr, "127.0.0.1:12345")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Build widgets") {
		t.Fatalf("resources/read failed: code=%d body=%s", rr.Code, rr.Body.String())
	}

	// 7. FR-24 audit events persisted in project SQLite events table.
	events, err := env.proj.Idx.ListEvents(50, 0, nil)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	auditCount := 0
	for _, ev := range events {
		if ev.EventType == "mcp_tool_call" {
			auditCount++
		}
	}
	if auditCount < 3 {
		t.Errorf("expected at least 3 mcp_tool_call audit events in project DB, got %d", auditCount)
	}
}

func TestMCPHTTP_PerRunAgentAuthAndReportProgress(t *testing.T) {
	env := setupMCPTestEnv(t)

	wsCh := make(chan []byte, 32)
	env.proj.Hub.Register(wsCh)
	defer env.proj.Hub.Unregister(wsCh)

	runID, err := env.proj.Agents.StartRun(context.Background(), "backend-developer", "lifecycle/backend-plans/demo-plan-3-be.md", "backend-developer", nil)
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(env.gateFile, []byte("go"), 0o644)
	})

	// Wait for subprocess to write its env vars so we get the real per-run secret.
	deadline := time.Now().Add(3 * time.Second)
	var secret string
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(env.envDump); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if k, v, ok := strings.Cut(line, "="); ok && k == "KAOS_CONTROL_RUN_SECRET" && v != "" {
					secret = v
					break
				}
			}
			if secret != "" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if secret == "" {
		t.Fatal("failed to capture KAOS_CONTROL_RUN_SECRET from running agent")
	}

	agentHdr := map[string]string{
		"Authorization":        "Bearer " + secret,
		"X-Kaos-Run-Id":        runID,
		"X-Kaos-MCP-Transport": "stdio",
	}

	// 1. report_progress succeeds for the active agent run.
	progBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"report_progress","arguments":{"milestone":"BE-1","next":"BE-2","note":"done"}}}`
	rr := doMCPPost(t, env.srv, "/mcp", progBody, agentHdr, "127.0.0.1:45678")
	if rr.Code != http.StatusOK {
		t.Fatalf("report_progress status=%d body=%s", rr.Code, rr.Body.String())
	}
	var progEnvelope mcp.Response
	if err := json.Unmarshal(rr.Body.Bytes(), &progEnvelope); err != nil || progEnvelope.Error != nil {
		t.Fatalf("unmarshal report_progress response: err=%v resp=%+v", err, progEnvelope)
	}
	pb, _ := json.Marshal(progEnvelope.Result)
	var progTC mcp.ToolCallResult
	_ = json.Unmarshal(pb, &progTC)
	var progOut mcp.ReportProgressResult
	if err := json.Unmarshal([]byte(progTC.Content[0].Text), &progOut); err != nil {
		t.Fatalf("unmarshal ReportProgressResult: %v", err)
	}
	if progOut.Milestone != "BE-1" || progOut.Next != "BE-2" || len(progOut.MilestonesCompleted) != 1 || len(progOut.MilestonesRemaining) != 1 {
		t.Errorf("unexpected report_progress result: %+v", progOut)
	}

	// Verify agent.milestone_update WebSocket broadcast.
	sawMilestone := false
	wsTimeout := time.After(2 * time.Second)
	for !sawMilestone {
		select {
		case raw := <-wsCh:
			var evt hub.Event
			if json.Unmarshal(raw, &evt) == nil && evt.Type == "agent.milestone_update" {
				sawMilestone = true
			}
		case <-wsTimeout:
			t.Fatal("timed out waiting for agent.milestone_update event")
		}
	}

	// 2. FR-23 denies kill_run for in-run agent.
	killBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"kill_run","arguments":{"run_id":"` + runID + `"}}}`
	rr = doMCPPost(t, env.srv, "/mcp", killBody, agentHdr, "127.0.0.1:45678")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"isError":true`) {
		t.Errorf("expected FR-23 isError:true for agent kill_run, got code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Release subprocess and wait for run completion; after finish, agent secret must 401.
	_ = os.WriteFile(env.gateFile, []byte("go"), 0o644)
	endDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(endDeadline) {
		r, _ := env.proj.Agents.GetRun(runID)
		if r != nil && r.Status != "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	rr = doMCPPost(t, env.srv, "/mcp", progBody, agentHdr, "127.0.0.1:45678")
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 after run finished, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestMCPHTTP_SSEStreamWithBearerAuth(t *testing.T) {
	env := setupMCPTestEnv(t)
	ts := httptest.NewServer(env.srv.router)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/mcp/sse", nil)
	req.Header.Set("Authorization", "Bearer "+env.poToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /mcp/sse: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp/sse status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read SSE event line: %v", err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read SSE data line: %v", err)
	}
	if strings.TrimSpace(line1) != "event: endpoint" || !strings.HasPrefix(strings.TrimSpace(line2), "data: /mcp?sessionId=") {
		t.Errorf("unexpected SSE handshake: %q / %q", line1, line2)
	}
}
