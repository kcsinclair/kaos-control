// SPDX-License-Identifier: AGPL-3.0-or-later

package projectcmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

func setupTestEnv(t *testing.T, serverURL string) string {
	t.Helper()
	tmp := t.TempDir()
	xdg := filepath.Join(tmp, "xdg")
	cfgDir := filepath.Join(xdg, "kaos-control")
	projRegDir := filepath.Join(cfgDir, "projects")
	projDir := filepath.Join(tmp, "demo-repo")

	_ = os.MkdirAll(projRegDir, 0o755)
	_ = os.MkdirAll(filepath.Join(projDir, "lifecycle"), 0o755)
	_ = os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("server:\n  listen: 127.0.0.1:8080\nprojects_dir: "+projRegDir+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projRegDir, "demo.yaml"), []byte("name: demo\npath: "+projDir+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(projDir, "lifecycle", "config.yaml"), []byte("project: demo\nusers:\n  - email: po@test\n    roles: [product-owner]\n"), 0o644)

	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("KAOS_CONTROL_SERVER", serverURL)
	t.Setenv("KAOS_CONTROL_TOKEN", "test-tok")
	return tmp
}

func captureOutput(t *testing.T, fn func() int) (int, string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr
	code := fn()
	wOut.Close()
	wErr.Close()
	os.Stdout, os.Stderr = origOut, origErr
	var outBuf, errBuf bytes.Buffer
	_, _ = io.Copy(&outBuf, rOut)
	_, _ = io.Copy(&errBuf, rErr)
	rOut.Close()
	rErr.Close()
	return code, outBuf.String(), errBuf.String()
}

func TestProjectCommands(t *testing.T) {
	var (
		gotRegister map[string]any
		denyReload  bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"projects": []map[string]any{
					{"name": "demo", "path": "/tmp/demo", "status": "ready", "initialised": true},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects":
			_ = json.NewDecoder(r.Body).Decode(&gotRegister)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": gotRegister["name"], "status": "ready"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/p/demo/reload":
			if denyReload {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "forbidden", "message": "role required"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "project": "demo", "agents": 6, "reindexed": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tmp := setupTestEnv(t, srv.URL)

	// project list table & json
	code, stdout, _ := captureOutput(t, func() int { return Run([]string{"list"}) })
	if code != cliclient.ExitOK || !strings.Contains(stdout, "NAME") || !strings.Contains(stdout, "ready") {
		t.Fatalf("project list got (%d, %q)", code, stdout)
	}
	code, stdout, _ = captureOutput(t, func() int { return Run([]string{"list", "--json"}) })
	if code != cliclient.ExitOK || !strings.Contains(stdout, `"demo"`) {
		t.Fatalf("project list --json got (%d, %q)", code, stdout)
	}

	// project register
	newProj := filepath.Join(tmp, "my-new-proj")
	_ = os.MkdirAll(filepath.Join(newProj, "lifecycle"), 0o755)
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"register", newProj, "--name", "custom-id", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("project register exit = %d", code)
	}
	if gotRegister["name"] != "custom-id" || gotRegister["mode"] != "existing" || gotRegister["require_initialised"] != true {
		t.Fatalf("unexpected register payload: %+v", gotRegister)
	}
	if !strings.Contains(stdout, `"custom-id"`) {
		t.Fatalf("unexpected register stdout: %s", stdout)
	}

	// project reload ok & 403
	code, stdout, _ = captureOutput(t, func() int { return Run([]string{"reload", "demo"}) })
	if code != cliclient.ExitOK || !strings.Contains(stdout, "6 agents") {
		t.Fatalf("project reload got (%d, %q)", code, stdout)
	}
	denyReload = true
	code, _, _ = captureOutput(t, func() int { return Run([]string{"reload", "demo"}) })
	if code != cliclient.ExitForbidden {
		t.Fatalf("project reload 403 got exit %d, want 4", code)
	}
}
