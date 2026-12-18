// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestShouldIgnore verifies the ShouldIgnore helper with various pattern/path
// combinations.  Run with: go test ./internal/config/ -run ShouldIgnore
func TestShouldIgnore(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		patterns []string
		want     bool
	}{
		{
			name:     "README.md matches exact pattern in ideas stage",
			path:     "lifecycle/ideas/README.md",
			patterns: []string{"README.md"},
			want:     true,
		},
		{
			name:     "README.md matches exact pattern in requirements stage",
			path:     "lifecycle/requirements/README.md",
			patterns: []string{"README.md"},
			want:     true,
		},
		{
			name:     "my-readme.md does not match README.md pattern",
			path:     "lifecycle/ideas/my-readme.md",
			patterns: []string{"README.md"},
			want:     false,
		},
		{
			name:     "glob *.draft.md matches feature.draft.md",
			path:     "lifecycle/ideas/feature.draft.md",
			patterns: []string{"*.draft.md"},
			want:     true,
		},
		{
			name:     "glob *.draft.md does not match feature.md",
			path:     "lifecycle/ideas/feature.md",
			patterns: []string{"*.draft.md"},
			want:     false,
		},
		{
			name:     "empty pattern list matches nothing",
			path:     "lifecycle/ideas/README.md",
			patterns: []string{},
			want:     false,
		},
		{
			name:     "nil pattern list matches nothing",
			path:     "lifecycle/ideas/README.md",
			patterns: nil,
			want:     false,
		},
		{
			name:     "second pattern in list matches",
			path:     "lifecycle/ideas/CHANGELOG.md",
			patterns: []string{"README.md", "CHANGELOG.md"},
			want:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ShouldIgnore(tc.path, tc.patterns)
			if got != tc.want {
				t.Errorf("ShouldIgnore(%q, %v) = %v, want %v",
					tc.path, tc.patterns, got, tc.want)
			}
		})
	}
}

// TestLoadProjectIgnoreField verifies that the Ignore field is correctly parsed
// from lifecycle/config.yaml and that the default (["README.md"]) is applied when
// the field is absent.
func TestLoadProjectIgnoreField(t *testing.T) {
	t.Run("explicit ignore patterns are loaded", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `ignore: ["README.md", "CHANGELOG.md"]`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if len(cfg.Ignore) != 2 {
			t.Fatalf("expected 2 ignore patterns, got %d: %v", len(cfg.Ignore), cfg.Ignore)
		}
		if cfg.Ignore[0] != "README.md" || cfg.Ignore[1] != "CHANGELOG.md" {
			t.Errorf("unexpected ignore patterns: %v", cfg.Ignore)
		}
	})

	t.Run("missing ignore key uses default README.md", func(t *testing.T) {
		// No ignore: key in the YAML; the default from defaultProject() must apply.
		dir := writeMinimalProjectConfig(t, "")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if len(cfg.Ignore) != 1 || cfg.Ignore[0] != "README.md" {
			t.Errorf(`expected default ignore ["README.md"], got %v`, cfg.Ignore)
		}
	})

	t.Run("invalid glob pattern returns validation error", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `ignore: ["[invalid"]`)
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for invalid glob pattern, got nil")
		}
	})
}

func TestLoadProjectCodexAgent(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `agents:
  - name: codex-developer
    role: [analyst]
    driver: codex-cli
    allowed_write_paths: [lifecycle/ideas]
    git_identity:
      name: Codex Developer Agent
      email: codex@test.local
    prompt_templates:
      analyst: "Analyse {target_path}"
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	// ValidateAndRepair appends the missing idea-capture and docs-capture
	// generation agents in-memory (see TestValidateAndRepair), so the
	// configured codex-developer agent is joined by two more.
	if len(cfg.Agents) != 3 {
		t.Fatalf("expected 3 agents, got %d", len(cfg.Agents))
	}
	if got := cfg.Agents[0].Driver; got != "codex-cli" {
		t.Errorf("driver: got %q, want %q", got, "codex-cli")
	}
}

// TestKanbanConfig verifies that the kanban section of lifecycle/config.yaml is
// correctly parsed (or absent) by LoadProject.
// Run with: go test ./internal/config/ -run TestKanban
func TestKanbanConfig(t *testing.T) {
	t.Run("full kanban config parses correctly", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `kanban:
  columns:
    - name: Backlog
      statuses: [draft, clarifying]
    - name: In Progress
      statuses: [in-development, in-qa]
    - name: Done
      statuses: [done]
  uncategorised: false
  card_fields: [title, type, priority]
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Kanban == nil {
			t.Fatal("expected Kanban to be non-nil")
		}
		if len(cfg.Kanban.Columns) != 3 {
			t.Fatalf("expected 3 columns, got %d", len(cfg.Kanban.Columns))
		}
		if cfg.Kanban.Columns[0].Name != "Backlog" {
			t.Errorf("column[0].Name = %q, want %q", cfg.Kanban.Columns[0].Name, "Backlog")
		}
		if len(cfg.Kanban.Columns[0].Statuses) != 2 {
			t.Errorf("column[0].Statuses len = %d, want 2", len(cfg.Kanban.Columns[0].Statuses))
		}
		if cfg.Kanban.Uncategorised == nil || *cfg.Kanban.Uncategorised != false {
			t.Errorf("expected Uncategorised=false, got %v", cfg.Kanban.Uncategorised)
		}
		if len(cfg.Kanban.CardFields) != 3 {
			t.Errorf("expected 3 card_fields, got %d", len(cfg.Kanban.CardFields))
		}
	})

	t.Run("minimal kanban config — only columns, uncategorised defaults to true semantics", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `kanban:
  columns:
    - name: Backlog
      statuses: [draft]
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Kanban == nil {
			t.Fatal("expected Kanban to be non-nil")
		}
		if len(cfg.Kanban.Columns) != 1 {
			t.Fatalf("expected 1 column, got %d", len(cfg.Kanban.Columns))
		}
		// Uncategorised is nil when not specified; callers treat nil as true.
		if cfg.Kanban.Uncategorised != nil {
			t.Errorf("expected Uncategorised to be nil (default-true), got %v", *cfg.Kanban.Uncategorised)
		}
		if len(cfg.Kanban.CardFields) != 0 {
			t.Errorf("expected empty card_fields, got %v", cfg.Kanban.CardFields)
		}
	})

	t.Run("no kanban key leaves Kanban nil", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Kanban != nil {
			t.Errorf("expected Kanban to be nil, got %+v", cfg.Kanban)
		}
	})

	t.Run("empty columns list parses without error", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `kanban:
  columns: []
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Kanban == nil {
			t.Fatal("expected Kanban to be non-nil")
		}
		if len(cfg.Kanban.Columns) != 0 {
			t.Errorf("expected empty columns slice, got %v", cfg.Kanban.Columns)
		}
	})
}

// TestRoadmapConfig verifies parsing and validation of the roadmap.default_period_mode field.
// Run with: go test ./internal/config/ -run Roadmap -v
func TestRoadmapConfig(t *testing.T) {
	validModes := []string{"autoscale", "month", "quarter", "half-year", "year"}

	for _, mode := range validModes {
		mode := mode
		t.Run("valid mode: "+mode, func(t *testing.T) {
			dir := writeMinimalProjectConfig(t, "roadmap:\n  default_period_mode: "+mode+"\n")
			cfg, err := LoadProject(dir)
			if err != nil {
				t.Fatalf("LoadProject with mode %q: %v", mode, err)
			}
			if cfg.Roadmap.DefaultPeriodMode != mode {
				t.Errorf("DefaultPeriodMode = %q, want %q", cfg.Roadmap.DefaultPeriodMode, mode)
			}
		})
	}

	t.Run("invalid mode returns descriptive error", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "roadmap:\n  default_period_mode: weekly\n")
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for invalid mode \"weekly\", got nil")
		}
		if !containsString(err.Error(), "weekly") {
			t.Errorf("error %q does not mention the invalid value \"weekly\"", err.Error())
		}
		if !containsString(err.Error(), "default_period_mode") {
			t.Errorf("error %q does not mention the field name", err.Error())
		}
	})

	t.Run("omitted roadmap section defaults to autoscale", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Roadmap.DefaultPeriodMode != "autoscale" {
			t.Errorf("DefaultPeriodMode = %q, want \"autoscale\"", cfg.Roadmap.DefaultPeriodMode)
		}
	})

	t.Run("empty default_period_mode defaults to autoscale", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "roadmap:\n  default_period_mode: \"\"\n")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Roadmap.DefaultPeriodMode != "autoscale" {
			t.Errorf("DefaultPeriodMode = %q, want \"autoscale\"", cfg.Roadmap.DefaultPeriodMode)
		}
	})
}

