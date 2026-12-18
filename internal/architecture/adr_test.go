// SPDX-License-Identifier: AGPL-3.0-or-later

package architecture_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/architecture"
)

func TestNextADRNumber_EmptyDecisionsDir(t *testing.T) {
	root := t.TempDir()
	n, err := architecture.NextADRNumber(root)
	if err != nil {
		t.Fatalf("NextADRNumber: %v", err)
	}
	if n != 1 {
		t.Errorf("want 1, got %d", n)
	}
}

func TestCreateADR_WritesADR0001AndDefaultsToDraft(t *testing.T) {
	root := t.TempDir()
	relPath, err := architecture.CreateADR(root, architecture.ADRRequest{
		Slug:  "adopt-postgres",
		Title: "Adopt Postgres",
		Body:  "Because reasons.",
	})
	if err != nil {
		t.Fatalf("CreateADR: %v", err)
	}
	if relPath != "lifecycle/architecture/decisions/adr-0001-adopt-postgres.md" {
		t.Errorf("relPath: got %q", relPath)
	}
	content := readFile(t, filepath.Join(root, relPath))
	if !strings.Contains(content, "status: draft") {
		t.Errorf("expected default status: draft, got:\n%s", content)
	}
}

func TestNextADRNumber_WithTwoPresent(t *testing.T) {
	root := t.TempDir()
	if _, err := architecture.CreateADR(root, architecture.ADRRequest{Slug: "one", Title: "One"}); err != nil {
		t.Fatalf("CreateADR one: %v", err)
	}
	if _, err := architecture.CreateADR(root, architecture.ADRRequest{Slug: "two", Title: "Two"}); err != nil {
		t.Fatalf("CreateADR two: %v", err)
	}

	n, err := architecture.NextADRNumber(root)
	if err != nil {
		t.Fatalf("NextADRNumber: %v", err)
	}
	if n != 3 {
		t.Fatalf("want 3, got %d", n)
	}

	// Deleting the highest-numbered file lowers the next allocation — numbering
	// derives from files present, not from a persisted counter.
	if err := os.Remove(filepath.Join(root, "lifecycle/architecture/decisions/adr-0002-two.md")); err != nil {
		t.Fatal(err)
	}
	n2, err := architecture.NextADRNumber(root)
	if err != nil {
		t.Fatalf("NextADRNumber after delete: %v", err)
	}
	if n2 != 2 {
		t.Errorf("want 2 after deleting adr-0002, got %d", n2)
	}
}

func TestNextADRNumber_SupersededStillCounts(t *testing.T) {
	root := t.TempDir()
	for i, slug := range []string{"one", "two", "three-superseded"} {
		status := "draft"
		if i == 2 {
			status = "superseded"
		}
		if _, err := architecture.CreateADR(root, architecture.ADRRequest{Slug: slug, Title: slug, Status: status}); err != nil {
			t.Fatalf("CreateADR %s: %v", slug, err)
		}
	}

	n, err := architecture.NextADRNumber(root)
	if err != nil {
		t.Fatalf("NextADRNumber: %v", err)
	}
	if n != 4 {
		t.Errorf("want 4 (superseded adr-0003 still counts), got %d", n)
	}
}

