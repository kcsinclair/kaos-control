// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/config"
)

func TestReorderArgsAndParseFlags(t *testing.T) {
	t.Run("trailing flags after positionals", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var cf CommonFlags
		RegisterCommonFlags(fs, &cf)
		note := fs.String("note", "", "note")

		code, ok := ParseFlags(fs, []string{"lifecycle/ideas/foo.md", "approved", "--note", "looks good", "--json", "--project=demo"})
		if !ok || code != ExitOK {
			t.Fatalf("ParseFlags got (%d, %v), want (%d, true)", code, ok, ExitOK)
		}
		if !cf.JSON || cf.Project != "demo" || *note != "looks good" {
			t.Fatalf("unexpected flags: cf=%+v note=%q", cf, *note)
		}
		wantArgs := []string{"lifecycle/ideas/foo.md", "approved"}
		if got := fs.Args(); len(got) != len(wantArgs) || got[0] != wantArgs[0] || got[1] != wantArgs[1] {
			t.Fatalf("fs.Args() = %v, want %v", got, wantArgs)
		}
	})

	t.Run("honours double dash separator", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		var cf CommonFlags
		RegisterCommonFlags(fs, &cf)

		code, ok := ParseFlags(fs, []string{"pos1", "--json", "--", "--not-a-flag", "-x"})
		if !ok || code != ExitOK {
			t.Fatalf("ParseFlags got (%d, %v), want (%d, true)", code, ok, ExitOK)
		}
		if !cf.JSON {
			t.Fatal("expected --json true")
		}
		wantArgs := []string{"pos1", "--not-a-flag", "-x"}
		got := fs.Args()
		if len(got) != len(wantArgs) {
			t.Fatalf("fs.Args() = %v, want %v", got, wantArgs)
		}
		for i := range wantArgs {
			if got[i] != wantArgs[i] {
				t.Fatalf("fs.Args()[%d] = %q, want %q", i, got[i], wantArgs[i])
			}
		}
	})

	t.Run("help returns ExitOK and ok=false", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		code, ok := ParseFlags(fs, []string{"some-pos", "--help"})
		if ok || code != ExitOK {
			t.Fatalf("ParseFlags(--help) got (%d, %v), want (%d, false)", code, ok, ExitOK)
		}
	})

	t.Run("unknown flag after positional returns ExitUsage", func(t *testing.T) {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		code, ok := ParseFlags(fs, []string{"some-pos", "--bogus"})
		if ok || code != ExitUsage {
			t.Fatalf("ParseFlags(--bogus) got (%d, %v), want (%d, false)", code, ok, ExitUsage)
		}
	})
}

func TestResolveIdentityPrecedence(t *testing.T) {
	origUserFn := currentUsername
	defer func() { currentUsername = origUserFn }()
	currentUsername = func() (string, error) { return "alice-os", nil }

	proj := &config.Project{
		Users: []config.UserBinding{
			{Email: "alice@example.com", LinuxUser: "alice-os"},
		},
	}

	// 1. --token wins over KAOS_CONTROL_TOKEN and --as
	t.Setenv("KAOS_CONTROL_TOKEN", "env-secret-tok")
	auth, code := ResolveIdentity(CommonFlags{Token: "flag-secret-tok", AsEmail: "as@example.com"}, proj)
	if code != ExitOK || auth.Bearer != "flag-secret-tok" || auth.LocalEmail != "" {
		t.Fatalf("precedence 1 got (%+v, %d)", auth, code)
	}
	if strings.Contains(auth.String(), "flag-secret-tok") {
		t.Fatalf("AuthMode.String leaked token: %q", auth.String())
	}

	// 2. KAOS_CONTROL_TOKEN wins over --as
	auth, code = ResolveIdentity(CommonFlags{AsEmail: "as@example.com"}, proj)
	if code != ExitOK || auth.Bearer != "env-secret-tok" || auth.LocalEmail != "" {
		t.Fatalf("precedence 2 got (%+v, %d)", auth, code)
	}

	// 3. --as wins over linux_user
	t.Setenv("KAOS_CONTROL_TOKEN", "")
	auth, code = ResolveIdentity(CommonFlags{AsEmail: "as@example.com"}, proj)
	if code != ExitOK || auth.Bearer != "" || auth.LocalEmail != "as@example.com" {
		t.Fatalf("precedence 3 got (%+v, %d)", auth, code)
	}

	// 4. linux_user fallback
	auth, code = ResolveIdentity(CommonFlags{}, proj)
	if code != ExitOK || auth.LocalEmail != "alice@example.com" {
		t.Fatalf("precedence 4 got (%+v, %d)", auth, code)
	}

	// 5. unresolved linux_user → ExitIdentityUnresolved (3)
	currentUsername = func() (string, error) { return "unmapped-user", nil }
	_, code = ResolveIdentity(CommonFlags{}, proj)
	if code != ExitIdentityUnresolved {
		t.Fatalf("unmapped user got exit %d, want %d", code, ExitIdentityUnresolved)
	}
}