func TestOpenQuestionsConfig(t *testing.T) {
	t.Run("omitted section defaults to blockquote", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if got := cfg.OpenQuestions.EffectiveFormat(); got != "blockquote" {
			t.Errorf("EffectiveFormat() = %q, want %q", got, "blockquote")
		}
	})

	t.Run("explicit blockquote override", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "open_questions:\n  answer_format: blockquote\n")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if got := cfg.OpenQuestions.EffectiveFormat(); got != "blockquote" {
			t.Errorf("EffectiveFormat() = %q, want %q", got, "blockquote")
		}
	})

	t.Run("unknown value falls back to blockquote", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, "open_questions:\n  answer_format: numbered\n")
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if got := cfg.OpenQuestions.EffectiveFormat(); got != "blockquote" {
			t.Errorf("EffectiveFormat() = %q, want %q (unknown value must fall back)", got, "blockquote")
		}
	})
}

// TestArchitectureWizardConfig_MissingSectionRepairsToDefault verifies that a
// project config with no architecture_wizard section is repaired in-memory to
// defaultArchitectureWizard(), mirroring the generation-template repair path
// (OQ-4).
func TestArchitectureWizardConfig_MissingSectionRepairsToDefault(t *testing.T) {
	dir := writeMinimalProjectConfig(t, "")
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	want := defaultArchitectureWizard()
	if !reflect.DeepEqual(cfg.ArchitectureWizard, want) {
		t.Errorf("ArchitectureWizard = %+v, want built-in default %+v", cfg.ArchitectureWizard, want)
	}

	found := false
	for _, n := range cfg.RepairNotes {
		if n.Agent == "architecture_wizard" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a RepairNote for architecture_wizard, got %+v", cfg.RepairNotes)
	}
}

// TestArchitectureWizardConfig_TooManyQuestionsTrimmed verifies that an
// on-disk question set beyond the FR-7 cap (10) is trimmed with a RepairNote.
func TestArchitectureWizardConfig_TooManyQuestionsTrimmed(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("architecture_wizard:\n  default_architecture: modular-monolith\n  questions:\n")
	for i := 1; i <= 11; i++ {
		n := strconv.Itoa(i)
		sb.WriteString("    - id: q" + n + "\n      prompt: \"Question " + n + "?\"\n      kind: soft\n")
	}

	dir := writeMinimalProjectConfig(t, sb.String())
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if len(cfg.ArchitectureWizard.Questions) != architectureWizardMaxQuestions {
		t.Errorf("len(Questions) = %d, want %d", len(cfg.ArchitectureWizard.Questions), architectureWizardMaxQuestions)
	}

	found := false
	for _, n := range cfg.RepairNotes {
		if n.Agent == "architecture_wizard" && n.TemplateKey == "questions" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a trim RepairNote, got %+v", cfg.RepairNotes)
	}
}

// TestArchitectureWizardConfig_InvalidKindSkipped verifies that a question
// with an unrecognised kind is dropped (with a RepairNote) rather than
// accepted.
func TestArchitectureWizardConfig_InvalidKindSkipped(t *testing.T) {
	yamlSnippet := "architecture_wizard:\n" +
		"  default_architecture: modular-monolith\n" +
		"  questions:\n" +
		"    - id: good\n      prompt: \"Good?\"\n      kind: soft\n" +
		"    - id: bad\n      prompt: \"Bad?\"\n      kind: mysterious\n"

	dir := writeMinimalProjectConfig(t, yamlSnippet)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if len(cfg.ArchitectureWizard.Questions) != 1 || cfg.ArchitectureWizard.Questions[0].ID != "good" {
		t.Errorf("Questions = %+v, want only the %q question to survive", cfg.ArchitectureWizard.Questions, "good")
	}

	found := false
	for _, n := range cfg.RepairNotes {
		if n.Agent == "architecture_wizard" && n.TemplateKey == "bad" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a RepairNote for the invalid-kind question, got %+v", cfg.RepairNotes)
	}
}

// TestArchitectureWizardConfig_ShippedConfigRoundTrips verifies that this
// repo's own lifecycle/config.yaml carries an architecture_wizard section
// byte-identical (in parsed form) to defaultArchitectureWizard(), so loading
// it applies zero architecture_wizard repairs.
func TestArchitectureWizardConfig_ShippedConfigRoundTrips(t *testing.T) {
	cfg, err := LoadProject(repoRoot(t))
	if err != nil {
		t.Fatalf("LoadProject(repoRoot): %v", err)
	}
	want := defaultArchitectureWizard()
	if !reflect.DeepEqual(cfg.ArchitectureWizard, want) {
		t.Errorf("shipped architecture_wizard does not match defaultArchitectureWizard():\ngot:  %+v\nwant: %+v", cfg.ArchitectureWizard, want)
	}
	for _, n := range cfg.RepairNotes {
		if n.Agent == "architecture_wizard" {
			t.Errorf("unexpected architecture_wizard repair on the shipped config: %+v", n)
		}
	}
}

// repoRoot locates the project root (two directories above internal/config)
// from this test file's own source path, so tests can load the real,
// checked-in lifecycle/config.yaml.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// containsString is a helper used by TestRoadmapConfig.
func containsString(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		func() bool {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
			return false
		}())
}

// TestLoadAppDefaultDataDir verifies that when LoadApp creates a fresh config file
// (first run, no existing file), the generated YAML contains a non-empty data_dir
// set to <config-dir>/data.
func TestLoadAppDefaultDataDir(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	cfg, err := LoadApp(cfgPath)
	if err != nil {
		t.Fatalf("LoadApp: %v", err)
	}

	wantDataDir := filepath.Join(dir, "data")
	if cfg.DataDir != wantDataDir {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, wantDataDir)
	}

	// Reload from the persisted file and confirm data_dir is present.
	cfg2, err := LoadApp(cfgPath)
	if err != nil {
		t.Fatalf("LoadApp (second call): %v", err)
	}
	if cfg2.DataDir != wantDataDir {
		t.Errorf("DataDir after reload = %q, want %q", cfg2.DataDir, wantDataDir)
	}
}

// TestLoadApp_AgentPrecheckDefaults verifies that when no agent: section is
// present in the app config file, the default values are applied correctly.
// Run with: go test ./internal/config/ -run TestLoadApp_AgentPrecheckDefaults
// TestLoadApp_OmittedSectionsKeepDefaults verifies that a config file which
// omits a section entirely keeps the defaults for that section. App.UnmarshalYAML
// previously decoded into a zero-valued appRaw and overwrote every field, so any
// key absent from the file lost its default. For auth that was fatal: no "auth:"
// key meant method "", which validateApp rejects as unsupported — the server
// refused to start on a minimal config, and 33 integration tests each burned
// their full 15s readiness timeout as a result.
func TestLoadApp_OmittedSectionsKeepDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	// No auth:, limits: or agent: section — only what a hand-written minimal
	// config would carry.
	minimalCfg := "server:\n  listen: \":9999\"\ndata_dir: " + filepath.Join(dir, "data") + "\n"
	if err := os.WriteFile(cfgPath, []byte(minimalCfg), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := LoadApp(cfgPath)
	if err != nil {
		t.Fatalf("LoadApp on a config without an auth: section: %v", err)
	}

	if cfg.Auth.Method != "local" {
		t.Errorf("Auth.Method = %q, want %q", cfg.Auth.Method, "local")
	}
	if cfg.Auth.SessionTTL != 30*24*time.Hour {
		t.Errorf("Auth.SessionTTL = %v, want %v", cfg.Auth.SessionTTL, 30*24*time.Hour)
	}
	// The value present in the file must still win over the default.
	if cfg.Server.Listen != ":9999" {
		t.Errorf("Server.Listen = %q, want %q", cfg.Server.Listen, ":9999")
	}
}

