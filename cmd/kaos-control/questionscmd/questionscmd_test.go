// SPDX-License-Identifier: AGPL-3.0-or-later

package questionscmd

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

func TestQuestionsList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/p/demo/artifacts" && r.URL.Query().Get("awaiting_answers") == "true":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"path":   "lifecycle/requirements/q-2.md",
						"title":  "Blocked Req",
						"status": "blocked",
						"assignees": []map[string]any{
							{"role": "product-owner", "who": "human"},
						},
					},
				},
			})
		case r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/q-2.md/open-questions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"questions": []map[string]any{
					{"index": 0, "text": "Use Postgres?", "answer": "No, SQLite."},
					{"index": 1, "text": "Target port?", "answer": ""},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Human output
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list exit = %d", code)
	}
	for _, want := range []string{"lifecycle/requirements/q-2.md", "1. [answered] Use Postgres?", "2. [open] Target port?"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("list output missing %q:\n%s", want, stdout)
		}
	}

	// JSON output with 1-based number alongside 0-based index
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"list", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("list --json exit = %d", code)
	}
	var entries []artifactQuestionsEntry
	if err := json.Unmarshal([]byte(stdout), &entries); err != nil || len(entries) != 1 || len(entries[0].Questions) != 2 {
		t.Fatalf("unexpected JSON: %v\n%s", err, stdout)
	}
	if entries[0].Questions[0].Number != 1 || entries[0].Questions[0].Index != 0 || entries[0].Questions[1].Number != 2 || entries[0].Questions[1].Index != 1 {
		t.Fatalf("unexpected numbering: %+v", entries[0].Questions)
	}
}

func TestQuestionsAnswer(t *testing.T) {
	var (
		gotPreview struct {
			Answers  map[string]string `json:"answers"`
			Complete bool              `json:"complete"`
		}
		gotPut struct {
			ExpectedSHA string `json:"expected_sha"`
			Body        string `json:"body"`
		}
		denyPreview bool
		questions   []map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/q-2.md":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"path":   "lifecycle/requirements/q-2.md",
					"status": "blocked",
					"frontmatter": map[string]any{
						"title":   "Blocked Req",
						"type":    "requirement",
						"status":  "blocked",
						"lineage": "q",
					},
				},
				"file_sha": "deadbeef1234",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/q-2.md/open-questions":
			_ = json.NewEncoder(w).Encode(map[string]any{"questions": questions})
		case r.Method == http.MethodPost && r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/q-2.md/open-questions/preview":
			if denyPreview {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "forbidden", "message": "role required: product-owner"}})
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&gotPreview)
			_ = json.NewEncoder(w).Encode(map[string]any{"body": "updated-body"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/p/demo/artifacts/lifecycle/requirements/q-2.md":
			_ = json.NewDecoder(r.Body).Decode(&gotPut)
			nextStatus := "blocked"
			if gotPreview.Complete {
				nextStatus = "draft"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"artifact": map[string]any{
					"path":   "lifecycle/requirements/q-2.md",
					"status": nextStatus,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupTestEnv(t, srv.URL)

	// Partial answer (1 of 2 answered → complete: false)
	questions = []map[string]any{
		{"index": 0, "text": "Q1?", "answer": ""},
		{"index": 1, "text": "Q2?", "answer": ""},
	}
	code, stdout, _ := captureOutput(t, func() int {
		return Run([]string{"answer", "lifecycle/requirements/q-2.md", "1", "Answer one", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("partial answer exit = %d", code)
	}
	if gotPreview.Answers["0"] != "Answer one" || gotPreview.Complete {
		t.Fatalf("unexpected partial preview req: %+v", gotPreview)
	}
	if gotPut.ExpectedSHA != "deadbeef1234" || gotPut.Body != "updated-body" {
		t.Fatalf("unexpected PUT req: %+v", gotPut)
	}
	if !strings.Contains(stdout, `"resolved": false`) {
		t.Fatalf("expected resolved:false in JSON, got %s", stdout)
	}

	// Final answer (Q1 already answered, now answering Q2 → complete: true, status: draft)
	questions = []map[string]any{
		{"index": 0, "text": "Q1?", "answer": "Answer one"},
		{"index": 1, "text": "Q2?", "answer": ""},
	}
	code, stdout, _ = captureOutput(t, func() int {
		return Run([]string{"answer", "lifecycle/requirements/q-2.md", "2", "Answer two", "--project", "demo", "--json"})
	})
	if code != cliclient.ExitOK {
		t.Fatalf("final answer exit = %d", code)
	}
	if gotPreview.Answers["1"] != "Answer two" || !gotPreview.Complete {
		t.Fatalf("unexpected final preview req: %+v", gotPreview)
	}
	if !strings.Contains(stdout, `"resolved": true`) || !strings.Contains(stdout, `"status": "draft"`) {
		t.Fatalf("expected resolved:true and status:draft in JSON, got %s", stdout)
	}

	// 403 on preview → exit 4
	denyPreview = true
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"answer", "lifecycle/requirements/q-2.md", "2", "Answer two", "--project", "demo"})
	})
	if code != cliclient.ExitForbidden {
		t.Fatalf("403 preview exit = %d, want 4", code)
	}
	denyPreview = false

	// Invalid index 0 → exit 2; out-of-range index 9 → exit 1
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"answer", "lifecycle/requirements/q-2.md", "0", "Nope", "--project", "demo"})
	})
	if code != cliclient.ExitUsage {
		t.Fatalf("index 0 exit = %d, want 2", code)
	}
	code, _, _ = captureOutput(t, func() int {
		return Run([]string{"answer", "lifecycle/requirements/q-2.md", "9", "Nope", "--project", "demo"})
	})
	if code != cliclient.ExitOpFailed {
		t.Fatalf("out-of-range index exit = %d, want 1", code)
	}
}
