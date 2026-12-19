// SPDX-License-Identifier: AGPL-3.0-or-later

package mcpcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/mcp"
)

func setupIsolatedHome(t *testing.T, projName, projPath, linuxUser, email string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KAOS_CONTROL_TOKEN", "")
	t.Setenv("KAOS_CONTROL_RUN_ID", "")
	t.Setenv("KAOS_CONTROL_RUN_SECRET", "")
	t.Setenv("KAOS_CONTROL_PROJECT", "")

	appDir := filepath.Join(home, ".kaos-control")
	projectsDir := filepath.Join(appDir, "projects")
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatalf("mkdir projectsDir: %v", err)
	}
	appYAML := "server:\n  listen: 127.0.0.1:19999\nprojects_dir: " + projectsDir + "\n"
	if err := os.WriteFile(filepath.Join(appDir, "config.yaml"), []byte(appYAML), 0o644); err != nil {
		t.Fatalf("write app config: %v", err)
	}

	if projName != "" && projPath != "" {
		if err := os.MkdirAll(filepath.Join(projPath, "lifecycle"), 0o755); err != nil {
			t.Fatalf("mkdir lifecycle: %v", err)
		}
		projCfg := "roles:\n  - product-owner\nusers:\n"
		if email != "" {
			projCfg += "  - email: " + email + "\n"
			if linuxUser != "" {
				projCfg += "    linux_user: " + linuxUser + "\n"
			}
			projCfg += "    roles:\n      - product-owner\n"
		}
		if err := os.WriteFile(filepath.Join(projPath, "lifecycle", "config.yaml"), []byte(projCfg), 0o644); err != nil {
			t.Fatalf("write project config: %v", err)
		}
		regYAML := "name: " + projName + "\npath: " + projPath + "\n"
		if err := os.WriteFile(filepath.Join(projectsDir, projName+".yaml"), []byte(regYAML), 0o644); err != nil {
			t.Fatalf("write project registry: %v", err)
		}
	}
	return home
}

