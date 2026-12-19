// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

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

func setupTestEnv(t *testing.T, serverURL string) string {
	t.Helper()
	tmp := t.TempDir()
	xdg := filepath.Join(tmp, "xdg")
	cfgDir := filepath.Join(xdg, "kaos-control")
	projRegDir := filepath.Join(cfgDir, "projects")
	projDir := filepath.Join(tmp, "demo-repo")

	if err := os.MkdirAll(projRegDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "lifecycle"), 0o755); err != nil {
		t.Fatal(err)
	}
	appYAML := "server:\n  listen: 127.0.0.1:8080\nprojects_dir: " + projRegDir + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(appYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	regYAML := "name: demo\npath: " + projDir + "\n"
	if err := os.WriteFile(filepath.Join(projRegDir, "demo.yaml"), []byte(regYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	projYAML := "project: demo\nusers:\n  - email: po@test\n    roles: [product-owner]\n"
	if err := os.WriteFile(filepath.Join(projDir, "lifecycle", "config.yaml"), []byte(projYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("KAOS_CONTROL_SERVER", serverURL)
	t.Setenv("KAOS_CONTROL_TOKEN", "test-tok")
	return tmp
}

func captureOutput(t *testing.T, fn func() int) (int, string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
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

func TestQueueHelpAndUnknownSubcommand(t *testing.T) {
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"--help"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, "status") || !strings.Contains(stdout, "resume") {
		t.Fatalf("queue --help got (%d, %q)", code, stdout)
	}

	for _, sub := range []string{"status", "list", "add", "cancel", "pause", "resume"} {
		code, _, stderr := captureOutput(t, func() int {
			return Run([]string{sub, "--help"})
		})
		if code != cliclient.ExitOK || !strings.Contains(stderr, "Usage:") {
			t.Errorf("queue %s --help got (%d, %q)", sub, code, stderr)
		}
	}

	code, _, stderr := captureOutput(t, func() int {
		return Run([]string{"bogus"})
	})
	if code != cliclient.ExitUsage || !strings.Contains(stderr, "unknown queue subcommand") {
		t.Fatalf("unknown subcommand got (%d, %q)", code, stderr)
	}

	code, _, _ = captureOutput(t, func() int { return Run(nil) })
	if code != cliclient.ExitUsage {
		t.Fatalf("empty args got %d, want %d", code, cliclient.ExitUsage)
	}
}

func TestQueueStatus(t *testing.T) {
	pausedUntil := time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339)
	started := time.Now().Add(-90 * time.Second).UTC().Format(time.RFC3339)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/queue" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"paused":       true,
			"pause_reason": "rate_limit",
			"paused_until": pausedUntil,
			"running": map[string]any{
				"id":            "job-run-1",
				"project":       "demo",
				"agent_name":    "backend-developer",
				"artifact_path": "lifecycle/backend-plans/x-3-be.md",
				"state":         "running",
				"started_at":    started,
			},
			"pending": []map[string]any{
				{"id": "p1", "project": "demo"},
				{"id": "p2", "project": "other"},
			},
			"recent": []any{},
		})
	}))
	defer srv.Close()
	tmp := setupTestEnv(t, srv.URL)

	// Human output with explicit --project shows scoped count.
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"status", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("status exit = %d", code)
	}
	for _, want := range []string{"Paused", "rate_limit", "job-run-1", "backend-developer", "2 (1 in demo)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status output missing %q:\n%s", want, stdout)
		}
	}

	// JSON output outside any registered project succeeds cleanly.
	origWD, _ := os.Getwd()
	defer func() { _ = os.Chdir(origWD) }()
	outside := filepath.Join(tmp, "outside")
	_ = os.MkdirAll(outside, 0o755)
	_ = os.Chdir(outside)

	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"status", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("status --json outside project exit = %d", code)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("status --json invalid JSON: %v\n%s", err, stdout)
	}
	if parsed["paused"] != true || parsed["pause_reason"] != "rate_limit" {
		t.Errorf("unexpected status JSON: %+v", parsed)
	}
}

