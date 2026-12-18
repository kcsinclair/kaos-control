// SPDX-License-Identifier: AGPL-3.0-or-later

package releasescmd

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
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

func setupShowTestEnv(t *testing.T, serverURL string) {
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

func captureShowOutput(t *testing.T, fn func() int) (int, string, string) {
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

func TestReleasesShow(t *testing.T) {
	origNow := nowFunc
	defer func() { nowFunc = origNow }()
	nowFunc = func() time.Time { return time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC) }

	endDate := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/demo/releases/KC-Release6":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"release": map[string]any{
					"id":          6,
					"name":        "KC-Release6",
					"slug":        "kc-release6",
					"status":      "active",
					"goal":        "First-class CLI",
					"description": "Ship CLI commands",
					"end_date":    endDate,
				},
			})
		case "/api/p/demo/releases/KC-Release6/artifacts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"path": "lifecycle/ideas/a.md", "type": "idea", "status": "done", "title": "A"},
					{"path": "lifecycle/ideas/b.md", "type": "idea", "status": "done", "title": "B"},
					{"path": "lifecycle/requirements/c-2.md", "type": "requirement", "status": "blocked", "title": "C Blocker"},
					{"path": "lifecycle/backend-plans/d-3-be.md", "type": "plan-backend", "status": "in-development", "title": "D"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupShowTestEnv(t, srv.URL)

	// Human output
	code, stdout, _ := captureShowOutput(t, func() int {
		return Run([]string{"show", "KC-Release6", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("releases show exit = %d", code)
	}
	for _, want := range []string{"KC-Release6", "5 days remaining", "2/4 done (50.0%)", "C Blocker"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("releases show output missing %q:\n%s", want, stdout)
		}
	}

	// JSON output
	code, stdout, _ = captureShowOutput(t, func() int {
		return Run([]string{"show", "--project", "demo", "KC-Release6", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("releases show --json exit = %d", code)
	}
	var out releaseShowOutput
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, stdout)
	}
	if out.DaysRemaining == nil || *out.DaysRemaining != 5 || out.TotalArtifacts != 4 || out.DoneArtifacts != 2 || out.CompletionPercent != 50.0 || len(out.Blockers) != 1 {
		t.Fatalf("unexpected releaseShowOutput: %+v", out)
	}

	// --help exits 0
	code, stdout, _ = captureShowOutput(t, func() int {
		return Run([]string{"--help"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "show") || !strings.Contains(stdout, "rehydrate") {
		t.Fatalf("releases --help got (%d, %q)", code, stdout)
	}
}
