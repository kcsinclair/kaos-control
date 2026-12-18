// SPDX-License-Identifier: AGPL-3.0-or-later

package lintcmd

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
	"github.com/kaos-control/kaos-control/internal/lint"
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

func TestLintCmd(t *testing.T) {
	var (
		reportToReturn lint.Report
		denyFix        bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/lint":
			_ = json.NewEncoder(w).Encode(reportToReturn)
		case r.Method == http.MethodPost && r.URL.Path == "/api/p/demo/lint/fix":
			if denyFix {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "forbidden", "message": "role required: product-owner"}})
				return
			}
			_ = json.NewEncoder(w).Encode(reportToReturn)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Warnings only → exit 0
	reportToReturn = lint.Report{
		Project:      "demo",
		FilesScanned: 5,
		WarningCount: 1,
		Findings: []lint.Finding{
			{Rule: lint.RuleMisplacedArtifact, Severity: lint.SeverityWarning, Path: "lifecycle/ideas/x-2.md", Message: "misplaced", Fixable: true},
		},
	}
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("warnings-only exit = %d, want 0", code)
	}
	if !strings.Contains(stdout, "[WARNING]") || !strings.Contains(stdout, "misplaced-artifact") {
		t.Fatalf("unexpected stdout:\n%s", stdout)
	}

	// Unresolved ERROR → exit 1
	reportToReturn = lint.Report{
		Project:      "demo",
		FilesScanned: 5,
		ErrorCount:   1,
		Findings: []lint.Finding{
			{Rule: lint.RuleBrokenParent, Severity: lint.SeverityError, Path: "lifecycle/requirements/x-2.md", Message: "missing parent"},
		},
	}
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"--project", "demo", "--json"})
	})
	if code != cliclient.ExitOpFailed {
		t.Fatalf("error finding exit = %d, want 1", code)
	}
	var parsed lint.Report
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil || parsed.ErrorCount != 1 {
		t.Fatalf("invalid JSON output: %q (err=%v)", stdout, err)
	}

	// --fix forbidden → exit 4
	denyFix = true
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"--project", "demo", "--fix"})
	})
	if code != cliclient.ExitForbidden {
		t.Fatalf("403 --fix exit = %d, want 4", code)
	}
	denyFix = false

	// --fix clean → exit 0
	reportToReturn = lint.Report{
		Project:      "demo",
		FilesScanned: 5,
		Findings:     []lint.Finding{},
		FixesApplied: []lint.FixAction{{Rule: lint.RuleMisplacedArtifact, Path: "lifecycle/ideas/x-2.md", Action: "moved", Applied: true}},
	}
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"--project", "demo", "--fix"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "Fixes Applied:") {
		t.Fatalf("--fix clean got exit=%d stdout=%q", code, stdout)
	}
}
