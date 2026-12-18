// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/architecture"
	"github.com/kaos-control/kaos-control/internal/project"
)

func seedWizardCatalog(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"lifecycle/architecture/architectures/modular-monolith.md": `---
title: Modular Monolith
type: architecture
status: approved
labels:
  - catalog
---

# Modular Monolith
`,
		"lifecycle/architecture/architectures/static-site.md": `---
title: Static Site
type: architecture
status: approved
labels:
  - catalog
---

# Static Site
`,
		"lifecycle/architecture/architectures/event-driven.md": `---
title: Event-Driven
type: architecture
status: approved
labels:
  - catalog
---

# Event-Driven
`,
		"lifecycle/architecture/tech-stacks/go-vue.md": `---
title: Go + Vue
type: tech-stack
status: approved
labels:
  - catalog
related_to:
  - lifecycle/architecture/architectures/modular-monolith.md
---

# Go + Vue
`,
		"lifecycle/architecture/tech-stacks/static-html-js.md": `---
title: Static HTML/JS
type: tech-stack
status: approved
labels:
  - catalog
related_to:
  - lifecycle/architecture/architectures/static-site.md
---

# Static HTML/JS
`,
		"lifecycle/architecture/tech-stacks/go-nats.md": `---
title: Go + NATS
type: tech-stack
status: approved
labels:
  - catalog
related_to:
  - lifecycle/architecture/architectures/event-driven.md
---

# Go + NATS
`,
	}
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func doWizardGet(t *testing.T, s *Server, p *project.Project) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/p/test/architecture/wizard", nil)
	req = withProjectAndUser(req, p, "po@test")
	w := httptest.NewRecorder()
	s.handleGetArchitectureWizard(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET wizard: status %d; body: %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode GET wizard: %v", err)
	}
	return out
}

