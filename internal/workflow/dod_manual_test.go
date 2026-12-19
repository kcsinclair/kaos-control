// SPDX-License-Identifier: AGPL-3.0-or-later

package workflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/index"
)

func TestManualMilestonesReady(t *testing.T) {
	root := t.TempDir()
	planDir := filepath.Join(root, "lifecycle", "backend-plans")
	if err := os.MkdirAll(planDir, 0o755); err != nil {
		t.Fatal(err)
	}

	planPath := filepath.Join(planDir, "demo-3-be.md")
	content := `---
title: Backend Plan
type: plan-backend
status: done
lineage: demo
manual_milestones:
  - BE-5
---

### BE-1. Auto task
### BE-4. Deploy to prod [manual]
### BE-5. Verify monitoring
`
	if err := os.WriteFile(planPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// Rejected plan with unchecked manual milestone must be ignored.
	rejPath := filepath.Join(planDir, "demo-2-be.md")
	rejContent := `---
title: Old Plan
type: plan-backend
status: rejected
lineage: demo
---

### BE-99. Old manual [manual]
`
	if err := os.WriteFile(rejPath, []byte(rejContent), 0o644); err != nil {
		t.Fatal(err)
	}

	stages := []config.Stage{{Name: "backend-plans", Dir: "backend-plans"}}
	idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), root, stages)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	if err := idx.IndexFile(planPath); err != nil {
		t.Fatal(err)
	}
	if err := idx.IndexFile(rejPath); err != nil {
		t.Fatal(err)
	}

	ready, pending, err := ManualMilestonesReady(idx, root, "demo")
	if err != nil {
		t.Fatalf("ManualMilestonesReady: %v", err)
	}
	if ready {
		t.Fatal("expected ready=false when BE-4 and BE-5 are unapproved")
	}
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending manual milestones, got %+v", pending)
	}

	// Approve both and re-check.
	approvedContent := `---
title: Backend Plan
type: plan-backend
status: done
lineage: demo
manual_milestones:
  - BE-5
manual_milestones_approved:
  - BE-4
  - BE-5
---

### BE-1. Auto task
### BE-4. Deploy to prod [manual]
### BE-5. Verify monitoring
`
	if err := os.WriteFile(planPath, []byte(approvedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.IndexFile(planPath); err != nil {
		t.Fatal(err)
	}

	ready2, pending2, err := ManualMilestonesReady(idx, root, "demo")
	if err != nil {
		t.Fatalf("ManualMilestonesReady after approval: %v", err)
	}
	if !ready2 || len(pending2) != 0 {
		t.Fatalf("expected ready=true, pending=[], got ready=%v pending=%+v", ready2, pending2)
	}
}