func TestLoadApp_AgentPrecheckDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	// Write a minimal valid app config without an agent: section.
	minimalCfg := "server:\n  listen: \":9999\"\nauth:\n  method: local\n  session_ttl: 24h\nprojects_dir: " + filepath.Join(dir, "projects") + "\ndata_dir: " + filepath.Join(dir, "data") + "\n"
	if err := os.WriteFile(cfgPath, []byte(minimalCfg), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := LoadApp(cfgPath)
	if err != nil {
		t.Fatalf("LoadApp: %v", err)
	}

	if cfg.Agent.InitEventTimeoutSeconds != 10 {
		t.Errorf("InitEventTimeoutSeconds = %d, want 10", cfg.Agent.InitEventTimeoutSeconds)
	}
	if cfg.Agent.PostResultGraceSeconds != 10 {
		t.Errorf("PostResultGraceSeconds = %d, want 10", cfg.Agent.PostResultGraceSeconds)
	}
	if cfg.Agent.MaxRunDurationMinutes != 240 {
		t.Errorf("MaxRunDurationMinutes = %d, want 240", cfg.Agent.MaxRunDurationMinutes)
	}
	if cfg.Agent.RequireBypassPermissions == nil {
		t.Fatal("RequireBypassPermissions is nil, want non-nil pointer to true")
	}
	if !*cfg.Agent.RequireBypassPermissions {
		t.Errorf("RequireBypassPermissions = false, want true")
	}
}

// TestLoadApp_AgentPrecheckExplicitFalse verifies that explicitly setting
// require_bypass_permissions: false in the config survives the load (pointer-bool
// semantics: false != unset).
// Run with: go test ./internal/config/ -run TestLoadApp_AgentPrecheckExplicitFalse
func TestLoadApp_AgentPrecheckExplicitFalse(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	cfgWithFalse := "server:\n  listen: \":9999\"\nauth:\n  method: local\n  session_ttl: 24h\nprojects_dir: " + filepath.Join(dir, "projects") + "\ndata_dir: " + filepath.Join(dir, "data") + "\nagent:\n  init_event_timeout_seconds: 30\n  require_bypass_permissions: false\n  post_result_grace_seconds: 25\n  max_run_duration_minutes: 90\n"
	if err := os.WriteFile(cfgPath, []byte(cfgWithFalse), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := LoadApp(cfgPath)
	if err != nil {
		t.Fatalf("LoadApp: %v", err)
	}

	if cfg.Agent.InitEventTimeoutSeconds != 30 {
		t.Errorf("InitEventTimeoutSeconds = %d, want 30", cfg.Agent.InitEventTimeoutSeconds)
	}
	if cfg.Agent.PostResultGraceSeconds != 25 {
		t.Errorf("PostResultGraceSeconds = %d, want 25", cfg.Agent.PostResultGraceSeconds)
	}
	if cfg.Agent.MaxRunDurationMinutes != 90 {
		t.Errorf("MaxRunDurationMinutes = %d, want 90", cfg.Agent.MaxRunDurationMinutes)
	}
	if cfg.Agent.RequireBypassPermissions == nil {
		t.Fatal("RequireBypassPermissions is nil, want non-nil pointer to false")
	}
	if *cfg.Agent.RequireBypassPermissions {
		t.Errorf("RequireBypassPermissions = true, want false (explicit override)")
	}
}

// ---------------------------------------------------------------------------
// Milestone 1 — ValidateProjectName
// ---------------------------------------------------------------------------

// TestValidateProjectName verifies the slug validation rules applied to project names.
func TestValidateProjectName(t *testing.T) {
	valid := []string{
		"abc",
		"my-project",
		"a1b2c3",
		"123",
		"project-01",
		strings.Repeat("a", 80), // maximum length
	}
	for _, name := range valid {
		if err := ValidateProjectName(name); err != nil {
			t.Errorf("ValidateProjectName(%q) = %v, want nil", name, err)
		}
	}

	type badCase struct {
		name   string
		errSub string
	}
	bad := []badCase{
		{"", "at least 3"},
		{"a", "at least 3"},
		{"ab", "at least 3"},
		{strings.Repeat("a", 81), "at most 80"},
		{"MyProject", "lowercase"},
		{"ABC", "lowercase"},
		{"my_project", "lowercase"},
		{"my project", "lowercase"},
		{"my.project", "lowercase"},
		{"my@project", "lowercase"},
	}
	for _, tc := range bad {
		err := ValidateProjectName(tc.name)
		if err == nil {
			t.Errorf("ValidateProjectName(%q) = nil, want error containing %q", tc.name, tc.errSub)
			continue
		}
		if !strings.Contains(err.Error(), tc.errSub) {
			t.Errorf("ValidateProjectName(%q) error = %q, want it to contain %q", tc.name, err.Error(), tc.errSub)
		}
	}
}

// ---------------------------------------------------------------------------
// Milestone 1 — ValidatePath / ValidatePathFormat
// ---------------------------------------------------------------------------

// TestValidatePathFormat verifies the format-only check (no filesystem access).
func TestValidatePathFormat(t *testing.T) {
	t.Run("relative path rejected", func(t *testing.T) {
		if err := ValidatePathFormat("relative/path"); err == nil {
			t.Error("expected error for relative path, got nil")
		}
	})

	t.Run("dotdot traversal (relative) rejected", func(t *testing.T) {
		if err := ValidatePathFormat("../foo"); err == nil {
			t.Error("expected error for ../foo, got nil")
		}
	})

	t.Run("absolute path accepted", func(t *testing.T) {
		if err := ValidatePathFormat("/tmp/some-project"); err != nil {
			t.Errorf("ValidatePathFormat(/tmp/some-project) = %v, want nil", err)
		}
	})

	t.Run("path inside kaos-control config dir rejected", func(t *testing.T) {
		// Override XDG_CONFIG_HOME so the config dir is predictable.
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "kaos-control")
		inside := filepath.Join(cfgDir, "projects", "foo")
		if err := ValidatePathFormat(inside); err == nil {
			t.Errorf("ValidatePathFormat(%q) = nil, want error for path inside config dir", inside)
		}
	})

	t.Run("path that IS the kaos-control config dir rejected", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "kaos-control")
		if err := ValidatePathFormat(cfgDir); err == nil {
			t.Errorf("ValidatePathFormat(%q) = nil, want error", cfgDir)
		}
	})
}

// TestValidatePath verifies full path validation including symlink resolution.
func TestValidatePath(t *testing.T) {
	t.Run("non-existent path rejected", func(t *testing.T) {
		_, err := ValidatePath("/tmp/kaos-test-definitely-does-not-exist-xyz-12345")
		if err == nil {
			t.Error("expected error for non-existent path, got nil")
		}
	})

	t.Run("existing directory accepted and returned", func(t *testing.T) {
		dir := t.TempDir()
		got, err := ValidatePath(dir)
		if err != nil {
			t.Fatalf("ValidatePath(%q) = %v, want nil", dir, err)
		}
		if got == "" {
			t.Error("resolved path must not be empty")
		}
	})

	t.Run("symlink resolves to real path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on Windows")
		}
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "symlink")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("creating symlink: %v", err)
		}
		resolved, err := ValidatePath(link)
		if err != nil {
			t.Fatalf("ValidatePath(%q) = %v, want nil", link, err)
		}
		// The resolved path must differ from the symlink path.
		if resolved == link {
			t.Errorf("resolved path %q == symlink path, expected real path", resolved)
		}
	})

	t.Run("symlink into config dir rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on Windows")
		}
		// On macOS, t.TempDir() may return a path under /var/folders which is
		// itself a symlink to /private/var/folders.  Resolve the base so that
		// XDG_CONFIG_HOME is set to the canonical path; this ensures the check
		// inside ValidatePath (which compares EvalSymlinks output against
		// kaosControlConfigDir()) succeeds.
		xdgBase := t.TempDir()
		xdg, err := filepath.EvalSymlinks(xdgBase)
		if err != nil {
			t.Fatalf("resolving temp dir: %v", err)
		}
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "kaos-control")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// A symlink that points INTO the config dir.
		link := filepath.Join(t.TempDir(), "sneaky")
		if err := os.Symlink(cfgDir, link); err != nil {
			t.Fatalf("creating symlink: %v", err)
		}
		_, valErr := ValidatePath(link)
		if valErr == nil {
			t.Errorf("ValidatePath(%q → %q) = nil, want error for config-dir target", link, cfgDir)
		}
	})
}

