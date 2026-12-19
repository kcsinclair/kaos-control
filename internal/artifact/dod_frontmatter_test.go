// SPDX-License-Identifier: AGPL-3.0-or-later

package artifact

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseManualMilestonesFrontmatter(t *testing.T) {
	raw := []byte(`---
title: Backend Plan
type: plan-backend
status: in-development
lineage: demo
manual_milestones:
  - BE-14
  - BE-15
manual_milestones_approved:
  - BE-14
---

# Plan body
`)
	art := Parse(raw, "lifecycle/backend-plans/demo-3-be.md", time.Now())
	if len(art.ParseErrs) > 0 {
		t.Fatalf("unexpected parse errors: %v", art.ParseErrs)
	}
	if !reflect.DeepEqual(art.FM.ManualMilestones, []string{"BE-14", "BE-15"}) {
		t.Fatalf("ManualMilestones = %v, want [BE-14 BE-15]", art.FM.ManualMilestones)
	}
	if !reflect.DeepEqual(art.FM.ManualMilestonesApproved, []string{"BE-14"}) {
		t.Fatalf("ManualMilestonesApproved = %v, want [BE-14]", art.FM.ManualMilestonesApproved)
	}
}

func TestAddFrontmatterListValue(t *testing.T) {
	t.Run("absent key", func(t *testing.T) {
		raw := []byte("---\ntitle: Test\ntype: plan-backend\nstatus: in-development\nlineage: demo\n---\n\n# Body\nKeep me.\n")
		out, added, err := AddFrontmatterListValue(raw, "manual_milestones_approved", "BE-14")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !added {
			t.Fatal("expected added=true")
		}
		art := Parse(out, "lifecycle/backend-plans/demo-3-be.md", time.Now())
		if !reflect.DeepEqual(art.FM.ManualMilestonesApproved, []string{"BE-14"}) {
			t.Fatalf("got %v, want [BE-14]", art.FM.ManualMilestonesApproved)
		}
		if !strings.Contains(art.Body, "Keep me.") {
			t.Fatalf("body corrupted: %q", art.Body)
		}

		// Idempotent second call.
		out2, added2, err := AddFrontmatterListValue(out, "manual_milestones_approved", "BE-14")
		if err != nil {
			t.Fatalf("unexpected err on repeat: %v", err)
		}
		if added2 {
			t.Fatal("expected added=false on duplicate")
		}
		if string(out2) != string(out) {
			t.Fatalf("content changed on no-op")
		}
	})

	t.Run("existing block sequence", func(t *testing.T) {
		raw := []byte("---\ntitle: Test\ntype: plan-backend\nstatus: in-development\nlineage: demo\nmanual_milestones_approved:\n    - BE-14\nlabels:\n    - keep\n---\n\nBody\n")
		out, added, err := AddFrontmatterListValue(raw, "manual_milestones_approved", "BE-15")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !added {
			t.Fatal("expected added=true")
		}
		art := Parse(out, "lifecycle/backend-plans/demo-3-be.md", time.Now())
		if !reflect.DeepEqual(art.FM.ManualMilestonesApproved, []string{"BE-14", "BE-15"}) {
			t.Fatalf("got %v, want [BE-14 BE-15]", art.FM.ManualMilestonesApproved)
		}
		if !reflect.DeepEqual(art.FM.Labels, []string{"keep"}) {
			t.Fatalf("labels corrupted: %v", art.FM.Labels)
		}
	})

	t.Run("existing inline sequence", func(t *testing.T) {
		raw := []byte("---\ntitle: Test\ntype: plan-backend\nstatus: in-development\nlineage: demo\nmanual_milestones_approved: [BE-14]\n---\n\nBody\n")
		out, added, err := AddFrontmatterListValue(raw, "manual_milestones_approved", "BE-15")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !added {
			t.Fatal("expected added=true")
		}
		art := Parse(out, "lifecycle/backend-plans/demo-3-be.md", time.Now())
		if !reflect.DeepEqual(art.FM.ManualMilestonesApproved, []string{"BE-14", "BE-15"}) {
			t.Fatalf("got %v, want [BE-14 BE-15]", art.FM.ManualMilestonesApproved)
		}
	})
}
