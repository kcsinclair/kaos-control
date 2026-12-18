// SPDX-License-Identifier: AGPL-3.0-or-later

package lint

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/initcmd"
	"github.com/kaos-control/kaos-control/internal/project"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestProject(t *testing.T) (*project.Project, func()) {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"ideas", "requirements", "backend-plans", "frontend-plans", "test-plans", "tests", "defects", "docs", "features", "releases", "architecture"} {
		if err := os.MkdirAll(filepath.Join(dir, "lifecycle", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgYAML := `project: lint-test
users:
  - email: po@test
    roles: [product-owner]
`
	writeFile(t, dir, "lifecycle/config.yaml", cfgYAML)
	cfg, err := config.LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := index.Open(filepath.Join(t.TempDir(), "idx.db"), dir, cfg.Stages)
	if err != nil {
		t.Fatal(err)
	}
	p := &project.Project{
		Entry: &config.ProjectEntry{Name: "lint-test", Path: dir},
		Cfg:   cfg,
		Idx:   idx,
		Hub:   hub.New(),
	}
	return p, func() { idx.Close() }
}

func hasFinding(rep *Report, rule, path string, sev Severity) bool {
	for _, f := range rep.Findings {
		if f.Rule == rule && (path == "" || f.Path == path) && (sev == "" || f.Severity == sev) {
			return true
		}
	}
	return false
}

func TestLintRules(t *testing.T) {
	p, cleanup := newTestProject(t)
	defer cleanup()
	root := p.Entry.Path

	// Clean valid lineage (originating idea + requirement -2)
	writeFile(t, root, "lifecycle/ideas/good.md", `---
title: Good Idea
type: idea
status: draft
lineage: good
created: "2026-12-01T00:00:00Z"
---

# Good Idea
`)
	writeFile(t, root, "lifecycle/requirements/good-2.md", `---
title: Good Req
type: requirement
status: draft
lineage: good
parent: lifecycle/ideas/good.md
created: "2026-12-01T00:00:00Z"
---

# Good Req

## Open Questions

1. First valid question?

> Already answered.

2. Second valid question?
`)

	// Standing reference paths exempt from lineage and index checks
	writeFile(t, root, "lifecycle/architecture/README.md", "# Architecture Catalog\n")
	writeFile(t, root, "lifecycle/architecture/summary.md", `---
title: Arch Summary
type: doc
status: approved
created: "2026-12-01T00:00:00Z"
---

# Summary
`)
	writeFile(t, root, "lifecycle/features/cli-tools.md", `---
title: CLI Tools
type: feature
status: done
created: "2026-12-01T00:00:00Z"
---

# CLI Tools
`)
	writeFile(t, root, "lifecycle/releases/kc-r6.md", `---
title: KC-Release6
type: release
status: active
created: "2026-12-01T00:00:00Z"
---

# Release 6
`)

	// Rule 1: missing-frontmatter (no fence, missing fields, unknown type/status, missing created)
	writeFile(t, root, "lifecycle/ideas/no-fm.md", "# Just markdown\n")
	writeFile(t, root, "lifecycle/ideas/bad-fm.md", `---
title: ""
type: bogus-type
status: bogus-status
---

Body
`)

	// Rule 2: broken-parent (missing + traversal)
	writeFile(t, root, "lifecycle/requirements/orphan-2.md", `---
title: Orphan
type: requirement
status: draft
lineage: orphan
parent: lifecycle/ideas/does-not-exist.md
created: "2026-12-01T00:00:00Z"
---

Body
`)
	writeFile(t, root, "lifecycle/requirements/escape-2.md", `---
title: Escape
type: requirement
status: draft
lineage: escape
parent: ../../etc/passwd
created: "2026-12-01T00:00:00Z"
---

Body
`)

	// Rule 3: invalid-lineage-index (-1, duplicate index, child <= parent)
	writeFile(t, root, "lifecycle/requirements/badidx-1.md", `---
title: Bad -1
type: requirement
status: draft
lineage: badidx
created: "2026-12-01T00:00:00Z"
---

Body
`)
	writeFile(t, root, "lifecycle/backend-plans/dup-2-be.md", `---
title: Dup A
type: plan-backend
status: draft
lineage: dup
created: "2026-12-01T00:00:00Z"
---

Body
`)
	writeFile(t, root, "lifecycle/frontend-plans/dup-2-fe.md", `---
title: Dup B
type: plan-frontend
status: draft
lineage: dup
created: "2026-12-01T00:00:00Z"
---

Body
`)
	writeFile(t, root, "lifecycle/requirements/order-5.md", `---
title: Parent 5
type: requirement
status: draft
lineage: order
created: "2026-12-01T00:00:00Z"
---

Body
`)
	writeFile(t, root, "lifecycle/backend-plans/order-3-be.md", `---
title: Child 3
type: plan-backend
status: draft
lineage: order
parent: lifecycle/requirements/order-5.md
created: "2026-12-01T00:00:00Z"
---

Body
`)

	// Rule 4: misplaced-artifact
	writeFile(t, root, "lifecycle/ideas/wrong-dir-2.md", `---
title: Misplaced Req
type: requirement
status: draft
lineage: wrong-dir
created: "2026-12-01T00:00:00Z"
---

Body
`)

	// Rule 5: unintended-open-questions
	writeFile(t, root, "lifecycle/docs/guide.md", `---
title: Guide
type: doc
status: done
lineage: guide
created: "2026-12-01T00:00:00Z"
---

## open questions

- Should this even be here?
`)

	// Rule 6: unparseable-open-questions (plain prose + * bullet)
	writeFile(t, root, "lifecycle/ideas/bad-oq.md", `---
title: Bad OQ
type: idea
status: draft
lineage: bad-oq
created: "2026-12-01T00:00:00Z"
---

## Open Questions

Should we use Foo or Bar?
* What about Baz?
`)

	rep, err := Run(p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Clean files must not be flagged.
	for _, clean := range []string{
		"lifecycle/ideas/good.md",
		"lifecycle/requirements/good-2.md",
		"lifecycle/architecture/README.md",
		"lifecycle/architecture/summary.md",
		"lifecycle/features/cli-tools.md",
		"lifecycle/releases/kc-r6.md",
	} {
		if hasFinding(rep, "", clean, "") {
			t.Errorf("clean file %s unexpectedly flagged: %+v", clean, rep.Findings)
		}
	}

	checks := []struct {
		rule string
		path string
		sev  Severity
	}{
		{RuleMissingFrontmatter, "lifecycle/ideas/no-fm.md", SeverityError},
		{RuleMissingFrontmatter, "lifecycle/ideas/bad-fm.md", SeverityError},
		{RuleMissingFrontmatter, "lifecycle/ideas/bad-fm.md", SeverityWarning}, // missing created
		{RuleBrokenParent, "lifecycle/requirements/orphan-2.md", SeverityError},
		{RuleBrokenParent, "lifecycle/requirements/escape-2.md", SeverityError},
		{RuleInvalidLineageIndex, "lifecycle/requirements/badidx-1.md", SeverityError},
		{RuleInvalidLineageIndex, "lifecycle/backend-plans/dup-2-be.md", SeverityError},
		{RuleInvalidLineageIndex, "lifecycle/frontend-plans/dup-2-fe.md", SeverityError},
		{RuleInvalidLineageIndex, "lifecycle/backend-plans/order-3-be.md", SeverityError},
		{RuleMisplacedArtifact, "lifecycle/ideas/wrong-dir-2.md", SeverityWarning},
		{RuleUnintendedOpenQuestions, "lifecycle/docs/guide.md", SeverityWarning},
		{RuleUnparseableOpenQuestions, "lifecycle/ideas/bad-oq.md", SeverityError},
	}
	for _, c := range checks {
		if !hasFinding(rep, c.rule, c.path, c.sev) {
			t.Errorf("expected finding (%s, %s, %s); got findings: %+v", c.rule, c.path, c.sev, rep.Findings)
		}
	}
}

func TestLintFix_MisplacedCollisionAndOpenQuestions(t *testing.T) {
	p, cleanup := newTestProject(t)
	defer cleanup()
	root := p.Entry.Path

	// 1. Misplaced requirement with inbound link from a plan.
	writeFile(t, root, "lifecycle/ideas/reloc-2.md", `---
title: Relocate Me
type: requirement
status: draft
lineage: reloc
created: "2026-12-01T00:00:00Z"
---

# Relocate Me
`)
	writeFile(t, root, "lifecycle/backend-plans/reloc-3-be.md", `---
title: Child Plan
type: plan-backend
status: draft
lineage: reloc
parent: lifecycle/ideas/reloc-2.md
created: "2026-12-01T00:00:00Z"
---

Parent is lifecycle/ideas/reloc-2.md.
`)

	// 2. Misplaced requirement that collides with an existing destination file.
	writeFile(t, root, "lifecycle/ideas/collide-2.md", `---
title: Colliding Source
type: requirement
status: draft
lineage: collide-src
created: "2026-12-01T00:00:00Z"
---

Source
`)
	writeFile(t, root, "lifecycle/requirements/collide-2.md", `---
title: Existing Dest
type: requirement
status: draft
lineage: collide-dst
created: "2026-12-01T00:00:00Z"
---

Dest
`)

	// 3. Unparseable open questions with surrounding sections that must stay byte-for-byte intact.
	const oqPrefix = `---
title: Fix OQ
type: idea
status: draft
lineage: fix-oq
created: "2026-12-01T00:00:00Z"
---

# Context

Exact intro paragraph with   spacing.

## Open Questions`
	const oqSuffix = `## Appendix

Exact appendix untouched.
`
	writeFile(t, root, "lifecycle/ideas/fix-oq.md", oqPrefix+"\n\n> Stray quote question?\n* Star bullet question?\nPlain paragraph question?\n\n"+oqSuffix)

	// 4. Unsafe issue (broken parent) must not be modified.
	writeFile(t, root, "lifecycle/requirements/unsafe-2.md", `---
title: Unsafe
type: requirement
status: draft
lineage: unsafe
parent: lifecycle/ideas/missing.md
created: "2026-12-01T00:00:00Z"
---

Unsafe
`)

	if err := p.Idx.Scan(p.Config().Stages); err != nil {
		t.Fatal(err)
	}

	rep, err := Fix(p)
	if err != nil {
		t.Fatalf("Fix: %v", err)
	}

	// Relocated file moved, old path gone, inbound link rewritten, index updated.
	if _, err := os.Stat(filepath.Join(root, "lifecycle/ideas/reloc-2.md")); !os.IsNotExist(err) {
		t.Error("expected old misplaced file to be moved")
	}
	if _, err := os.Stat(filepath.Join(root, "lifecycle/requirements/reloc-2.md")); err != nil {
		t.Errorf("expected relocated file at lifecycle/requirements/reloc-2.md: %v", err)
	}
	childRaw, err := os.ReadFile(filepath.Join(root, "lifecycle/backend-plans/reloc-3-be.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(childRaw), "parent: lifecycle/requirements/reloc-2.md") {
		t.Errorf("expected inbound parent link to be rewritten, got:\n%s", string(childRaw))
	}
	if row, _ := p.Idx.Get("lifecycle/requirements/reloc-2.md"); row == nil {
		t.Error("expected relocated artifact to be indexed at new path")
	}
	if row, _ := p.Idx.Get("lifecycle/ideas/reloc-2.md"); row != nil {
		t.Error("expected old path to be removed from index")
	}

	// Collision must NOT overwrite destination.
	destRaw, _ := os.ReadFile(filepath.Join(root, "lifecycle/requirements/collide-2.md"))
	if !strings.Contains(string(destRaw), "Existing Dest") {
		t.Error("collision destination was overwritten")
	}
	if !hasFinding(rep, RuleMisplacedArtifact, "lifecycle/ideas/collide-2.md", SeverityWarning) {
		t.Error("expected colliding misplaced file to remain in findings")
	}

	// Open questions reformatted and parseable, surrounding sections intact.
	oqRaw, err := os.ReadFile(filepath.Join(root, "lifecycle/ideas/fix-oq.md"))
	if err != nil {
		t.Fatal(err)
	}
	oqStr := string(oqRaw)
	if !strings.HasPrefix(oqStr, oqPrefix) || !strings.HasSuffix(oqStr, oqSuffix) {
		t.Errorf("surrounding sections altered by open-questions fix:\n%s", oqStr)
	}
	qs, ok := artifact.ParseOpenQuestions(oqStr)
	if !ok || len(qs) != 3 {
		t.Fatalf("reformatted open questions did not parse cleanly: ok=%v qs=%+v\nbody:\n%s", ok, qs, oqStr)
	}
	if hasFinding(rep, RuleUnparseableOpenQuestions, "lifecycle/ideas/fix-oq.md", "") {
		t.Errorf("expected unparseable-open-questions to be cleared after Fix")
	}

	// Unsafe issue untouched.
	if !hasFinding(rep, RuleBrokenParent, "lifecycle/requirements/unsafe-2.md", SeverityError) {
		t.Error("expected unsafe broken-parent finding to remain untouched")
	}
}

func TestLintDirectiveWritePathsDriftAndFix(t *testing.T) {
	dir := t.TempDir()
	if _, err := initcmd.ScaffoldProject(initcmd.ScaffoldOptions{
		ProjectRoot: dir,
		ProjectName: "drift-proj",
		OwnerEmail:  "po@test",
	}); err != nil {
		t.Fatalf("ScaffoldProject: %v", err)
	}

	// Promote a tech stack by copying go-vue.md from catalog to architecture root.
	catalogStack := filepath.Join(dir, "lifecycle", "architecture", "tech-stacks", "go-vue.md")
	stackBytes, err := os.ReadFile(catalogStack)
	if err != nil {
		t.Fatalf("reading catalog go-vue.md: %v", err)
	}
	promotedBytes, _ := artifact.RemoveFrontmatterListItem(stackBytes, "labels", "catalog")
	if err := os.WriteFile(filepath.Join(dir, "lifecycle", "architecture", "go-vue.md"), promotedBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Introduce drift into backend-developer's allowed_write_paths in lifecycle/config.yaml.
	cfgPath := filepath.Join(dir, "lifecycle", "config.yaml")
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	drifted := strings.Replace(string(cfgRaw), "allowed_write_paths:\n      - internal/", "allowed_write_paths:\n      - custom-drift-dir/\n      - internal/", 1)
	if drifted == string(cfgRaw) {
		// Fallback: inject custom path right after backend-developer's allowed_write_paths header.
		drifted = strings.Replace(string(cfgRaw), "allowed_write_paths:", "allowed_write_paths:\n      - custom-drift-dir/", 1)
	}
	if err := os.WriteFile(cfgPath, []byte(drifted), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := index.Open(filepath.Join(t.TempDir(), "idx.db"), dir, cfg.Stages)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	p := &project.Project{
		Entry: &config.ProjectEntry{Name: "drift-proj", Path: dir},
		Cfg:   cfg,
		Idx:   idx,
		Hub:   hub.New(),
	}

	rep, err := Run(p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !hasFinding(rep, RuleDirectiveWritePathsDrift, "lifecycle/config.yaml", SeverityWarning) {
		t.Fatalf("expected directive-write-paths-drift finding, got: %+v", rep.Findings)
	}

	after, err := Fix(p)
	if err != nil {
		t.Fatalf("Fix: %v", err)
	}
	if hasFinding(after, RuleDirectiveWritePathsDrift, "lifecycle/config.yaml", "") {
		t.Fatalf("expected directive-write-paths-drift to be resolved after Fix, remaining: %+v", after.Findings)
	}
}

func TestLintPerformance2000Artifacts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 2,000-artifact perf test in -short mode")
	}
	p, cleanup := newTestProject(t)
	defer cleanup()
	root := p.Entry.Path

	for i := 0; i < 2000; i++ {
		rel := fmt.Sprintf("lifecycle/ideas/perfitem%04d.md", i)
		content := fmt.Sprintf("---\ntitle: Perf %d\ntype: idea\nstatus: draft\nlineage: perfitem%04d\ncreated: \"2026-12-01T00:00:00Z\"\n---\n\n# Perf %d\n", i, i, i)
		writeFile(t, root, rel, content)
	}

	start := time.Now()
	rep, err := Run(p)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.FilesScanned != 2000 {
		t.Fatalf("FilesScanned = %d, want 2000", rep.FilesScanned)
	}
	if rep.ErrorCount != 0 {
		t.Fatalf("expected 0 errors on clean fixture, got %d: %+v", rep.ErrorCount, rep.Findings)
	}
	t.Logf("2,000-artifact lint completed in %v", elapsed)
	if elapsed > 500*time.Millisecond {
		t.Errorf("2,000-artifact lint took %v (> 500ms budget)", elapsed)
	}
}