// ---------------------------------------------------------------------------
// Milestone 1 — IsInitialised
// ---------------------------------------------------------------------------

// TestIsInitialised checks that the function correctly detects lifecycle/config.yaml.
func TestIsInitialised(t *testing.T) {
	t.Run("returns true when lifecycle/config.yaml exists", func(t *testing.T) {
		dir := t.TempDir()
		lcDir := filepath.Join(dir, "lifecycle")
		if err := os.MkdirAll(lcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lcDir, "config.yaml"), []byte("stages: []\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !IsInitialised(dir) {
			t.Error("IsInitialised = false, want true when lifecycle/config.yaml exists")
		}
	})

	t.Run("returns false when lifecycle/config.yaml absent", func(t *testing.T) {
		dir := t.TempDir()
		if IsInitialised(dir) {
			t.Error("IsInitialised = true, want false when lifecycle/ does not exist")
		}
	})

	t.Run("returns false when lifecycle/ exists but config.yaml absent", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "lifecycle"), 0o755); err != nil {
			t.Fatal(err)
		}
		if IsInitialised(dir) {
			t.Error("IsInitialised = true, want false when lifecycle/config.yaml missing")
		}
	})
}

// ---------------------------------------------------------------------------
// Milestone 1 — SaveProjectEntry atomicity
// ---------------------------------------------------------------------------

// TestSaveProjectEntry_Atomic verifies that SaveProjectEntry writes via a temp
// file so the destination is either absent or complete — never partial.
func TestSaveProjectEntry_Atomic(t *testing.T) {
	dir := t.TempDir()
	entry := &ProjectEntry{
		Name:        "my-project",
		Path:        "/some/path",
		Description: "test project",
		Owner:       "alice",
	}

	if err := SaveProjectEntry(dir, entry); err != nil {
		t.Fatalf("SaveProjectEntry: %v", err)
	}

	dest := filepath.Join(dir, "my-project.yaml")
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading saved entry: %v", err)
	}
	if len(data) == 0 {
		t.Error("saved entry file is empty")
	}
	// Verify it's well-formed YAML by loading it back.
	loaded, err := loadProjectEntry(dest)
	if err != nil {
		t.Fatalf("loadProjectEntry on saved file: %v", err)
	}
	if loaded.Name != entry.Name {
		t.Errorf("loaded.Name = %q, want %q", loaded.Name, entry.Name)
	}
	if loaded.Path != entry.Path {
		t.Errorf("loaded.Path = %q, want %q", loaded.Path, entry.Path)
	}
	if loaded.Description != entry.Description {
		t.Errorf("loaded.Description = %q, want %q", loaded.Description, entry.Description)
	}
	if loaded.Owner != entry.Owner {
		t.Errorf("loaded.Owner = %q, want %q", loaded.Owner, entry.Owner)
	}

	// Verify no stray temp files were left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

// ---------------------------------------------------------------------------
// Shared helpers (used above; also used by existing tests below)
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// T-1 — claude-env config validation
// ---------------------------------------------------------------------------

// validClaudeEnvAgent returns YAML for a minimal valid claude-env agent.
func validClaudeEnvAgentYAML(baseURL, authToken, model string) string {
	return `agents:
  - name: env-agent
    role: [analyst]
    driver: claude-env
    base_url: ` + baseURL + `
    auth_token: ` + authToken + `
    model: ` + model + `
    allowed_write_paths: [lifecycle/ideas]
    git_identity:
      name: Env Agent
      email: env@test.local
    prompt_templates:
      analyst: "Analyse {target_path}"
`
}

// TestValidateClaudeEnvAgent verifies BE-2 validation for the claude-env driver.
func TestValidateClaudeEnvAgent(t *testing.T) {
	t.Run("valid agent fields are populated", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, validClaudeEnvAgentYAML("https://api.example.com", "secret-tok", "claude-opus-4-6"))
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		// ValidateAndRepair appends the missing idea-capture and
		// docs-capture generation agents in-memory (see
		// TestValidateAndRepair), so the configured claude-env agent is
		// joined by two more.
		if len(cfg.Agents) != 3 {
			t.Fatalf("expected 3 agents, got %d", len(cfg.Agents))
		}
		ag := cfg.Agents[0]
		if ag.Driver != "claude-env" {
			t.Errorf("driver: got %q, want claude-env", ag.Driver)
		}
		if ag.BaseURL != "https://api.example.com" {
			t.Errorf("base_url: got %q", ag.BaseURL)
		}
		if ag.AuthToken != "secret-tok" {
			t.Errorf("auth_token: got %q", ag.AuthToken)
		}
		if ag.Model != "claude-opus-4-6" {
			t.Errorf("model: got %q", ag.Model)
		}
	})

	t.Run("http base_url accepted", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, validClaudeEnvAgentYAML("http://localhost:11434", "tok", "claude-opus-4-6"))
		if _, err := LoadProject(dir); err != nil {
			t.Errorf("http base_url should be accepted: %v", err)
		}
	})

	t.Run("missing base_url names agent and field", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: env-agent
    role: [analyst]
    driver: claude-env
    auth_token: secret
    model: claude-opus-4-6
    prompt_templates:
      analyst: "x"
`)
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for missing base_url, got nil")
		}
		if !strings.Contains(err.Error(), "env-agent") {
			t.Errorf("error %q does not mention agent name", err.Error())
		}
		if !strings.Contains(err.Error(), "base_url") {
			t.Errorf("error %q does not mention base_url", err.Error())
		}
	})

	t.Run("malformed base_url (not-a-url)", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, validClaudeEnvAgentYAML("not-a-url", "tok", "claude-opus-4-6"))
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for malformed base_url, got nil")
		}
		if !strings.Contains(err.Error(), "env-agent") {
			t.Errorf("error %q does not mention agent name", err.Error())
		}
	})

	t.Run("malformed base_url (non-http scheme)", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, validClaudeEnvAgentYAML("ftp://x", "tok", "claude-opus-4-6"))
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for ftp base_url, got nil")
		}
		if !strings.Contains(err.Error(), "env-agent") {
			t.Errorf("error %q does not mention agent name", err.Error())
		}
	})

	t.Run("missing auth_token names agent and field", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: env-agent
    role: [analyst]
    driver: claude-env
    base_url: http://localhost:11434
    model: claude-opus-4-6
    prompt_templates:
      analyst: "x"
`)
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for missing auth_token, got nil")
		}
		if !strings.Contains(err.Error(), "env-agent") {
			t.Errorf("error %q does not mention agent name", err.Error())
		}
		if !strings.Contains(err.Error(), "auth_token") {
			t.Errorf("error %q does not mention auth_token", err.Error())
		}
	})

	t.Run("missing model names agent and field", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: env-agent
    role: [analyst]
    driver: claude-env
    base_url: http://localhost:11434
    auth_token: secret
    prompt_templates:
      analyst: "x"
`)
		_, err := LoadProject(dir)
		if err == nil {
			t.Fatal("expected error for missing model, got nil")
		}
		if !strings.Contains(err.Error(), "env-agent") {
			t.Errorf("error %q does not mention agent name", err.Error())
		}
		if !strings.Contains(err.Error(), "model") {
			t.Errorf("error %q does not mention model", err.Error())
		}
	})

	// Driver "ollama" is removed and must be rejected.
	t.Run("driver ollama is rejected", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: ollama-agent
    role: [analyst]
    driver: ollama
    model: llama3
    prompt_templates:
      analyst: "x"
`)
		_, err := LoadProject(dir)
		if err == nil || !strings.Contains(err.Error(), "deprecated driver \"ollama\"") {
			t.Fatalf("expected deprecated driver ollama error, got: %v", err)
		}
	})

	t.Run("regression claude-mediated still validates", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: mediated-agent
    role: [analyst]
    driver: claude-mediated
    prompt_templates:
      analyst: "x"
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("claude-mediated agent should validate: %v", err)
		}
		if cfg.Agents[0].Driver != "claude-mediated" {
			t.Errorf("driver: got %q", cfg.Agents[0].Driver)
		}
	})

	t.Run("regression gemini still validates", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: gemini-agent
    role: [analyst]
    driver: gemini
    model: gemini-2.5-pro
    prompt_templates:
      analyst: "x"
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("gemini agent should validate: %v", err)
		}
		if cfg.Agents[0].Driver != "gemini" {
			t.Errorf("driver: got %q", cfg.Agents[0].Driver)
		}
	})
}

