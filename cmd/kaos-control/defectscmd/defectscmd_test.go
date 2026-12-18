// SPDX-License-Identifier: AGPL-3.0-or-later

package defectscmd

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

func setupTestEnv(t *testing.T, serverURL string) {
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

func TestDefectsListAndRaise(t *testing.T) {
	var (
		gotListQuery string
		gotCreate    map[string]any
		denyCreate   bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/artifacts":
			gotListQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"path":   "lifecycle/defects/bug-4-defect.md",
						"title":  "Login Bug",
						"status": "draft",
						"frontmatter": map[string]any{
							"priority": "high",
							"assignees": []map[string]any{
								{"role": "frontend-developer", "who": "agent"},
							},
						},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/agents/runs/run-abc":
			exitCode := 1
			_ = json.NewEncoder(w).Encode(map[string]any{
				"run": map[string]any{
					"run_id":      "run-abc",
					"agent_name":  "frontend-developer",
					"role":        "frontend-developer",
					"target_path": "lifecycle/frontend-plans/login-4-fe.md",
					"status":      "failed",
					"exit_code":   exitCode,
					"stderr_tail": "TypeScript compile error",
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/agents/runs/run-abc/result":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"is_error": true, "result": "vite build failed"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/agents/runs/run-abc/log":
			_, _ = w.Write([]byte("line 1\nline 2\nERROR: failed build\n"))
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/artifacts/lifecycle/frontend-plans/login-4-fe.md":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{"lineage": "login", "title": "Login FE Plan"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/p/demo/artifacts":
			if denyCreate {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "forbidden", "message": "forbidden"}})
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&gotCreate)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"path": "lifecycle/defects/login-5-defect.md"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// defects list
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo", "--status", "draft", "--severity", "high"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("defects list exit = %d", code)
	}
	if !strings.Contains(gotListQuery, "type=defect") || !strings.Contains(gotListQuery, "priority=high") {
		t.Fatalf("unexpected list query: %q", gotListQuery)
	}
	if !strings.Contains(stdout, "Login Bug") || !strings.Contains(stdout, "frontend-developer") {
		t.Fatalf("unexpected list output:\n%s", stdout)
	}

	// defects raise missing --from-run → exit 2
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"raise", "--project", "demo"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("missing --from-run exit = %d, want 2", code)
	}

	// defects raise success
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"raise", "--project", "demo", "--from-run", "run-abc", "--title", "FE build broke", "--severity", "critical", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("defects raise exit = %d", code)
	}
	if gotCreate["stage"] != "defects" || gotCreate["slug"] != "login" {
		t.Fatalf("unexpected create req: %+v", gotCreate)
	}
	fm := gotCreate["frontmatter"].(map[string]any)
	if fm["type"] != "defect" || fm["priority"] != "critical" || fm["parent"] != "lifecycle/frontend-plans/login-4-fe.md" {
		t.Fatalf("unexpected frontmatter: %+v", fm)
	}
	body := gotCreate["body"].(string)
	if !strings.Contains(body, "## Reproduction Steps") || !strings.Contains(body, "ERROR: failed build") {
		t.Fatalf("unexpected defect body:\n%s", body)
	}
	if !strings.Contains(stdout, "lifecycle/defects/login-5-defect.md") {
		t.Fatalf("unexpected stdout: %s", stdout)
	}

	// 403 → exit 4
	denyCreate = true
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"raise", "--project", "demo", "--from-run", "run-abc"})
	})
	if code != cliclient.ExitForbidden {
		t.Fatalf("403 raise exit = %d, want 4", code)
	}
}
