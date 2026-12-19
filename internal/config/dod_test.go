// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func boolPtr(b bool) *bool { return &b }
func intPtr(i int) *int    { return &i }

func TestEffectiveDefinitionOfDone(t *testing.T) {
	t.Run("unconfigured defaults", func(t *testing.T) {
		got := EffectiveDefinitionOfDone(&Project{}, AgentConfig{Name: "dev"})
		if got.Configured {
			t.Errorf("Configured = true, want false")
		}
		if !got.Milestones || !got.CompletionMarker || got.MaxAutoContinues != 0 {
			t.Errorf("unexpected defaults: %+v", got)
		}
	})

	t.Run("project defaults overridden by agent", func(t *testing.T) {
		proj := &Project{
			DefinitionOfDone: &DefinitionOfDoneConfig{
				Milestones:       boolPtr(true),
				CompletionMarker: boolPtr(false),
				MaxAutoContinues: intPtr(2),
			},
		}
		ag := AgentConfig{
			Name: "dev",
			DefinitionOfDone: &DefinitionOfDoneConfig{
				CompletionMarker: boolPtr(true),
				MaxAutoContinues: intPtr(5),
			},
		}
		got := EffectiveDefinitionOfDone(proj, ag)
		if !got.Configured {
			t.Errorf("Configured = false, want true")
		}
		if !got.Milestones {
			t.Errorf("Milestones = false, want true (inherited from project)")
		}
		if !got.CompletionMarker {
			t.Errorf("CompletionMarker = false, want true (overridden by agent)")
		}
		if got.MaxAutoContinues != 5 {
			t.Errorf("MaxAutoContinues = %d, want 5", got.MaxAutoContinues)
		}
	})

	t.Run("agent only configured", func(t *testing.T) {
		ag := AgentConfig{
			Name: "dev",
			DefinitionOfDone: &DefinitionOfDoneConfig{
				Milestones: boolPtr(false),
			},
		}
		got := EffectiveDefinitionOfDone(nil, ag)
		if !got.Configured {
			t.Errorf("Configured = false, want true")
		}
		if got.Milestones {
			t.Errorf("Milestones = true, want false")
		}
		if !got.CompletionMarker {
			t.Errorf("CompletionMarker = false, want true default")
		}
		if got.MaxAutoContinues != 0 {
			t.Errorf("MaxAutoContinues = %d, want 0 default", got.MaxAutoContinues)
		}
	})
}

func TestLoadProjectDefinitionOfDone(t *testing.T) {
	dir := t.TempDir()
	lcDir := filepath.Join(dir, "lifecycle")
	if err := os.MkdirAll(lcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlCfg := `
stages:
  - name: ideas
    dir: ideas
definition_of_done:
  milestones: true
  completion_marker: true
  max_auto_continues: 2
agents:
  - name: backend-dev
    role: [backend-developer]
    driver: shell-stub
    definition_of_done:
      max_auto_continues: 3
      completion_marker: false
`
	if err := os.WriteFile(filepath.Join(lcDir, "config.yaml"), []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(dir)
	if err != nil {
		t.Fatalf("LoadProject failed: %v", err)
	}
	if proj.DefinitionOfDone == nil || proj.DefinitionOfDone.MaxAutoContinues == nil || *proj.DefinitionOfDone.MaxAutoContinues != 2 {
		t.Fatalf("unexpected project DefinitionOfDone: %+v", proj.DefinitionOfDone)
	}
	var dev AgentConfig
	for _, ag := range proj.Agents {
		if ag.Name == "backend-dev" {
			dev = ag
			break
		}
	}
	resolved := EffectiveDefinitionOfDone(proj, dev)
	if !resolved.Configured || !resolved.Milestones || resolved.CompletionMarker || resolved.MaxAutoContinues != 3 {
		t.Fatalf("unexpected resolved DoD: %+v", resolved)
	}
}

func TestLoadProjectDefinitionOfDoneRejectsNegativeMaxAutoContinues(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "project negative",
			yaml: `
stages:
  - name: ideas
    dir: ideas
definition_of_done:
  max_auto_continues: -1
`,
		},
		{
			name: "agent negative",
			yaml: `
stages:
  - name: ideas
    dir: ideas
agents:
  - name: backend-dev
    role: [backend-developer]
    driver: shell-stub
    definition_of_done:
      max_auto_continues: -2
`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lcDir := filepath.Join(dir, "lifecycle")
			if err := os.MkdirAll(lcDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(lcDir, "config.yaml"), []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadProject(dir)
			if err == nil {
				t.Fatal("expected error for negative max_auto_continues, got nil")
			}
			if !strings.Contains(err.Error(), "max_auto_continues") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