// ---------------------------------------------------------------------------
// Shared helpers (used above; also used by existing tests below)
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Milestone 1 — linux_user field, EmailForLinuxUser, and duplicate validation
// ---------------------------------------------------------------------------

// TestLinuxUserBinding_RoundTrip verifies that linux_user on a user binding
// round-trips through LoadProject with the field populated.
func TestLinuxUserBinding_RoundTrip(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `users:
  - email: alice@test.local
    roles: [analyst]
    linux_user: alice
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if len(cfg.Users) != 1 {
		t.Fatalf("expected 1 user, got %d", len(cfg.Users))
	}
	if cfg.Users[0].LinuxUser != "alice" {
		t.Errorf("LinuxUser = %q, want %q", cfg.Users[0].LinuxUser, "alice")
	}
	if cfg.Users[0].Email != "alice@test.local" {
		t.Errorf("Email = %q, want %q", cfg.Users[0].Email, "alice@test.local")
	}
}

// TestEmailForLinuxUser covers the three cases: bound, unmapped, and empty input.
func TestEmailForLinuxUser(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `users:
  - email: alice@test.local
    roles: [analyst]
    linux_user: alice
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}

	// Bound email → email + true.
	email, ok := cfg.EmailForLinuxUser("alice")
	if !ok || email != "alice@test.local" {
		t.Errorf("EmailForLinuxUser(%q) = (%q, %v), want (alice@test.local, true)", "alice", email, ok)
	}

	// Unmapped name → ("", false).
	email, ok = cfg.EmailForLinuxUser("nobody")
	if ok || email != "" {
		t.Errorf("EmailForLinuxUser(%q) = (%q, %v), want (\"\", false)", "nobody", email, ok)
	}

	// Empty input → ("", false) (NF3 guard).
	email, ok = cfg.EmailForLinuxUser("")
	if ok || email != "" {
		t.Errorf("EmailForLinuxUser(%q) = (%q, %v), want (\"\", false)", "", email, ok)
	}
}

// TestLinuxUserDuplicate_Error verifies that two bindings sharing the same
// linux_user cause LoadProject to return an error (ambiguous mapping).
func TestLinuxUserDuplicate_Error(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `users:
  - email: alice@test.local
    roles: [analyst]
    linux_user: shareduser
  - email: bob@test.local
    roles: [analyst]
    linux_user: shareduser
`)
	_, err := LoadProject(dir)
	if err == nil {
		t.Fatal("expected error for duplicate linux_user, got nil")
	}
	if !strings.Contains(err.Error(), "linux_user") {
		t.Errorf("error %q does not mention linux_user field", err.Error())
	}
	if !strings.Contains(err.Error(), "shareduser") {
		t.Errorf("error %q does not mention the duplicate value", err.Error())
	}
}

// TestNormalizePath verifies FR9 trimming and "~" expansion.
func TestNormalizePath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("os.UserHomeDir unavailable: %v", err)
	}

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "whitespace-padded tilde path expands and trims",
			raw:  "  ~/foo  ",
			want: filepath.Join(home, "foo"),
		},
		{
			name: "bare tilde expands to home",
			raw:  "  ~  ",
			want: home,
		},
		{
			name: "non-tilde path is only trimmed",
			raw:  "  /var/tmp/project  ",
			want: "/var/tmp/project",
		},
		{
			name: "path without leading/trailing whitespace is unchanged",
			raw:  "/already/clean",
			want: "/already/clean",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizePath(tc.raw)
			if got != tc.want {
				t.Errorf("NormalizePath(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestValidateDirName verifies FR4 directory-name validation.
func TestValidateDirName(t *testing.T) {
	tests := []struct {
		name    string
		dirName string
		wantErr bool
	}{
		{name: "valid simple name", dirName: "my-project", wantErr: false},
		{name: "empty name rejected", dirName: "", wantErr: true},
		{name: "forward slash rejected", dirName: "a/b", wantErr: true},
		{name: "backslash rejected", dirName: `a\b`, wantErr: true},
		{name: "dot-dot rejected", dirName: "..", wantErr: true},
		{name: "embedded traversal segment rejected", dirName: "a/../b", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDirName(tc.dirName)
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateDirName(%q) error = %v, wantErr %v", tc.dirName, err, tc.wantErr)
			}
		})
	}

	// Each failure category (empty / forward-slash / backslash / traversal
	// segment) has a distinctly worded error; ".." and "a/../b" both fall in
	// the traversal-segment category and share that wording.
	category := map[string]string{
		"":       "empty",
		"a/b":    "slash",
		`a\b`:    "backslash",
		"..":     "traversal",
		"a/../b": "traversal",
	}
	msgByCategory := make(map[string]string)
	for dirName, cat := range category {
		err := ValidateDirName(dirName)
		if err == nil {
			t.Fatalf("ValidateDirName(%q): expected error, got nil", dirName)
		}
		msg := err.Error()
		if prior, ok := msgByCategory[cat]; ok && prior != msg {
			t.Errorf("ValidateDirName(%q): category %q previously produced %q, now %q", dirName, cat, prior, msg)
		}
		msgByCategory[cat] = msg
	}
	if len(msgByCategory) != 4 {
		t.Fatalf("expected 4 distinct error categories, got %d: %v", len(msgByCategory), msgByCategory)
	}
	seen := make(map[string]bool)
	for cat, msg := range msgByCategory {
		if seen[msg] {
			t.Errorf("category %q shares its error message with another category: %q", cat, msg)
		}
		seen[msg] = true
	}
}

// TestResolveNewTarget verifies FR3/FR4/NFR1 target resolution.
func TestResolveNewTarget(t *testing.T) {
	t.Run("valid name resolves to an absolute joined path", func(t *testing.T) {
		parent := t.TempDir()
		resolvedParent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			resolvedParent = parent
		}

		got, err := ResolveNewTarget(parent, "newproj")
		if err != nil {
			t.Fatalf("ResolveNewTarget: unexpected error: %v", err)
		}
		want := filepath.Join(resolvedParent, "newproj")
		if got != want {
			t.Errorf("ResolveNewTarget(%q, %q) = %q, want %q", parent, "newproj", got, want)
		}
		if !filepath.IsAbs(got) {
			t.Errorf("ResolveNewTarget(%q, %q) = %q, want an absolute path", parent, "newproj", got)
		}
	})

	t.Run("traversal name is rejected", func(t *testing.T) {
		parent := t.TempDir()
		if got, err := ResolveNewTarget(parent, "../escape"); err == nil {
			t.Errorf("ResolveNewTarget with a traversal name: expected error, got nil (target %q)", got)
		}
	})

	// NFR1 regression: a name crafted to escape the parent is rejected and
	// never joined onto the filesystem, whether relative (../../etc) or
	// absolute (/etc/passwd).
	t.Run("deep traversal name is rejected and never joined", func(t *testing.T) {
		parent := t.TempDir()
		got, err := ResolveNewTarget(parent, "../../etc")
		if err == nil {
			t.Errorf("ResolveNewTarget with a deep traversal name: expected error, got nil (target %q)", got)
		}
		if got != "" {
			t.Errorf("ResolveNewTarget with a deep traversal name: expected empty target on error, got %q", got)
		}
	})

	t.Run("absolute name is rejected and never joined", func(t *testing.T) {
		parent := t.TempDir()
		got, err := ResolveNewTarget(parent, "/etc/passwd")
		if err == nil {
			t.Errorf("ResolveNewTarget with an absolute name: expected error, got nil (target %q)", got)
		}
		if got != "" {
			t.Errorf("ResolveNewTarget with an absolute name: expected empty target on error, got %q", got)
		}
	})

	t.Run("whitespace-padded parent is normalised before joining", func(t *testing.T) {
		parent := t.TempDir()
		resolvedParent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			resolvedParent = parent
		}

		got, err := ResolveNewTarget("  "+parent+"  ", "newproj")
		if err != nil {
			t.Fatalf("ResolveNewTarget: unexpected error: %v", err)
		}
		want := filepath.Join(resolvedParent, "newproj")
		if got != want {
			t.Errorf("ResolveNewTarget(padded parent, %q) = %q, want %q", "newproj", got, want)
		}
	})
}