func TestQueueList(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/queue/jobs" {
			http.NotFound(w, r)
			return
		}
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jobs": []map[string]any{
				{
					"id":            "j1",
					"position":      1,
					"project":       "demo",
					"agent_name":    "backend-developer",
					"artifact_path": "lifecycle/backend-plans/a-3-be.md",
					"state":         "pending",
					"reason":        "",
					"enqueued_at":   "2026-12-16T08:35:10Z",
				},
			},
		})
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Table mode with filters.
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo", "--state", "pending", "--limit", "5"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list exit = %d", code)
	}
	if !strings.Contains(gotQuery, "project=demo") || !strings.Contains(gotQuery, "state=pending") || !strings.Contains(gotQuery, "limit=5") {
		t.Fatalf("unexpected query: %q", gotQuery)
	}
	for _, want := range []string{"ID", "Pos", "Project", "Agent", "Artifact", "State", "j1", "backend-developer"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("list output missing %q:\n%s", want, stdout)
		}
	}

	// Omitting --project sends no project filter.
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"list", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list --json exit = %d", code)
	}
	if strings.Contains(gotQuery, "project=") {
		t.Errorf("expected no project param when --project omitted, got %q", gotQuery)
	}
	var jobs []map[string]any
	if err := json.Unmarshal([]byte(stdout), &jobs); err != nil || len(jobs) != 1 || jobs[0]["id"] != "j1" {
		t.Fatalf("unexpected JSON output: %q (err=%v)", stdout, err)
	}

	// Invalid --state -> exit 2.
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"list", "--state", "bogus"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("invalid --state exit = %d, want %d", code, cliclient.ExitUsage)
	}

	// Negative --limit -> exit 2.
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"list", "--limit", "-1"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("negative --limit exit = %d, want %d", code, cliclient.ExitUsage)
	}
}

