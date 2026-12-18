// SPDX-License-Identifier: AGPL-3.0-or-later

package reportscmd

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
	"github.com/kaos-control/kaos-control/internal/reports"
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

func TestReportsUsage(t *testing.T) {
	var gotSince string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSince = r.URL.Query().Get("since")
		rep := reports.AgentUsageReport{
			Summary: reports.AgentUsageSummary{
				Overall: reports.AgentUsageAggregate{
					RunCount:          12,
					SuccessCount:      10,
					FailureCount:      2,
					TotalCostUSD:      14.5,
					TotalInputTokens:  1234567,
					TotalOutputTokens: 89012,
				},
				PerAgent: []reports.AgentUsageByAgent{
					{
						AgentName: "backend-developer",
						AgentUsageAggregate: reports.AgentUsageAggregate{
							RunCount: 12, SuccessCount: 10, FailureCount: 2,
							TotalCostUSD: 14.5, TotalInputTokens: 1234567, TotalOutputTokens: 89012,
						},
					},
				},
				PerModel: []reports.AgentUsageByModel{
					{
						Model: "claude-sonnet-4-6",
						AgentUsageAggregate: reports.AgentUsageAggregate{
							RunCount: 12, SuccessCount: 10, FailureCount: 2,
							TotalCostUSD: 14.5, TotalInputTokens: 1234567, TotalOutputTokens: 89012,
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(rep)
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Default (both tables, default --since 7d)
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"usage", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("usage exit = %d", code)
	}
	if gotSince != "7d" {
		t.Fatalf("default since = %q, want 7d", gotSince)
	}
	for _, want := range []string{"$14.50", "1,234,567", "89,012", "By Agent:", "By Model:", "backend-developer", "claude-sonnet-4-6"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("usage output missing %q:\n%s", want, stdout)
		}
	}

	// --by-agent only with --since 24h
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"usage", "--project", "demo", "--since", "24h", "--by-agent"})
	})
	if code != cliclient.ExitOK || gotSince != "24h" {
		t.Fatalf("--by-agent exit=%d since=%q", code, gotSince)
	}
	if !strings.Contains(stdout, "By Agent:") || strings.Contains(stdout, "By Model:") {
		t.Fatalf("expected only By Agent table:\n%s", stdout)
	}

	// --by-model only
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"usage", "--project", "demo", "--by-model"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "By Model:") || strings.Contains(stdout, "By Agent:") {
		t.Fatalf("expected only By Model table:\n%s", stdout)
	}

	// --json
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"usage", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("--json exit = %d", code)
	}
	var raw reports.AgentUsageReport
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil || raw.Summary.Overall.RunCount != 12 {
		t.Fatalf("invalid JSON output: %v\n%s", err, stdout)
	}
}