func TestMCPCmd_HelpAndUnknownFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runWithIO(context.Background(), []string{"--help"}, strings.NewReader(""), &stdout, &stderr, nil)
	if code != cliclient.ExitOK {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "kaos-control mcp") || !strings.Contains(stdout.String(), "mcpServers") {
		t.Errorf("unexpected --help output: %s", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr on --help, got: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runWithIO(context.Background(), []string{"--bogus-flag"}, strings.NewReader(""), &stdout, &stderr, nil)
	if code != cliclient.ExitUsage {
		t.Fatalf("unknown flag exit = %d, want %d", code, cliclient.ExitUsage)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout on usage error, got: %s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Usage:") {
		t.Errorf("expected usage on stderr, got: %s", stderr.String())
	}
}

func TestMCPCmd_DaemonOfflineDiagnosticError(t *testing.T) {
	projDir := t.TempDir()
	setupIsolatedHome(t, "demo", projDir, "tester", "tester@example.com")

	// Start and immediately close a test server to get a guaranteed-refused port.
	closedSrv := httptest.NewServer(http.NewServeMux())
	closedURL := closedSrv.URL
	closedSrv.Close()
	t.Setenv("KAOS_CONTROL_SERVER", closedURL)

	oldUser := currentUsername
	currentUsername = func() (string, error) { return "tester", nil }
	t.Cleanup(func() { currentUsername = oldUser })

	oldTimeout := healthCheckTimeout
	healthCheckTimeout = 500 * time.Millisecond
	t.Cleanup(func() { healthCheckTimeout = oldTimeout })

	var stdout, stderr bytes.Buffer
	code := runWithIO(context.Background(), []string{"--project", "demo"}, strings.NewReader(""), &stdout, &stderr, nil)
	if code != cliclient.ExitOpFailed {
		t.Fatalf("daemon offline exit = %d, want %d", code, cliclient.ExitOpFailed)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected zero stdout noise when daemon offline, got: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "kaos-control daemon is not running") {
		t.Errorf("expected diagnostic daemon-offline message on stderr, got: %q", stderr.String())
	}
}

func TestMCPCmd_IdentityResolutionPriorityAndUnresolvedExit3(t *testing.T) {
	projDir := t.TempDir()
	setupIsolatedHome(t, "demo", projDir, "alice", "alice@example.com")

	var mu sync.Mutex
	var gotPaths []string
	var gotAuth []string
	var gotLocal []string
	var gotRunID []string
	var gotTransport []string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.Path)
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		gotLocal = append(gotLocal, r.Header.Get("X-Kaos-Local-User"))
		gotRunID = append(gotRunID, r.Header.Get("X-Kaos-Run-Id"))
		gotTransport = append(gotTransport, r.Header.Get("X-Kaos-MCP-Transport"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer ts.Close()
	t.Setenv("KAOS_CONTROL_SERVER", ts.URL)

	oldUser := currentUsername
	t.Cleanup(func() { currentUsername = oldUser })

	pingIn := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"

	// 1. Mapped linux_user -> X-Kaos-Local-User (takes priority over KAOS_CONTROL_TOKEN per FR-3).
	currentUsername = func() (string, error) { return "alice", nil }
	t.Setenv("KAOS_CONTROL_TOKEN", "fallback-tok")
	var stdout, stderr bytes.Buffer
	code := runWithIO(context.Background(), []string{"--project", "demo"}, strings.NewReader(pingIn), &stdout, &stderr, ts.Client())
	if code != cliclient.ExitOK {
		t.Fatalf("linux_user run exit=%d stderr=%s", code, stderr.String())
	}
	if gotLocal[0] != "alice@example.com" || gotAuth[0] != "" || gotPaths[0] != "/api/p/demo/mcp" || gotTransport[0] != "stdio" {
		t.Errorf("linux_user headers mismatch: path=%q local=%q auth=%q transport=%q", gotPaths[0], gotLocal[0], gotAuth[0], gotTransport[0])
	}

	// 2. Unmapped linux_user -> falls back to KAOS_CONTROL_TOKEN.
	currentUsername = func() (string, error) { return "unmapped-user", nil }
	stdout.Reset()
	stderr.Reset()
	code = runWithIO(context.Background(), []string{"--project", "demo"}, strings.NewReader(pingIn), &stdout, &stderr, ts.Client())
	if code != cliclient.ExitOK {
		t.Fatalf("KAOS_CONTROL_TOKEN fallback exit=%d stderr=%s", code, stderr.String())
	}
	if gotAuth[1] != "Bearer fallback-tok" || gotLocal[1] != "" {
		t.Errorf("fallback token headers mismatch: auth=%q local=%q", gotAuth[1], gotLocal[1])
	}

	// 3. Unmapped linux_user + no KAOS_CONTROL_TOKEN -> exits 3 (ExitIdentityUnresolved).
	t.Setenv("KAOS_CONTROL_TOKEN", "")
	stdout.Reset()
	stderr.Reset()
	code = runWithIO(context.Background(), []string{"--project", "demo"}, strings.NewReader(pingIn), &stdout, &stderr, ts.Client())
	if code != cliclient.ExitIdentityUnresolved {
		t.Fatalf("unresolved identity exit=%d, want %d (stderr=%s)", code, cliclient.ExitIdentityUnresolved, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout on identity error, got: %q", stdout.String())
	}

	// 4. In-run agent env -> Authorization: Bearer <run-secret> + X-Kaos-Run-Id + KAOS_CONTROL_PROJECT binding.
	t.Setenv("KAOS_CONTROL_RUN_ID", "run-abc")
	t.Setenv("KAOS_CONTROL_RUN_SECRET", "super-secret-run-key")
	t.Setenv("KAOS_CONTROL_PROJECT", "demo")
	stdout.Reset()
	stderr.Reset()
	code = runWithIO(context.Background(), nil, strings.NewReader(pingIn), &stdout, &stderr, ts.Client())
	if code != cliclient.ExitOK {
		t.Fatalf("agent env exit=%d stderr=%s", code, stderr.String())
	}
	idx := len(gotAuth) - 1
	if gotAuth[idx] != "Bearer super-secret-run-key" || gotRunID[idx] != "run-abc" || gotPaths[idx] != "/api/p/demo/mcp" {
		t.Errorf("agent env headers mismatch: path=%q auth=%q runID=%q", gotPaths[idx], gotAuth[idx], gotRunID[idx])
	}
}

func TestMCPCmd_CWDProjectAutoDetection(t *testing.T) {
	projDir := t.TempDir()
	subDir := filepath.Join(projDir, "internal", "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir subDir: %v", err)
	}
	setupIsolatedHome(t, "auto-proj", projDir, "alice", "alice@example.com")

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(subDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	oldUser := currentUsername
	currentUsername = func() (string, error) { return "alice", nil }
	t.Cleanup(func() { currentUsername = oldUser })

	var capturedPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		capturedPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer ts.Close()
	t.Setenv("KAOS_CONTROL_SERVER", ts.URL)

	var stdout, stderr bytes.Buffer
	code := runWithIO(context.Background(), nil, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"), &stdout, &stderr, ts.Client())
	if code != cliclient.ExitOK {
		t.Fatalf("cwd auto-detect exit=%d stderr=%s", code, stderr.String())
	}
	if capturedPath != "/api/p/auto-proj/mcp" {
		t.Errorf("capturedPath = %q, want /api/p/auto-proj/mcp", capturedPath)
	}
}

func TestStdioBridge_FramingLargePayloadMalformedJSONAndSessionLifecycle(t *testing.T) {
	var mu sync.Mutex
	var seenSessHeaders []string
	var sawDelete bool
	var maxBodySeen int

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			if r.Header.Get(mcp.HeaderMCPSessionID) == "sess-123" {
				sawDelete = true
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) > maxBodySeen {
			maxBodySeen = len(body)
		}
		seenSessHeaders = append(seenSessHeaders, r.Header.Get(mcp.HeaderMCPSessionID))

		var req mcp.Request
		_ = json.Unmarshal(body, &req)
		if req.Method == "initialize" {
			w.Header().Set(mcp.HeaderMCPSessionID, "sess-123")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","serverInfo":{"name":"kaos-control","version":"1.0"}}}`))
			return
		}
		if req.IsNotification() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp, _ := json.Marshal(mcp.NewResponse(req.ID, map[string]any{"echo_bytes": len(body)}))
		_, _ = w.Write(resp)
	}))
	defer ts.Close()

	// Build a > 128 KiB JSON-RPC payload to verify expanded scanner buffer (10 MiB max).
	largeText := strings.Repeat("X", 150*1024)
	largeCall, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params":  map[string]any{"name": "create_idea", "arguments": map[string]any{"title": "Big", "body": largeText}},
	})

	input := strings.Join([]string{
		"", // blank line skipped
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, // 202 Accepted -> no stdout
		`{not valid json`,                                        // malformed -> -32700 on stdout
		string(largeCall),
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	code := RunStdioBridge(context.Background(), BridgeConfig{
		BaseURL:    ts.URL,
		MCPPath:    "/mcp",
		Auth:       mcpAuth{Bearer: "tok"},
		HTTPClient: ts.Client(),
		Stdin:      strings.NewReader(input),
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if code != cliclient.ExitOK {
		t.Fatalf("RunStdioBridge exit=%d stderr=%s", code, stderr.String())
	}

	// Verify stdout contains strictly 3 valid single-line JSON-RPC 2.0 responses (init, -32700, largeCall).
	outLines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(outLines) != 3 {
		t.Fatalf("expected 3 JSON-RPC response lines on stdout, got %d:\n%s", len(outLines), stdout.String())
	}
	for i, line := range outLines {
		var resp mcp.Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("stdout line %d is not valid JSON-RPC: %v (line=%q)", i, err, line)
		}
		if resp.JSONRPC != "2.0" {
			t.Errorf("line %d jsonrpc = %q, want 2.0", i, resp.JSONRPC)
		}
		if i == 1 && (resp.Error == nil || resp.Error.Code != mcp.ErrCodeParse) {
			t.Errorf("line 1 expected -32700 parse error, got %+v", resp)
		}
	}

	// Session ID captured from initialize must be propagated to subsequent POSTs and DELETEd on EOF.
	if len(seenSessHeaders) != 3 || seenSessHeaders[0] != "" || seenSessHeaders[1] != "sess-123" || seenSessHeaders[2] != "sess-123" {
		t.Errorf("unexpected Mcp-Session-Id propagation: %+v", seenSessHeaders)
	}
	if !sawDelete {
		t.Error("expected best-effort DELETE for sess-123 on EOF")
	}
	if maxBodySeen < 150*1024 {
		t.Errorf("large payload not forwarded intact: maxBodySeen=%d", maxBodySeen)
	}
}