func doWizardCommit(t *testing.T, s *Server, p *project.Project, archPath, stackPath string) map[string]any {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"architecture_path": archPath,
		"tech_stack_path":   stackPath,
		"qa":                []map[string]string{{"question": "Scale?", "answer": "Low"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/p/test/architecture/wizard/commit", bytes.NewReader(payload))
	req = withProjectAndUser(req, p, "po@test")
	w := httptest.NewRecorder()
	s.handleCommitArchitectureWizard(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST wizard/commit: status %d; body: %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode commit: %v", err)
	}
	return out
}

// TestArchitectureWizard_RetrofitWithUnrelatedADR0001_DoesNotSupersedeIt
// reproduces the exact defect from lifecycle/defects/wizard-supersedes-unrelated-adr.md:
// a pre-existing unrelated adr-0001-* must not be mistaken for a prior
// architecture-selection ADR, must not be superseded or overwritten, and the
// subsequent selection chain must only link selection ADRs.
func TestArchitectureWizard_RetrofitWithUnrelatedADR0001_DoesNotSupersedeIt(t *testing.T) {
	p, cleanup := newTestProject(t)
	defer cleanup()
	seedWizardCatalog(t, p.Entry.Path)

	unrelatedRel := "lifecycle/architecture/decisions/adr-0001-no-header-based-client-ip-trust.md"
	unrelatedAbs := filepath.Join(p.Entry.Path, filepath.FromSlash(unrelatedRel))
	unrelatedContent := "---\ntitle: No header-based client IP trust\ntype: adr\nstatus: draft\nlabels:\n  - adr\n  - security\n---\n\nSecurity decision.\n"
	if err := os.MkdirAll(filepath.Dir(unrelatedAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedAbs, []byte(unrelatedContent), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{dataDir: t.TempDir()}

	// 1. GET wizard must not report a prior run for an unrelated ADR-0001.
	getBefore := doWizardGet(t, s, p)
	priorBefore, _ := getBefore["prior_run"].(map[string]any)
	if detected, _ := priorBefore["detected"].(bool); detected {
		t.Fatalf("expected prior_run.detected=false when only an unrelated adr-0001 exists, got %v", priorBefore)
	}
	if adrPath, _ := priorBefore["adr_path"].(string); adrPath != "" {
		t.Fatalf("expected prior_run.adr_path empty, got %q", adrPath)
	}

	// 2. First wizard commit on retrofit: allocates adr-0002, supersedes nothing,
	//    stamps architecture-selection label, leaves adr-0001 untouched.
	commit1 := doWizardCommit(t, s, p, "architectures/modular-monolith.md", "tech-stacks/go-vue.md")
	adr1, _ := commit1["adr_path"].(string)
	wantADR1 := "lifecycle/architecture/decisions/adr-0002-adopt-modular-monolith.md"
	if adr1 != wantADR1 {
		t.Fatalf("first commit adr_path = %q, want %q", adr1, wantADR1)
	}
	if sup1, _ := commit1["superseded_adr_path"].(string); sup1 != "" {
		t.Fatalf("first commit superseded_adr_path = %q, want empty", sup1)
	}

	gotUnrelated, err := os.ReadFile(unrelatedAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotUnrelated) != unrelatedContent {
		t.Fatalf("unrelated adr-0001 was modified on retrofit commit:\ngot:\n%s\nwant:\n%s", string(gotUnrelated), unrelatedContent)
	}

	adr1Bytes, err := os.ReadFile(filepath.Join(p.Entry.Path, filepath.FromSlash(adr1)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(adr1Bytes), architecture.SelectionADRLabel) {
		t.Errorf("expected %q label in %s:\n%s", architecture.SelectionADRLabel, adr1, string(adr1Bytes))
	}
	if strings.Contains(string(adr1Bytes), "Supersedes:") {
		t.Errorf("first selection ADR must not contain a Supersedes line:\n%s", string(adr1Bytes))
	}

	// 3. Idempotent re-commit of the same selection updates adr-0002 in place
	//    without creating adr-0003 or touching adr-0001.
	commit1Repeat := doWizardCommit(t, s, p, "architectures/modular-monolith.md", "tech-stacks/go-vue.md")
	if got, _ := commit1Repeat["adr_path"].(string); got != wantADR1 {
		t.Fatalf("idempotent recommit adr_path = %q, want %q", got, wantADR1)
	}
	if sup, _ := commit1Repeat["superseded_adr_path"].(string); sup != "" {
		t.Fatalf("idempotent recommit superseded_adr_path = %q, want empty", sup)
	}

	// 4. Changed selection creates adr-0003-readopt-static-site, supersedes adr-0002
	//    (not adr-0001!), and stamps architecture-selection label on adr-0003.
	commit2 := doWizardCommit(t, s, p, "architectures/static-site.md", "tech-stacks/static-html-js.md")
	adr2, _ := commit2["adr_path"].(string)
	wantADR2 := "lifecycle/architecture/decisions/adr-0003-readopt-static-site.md"
	if adr2 != wantADR2 {
		t.Fatalf("second commit adr_path = %q, want %q", adr2, wantADR2)
	}
	if sup2, _ := commit2["superseded_adr_path"].(string); sup2 != wantADR1 {
		t.Fatalf("second commit superseded_adr_path = %q, want %q", sup2, wantADR1)
	}

	gotUnrelated, err = os.ReadFile(unrelatedAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotUnrelated) != unrelatedContent {
		t.Fatalf("unrelated adr-0001 was modified on changed-selection commit:\ngot:\n%s", string(gotUnrelated))
	}

	adr1After, err := os.ReadFile(filepath.Join(p.Entry.Path, filepath.FromSlash(adr1)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(adr1After), "status: superseded") {
		t.Errorf("expected %s to be marked superseded:\n%s", adr1, string(adr1After))
	}
	adr2Bytes, err := os.ReadFile(filepath.Join(p.Entry.Path, filepath.FromSlash(adr2)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(adr2Bytes), architecture.SelectionADRLabel) {
		t.Errorf("expected %q label in %s:\n%s", architecture.SelectionADRLabel, adr2, string(adr2Bytes))
	}

	// 5. Third changed selection must supersede adr-0003 (most recent selection),
	//    not adr-0002 and not adr-0001.
	commit3 := doWizardCommit(t, s, p, "architectures/event-driven.md", "tech-stacks/go-nats.md")
	adr3, _ := commit3["adr_path"].(string)
	wantADR3 := "lifecycle/architecture/decisions/adr-0004-readopt-event-driven.md"
	if adr3 != wantADR3 {
		t.Fatalf("third commit adr_path = %q, want %q", adr3, wantADR3)
	}
	if sup3, _ := commit3["superseded_adr_path"].(string); sup3 != wantADR2 {
		t.Fatalf("third commit superseded_adr_path = %q, want %q", sup3, wantADR2)
	}
}

// TestArchitectureWizard_LegacyPreMarkerSelectionADR_RecognisedAndSuperseded
// verifies backwards compatibility for projects whose prior selection ADR
// predates the architecture-selection label (both retrofitted readopt and
// greenfield adr-0001-adopt shapes).
func TestArchitectureWizard_LegacyPreMarkerSelectionADR_RecognisedAndSuperseded(t *testing.T) {
	p, cleanup := newTestProject(t)
	defer cleanup()
	seedWizardCatalog(t, p.Entry.Path)

	decisionsDir := filepath.Join(p.Entry.Path, "lifecycle/architecture/decisions")
	if err := os.MkdirAll(decisionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing unrelated adr-0001 + pre-marker retrofitted adr-0002-readopt-*
	unrelatedAbs := filepath.Join(decisionsDir, "adr-0001-no-header-based-client-ip-trust.md")
	unrelatedContent := "---\ntitle: No header-based client IP trust\ntype: adr\nstatus: approved\n---\n\nSecurity.\n"
	if err := os.WriteFile(unrelatedAbs, []byte(unrelatedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	legacySelRel := "lifecycle/architecture/decisions/adr-0002-readopt-modular-monolith.md"
	legacySelAbs := filepath.Join(p.Entry.Path, filepath.FromSlash(legacySelRel))
	if err := os.WriteFile(legacySelAbs,
		[]byte("---\ntitle: Re-adopt Modular Monolith with Go + Vue\ntype: adr\nstatus: approved\n---\n\n## Selection Q&A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Promote modular-monolith + go-vue so SelectionChanged reflects the existing selection.
	if _, err := architecture.Promote(p.Entry.Path, architecture.PromotionRequest{
		ArchitectureCatalogPath: "architectures/modular-monolith.md",
		TechStackCatalogPath:    "tech-stacks/go-vue.md",
	}); err != nil {
		t.Fatal(err)
	}

	s := &Server{dataDir: t.TempDir()}

	getResp := doWizardGet(t, s, p)
	prior, _ := getResp["prior_run"].(map[string]any)
	if got, _ := prior["adr_path"].(string); got != legacySelRel {
		t.Fatalf("prior_run.adr_path = %q, want %q", got, legacySelRel)
	}

	commit := doWizardCommit(t, s, p, "architectures/static-site.md", "tech-stacks/static-html-js.md")
	if sup, _ := commit["superseded_adr_path"].(string); sup != legacySelRel {
		t.Fatalf("superseded_adr_path = %q, want %q", sup, legacySelRel)
	}
	gotUnrelated, err := os.ReadFile(unrelatedAbs)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotUnrelated) != unrelatedContent {
		t.Fatalf("unrelated adr-0001 was modified:\n%s", string(gotUnrelated))
	}
}