// writeMinimalProjectConfig writes a lifecycle/config.yaml with a minimal valid
// base configuration plus an optional extra YAML snippet (e.g. an ignore: line),
// and returns the temp project root directory.
func writeMinimalProjectConfig(t *testing.T, extraYAML string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lifecycle"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "stages:\n  - {name: ideas, dir: ideas}\ngit:\n  default_branch: main\nroles:\n  - analyst\n"
	if extraYAML != "" {
		content += extraYAML + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// ---------------------------------------------------------------------------
// Milestone 1 — Provider & openai-compatible AgentConfig tests
// ---------------------------------------------------------------------------

func TestProviderConfig_Validation(t *testing.T) {
	t.Run("valid provider loads cleanly", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: local-llama
    base_url: http://localhost:7442
    driver: openai-compatible
    api_key: secret-token
    extra_headers:
      X-Title: InnovationMaker
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadApp(cfgPath)
		if err != nil {
			t.Fatalf("LoadApp: %v", err)
		}
		if len(cfg.Providers) != 1 {
			t.Fatalf("len(Providers) = %d, want 1", len(cfg.Providers))
		}
		p := cfg.Providers[0]
		if p.Name != "local-llama" || p.BaseURL != "http://localhost:7442" || p.Driver != "openai-compatible" {
			t.Errorf("unexpected provider: %+v", p)
		}
		if p.APIKey != "secret-token" || p.ExtraHeaders["X-Title"] != "InnovationMaker" {
			t.Errorf("unexpected provider fields: %+v", p)
		}
	})

	t.Run("empty provider name rejected", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: ""
    base_url: http://localhost:7442
    driver: openai-compatible
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "name must not be empty") {
			t.Fatalf("expected empty name error, got: %v", err)
		}
	})

	t.Run("duplicate provider name rejected", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: dup-prov
    base_url: http://localhost:7442
    driver: openai-compatible
  - name: dup-prov
    base_url: http://localhost:7443
    driver: openai-compatible
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "duplicate name") {
			t.Fatalf("expected duplicate name error, got: %v", err)
		}
	})

	t.Run("invalid slug name rejected (uppercase)", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: "Invalid_Name"
    base_url: http://localhost:7442
    driver: openai-compatible
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "lowercase letters, digits, and hyphens") {
			t.Fatalf("expected slug format error, got: %v", err)
		}
	})

	t.Run("invalid slug name rejected (too short)", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: "a"
    base_url: http://localhost:7442
    driver: openai-compatible
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "at least 2 characters") {
			t.Fatalf("expected length error, got: %v", err)
		}
	})

	t.Run("empty base_url rejected", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: prov
    base_url: ""
    driver: openai-compatible
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "base_url must not be empty") {
			t.Fatalf("expected empty base_url error, got: %v", err)
		}
	})

	t.Run("invalid base_url rejected", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: prov
    base_url: "ftp://invalid-url"
    driver: openai-compatible
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "not a valid http/https URL") {
			t.Fatalf("expected invalid url error, got: %v", err)
		}
	})

	t.Run("empty driver rejected", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
providers:
  - name: prov
    base_url: "http://localhost:7442"
    driver: ""
`
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadApp(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "driver must not be empty") {
			t.Fatalf("expected empty driver error, got: %v", err)
		}
	})
}

func TestProviderConfig_OllamaMigration(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := `
server:
  listen: ":8042"
auth:
  method: local
  session_ttl: 24h
ollama_instances:
  - name: legacy-ollama
    base_url: http://localhost:11434
    api_key: secret-key
`
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadApp(cfgPath)
	if err != nil {
		t.Fatalf("LoadApp: %v", err)
	}
	if len(cfg.Providers) != 1 {
		t.Fatalf("expected 1 migrated provider, got %d", len(cfg.Providers))
	}
	p := cfg.Providers[0]
	if p.Name != "legacy-ollama" || p.BaseURL != "http://localhost:11434" || p.Driver != "openai-compatible" || p.APIKey != "secret-key" {
		t.Errorf("migrated provider mismatch: %+v", p)
	}

	// Verify persistence to disk
	diskBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("reading persisted config: %v", err)
	}
	diskStr := string(diskBytes)
	if strings.Contains(diskStr, "ollama_instances") {
		t.Errorf("persisted config should not contain ollama_instances: %s", diskStr)
	}
	if !strings.Contains(diskStr, "legacy-ollama") || !strings.Contains(diskStr, "openai-compatible") {
		t.Errorf("persisted config missing provider data: %s", diskStr)
	}
}

func TestProjectConfig_OpenAICompatibleAgent(t *testing.T) {
	t.Run("valid openai-compatible agent loads cleanly", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: local-agent
    role: [analyst]
    driver: openai-compatible
    provider: local-llama
    model: gemma-4-26b
    max_tool_iterations: 15
    allowed_write_paths: [lifecycle/requirements]
    git_identity:
      name: Local Agent
      email: local@test.local
    prompt_templates:
      analyst: "Analyse {target_path}"
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		var found *AgentConfig
		for i := range cfg.Agents {
			if cfg.Agents[i].Name == "local-agent" {
				found = &cfg.Agents[i]
				break
			}
		}
		if found == nil {
			t.Fatal("local-agent not found")
		}
		if found.Driver != "openai-compatible" || found.Provider != "local-llama" || found.Model != "gemma-4-26b" || found.MaxToolIterations != 15 {
			t.Errorf("agent fields mismatch: %+v", found)
		}
	})

	t.Run("openrouter provider with anthropic/claude-3.5-sonnet parses correctly", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: openrouter-agent
    role: [analyst]
    driver: openai-compatible
    provider: openrouter
    model: anthropic/claude-3.5-sonnet
    prompt_templates:
      analyst: "Analyse {target_path}"
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		var found *AgentConfig
		for i := range cfg.Agents {
			if cfg.Agents[i].Name == "openrouter-agent" {
				found = &cfg.Agents[i]
				break
			}
		}
		if found == nil {
			t.Fatal("openrouter-agent not found")
		}
		if found.Provider != "openrouter" || found.Model != "anthropic/claude-3.5-sonnet" {
			t.Errorf("agent fields mismatch: %+v", found)
		}
	})

	t.Run("provider-backed agent with empty model rejected", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: prov-agent
    role: [analyst]
    provider: openrouter
    prompt_templates:
      analyst: "x"
`)
		_, err := LoadProject(dir)
		if err == nil || !strings.Contains(err.Error(), "missing model") {
			t.Fatalf("expected missing model error, got: %v", err)
		}
	})

	t.Run("CLI agent parses and validates without provider", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `agents:
  - name: claude-cli-agent
    role: [analyst]
    driver: claude-code-cli
    prompt_templates:
      analyst: "x"
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		var found *AgentConfig
		for i := range cfg.Agents {
			if cfg.Agents[i].Name == "claude-cli-agent" {
				found = &cfg.Agents[i]
				break
			}
		}
		if found == nil {
			t.Fatal("claude-cli-agent not found")
		}
		if found.Provider != "" {
			t.Errorf("expected empty provider, got %q", found.Provider)
		}
	})
}

// ---------------------------------------------------------------------------
// inline-driver-provider-abstraction-3-be Milestone 5 — config validation
// for inline provider bindings (FR-6)
// ---------------------------------------------------------------------------

func TestProjectConfig_InlineAgentProviderRequiresModel(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `agents:
  - name: idea-capture
    role: [analyst]
    driver: inline
    provider: local-llama
    prompt_templates:
      idea-capture: "x"
`)
	_, err := LoadProject(dir)
	if err == nil || !strings.Contains(err.Error(), "missing model") {
		t.Fatalf("expected missing model error, got: %v", err)
	}
}

func TestProjectConfig_InlineAgentNoProviderValidatesAsToday(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `agents:
  - name: idea-capture
    role: [analyst]
    driver: inline
    model: claude-sonnet-4-6
    prompt_templates:
      idea-capture: "x"
`)
	if _, err := LoadProject(dir); err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
}

func TestValidateAgentProviders(t *testing.T) {
	t.Run("inline agent with unregistered provider is rejected", func(t *testing.T) {
		cfg := &Project{Agents: []AgentConfig{{
			Name:     "idea-capture",
			Driver:   "inline",
			Provider: "ghost",
			Model:    "m",
		}}}
		err := ValidateAgentProviders(cfg, []ProviderConfig{{Name: "local-llama"}})
		if err == nil || !strings.Contains(err.Error(), "idea-capture") || !strings.Contains(err.Error(), "ghost") {
			t.Fatalf("expected error naming agent and provider, got: %v", err)
		}
	})

	t.Run("inline agent with registered provider passes", func(t *testing.T) {
		cfg := &Project{Agents: []AgentConfig{{
			Name:     "idea-capture",
			Driver:   "inline",
			Provider: "local-llama",
			Model:    "m",
		}}}
		if err := ValidateAgentProviders(cfg, []ProviderConfig{{Name: "local-llama"}}); err != nil {
			t.Fatalf("ValidateAgentProviders: %v", err)
		}
	})

	t.Run("inline agent with no provider passes regardless of app config", func(t *testing.T) {
		cfg := &Project{Agents: []AgentConfig{{
			Name:   "idea-capture",
			Driver: "inline",
			Model:  "claude-sonnet-4-6",
		}}}
		if err := ValidateAgentProviders(cfg, nil); err != nil {
			t.Fatalf("ValidateAgentProviders: %v", err)
		}
	})

	t.Run("non-inline agent with unregistered provider is not this check's concern", func(t *testing.T) {
		cfg := &Project{Agents: []AgentConfig{{
			Name:     "async-agent",
			Driver:   "openai-compatible",
			Provider: "ghost",
			Model:    "m",
		}}}
		if err := ValidateAgentProviders(cfg, nil); err != nil {
			t.Fatalf("ValidateAgentProviders: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// switch-provider-3-be Milestone 1 — fallback config, failover policy,
// provider templates
// ---------------------------------------------------------------------------

func TestAgentConfig_FallbackFieldsRoundTrip(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `agents:
  - name: analyst-agent
    role: [analyst]
    driver: openai-compatible
    provider: anthropic-cloud
    model: claude-3-7-sonnet
    fallback_provider: gemini-cloud
    fallback_model: gemini-2.5-flash
    primary_provider: anthropic-cloud
    primary_model: claude-3-7-sonnet
    prompt_templates:
      analyst: "x"
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	ag := cfg.Agents[0]
	if ag.FallbackProvider != "gemini-cloud" {
		t.Errorf("fallback_provider: got %q", ag.FallbackProvider)
	}
	if ag.FallbackModel != "gemini-2.5-flash" {
		t.Errorf("fallback_model: got %q", ag.FallbackModel)
	}
	if ag.PrimaryProvider != "anthropic-cloud" {
		t.Errorf("primary_provider: got %q", ag.PrimaryProvider)
	}
	if ag.PrimaryModel != "claude-3-7-sonnet" {
		t.Errorf("primary_model: got %q", ag.PrimaryModel)
	}
}

