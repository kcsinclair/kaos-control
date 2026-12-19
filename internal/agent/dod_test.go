// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"reflect"
	"strings"
	"testing"

	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
)

func TestParsePlanMilestones(t *testing.T) {
	fence := "```"
	plan := "---\n" +
		"title: Backend Plan\n" +
		"type: plan-backend\n" +
		"status: in-development\n" +
		"lineage: demo\n" +
		"manual_milestones:\n" +
		"  - BE-4\n" +
		"manual_milestones_approved:\n" +
		"  - BE-4\n" +
		"---\n\n" +
		"# Plan\n\n" +
		"### BE-1. Config extension\n" +
		"Some description.\n\n" +
		fence + "markdown\n" +
		"### BE-99. Example inside code block — must be ignored\n" +
		"## M99 Also ignored\n" +
		fence + "\n\n" +
		"## BE-2: Parser engine\n" +
		"### BE-3 — Manual deployment [manual]\n" +
		"### BE-4. Frontmatter manual milestone\n" +
		"### FE-1. Frontend item\n" +
		"### TEST-1. Test item\n" +
		"## M1 General milestone\n" +
		"### BE-1. Duplicate heading should be ignored\n"
	pm := ParsePlanMilestones([]byte(plan), "lifecycle/backend-plans/demo-3-be.md")
	if pm.ParseFailed {
		t.Fatalf("unexpected ParseFailed: %s", pm.ParseError)
	}

	var gotAuto, gotManual []string
	for _, m := range pm.Automated {
		gotAuto = append(gotAuto, m.ID)
	}
	for _, m := range pm.Manual {
		gotManual = append(gotManual, m.ID)
	}

	wantAuto := []string{"BE-1", "BE-2", "FE-1", "TEST-1", "M1"}
	wantManual := []string{"BE-3", "BE-4"}
	if !reflect.DeepEqual(gotAuto, wantAuto) {
		t.Fatalf("Automated = %v, want %v", gotAuto, wantAuto)
	}
	if !reflect.DeepEqual(gotManual, wantManual) {
		t.Fatalf("Manual = %v, want %v", gotManual, wantManual)
	}
	if pm.Manual[0].Approved {
		t.Errorf("BE-3 should not be approved")
	}
	if !pm.Manual[1].Approved {
		t.Errorf("BE-4 should be approved")
	}
}

func TestParsePlanMilestonesMalformedFrontmatterFailSafe(t *testing.T) {
	bad := "---\ntitle: [broken yaml\n---\n### BE-1. Task\n"
	pm := ParsePlanMilestones([]byte(bad), "lifecycle/backend-plans/bad-3-be.md")
	if !pm.ParseFailed {
		t.Fatalf("expected ParseFailed=true on malformed frontmatter, got %+v", pm)
	}
}

func TestMatchMilestoneCommitsWordBoundaries(t *testing.T) {
	milestones := []Milestone{
		{ID: "BE-1"},
		{ID: "BE-2"},
		{ID: "BE-3"},
		{ID: "BE-4"},
		{ID: "BE-10"},
	}
	commits := []*kgit.CommitInfo{
		{Message: "feat: implement BE-10 only"},
		{Message: "feat: [BE-2] done"},
		{Message: "fix: BE-3. clean up"},
		{Message: "chore: BE-4: finalize"},
	}

	completed, remaining := MatchMilestoneCommits(milestones, commits)
	wantCompleted := []string{"BE-2", "BE-3", "BE-4", "BE-10"}
	wantRemaining := []string{"BE-1"}
	if !reflect.DeepEqual(completed, wantCompleted) {
		t.Fatalf("completed = %v, want %v", completed, wantCompleted)
	}
	if !reflect.DeepEqual(remaining, wantRemaining) {
		t.Fatalf("remaining = %v, want %v", remaining, wantRemaining)
	}
}

