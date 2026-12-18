// SPDX-License-Identifier: AGPL-3.0-or-later

package artifactscmd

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

func setupTestEnv(t *testing.T, serverURL string) {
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

func TestArtifactsList(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{
					"path":    "lifecycle/ideas/foo.md",
					"type":    "idea",
					"status":  "draft",
					"lineage": "foo",
					"title":   "Foo Idea",
					"frontmatter": map[string]any{
						"priority": "high",
						"release":  "KC-Release6",
					},
				},
			},
		})
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Table mode with filters
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo", "--type", "idea", "--status", "draft", "--release", "KC-Release6", "--lineage", "foo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list exit = %d, want 0", code)
	}
	if !strings.Contains(gotQuery, "type=idea") || !strings.Contains(gotQuery, "status=draft") || !strings.Contains(gotQuery, "limit=0") {
		t.Fatalf("unexpected query: %q", gotQuery)
	}
	if !strings.Contains(stdout, "PATH") || !strings.Contains(stdout, "lifecycle/ideas/foo.md") || !strings.Contains(stdout, "KC-Release6") {
		t.Fatalf("unexpected table output:\n%s", stdout)
	}

	// JSON mode
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list --json exit = %d", code)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(stdout), &items); err != nil || len(items) != 1 {
		t.Fatalf("invalid JSON array output: %q (err=%v)", stdout, err)
	}
}

func TestArtifactsShow(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/foo-2.md":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"path":    "lifecycle/requirements/foo-2.md",
					"type":    "requirement",
					"status":  "planning",
					"lineage": "foo",
					"index":   2,
					"title":   "Foo Req",
					"frontmatter": map[string]any{
						"title":   "Foo Req",
						"type":    "requirement",
						"status":  "planning",
						"lineage": "foo",
						"parent":  "lifecycle/ideas/foo.md",
						"labels":  []string{"cli"},
					},
				},
			})
		case r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/foo-2.md/history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"commits": []map[string]any{
					{"sha": "abcdef123456", "author": "keith", "message": "init req", "when": now},
				},
			})
		case r.URL.Path == "/api/p/demo/agents/runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runs": []map[string]any{
					{"run_id": "run-1", "agent_name": "planning-analyst", "role": "analyst", "status": "done", "started_at": now},
				},
			})
		case r.URL.Path == "/api/p/demo/artifacts" && r.URL.Query().Get("lineage") == "foo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"path": "lifecycle/ideas/foo.md", "index": 0, "type": "idea", "status": "done", "title": "Foo Idea", "frontmatter": map[string]any{}},
					{"path": "lifecycle/requirements/foo-2.md", "index": 2, "type": "requirement", "status": "planning", "title": "Foo Req", "frontmatter": map[string]any{"parent": "lifecycle/ideas/foo.md"}},
					{"path": "lifecycle/backend-plans/foo-3-be.md", "index": 3, "type": "plan-backend", "status": "draft", "title": "Foo BE", "frontmatter": map[string]any{"parent": "lifecycle/requirements/foo-2.md"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Trailing --json flag
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"show", "lifecycle/requirements/foo-2.md", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("show --json exit = %d", code)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, stdout)
	}
	children, ok := payload["children"].([]any)
	if !ok || len(children) != 1 {
		t.Fatalf("expected 1 child, got %#v", payload["children"])
	}

	// Human output
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"show", "--project", "demo", "lifecycle/requirements/foo-2.md"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("show human exit = %d", code)
	}
	for _, want := range []string{"Foo Req", "lifecycle/ideas/foo.md", "lifecycle/backend-plans/foo-3-be.md", "planning-analyst", "abcdef12"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("show human output missing %q:\n%s", want, stdout)
		}
	}
}

func TestArtifactsLineage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lineage") == "empty" {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"path": "lifecycle/backend-plans/foo-3-be.md", "index": 3, "type": "plan-backend", "status": "draft", "title": "BE"},
				{"path": "lifecycle/ideas/foo.md", "index": 0, "type": "idea", "status": "done", "title": "Idea"},
				{"path": "lifecycle/requirements/foo-2.md", "index": 2, "type": "requirement", "status": "planning", "title": "Req"},
			},
		})
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"lineage", "foo", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("lineage exit = %d", code)
	}
	var items []struct {
		Index int `json:"index"`
	}
	if err := json.Unmarshal([]byte(stdout), &items); err != nil || len(items) != 3 {
		t.Fatalf("lineage JSON decode failed: %v %s", err, stdout)
	}
	if items[0].Index != 0 || items[1].Index != 2 || items[2].Index != 3 {
		t.Fatalf("expected chronological index sort [0,2,3], got %+v", items)
	}

	// Empty lineage exits 1
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"lineage", "empty", "--project", "demo"})
	})
	if code != cliclient.ExitOpFailed {
		t.Fatalf("empty lineage exit = %d, want 1", code)
	}
}

func TestArtifactsStatus(t *testing.T) {
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		switch gotBody["to"] {
		case "approved":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"path":   "lifecycle/ideas/foo.md",
					"status": "approved",
					"title":  "Foo",
				},
			})
		case "in-development":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":   map[string]any{"code": "gate_not_ready", "message": "required plans are not yet approved"},
				"missing": []string{"plan-backend", "plan-test"},
			})
		case "done":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":           map[string]any{"code": "forbidden", "message": "role cannot transition"},
				"allowed_targets": []string{"approved"},
			})
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Success with trailing --note and --json
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"status", "lifecycle/ideas/foo.md", "approved", "--note", "ship it", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("status approved exit = %d", code)
	}
	if gotBody["to"] != "approved" || gotBody["comment"] != "ship it" {
		t.Fatalf("unexpected transition payload: %+v", gotBody)
	}
	if !strings.Contains(stdout, `"approved"`) {
		t.Fatalf("unexpected stdout: %s", stdout)
	}

	// 409 gate_not_ready → exit 4
	code, _, stderr := captureOutput(t, func() int {
		return Run([]string{"status", "lifecycle/ideas/foo.md", "in-development", "--project", "demo"})
	})
	if code != cliclient.ExitForbidden {
		t.Fatalf("gate_not_ready exit = %d, want 4", code)
	}
	if !strings.Contains(stderr, "plan-backend") {
		t.Fatalf("expected missing plans on stderr, got %q", stderr)
	}

	// 403 forbidden → exit 4
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"status", "lifecycle/ideas/foo.md", "done", "--project", "demo"})
	})
	if code != cliclient.ExitForbidden {
		t.Fatalf("forbidden exit = %d, want 4", code)
	}

	// Missing positional arg → exit 2
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"status", "lifecycle/ideas/foo.md", "--project", "demo"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("missing arg exit = %d, want 2", code)
	}
}