func TestValidateProject_FallbackProviderSameAsProvider(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `agents:
  - name: analyst-agent
    role: [analyst]
    driver: openai-compatible
    provider: anthropic-cloud
    model: claude-3-7-sonnet
    fallback_provider: anthropic-cloud
    fallback_model: claude-3-7-sonnet
    prompt_templates:
      analyst: "x"
`)
	_, err := LoadProject(dir)
	if err == nil || !strings.Contains(err.Error(), "fallback_provider must differ from provider") {
		t.Fatalf("expected fallback_provider==provider error, got: %v", err)
	}
}

func TestValidateProject_FallbackProviderMissingModel(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `agents:
  - name: analyst-agent
    role: [analyst]
    driver: openai-compatible
    provider: anthropic-cloud
    model: claude-3-7-sonnet
    fallback_provider: gemini-cloud
    prompt_templates:
      analyst: "x"
`)
	_, err := LoadProject(dir)
	if err == nil || !strings.Contains(err.Error(), "missing fallback_model") {
		t.Fatalf("expected missing fallback_model error, got: %v", err)
	}
}

func TestEffectiveFailoverConfig_Defaults(t *testing.T) {
	dir := writeMinimalProjectConfig(t, "")
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	eff := cfg.EffectiveFailoverConfig()
	if eff.Enabled == nil || !*eff.Enabled {
		t.Errorf("expected Enabled=true by default")
	}
	if eff.AutoSwitch == nil || *eff.AutoSwitch {
		t.Errorf("expected AutoSwitch=false by default")
	}
	if len(eff.SwitchOnKinds) != 3 {
		t.Errorf("expected 3 default switch_on_kinds, got %v", eff.SwitchOnKinds)
	}
	if eff.MaxFailoversPerRun != 1 {
		t.Errorf("expected MaxFailoversPerRun=1, got %d", eff.MaxFailoversPerRun)
	}
	if eff.ProbeIntervalSeconds != 60 {
		t.Errorf("expected ProbeIntervalSeconds=60, got %d", eff.ProbeIntervalSeconds)
	}
}

func TestEffectiveFailoverConfig_Overrides(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `provider_failover:
  enabled: true
  auto_switch: true
  switch_on_kinds: [overloaded]
  max_failovers_per_run: 3
  probe_interval_seconds: 30
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	eff := cfg.EffectiveFailoverConfig()
	if eff.AutoSwitch == nil || !*eff.AutoSwitch {
		t.Errorf("expected AutoSwitch=true override")
	}
	if len(eff.SwitchOnKinds) != 1 || eff.SwitchOnKinds[0] != "overloaded" {
		t.Errorf("expected switch_on_kinds override, got %v", eff.SwitchOnKinds)
	}
	if eff.MaxFailoversPerRun != 3 {
		t.Errorf("expected MaxFailoversPerRun=3 override, got %d", eff.MaxFailoversPerRun)
	}
	if eff.ProbeIntervalSeconds != 30 {
		t.Errorf("expected ProbeIntervalSeconds=30 override, got %d", eff.ProbeIntervalSeconds)
	}
}

func TestValidateProject_InvalidSwitchOnKind(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `provider_failover:
  switch_on_kinds: [bogus]
`)
	_, err := LoadProject(dir)
	if err == nil || !strings.Contains(err.Error(), "unrecognized kind") {
		t.Fatalf("expected unrecognized kind error, got: %v", err)
	}
}

func TestProviderTemplates_ParseAndValidate(t *testing.T) {
	t.Run("valid template parses", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `provider_templates:
  - name: local-ai
    description: Route everything to local Ollama
    agents:
      analyst-agent:
        provider: local-ollama
        model: llama3
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if len(cfg.ProviderTemplates) != 1 {
			t.Fatalf("expected 1 template, got %d", len(cfg.ProviderTemplates))
		}
		tpl := cfg.ProviderTemplates[0]
		if tpl.Name != "local-ai" {
			t.Errorf("name: got %q", tpl.Name)
		}
		binding, ok := tpl.Agents["analyst-agent"]
		if !ok {
			t.Fatal("expected binding for analyst-agent")
		}
		if binding.Provider != "local-ollama" || binding.Model != "llama3" {
			t.Errorf("binding: got %+v", binding)
		}
	})

	t.Run("duplicate template name rejected", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `provider_templates:
  - name: local-ai
    agents:
      analyst-agent: {provider: local-ollama, model: llama3}
  - name: local-ai
    agents:
      analyst-agent: {provider: local-ollama, model: llama3}
`)
		_, err := LoadProject(dir)
		if err == nil || !strings.Contains(err.Error(), "duplicate name") {
			t.Fatalf("expected duplicate name error, got: %v", err)
		}
	})

	t.Run("empty agents map rejected", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `provider_templates:
  - name: empty-template
    agents: {}
`)
		_, err := LoadProject(dir)
		if err == nil || !strings.Contains(err.Error(), "agents must not be empty") {
			t.Fatalf("expected empty agents error, got: %v", err)
		}
	})
}