func writeTestProject(t *testing.T, dir, email, linuxUser string) {
	t.Helper()
	lcDir := filepath.Join(dir, "lifecycle")
	if err := os.MkdirAll(lcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "project: test\nusers:\n  - email: " + email + "\n    linux_user: " + linuxUser + "\n    roles: [product-owner]\n"
	if err := os.WriteFile(filepath.Join(lcDir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeRegistryEntry(t *testing.T, projectsDir, name, projPath string) {
	t.Helper()
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "name: " + name + "\npath: " + projPath + "\n"
	if err := os.WriteFile(filepath.Join(projectsDir, name+".yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveAppIdentity(t *testing.T) {
	origUserFn := currentUsername
	defer func() { currentUsername = origUserFn }()
	currentUsername = func() (string, error) { return "bob", nil }
	t.Setenv("KAOS_CONTROL_TOKEN", "")

	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "p1")
	writeTestProject(t, projDir, "bob@example.com", "bob")
	regDir := filepath.Join(tmp, "projects")
	writeRegistryEntry(t, regDir, "p1", projDir)

	appCfg := &config.App{ProjectsDir: regDir}

	// From hint path
	auth, code := ResolveAppIdentity(CommonFlags{}, appCfg, projDir)
	if code != ExitOK || auth.LocalEmail != "bob@example.com" {
		t.Fatalf("hint resolution got (%+v, %d)", auth, code)
	}

	// From registry scan
	auth, code = ResolveAppIdentity(CommonFlags{}, appCfg, "")
	if code != ExitOK || auth.LocalEmail != "bob@example.com" {
		t.Fatalf("registry scan got (%+v, %d)", auth, code)
	}

	// Ambiguous across two projects with different emails
	proj2Dir := filepath.Join(tmp, "p2")
	writeTestProject(t, proj2Dir, "bob2@example.com", "bob")
	writeRegistryEntry(t, regDir, "p2", proj2Dir)
	_, code = ResolveAppIdentity(CommonFlags{}, appCfg, "")
	if code != ExitIdentityUnresolved {
		t.Fatalf("ambiguous registry got exit %d, want %d", code, ExitIdentityUnresolved)
	}
}

func TestSelectProject(t *testing.T) {
	tmp := t.TempDir()
	regDir := filepath.Join(tmp, "projects")
	p1 := filepath.Join(tmp, "alpha")
	p2 := filepath.Join(tmp, "beta")
	writeTestProject(t, p1, "a@example.com", "a")
	writeTestProject(t, p2, "b@example.com", "b")
	writeRegistryEntry(t, regDir, "alpha", p1)
	writeRegistryEntry(t, regDir, "beta", p2)

	appCfg := &config.App{ProjectsDir: regDir}
	t.Setenv("KAOS_CONTROL_SERVER", "")

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	// Explicit --project
	entry, proj, code := SelectProject(CommonFlags{Project: "beta"}, appCfg)
	if code != ExitOK || entry.Name != "beta" || proj == nil {
		t.Fatalf("explicit --project got (%v, %v, %d)", entry, proj, code)
	}

	// Infer from nested subdirectory of alpha
	subDir := filepath.Join(p1, "sub", "dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(subDir); err != nil {
		t.Fatal(err)
	}
	entry, _, code = SelectProject(CommonFlags{}, appCfg)
	if code != ExitOK || entry.Name != "alpha" {
		t.Fatalf("cwd inference got (%v, %d)", entry, code)
	}

	// .kaos-control.yaml overrides cwd directory name
	dotDir := filepath.Join(tmp, "workspace", "nested")
	if err := os.MkdirAll(dotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "workspace", ".kaos-control.yaml"), []byte("project: beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dotDir); err != nil {
		t.Fatal(err)
	}
	entry, _, code = SelectProject(CommonFlags{}, appCfg)
	if code != ExitOK || entry.Name != "beta" {
		t.Fatalf(".kaos-control.yaml inference got (%v, %d)", entry, code)
	}

	// Unregistered cwd fails with ExitOpFailed
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(outside); err != nil {
		t.Fatal(err)
	}
	_, _, code = SelectProject(CommonFlags{}, appCfg)
	if code != ExitOpFailed {
		t.Fatalf("unregistered cwd got exit %d, want %d", code, ExitOpFailed)
	}

	// Ambiguous nested project roots fail with ExitOpFailed
	nestedProj := filepath.Join(p1, "nested-proj")
	writeTestProject(t, nestedProj, "n@example.com", "n")
	writeRegistryEntry(t, regDir, "nested", nestedProj)
	if err := os.Chdir(nestedProj); err != nil {
		t.Fatal(err)
	}
	_, _, code = SelectProject(CommonFlags{}, appCfg)
	if code != ExitOpFailed {
		t.Fatalf("ambiguous cwd got exit %d, want %d", code, ExitOpFailed)
	}

	// GET /api/projects fallback when local registry is empty
	remoteProj := filepath.Join(tmp, "remote-local")
	writeTestProject(t, remoteProj, "r@example.com", "r")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"projects": []map[string]any{
				{"name": "remote-proj", "path": remoteProj},
			},
		})
	}))
	defer srv.Close()

	t.Setenv("KAOS_CONTROL_SERVER", srv.URL)
	emptyReg := filepath.Join(tmp, "empty-projects")
	if err := os.MkdirAll(emptyReg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(remoteProj); err != nil {
		t.Fatal(err)
	}
	entry, _, code = SelectProject(CommonFlags{Token: "tok"}, &config.App{ProjectsDir: emptyReg})
	if code != ExitOK || entry.Name != "remote-proj" {
		t.Fatalf("remote fallback got (%v, %d)", entry, code)
	}
}

func TestClientErrorMappingAndHeaders(t *testing.T) {
	const secretTok = "super-secret-bearer-token-12345"

	var lastAuth, lastLocal string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastLocal = r.Header.Get("X-Kaos-Local-User")
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/401":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
		case "/403":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"role required"},"allowed_targets":["draft","rejected"]}`))
		case "/409-gate":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"gate_not_ready","message":"required plans are not yet approved"},"missing":["plan-backend","plan-test"]}`))
		case "/409-other":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"conflict","message":"modified concurrently"}}`))
		case "/500-flat":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"internal","message":"boom"}`))
		}
	}))
	defer srv.Close()

	// Wildcard listen address rewrite check
	t.Setenv("KAOS_CONTROL_SERVER", "")
	cWild := New(&config.App{Server: config.ServerConfig{Listen: "0.0.0.0:9999"}}, AuthMode{})
	if cWild.BaseURL() != "http://127.0.0.1:9999" {
		t.Fatalf("wildcard BaseURL = %q, want http://127.0.0.1:9999", cWild.BaseURL())
	}

	var stderr bytes.Buffer
	c := NewWithBaseURL(srv.URL, AuthMode{Bearer: secretTok}, srv.Client())
	c.SetStderr(&stderr)

	body, code := c.Get("/ok")
	if code != ExitOK || string(body) != `{"ok":true}` {
		t.Fatalf("GET /ok got (%q, %d)", string(body), code)
	}
	if lastAuth != "Bearer "+secretTok || lastLocal != "" {
		t.Fatalf("headers got auth=%q local=%q", lastAuth, lastLocal)
	}

	stderr.Reset()
	_, code = c.Get("/401")
	if code != ExitIdentityUnresolved {
		t.Fatalf("401 got exit %d, want %d", code, ExitIdentityUnresolved)
	}
	if strings.Contains(stderr.String(), secretTok) {
		t.Fatal("secret token leaked to stderr")
	}

	stderr.Reset()
	_, code = c.Post("/403", map[string]string{"to": "approved"})
	if code != ExitForbidden {
		t.Fatalf("403 got exit %d, want %d", code, ExitForbidden)
	}
	if !strings.Contains(stderr.String(), "role required") || !strings.Contains(stderr.String(), "draft, rejected") {
		t.Fatalf("403 stderr missing details: %q", stderr.String())
	}

	stderr.Reset()
	_, code = c.Post("/409-gate", map[string]string{"to": "in-development"})
	if code != ExitForbidden {
		t.Fatalf("409 gate_not_ready got exit %d, want %d", code, ExitForbidden)
	}
	if !strings.Contains(stderr.String(), "plan-backend, plan-test") {
		t.Fatalf("409 gate_not_ready stderr missing plans: %q", stderr.String())
	}

	stderr.Reset()
	_, code = c.Put("/409-other", map[string]string{"a": "b"})
	if code != ExitOpFailed {
		t.Fatalf("409 other got exit %d, want %d", code, ExitOpFailed)
	}

	stderr.Reset()
	_, code = c.Delete("/500-flat")
	if code != ExitOpFailed || !strings.Contains(stderr.String(), "boom") {
		t.Fatalf("500 flat got (%d, %q)", code, stderr.String())
	}
}