func TestWriteADR0001_IsIdempotent(t *testing.T) {
	root := t.TempDir()
	path1, err := architecture.WriteADR0001(root, "Postgres Modular Monolith", "Go + Vue", "Q: why? A: because.", []string{"Microservices"})
	if err != nil {
		t.Fatalf("first WriteADR0001: %v", err)
	}
	path2, err := architecture.WriteADR0001(root, "Postgres Modular Monolith", "Go + Vue", "Q: why? A: because.", []string{"Microservices"})
	if err != nil {
		t.Fatalf("second WriteADR0001: %v", err)
	}
	if path1 != path2 {
		t.Errorf("expected the same path both times, got %q then %q", path1, path2)
	}

	entries, err := os.ReadDir(filepath.Join(root, "lifecycle/architecture/decisions"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("expected exactly one adr-0001-*.md, got %v", names)
	}
	if !strings.HasPrefix(entries[0].Name(), "adr-0001-") {
		t.Errorf("expected adr-0001-*, got %q", entries[0].Name())
	}

	content := readFile(t, filepath.Join(root, path1))
	if !strings.Contains(content, "status: approved") {
		t.Errorf("expected status: approved, got:\n%s", content)
	}
	if !strings.Contains(content, "## Rejected alternatives") || !strings.Contains(content, "Microservices") {
		t.Errorf("expected rejected-alternatives section, got:\n%s", content)
	}
	if !strings.Contains(content, "created:") {
		t.Errorf("expected a created: field in the ADR frontmatter, got:\n%s", content)
	}
	if !strings.Contains(content, architecture.SelectionADRLabel) {
		t.Errorf("expected %q label in selection ADR frontmatter, got:\n%s", architecture.SelectionADRLabel, content)
	}
}

func TestWriteADR0001_DoesNotCollideWithUnrelatedADR0001(t *testing.T) {
	root := t.TempDir()
	unrelatedPath := filepath.Join(root, "lifecycle/architecture/decisions/adr-0001-no-header-based-client-ip-trust.md")
	unrelatedContent := "---\ntitle: No header-based client IP trust\ntype: adr\nstatus: draft\nlabels:\n  - security\n---\n\nSecurity decision.\n"
	if err := os.MkdirAll(filepath.Dir(unrelatedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedPath, []byte(unrelatedContent), 0o644); err != nil {
		t.Fatal(err)
	}

	path1, err := architecture.WriteADR0001(root, "Modular Monolith", "Go + Vue", "Q: why? A: because.", []string{"Microservices"})
	if err != nil {
		t.Fatalf("first WriteADR0001: %v", err)
	}
	wantPath := "lifecycle/architecture/decisions/adr-0002-adopt-modular-monolith.md"
	if path1 != wantPath {
		t.Fatalf("first WriteADR0001 path = %q, want %q", path1, wantPath)
	}

	// Unrelated adr-0001 must remain completely untouched.
	if got := readFile(t, unrelatedPath); got != unrelatedContent {
		t.Errorf("unrelated adr-0001 was modified:\ngot:\n%s\nwant:\n%s", got, unrelatedContent)
	}

	// Re-running WriteADR0001 must be idempotent on adr-0002 (no adr-0003).
	path2, err := architecture.WriteADR0001(root, "Modular Monolith", "Go + Vue", "Q: updated? A: yes.", nil)
	if err != nil {
		t.Fatalf("second WriteADR0001: %v", err)
	}
	if path2 != path1 {
		t.Errorf("second WriteADR0001 path = %q, want %q", path2, path1)
	}
	entries, err := os.ReadDir(filepath.Join(root, "lifecycle/architecture/decisions"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 ADRs (unrelated adr-0001 + selection adr-0002), got %d", len(entries))
	}
}

func TestWriteADR0001_UpgradesLegacySelectionADRInPlace(t *testing.T) {
	root := t.TempDir()
	legacyPath := filepath.Join(root, "lifecycle/architecture/decisions/adr-0001-adopt-modular-monolith.md")
	legacyContent := "---\ntitle: Adopt Modular Monolith with Go + Vue\ntype: adr\nstatus: approved\ncreated: \"2026-08-01T00:00:00Z\"\n---\n\nOld Q&A.\n"
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o644); err != nil {
		t.Fatal(err)
	}

	gotPath, err := architecture.WriteADR0001(root, "Modular Monolith", "Go + Vue", "New Q&A.", nil)
	if err != nil {
		t.Fatalf("WriteADR0001: %v", err)
	}
	wantPath := "lifecycle/architecture/decisions/adr-0001-adopt-modular-monolith.md"
	if gotPath != wantPath {
		t.Fatalf("got %q, want %q", gotPath, wantPath)
	}
	content := readFile(t, legacyPath)
	if !strings.Contains(content, architecture.SelectionADRLabel) {
		t.Errorf("expected upgraded ADR to carry %q label:\n%s", architecture.SelectionADRLabel, content)
	}
	if !strings.Contains(content, "2026-08-01T00:00:00Z") {
		t.Errorf("expected existing created timestamp to be preserved:\n%s", content)
	}
}

func TestWriteADR0001_ReauthorReadoptPreservesSupersedes(t *testing.T) {
	root := t.TempDir()
	firstRel, err := architecture.WriteADR0001(root, "Modular Monolith", "Go + Vue", "Q1", nil)
	if err != nil {
		t.Fatalf("WriteADR0001: %v", err)
	}
	readoptRel, err := architecture.CreateADR(root, architecture.ADRRequest{
		Slug:   "readopt-static-site",
		Title:  "Re-adopt Static Site with Static HTML",
		Status: "approved",
		Labels: []string{architecture.SelectionADRLabel},
		Body:   "## Selection Q&A\n\nQ2\n\nSupersedes: [" + filepath.Base(firstRel) + "](" + filepath.Base(firstRel) + ")\n",
	})
	if err != nil {
		t.Fatalf("CreateADR readopt: %v", err)
	}
	if err := architecture.Supersede(root, firstRel, readoptRel); err != nil {
		t.Fatalf("Supersede: %v", err)
	}

	gotPath, err := architecture.WriteADR0001(root, "Static Site", "Static HTML", "## Selection Q&A\n\nQ2 updated", nil)
	if err != nil {
		t.Fatalf("WriteADR0001 reauthor: %v", err)
	}
	if gotPath != readoptRel {
		t.Fatalf("expected re-author of %q, got %q", readoptRel, gotPath)
	}
	content := readFile(t, filepath.Join(root, readoptRel))
	if !strings.Contains(content, "title: Re-adopt Static Site with Static HTML") {
		t.Errorf("expected Re-adopt title preserved, got:\n%s", content)
	}
	if !strings.Contains(content, "Supersedes: ["+filepath.Base(firstRel)+"]") {
		t.Errorf("expected Supersedes link preserved, got:\n%s", content)
	}
}

func TestFindLatestSelectionADR(t *testing.T) {
	t.Run("empty dir returns empty", func(t *testing.T) {
		root := t.TempDir()
		got, err := architecture.FindLatestSelectionADR(root)
		if err != nil || got != "" {
			t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("ignores unrelated adr-0001 and draft adopt-postgres", func(t *testing.T) {
		root := t.TempDir()
		if _, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "no-header-based-client-ip-trust",
			Title:  "No header-based client IP trust",
			Status: "draft",
			Labels: []string{"security"},
			Body:   "Body.",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "adopt-postgres",
			Title:  "Adopt Postgres",
			Status: "draft",
			Body:   "Body.",
		}); err != nil {
			t.Fatal(err)
		}
		got, err := architecture.FindLatestSelectionADR(root)
		if err != nil || got != "" {
			t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})

	t.Run("returns highest active selection ADR ignoring unrelated higher ADRs", func(t *testing.T) {
		root := t.TempDir()
		// adr-0001: unrelated
		if _, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "no-header-ip",
			Title:  "No header IP",
			Status: "approved",
		}); err != nil {
			t.Fatal(err)
		}
		// adr-0002: first selection (will be superseded)
		sel1, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "adopt-monolith",
			Title:  "Adopt Monolith with Go",
			Status: "approved",
			Labels: []string{architecture.SelectionADRLabel},
		})
		if err != nil {
			t.Fatal(err)
		}
		// adr-0003: second selection (active)
		sel2, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "readopt-static-site",
			Title:  "Re-adopt Static Site with HTML",
			Status: "approved",
			Labels: []string{architecture.SelectionADRLabel},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := architecture.Supersede(root, sel1, sel2); err != nil {
			t.Fatal(err)
		}
		// adr-0004: unrelated higher-numbered ADR
		if _, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "pure-go-sqlite",
			Title:  "Pure-Go SQLite",
			Status: "approved",
			Labels: []string{"architecture"},
		}); err != nil {
			t.Fatal(err)
		}

		got, err := architecture.FindLatestSelectionADR(root)
		if err != nil {
			t.Fatalf("FindLatestSelectionADR: %v", err)
		}
		if got != sel2 {
			t.Errorf("got %q, want %q", got, sel2)
		}
	})

	t.Run("back-compat detects legacy unlabeled greenfield and readopt ADRs", func(t *testing.T) {
		root := t.TempDir()
		decisionsDir := filepath.Join(root, "lifecycle/architecture/decisions")
		if err := os.MkdirAll(decisionsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Unrelated adr-0001
		if err := os.WriteFile(filepath.Join(decisionsDir, "adr-0001-no-header-ip.md"),
			[]byte("---\ntitle: No header IP\ntype: adr\nstatus: approved\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Pre-marker retrofitted readopt adr-0002 (matches kaos-control repo state)
		if err := os.WriteFile(filepath.Join(decisionsDir, "adr-0002-readopt-modular-monolith.md"),
			[]byte("---\ntitle: Re-adopt Modular Monolith with Go + Vue\ntype: adr\nstatus: approved\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := architecture.FindLatestSelectionADR(root)
		if err != nil {
			t.Fatalf("FindLatestSelectionADR: %v", err)
		}
		want := "lifecycle/architecture/decisions/adr-0002-readopt-modular-monolith.md"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("all selection ADRs superseded returns empty", func(t *testing.T) {
		root := t.TempDir()
		if _, err := architecture.CreateADR(root, architecture.ADRRequest{
			Slug:   "adopt-monolith",
			Title:  "Adopt Monolith with Go",
			Status: "superseded",
			Labels: []string{architecture.SelectionADRLabel},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := architecture.FindLatestSelectionADR(root)
		if err != nil || got != "" {
			t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})
}

func TestCreateADR_StampsLabelsWhenProvided(t *testing.T) {
	root := t.TempDir()
	relPath, err := architecture.CreateADR(root, architecture.ADRRequest{
		Slug:   "readopt-monolith",
		Title:  "Re-adopt Monolith with Go",
		Status: "approved",
		Labels: []string{architecture.SelectionADRLabel},
		Body:   "Body.",
	})
	if err != nil {
		t.Fatalf("CreateADR: %v", err)
	}
	content := readFile(t, filepath.Join(root, relPath))
	if !strings.Contains(content, "labels:") || !strings.Contains(content, architecture.SelectionADRLabel) {
		t.Errorf("expected labels with %q, got:\n%s", architecture.SelectionADRLabel, content)
	}
}

func TestCreateADR_DefaultStatusIsDraftWhenEmpty(t *testing.T) {
	root := t.TempDir()
	relPath, err := architecture.CreateADR(root, architecture.ADRRequest{Slug: "x", Title: "X", Status: ""})
	if err != nil {
		t.Fatalf("CreateADR: %v", err)
	}
	content := readFile(t, filepath.Join(root, relPath))
	if !strings.Contains(content, "status: draft") {
		t.Errorf("expected status: draft, got:\n%s", content)
	}
}

// The slug arrives from the API and becomes part of the filename; a slug
// carrying path separators must not write outside decisions/.
func TestCreateADR_SlugCannotEscapeDecisionsDir(t *testing.T) {
	root := t.TempDir()
	relPath, err := architecture.CreateADR(root, architecture.ADRRequest{
		Slug:  "x/../../../../escaped",
		Title: "Traversal attempt",
	})
	if err != nil {
		t.Fatalf("CreateADR: %v", err)
	}
	if relPath != "lifecycle/architecture/decisions/adr-0001-x-escaped.md" {
		t.Errorf("relPath: got %q, want the slug normalised inside decisions/", relPath)
	}
	if _, err := os.Stat(filepath.Join(root, "..", "escaped.md")); err == nil {
		t.Error("CreateADR wrote outside the project root")
	}
}