func TestParseCompletionMarkerAcrossDrivers(t *testing.T) {
	t.Run("claude stream-json takes last occurrence and ignores prompt echo", func(t *testing.T) {
		log := strings.Join([]string{
			`# run_id: abc`,
			`{"type":"user","message":{"content":[{"type":"text","text":"End with KAOS-STATUS: complete"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"Working...\nKAOS-STATUS: complete\nWait, actually stopping early.\nKAOS-STATUS: partial next=BE-7 reason=\"hit context window\""}]}}`,
		}, "\n")
		m := ParseCompletionMarker(log, nil)
		if !m.Found || m.Status != "partial" || m.Next != "BE-7" || m.Reason != "hit context window" {
			t.Fatalf("unexpected marker: %+v", m)
		}
	})

	t.Run("gemini-cli agy NDJSON result", func(t *testing.T) {
		log := `{"event":"result","result":"Finished all work.\nKAOS-STATUS: complete"}`
		m := ParseCompletionMarker(log, nil)
		if !m.Found || m.Status != "complete" {
			t.Fatalf("unexpected marker: %+v", m)
		}
	})

	t.Run("openai-compatible runResult text redacts secrets", func(t *testing.T) {
		res := &RunResult{
			Result: `Done so far.\nKAOS-STATUS: partial next=BE-4 reason="Bearer sk-ant-secret1234567890 failed"`,
		}
		res.Result = strings.ReplaceAll(res.Result, `\n`, "\n")
		m := ParseCompletionMarker("", res)
		if !m.Found || m.Status != "partial" || m.Next != "BE-4" {
			t.Fatalf("unexpected marker: %+v", m)
		}
		if strings.Contains(m.Reason, "sk-ant-secret1234567890") {
			t.Fatalf("secret leaked in marker reason: %q", m.Reason)
		}
	})
}