func TestEffectiveSwitchoverPolicy_CompleteByConstruction(t *testing.T) {
	dir := writeMinimalProjectConfig(t, "")
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	eff := cfg.EffectiveSwitchoverPolicy()
	if eff.AutomatedSwitchover {
		t.Error("expected automated_switchover disabled by default (FR-2.1)")
	}
	if len(eff.Actions) != len(SwitchoverReasons) {
		t.Fatalf("expected one action per known reason, got %d actions for %d reasons", len(eff.Actions), len(SwitchoverReasons))
	}
	for _, reason := range SwitchoverReasons {
		action, ok := eff.Actions[reason]
		if !ok {
			t.Errorf("missing action for reason %q", reason)
			continue
		}
		if !validSwitchoverActions[action] {
			t.Errorf("reason %q: unrecognized action %q", reason, action)
		}
	}
	// FR-2.3 "else" columns: with automated switchover disabled, every
	// would-be-failover reason defaults to pause_queue.
	for _, reason := range []string{SwitchoverReasonRateLimit, SwitchoverReasonOverloaded, SwitchoverReasonUnreachable, SwitchoverReasonAuthError, SwitchoverReasonInsufficientCredits} {
		if eff.Actions[reason] != SwitchoverActionPauseQueue {
			t.Errorf("reason %q: expected pause_queue when disabled, got %q", reason, eff.Actions[reason])
		}
	}
	if eff.Actions[SwitchoverReasonProviderDisconnected] != SwitchoverActionRetryInPlace {
		t.Errorf("provider_disconnected: expected retry_in_place, got %q", eff.Actions[SwitchoverReasonProviderDisconnected])
	}
	for _, reason := range []string{SwitchoverReasonModelNotFound, SwitchoverReasonModelUnloaded, SwitchoverReasonToolsUnsupported, SwitchoverReasonContextWindowExceeded, SwitchoverReasonTurnTokenCeiling, SwitchoverReasonMaxIterationsReached, SwitchoverReasonTimeout} {
		if eff.Actions[reason] != SwitchoverActionFailRun {
			t.Errorf("reason %q: expected fail_run, got %q", reason, eff.Actions[reason])
		}
	}
}

func TestEffectiveSwitchoverPolicy_EnabledDefaultsToFailover(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `switchover:
  automated_switchover: true
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	eff := cfg.EffectiveSwitchoverPolicy()
	if !eff.AutomatedSwitchover {
		t.Error("expected automated_switchover enabled")
	}
	for _, reason := range []string{SwitchoverReasonRateLimit, SwitchoverReasonOverloaded, SwitchoverReasonUnreachable, SwitchoverReasonAuthError, SwitchoverReasonInsufficientCredits} {
		if eff.Actions[reason] != SwitchoverActionFailover {
			t.Errorf("reason %q: expected failover when enabled, got %q", reason, eff.Actions[reason])
		}
	}
}

func TestEffectiveSwitchoverPolicy_EventsOverrideDefaults(t *testing.T) {
	dir := writeMinimalProjectConfig(t, `switchover:
  automated_switchover: true
  events:
    rate_limit: pause_queue
    timeout: retry_in_place
`)
	cfg, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	eff := cfg.EffectiveSwitchoverPolicy()
	if eff.Actions[SwitchoverReasonRateLimit] != SwitchoverActionPauseQueue {
		t.Errorf("rate_limit override: got %q", eff.Actions[SwitchoverReasonRateLimit])
	}
	if eff.Actions[SwitchoverReasonTimeout] != SwitchoverActionRetryInPlace {
		t.Errorf("timeout override: got %q", eff.Actions[SwitchoverReasonTimeout])
	}
	// Reasons not overridden still get the enabled-default.
	if eff.Actions[SwitchoverReasonOverloaded] != SwitchoverActionFailover {
		t.Errorf("overloaded (not overridden): got %q", eff.Actions[SwitchoverReasonOverloaded])
	}
}

func TestEffectiveSwitchoverPolicy_LegacyBackCompat(t *testing.T) {
	t.Run("legacy auto_switch enables failover when switchover block unset", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `provider_failover:
  auto_switch: true
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		eff := cfg.EffectiveSwitchoverPolicy()
		if !eff.AutomatedSwitchover {
			t.Error("expected legacy auto_switch to enable automated_switchover")
		}
		if eff.Actions[SwitchoverReasonOverloaded] != SwitchoverActionFailover {
			t.Errorf("overloaded: got %q", eff.Actions[SwitchoverReasonOverloaded])
		}
	})

	t.Run("new switchover block supersedes legacy auto_switch", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `provider_failover:
  auto_switch: true
switchover:
  automated_switchover: false
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		eff := cfg.EffectiveSwitchoverPolicy()
		if eff.AutomatedSwitchover {
			t.Error("expected switchover.automated_switchover=false to supersede legacy auto_switch=true")
		}
	})

	t.Run("legacy switch_on_kinds restricts which reasons fail over", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `provider_failover:
  auto_switch: true
  switch_on_kinds: [overloaded]
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		eff := cfg.EffectiveSwitchoverPolicy()
		if eff.Actions[SwitchoverReasonOverloaded] != SwitchoverActionFailover {
			t.Errorf("overloaded (in switch_on_kinds): got %q", eff.Actions[SwitchoverReasonOverloaded])
		}
		if eff.Actions[SwitchoverReasonRateLimit] != SwitchoverActionPauseQueue {
			t.Errorf("rate_limit (excluded from switch_on_kinds): got %q", eff.Actions[SwitchoverReasonRateLimit])
		}
		// auth_error isn't part of the legacy switch_on_kinds vocabulary, so
		// it is unaffected by the restriction.
		if eff.Actions[SwitchoverReasonAuthError] != SwitchoverActionFailover {
			t.Errorf("auth_error (not in legacy vocabulary): got %q", eff.Actions[SwitchoverReasonAuthError])
		}
	})
}

func TestValidateProject_SwitchoverEvents(t *testing.T) {
	t.Run("unrecognized reason rejected", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `switchover:
  events:
    bogus_reason: fail_run
`)
		_, err := LoadProject(dir)
		if err == nil || !strings.Contains(err.Error(), "unrecognized reason") {
			t.Fatalf("expected unrecognized reason error, got: %v", err)
		}
	})

	t.Run("unrecognized action rejected", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `switchover:
  events:
    timeout: reboot_the_server
`)
		_, err := LoadProject(dir)
		if err == nil || !strings.Contains(err.Error(), "unrecognized action") {
			t.Fatalf("expected unrecognized action error, got: %v", err)
		}
	})

	t.Run("valid events parse", func(t *testing.T) {
		dir := writeMinimalProjectConfig(t, `switchover:
  automated_switchover: true
  events:
    timeout: fail_run
    provider_disconnected: retry_in_place
`)
		cfg, err := LoadProject(dir)
		if err != nil {
			t.Fatalf("LoadProject: %v", err)
		}
		if cfg.Switchover.Events["timeout"] != "fail_run" {
			t.Errorf("expected events round-trip, got %+v", cfg.Switchover.Events)
		}
	})
}