func TestQueueAdd_TypeMappingAndErrors(t *testing.T) {
	typeCases := []struct {
		artType   string
		wantAgent string
	}{
		{"idea", "requirements-analyst"},
		{"ticket", "planning-analyst"},
		{"requirement", "planning-analyst"},
		{"plan-backend", "backend-developer"},
		{"plan-frontend", "frontend-developer"},
		{"plan-test", "test-developer"},
		{"test", "qa"},
		{"doc", "tech-writer"},
	}

	for _, tc := range typeCases {
		t.Run("type_"+tc.artType, func(t *testing.T) {
			var gotBody map[string]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/p/demo/artifacts/"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"artifact": map[string]any{
							"type":        tc.artType,
							"frontmatter": map[string]any{"type": tc.artType},
						},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/api/queue":
					_ = json.NewDecoder(r.Body).Decode(&gotBody)
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "job-123", "position": 4})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			setupTestEnv(t, srv.URL)

			code, stdout, _ := captureOutput(t, func() int {
				return Run([]string{"add", "lifecycle/x/item.md", "--project", "demo"})
			})
			if code != cliclient.ExitOK {
				t.Fatalf("exit = %d", code)
			}
			if gotBody["agent"] != tc.wantAgent {
				t.Errorf("agent = %q, want %q", gotBody["agent"], tc.wantAgent)
			}
			if !strings.Contains(stdout, "job-123") || !strings.Contains(stdout, "position 4") {
				t.Errorf("unexpected stdout: %q", stdout)
			}
		})
	}

	t.Run("defect_assignee_lookup", func(t *testing.T) {
		var gotBody map[string]string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/p/demo/artifacts/"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"artifact": map[string]any{
						"type": "defect",
						"frontmatter": map[string]any{
							"type":      "defect",
							"assignees": []map[string]any{{"role": "frontend-developer", "who": "agent"}},
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/agents":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"agents": []map[string]any{
						{"name": "backend-developer", "roles": []string{"backend-developer"}},
						{"name": "fe-coder", "roles": []string{"frontend-developer"}},
					},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/queue":
				_ = json.NewDecoder(r.Body).Decode(&gotBody)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "job-def", "position": 2})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		setupTestEnv(t, srv.URL)

		code, stdout, _ := captureOutput(t, func() int {
			return Run([]string{"add", "lifecycle/defects/bug.md", "--project", "demo", "--json"})
		})
		if code != cliclient.ExitOK {
			t.Fatalf("defect add exit = %d", code)
		}
		if gotBody["agent"] != "fe-coder" {
			t.Errorf("defect resolved agent = %q, want fe-coder", gotBody["agent"])
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(stdout), &out); err != nil || out["id"] != "job-def" {
			t.Errorf("unexpected JSON output: %q", stdout)
		}
	})

	t.Run("unmapped_type_prompts_agent_flag", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{"type": "sprint"},
			})
		}))
		defer srv.Close()
		setupTestEnv(t, srv.URL)

		code, _, stderr := captureOutput(t, func() int {
			return Run([]string{"add", "lifecycle/sprints/s1.md", "--project", "demo"})
		})
		if code != cliclient.ExitOpFailed || !strings.Contains(stderr, "--agent") {
			t.Fatalf("unmapped type got (%d, %q)", code, stderr)
		}
	})

	t.Run("duplicate_409_and_forbidden_403_and_unauthorized_401", func(t *testing.T) {
		statusToReturn := http.StatusConflict
		respBody := `{"error":{"code":"duplicate","message":"an active job for this artifact already exists"}}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(statusToReturn)
			_, _ = w.Write([]byte(respBody))
		}))
		defer srv.Close()
		setupTestEnv(t, srv.URL)

		// 409 duplicate
		code, _, stderr := captureOutput(t, func() int {
			return Run([]string{"add", "lifecycle/ideas/a.md", "--project", "demo", "--agent", "requirements-analyst"})
		})
		if code != cliclient.ExitOpFailed || !strings.Contains(stderr, "active job") {
			t.Fatalf("409 got (%d, %q)", code, stderr)
		}

		// 403 forbidden -> exit 4 with required role
		statusToReturn = http.StatusForbidden
		respBody = `{"error":{"code":"forbidden","message":"role required: product-owner,analyst"}}`
		code, _, stderr = captureOutput(t, func() int {
			return Run([]string{"add", "lifecycle/ideas/a.md", "--project", "demo", "--agent", "requirements-analyst"})
		})
		if code != cliclient.ExitForbidden || !strings.Contains(stderr, "role required: product-owner,analyst") {
			t.Fatalf("403 got (%d, %q)", code, stderr)
		}

		// 401 unauthorized -> exit 3
		statusToReturn = http.StatusUnauthorized
		respBody = `{"error":{"code":"unauthorized","message":"bad token"}}`
		code, _, _ = captureOutput(t, func() int {
			return Run([]string{"add", "lifecycle/ideas/a.md", "--project", "demo", "--agent", "requirements-analyst"})
		})
		if code != cliclient.ExitIdentityUnresolved {
			t.Fatalf("401 got %d, want %d", code, cliclient.ExitIdentityUnresolved)
		}

		// Missing arg -> exit 2
		code, _, _ = captureOutput(t, func() int {
			return Run([]string{"add", "--project", "demo"})
		})
		if code != cliclient.ExitUsage {
			t.Fatalf("missing arg got %d, want %d", code, cliclient.ExitUsage)
		}
	})
}

func TestQueueCancelPauseResume(t *testing.T) {
	var lastMethod, lastPath string
	var lastBody map[string]string
	nextStatus := http.StatusNoContent
	nextBody := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.WriteHeader(nextStatus)
		if nextBody != "" {
			_, _ = w.Write([]byte(nextBody))
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// cancel 204
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"cancel", "job-42"})
	})
	if code != cliclient.ExitOK || lastMethod != http.MethodDelete || lastPath != "/api/queue/job-42" || !strings.Contains(stdout, "job-42") {
		t.Fatalf("cancel 204 got (%d, %s %s, %q)", code, lastMethod, lastPath, stdout)
	}

	// cancel --json
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"cancel", "job-42", "--json"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, `"cancelled": true`) {
		t.Fatalf("cancel --json got (%d, %q)", code, stdout)
	}

	// cancel 409 running suggests agents kill
	nextStatus = http.StatusConflict
	nextBody = `{"error":{"code":"running","message":"cannot cancel a running job"}}`
	code, _, stderr := captureOutput(t, func() int {
		return Run([]string{"cancel", "job-run"})
	})
	if code != cliclient.ExitOpFailed || !strings.Contains(stderr, "kaos-control agents kill <run-id>") {
		t.Fatalf("cancel 409 got (%d, %q)", code, stderr)
	}

	// cancel 404
	nextStatus = http.StatusNotFound
	nextBody = `{"error":{"code":"not_found","message":"queue job not found"}}`
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"cancel", "missing"})
	})
	if code != cliclient.ExitOpFailed {
		t.Fatalf("cancel 404 got %d", code)
	}

	// pause with custom reason
	nextStatus = http.StatusNoContent
	nextBody = ""
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"pause", "--reason", "maintenance"})
	})
	if code != cliclient.ExitOK || lastPath != "/api/queue/pause" || lastBody["reason"] != "maintenance" || !strings.Contains(stdout, "maintenance") {
		t.Fatalf("pause got (%d, %s, body=%v, out=%q)", code, lastPath, lastBody, stdout)
	}

	// pause --json default reason
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"pause", "--json"})
	})
	if code != cliclient.ExitOK || !strings.Contains(stdout, `"reason": "manual"`) {
		t.Fatalf("pause --json got (%d, %q)", code, stdout)
	}

	// pause 403 -> exit 4
	nextStatus = http.StatusForbidden
	nextBody = `{"error":{"code":"forbidden","message":"role required: product-owner,devops"}}`
	code, _, stderr = captureOutput(t, func() int {
		return Run([]string{"pause"})
	})
	if code != cliclient.ExitForbidden || !strings.Contains(stderr, "product-owner,devops") {
		t.Fatalf("pause 403 got (%d, %q)", code, stderr)
	}

	// resume 204
	nextStatus = http.StatusNoContent
	nextBody = ""
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"resume", "--json"})
	})
	if code != cliclient.ExitOK || lastPath != "/api/queue/resume" || !strings.Contains(stdout, `"resumed": true`) {
		t.Fatalf("resume --json got (%d, %s, %q)", code, lastPath, stdout)
	}

	// resume 403 -> exit 4
	nextStatus = http.StatusForbidden
	nextBody = `{"error":{"code":"forbidden","message":"role required: product-owner,devops"}}`
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"resume"})
	})
	if code != cliclient.ExitForbidden {
		t.Fatalf("resume 403 got %d, want %d", code, cliclient.ExitForbidden)
	}
}