func TestEvaluateDoD(t *testing.T) {
	planRaw := []byte(`---
title: Backend Plan
type: plan-backend
status: in-development
lineage: demo
---

### BE-1. First
### BE-2. Second
### BE-3. Deploy [manual]
`)
	dodCfg := config.ResolvedDefinitionOfDone{
		Configured:       true,
		Milestones:       true,
		CompletionMarker: true,
	}

	t.Run("partial commits overrides complete marker", func(t *testing.T) {
		eval := EvaluateDoD(DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits:       []*kgit.CommitInfo{{Message: "feat: BE-1 implemented"}},
			RunResult:     &RunResult{Result: "KAOS-STATUS: complete"},
		})
		if eval.CompletionStatus != "partial" || eval.ShouldMarkDone || !eval.MarkerMismatch {
			t.Fatalf("unexpected eval: %+v", eval)
		}
		if !reflect.DeepEqual(eval.MilestonesCompleted, []string{"BE-1"}) ||
			!reflect.DeepEqual(eval.MilestonesRemaining, []string{"BE-2"}) ||
			!reflect.DeepEqual(eval.MilestonesManual, []string{"BE-3"}) {
			t.Fatalf("unexpected milestone lists: %+v", eval)
		}
	})

	t.Run("all automated commits satisfied ignores manual milestone", func(t *testing.T) {
		eval := EvaluateDoD(DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits: []*kgit.CommitInfo{
				{Message: "feat: BE-1 done"},
				{Message: "feat: BE-2 done"},
			},
			RunResult: &RunResult{Result: "KAOS-STATUS: complete"},
		})
		if eval.CompletionStatus != "complete" || !eval.ShouldMarkDone || eval.MarkerMismatch {
			t.Fatalf("unexpected eval: %+v", eval)
		}
		if !reflect.DeepEqual(eval.MilestonesManual, []string{"BE-3"}) {
			t.Fatalf("expected manual milestone tracked: %+v", eval.MilestonesManual)
		}
	})

	t.Run("explicit partial marker blocks done even when commits exist", func(t *testing.T) {
		eval := EvaluateDoD(DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits: []*kgit.CommitInfo{
				{Message: "feat: BE-1 done"},
				{Message: "feat: BE-2 done"},
			},
			RunResult: &RunResult{Result: `KAOS-STATUS: partial next=BE-2 reason="needs refactor"`},
		})
		if eval.CompletionStatus != "partial" || eval.ShouldMarkDone {
			t.Fatalf("unexpected eval: %+v", eval)
		}
	})

	t.Run("self-blocked artifact preserves blocked status", func(t *testing.T) {
		blockedRaw := []byte("---\ntitle: Plan\ntype: plan-backend\nstatus: blocked\nlineage: demo\n---\n### BE-1. Task\n## Open Questions\n1. Ambiguous?\n")
		eval := EvaluateDoD(DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     blockedRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
		})
		if !eval.PreserveBlocked || eval.ShouldMarkDone || eval.CompletionStatus != "exempt" {
			t.Fatalf("unexpected eval: %+v", eval)
		}
	})

	t.Run("NFR-3 legacy fallback when unconfigured and no milestones", func(t *testing.T) {
		noMilestones := []byte("---\ntitle: Legacy Plan\ntype: plan-backend\nstatus: in-development\nlineage: demo\n---\nJust prose.\n")
		eval := EvaluateDoD(DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     noMilestones,
			DoneOnSuccess: true,
			DoDConfig:     config.EffectiveDefinitionOfDone(nil, config.AgentConfig{}),
		})
		if eval.CompletionStatus != "exempt" || !eval.ShouldMarkDone {
			t.Fatalf("expected legacy done_on_success fallback, got %+v", eval)
		}
	})

	t.Run("QA run verifies test command and outcome", func(t *testing.T) {
		testRaw := []byte("---\ntitle: Tests\ntype: test\nstatus: in-qa\nlineage: demo\n---\n")
		// Missing test execution -> partial
		evalFail := EvaluateDoD(DoDEvalInput{
			TargetPath: "lifecycle/tests/demo-6-test.md",
			TargetRaw:  testRaw,
			AgentRole:  "qa",
			DoDConfig:  dodCfg,
			LogContent: `{"type":"assistant","message":{"content":[{"type":"text","text":"looks fine"}]}}`,
			RunResult:  &RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalFail.CompletionStatus != "partial" || !evalFail.MarkerMismatch {
			t.Fatalf("expected partial QA without test run, got %+v", evalFail)
		}

		// With bash tool_use + clean result -> complete
		evalPass := EvaluateDoD(DoDEvalInput{
			TargetPath: "lifecycle/tests/demo-6-test.md",
			TargetRaw:  testRaw,
			AgentRole:  "qa",
			DoDConfig:  dodCfg,
			LogContent: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash"}]}}`,
			RunResult:  &RunResult{Result: "All tests passed.\nKAOS-STATUS: complete"},
		})
		if evalPass.CompletionStatus != "complete" {
			t.Fatalf("expected complete QA run, got %+v", evalPass)
		}
	})
}

func TestBuildResumePromptAndDirective(t *testing.T) {
	got := BuildResumePrompt(
		[]string{"BE-1", "BE-2", "BE-3", "BE-4", "BE-5", "BE-6"},
		[]string{"BE-7", "BE-8", "BE-9", "BE-10", "BE-11", "BE-12", "BE-13", "BE-14"},
	)
	want := "RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-6]. Resume implementation at milestone BE-7. Remaining milestones: [BE-7..BE-14]."
	if got != want {
		t.Fatalf("BuildResumePrompt = %q, want %q", got, want)
	}

	p := EnsureCompletionMarkerDirective("Do work.")
	if !strings.Contains(p, "KAOS-STATUS: complete") {
		t.Fatalf("expected KAOS-STATUS directive appended")
	}
	if EnsureCompletionMarkerDirective(p) != p {
		t.Fatalf("EnsureCompletionMarkerDirective should be idempotent")
	}
}