func TestFormatters(t *testing.T) {
	usdCases := []struct {
		in   float64
		want string
	}{
		{0, "$0.00"},
		{-0.001, "$0.00"},
		{1.5, "$1.50"},
		{12.345, "$12.35"},
		{-3.4, "-$3.40"},
	}
	for _, tc := range usdCases {
		if got := FormatUSD(tc.in); got != tc.want {
			t.Errorf("FormatUSD(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}

	intCases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1000, "1,000"},
		{1234567, "1,234,567"},
		{-1234567, "-1,234,567"},
		{math.MinInt64, "-9,223,372,036,854,775,808"},
	}
	for _, tc := range intCases {
		if got := FormatIntComma(tc.in); got != tc.want {
			t.Errorf("FormatIntComma(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}

	var buf bytes.Buffer
	if err := WriteTable(&buf, []string{"NAME", "COUNT"}, [][]string{{"alpha", "10"}, {"beta-long", "2"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "NAME") || !strings.Contains(buf.String(), "beta-long") {
		t.Fatalf("unexpected table output:\n%s", buf.String())
	}

	buf.Reset()
	if err := WriteJSON(&buf, map[string]int{"x": 1}); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]int
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil || parsed["x"] != 1 {
		t.Fatalf("unexpected JSON output: %q (err=%v)", buf.String(), err)
	}
}
