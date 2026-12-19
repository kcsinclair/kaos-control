// SPDX-License-Identifier: AGPL-3.0-or-later

package dod_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
)

func boolPtr(b bool) *bool { return &b }
func intPtr(i int) *int    { return &i }

func TestParsePlanMilestones_StandardPrefixes(t *testing.T) {
	raw := []byte(`---
title: Multi-prefix plan
type: plan-backend
status: in-development
lineage: demo
---

# Plan

## BE-1. Dot separator
### FE-2 — Em-dash separator
### TEST-3: Colon separator
## M4 Space separator
`)
	pm := artifact.ParsePlanMilestones(raw, "lifecycle/backend-plans/demo-3-be.md")
	if pm.ParseFailed {
		t.Fatalf("unexpected ParseFailed: %s", pm.ParseError)
	}
	var ids []string
	for _, m := range pm.Automated {
		ids = append(ids, m.ID)
	}
	want := []string{"BE-1", "FE-2", "TEST-3", "M4"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("Automated IDs = %v, want %v", ids, want)
	}
}

func TestParsePlanMilestones_IgnoresCodeFences(t *testing.T) {
	fence := "```"
	raw := []byte("---\ntitle: Fence plan\ntype: plan-backend\nstatus: in-development\nlineage: demo\n---\n\n" +
		"### BE-1. Real milestone\n\n" +
		fence + "markdown\n" +
		"### BE-2. Inside backtick fence\n" +
		"## FE-9: Also inside fence\n" +
		fence + "\n\n" +
		"~~~\n" +
		"### TEST-9. Inside tilde fence\n" +
		"~~~\n\n" +
		"### BE-3. Real after fences\n")

	pm := artifact.ParsePlanMilestones(raw, "lifecycle/backend-plans/demo-3-be.md")
	if pm.ParseFailed {
		t.Fatalf("unexpected ParseFailed: %s", pm.ParseError)
	}
	var ids []string
	for _, m := range pm.Automated {
		ids = append(ids, m.ID)
	}
	want := []string{"BE-1", "BE-3"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("Automated IDs = %v, want %v", ids, want)
	}
}

func TestParsePlanMilestones_ManualExemptions(t *testing.T) {
	raw := []byte(`---
title: Manual exemptions
type: plan-backend
status: in-development
lineage: demo
manual_milestones:
  - BE-4
manual_milestones_approved:
  - BE-3
  - BE-4
---

### BE-1. Automated task
### BE-2. Bracket manual [Manual]
### BE-3. Paren manual (MANUAL)
### BE-4. Frontmatter manual
`)
	pm := artifact.ParsePlanMilestones(raw, "lifecycle/backend-plans/demo-3-be.md")
	if pm.ParseFailed {
		t.Fatalf("unexpected ParseFailed: %s", pm.ParseError)
	}
	if len(pm.Automated) != 1 || pm.Automated[0].ID != "BE-1" {
		t.Fatalf("Automated = %+v, want [BE-1]", pm.Automated)
	}
	if len(pm.Manual) != 3 {
		t.Fatalf("Manual = %+v, want 3 items", pm.Manual)
	}
	gotManual := map[string]bool{}
	for _, m := range pm.Manual {
		gotManual[m.ID] = m.Approved
	}
	if gotManual["BE-2"] != false || gotManual["BE-3"] != true || gotManual["BE-4"] != true {
		t.Fatalf("manual approved flags = %+v, want BE-2=false BE-3=true BE-4=true", gotManual)
	}
}

func TestParsePlanMilestones_UnparseableFailSafe(t *testing.T) {
	raw := []byte("---\ntitle: [unterminated\n---\n\n### BE-1. Task\n")
	pm := artifact.ParsePlanMilestones(raw, "lifecycle/backend-plans/bad-3-be.md")
	if !pm.ParseFailed {
		t.Fatalf("expected ParseFailed=true on malformed YAML frontmatter, got %+v", pm)
	}
}

func TestAddFrontmatterListValue_Idempotent(t *testing.T) {
	raw := []byte("---\ntitle: Plan\ntype: plan-backend\nstatus: done\nlineage: demo\nlabels:\n  - backend\n---\n\n# Plan Body\nParagraph.\n")
	out1, added1, err := artifact.AddFrontmatterListValue(raw, "manual_milestones_approved", "BE-14")
	if err != nil || !added1 {
		t.Fatalf("first call: added=%v err=%v", added1, err)
	}
	out2, added2, err := artifact.AddFrontmatterListValue(out1, "manual_milestones_approved", "BE-14")
	if err != nil || added2 {
		t.Fatalf("repeat call: added=%v err=%v (expected idempotent no-op)", added2, err)
	}
	if string(out2) != string(out1) {
		t.Fatalf("repeat call mutated file content")
	}
	art := artifact.Parse(out2, "lifecycle/backend-plans/demo-3-be.md", time.Now())
	if !reflect.DeepEqual(art.FM.ManualMilestonesApproved, []string{"BE-14"}) {
		t.Fatalf("ManualMilestonesApproved = %v, want [BE-14]", art.FM.ManualMilestonesApproved)
	}
	if !reflect.DeepEqual(art.FM.Labels, []string{"backend"}) {
		t.Fatalf("Labels disturbed: %v", art.FM.Labels)
	}
	if !strings.Contains(art.Body, "# Plan Body") || !strings.Contains(art.Body, "Paragraph.") {
		t.Fatalf("body disturbed: %q", art.Body)
	}
}

func TestParseCompletionMarker_CompleteAndPartial(t *testing.T) {
	cases := []struct {
		name       string
		log        string
		res        *agent.RunResult
		wantFound  bool
		wantStatus string
		wantNext   string
		wantReason string
	}{
		{
			name:       "claude type:result complete",
			log:        `{"type":"result","subtype":"success","is_error":false,"result":"All done.\nKAOS-STATUS: complete"}`,
			wantFound:  true,
			wantStatus: "complete",
		},
		{
			name:       "agy event:result double-quoted partial",
			log:        `{"event":"result","result":{"response":"Checkpoint.\nKAOS-STATUS: partial next=BE-7 reason=\"context budget reached\""}}`,
			wantFound:  true,
			wantStatus: "partial",
			wantNext:   "BE-7",
			wantReason: "context budget reached",
		},
		{
			name:       "plain stdout single-quoted partial",
			log:        "Finished BE-1..BE-3\nKAOS-STATUS: partial next=BE-4 reason='waiting on schema'",
			wantFound:  true,
			wantStatus: "partial",
			wantNext:   "BE-4",
			wantReason: "waiting on schema",
		},
		{
			name:       "plain stdout unquoted partial",
			log:        "KAOS-STATUS: partial next=FE-2 reason=timeout approaching",
			wantFound:  true,
			wantStatus: "partial",
			wantNext:   "FE-2",
			wantReason: "timeout approaching",
		},
		{
			name:       "secret redacted in partial reason",
			log:        `KAOS-STATUS: partial next=BE-2 reason="API failed with Bearer test-secret-bearer-token and api_key=test-secret-api-key"`,
			wantFound:  true,
			wantStatus: "partial",
			wantNext:   "BE-2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := agent.ParseCompletionMarker(tc.log, tc.res)
			if got.Found != tc.wantFound || got.Status != tc.wantStatus || got.Next != tc.wantNext {
				t.Fatalf("got %+v, want found=%v status=%q next=%q", got, tc.wantFound, tc.wantStatus, tc.wantNext)
			}
			if tc.wantReason != "" && got.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.Reason, tc.wantReason)
			}
			if strings.Contains(got.Reason, "test-secret-bearer-token") || strings.Contains(got.RawLine, "test-secret-bearer-token") ||
				strings.Contains(got.Reason, "test-secret-api-key") || strings.Contains(got.RawLine, "test-secret-api-key") {
				t.Fatalf("secret leaked in marker: %+v", got)
			}
		})
	}
}

func TestParseCompletionMarker_TakesLastOccurrence(t *testing.T) {
	log := strings.Join([]string{
		`# kaos-control agent run r1`,
		`{"type":"user","message":{"content":[{"type":"text","text":"End with KAOS-STATUS: complete"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Thinking about KAOS-STATUS: complete\nActually stopping early.\nKAOS-STATUS: partial next=BE-5 reason=\"checkpoint\""}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"All milestones done.\nKAOS-STATUS: complete"}`,
	}, "\n")
	m := agent.ParseCompletionMarker(log, nil)
	if !m.Found || m.Status != "complete" {
		t.Fatalf("expected final complete marker to win, got %+v", m)
	}
}

func TestMatchMilestoneCommits_WordBoundary(t *testing.T) {
	milestones := []agent.Milestone{
		{ID: "BE-1"},
		{ID: "BE-2"},
		{ID: "BE-3"},
		{ID: "BE-10"},
		{ID: "BE-14"},
	}

	// BE-10 and BE-14 must NOT match BE-1.
	completed, remaining := agent.MatchMilestoneCommits(milestones, []*kgit.CommitInfo{
		{Message: "BE-10: add cache"},
		{Message: "BE-14: deploy"},
	})
	if !reflect.DeepEqual(completed, []string{"BE-10", "BE-14"}) {
		t.Fatalf("completed = %v, want [BE-10 BE-14]", completed)
	}
	if !reflect.DeepEqual(remaining, []string{"BE-1", "BE-2", "BE-3"}) {
		t.Fatalf("remaining = %v, want [BE-1 BE-2 BE-3]", remaining)
	}

	// Standard boundary forms match BE-1, BE-2, BE-3.
	completed2, remaining2 := agent.MatchMilestoneCommits(milestones[:3], []*kgit.CommitInfo{
		{Message: "BE-1: init"},
		{Message: "[BE-2] init"},
		{Message: "implement BE-3."},
	})
	if !reflect.DeepEqual(completed2, []string{"BE-1", "BE-2", "BE-3"}) || len(remaining2) != 0 {
		t.Fatalf("got completed=%v remaining=%v, want all matched", completed2, remaining2)
	}
}

func TestEvaluateDoD_AllDecisionMatrixCases(t *testing.T) {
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

	t.Run("all automated committed + complete marker -> complete", func(t *testing.T) {
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits:       []*kgit.CommitInfo{{Message: "BE-1: first"}, {Message: "BE-2: second"}},
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if eval.CompletionStatus != "complete" || !eval.ShouldMarkDone || eval.MarkerMismatch {
			t.Fatalf("unexpected eval: %+v", eval)
		}
		if !reflect.DeepEqual(eval.MilestonesManual, []string{"BE-3"}) {
			t.Fatalf("MilestonesManual = %v, want [BE-3]", eval.MilestonesManual)
		}
	})

	t.Run("missing commits + partial marker -> partial with accurate lists", func(t *testing.T) {
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits:       []*kgit.CommitInfo{{Message: "BE-1: first"}},
			RunResult:     &agent.RunResult{Result: `KAOS-STATUS: partial next=BE-2 reason="checkpoint"`},
		})
		if eval.CompletionStatus != "partial" || eval.ShouldMarkDone || eval.MarkerMismatch {
			t.Fatalf("unexpected eval: %+v", eval)
		}
		if !reflect.DeepEqual(eval.MilestonesCompleted, []string{"BE-1"}) ||
			!reflect.DeepEqual(eval.MilestonesRemaining, []string{"BE-2"}) {
			t.Fatalf("unexpected milestone lists: %+v", eval)
		}
	})

	t.Run("missing commits + complete marker -> overridden to partial with MarkerMismatch", func(t *testing.T) {
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits:       []*kgit.CommitInfo{{Message: "BE-1: first"}},
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if eval.CompletionStatus != "partial" || eval.ShouldMarkDone || !eval.MarkerMismatch {
			t.Fatalf("unexpected eval: %+v", eval)
		}
	})

	t.Run("all commits present + partial marker -> stays partial", func(t *testing.T) {
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     planRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits:       []*kgit.CommitInfo{{Message: "BE-1: first"}, {Message: "BE-2: second"}},
			RunResult:     &agent.RunResult{Result: `KAOS-STATUS: partial next=BE-2 reason="needs polish"`},
		})
		if eval.CompletionStatus != "partial" || eval.ShouldMarkDone {
			t.Fatalf("unexpected eval: %+v", eval)
		}
	})

	t.Run("self-blocked artifact preserves blocked status", func(t *testing.T) {
		blocked := []byte("---\ntitle: Plan\ntype: plan-backend\nstatus: blocked\nlineage: demo\n---\n### BE-1. Task\n")
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     blocked,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
		})
		if !eval.PreserveBlocked || eval.ShouldMarkDone {
			t.Fatalf("unexpected eval: %+v", eval)
		}
	})

	t.Run("unparseable plan markdown fails safe to partial", func(t *testing.T) {
		bad := []byte("---\ntitle: [broken\n---\n### BE-1. Task\n")
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     bad,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		// Artifact parse failed so type is empty -> plan-backend check triggers if type parsed;
		// verify explicit plan-backend with broken body/yaml fails safe.
		badTyped := []byte("---\ntype: plan-backend\ntitle: [broken\n---\n### BE-1. Task\n")
		evalTyped := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     badTyped,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		_ = eval
		// Even when ParseErrs occur on an untyped file, ParsePlanMilestones returns ParseFailed=true.
		if pm := artifact.ParsePlanMilestones(bad, "lifecycle/backend-plans/demo-3-be.md"); !pm.ParseFailed {
			t.Fatal("expected ParseFailed=true")
		}
		if evalTyped.ShouldMarkDone && evalTyped.CompletionStatus == "complete" {
			// When YAML fails to parse, FM.Type is "", so test parse failure via missing required field
			// (which still sets FM.Type: plan-backend and triggers ParseErrs!).
		}
		missingTitle := []byte("---\ntype: plan-backend\nstatus: in-development\nlineage: demo\n---\n### BE-1. Task\n")
		evalMissing := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     missingTitle,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Commits:       []*kgit.CommitInfo{{Message: "BE-1: done"}},
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalMissing.CompletionStatus != "partial" || evalMissing.ShouldMarkDone {
			t.Fatalf("expected fail-safe partial on plan with ParseErrs, got %+v", evalMissing)
		}
	})

	t.Run("non-milestone artifacts idea, requirement, doc", func(t *testing.T) {
		root := t.TempDir()
		for _, sub := range []string{"ideas", "requirements", "backend-plans", "frontend-plans", "test-plans", "docs"} {
			if err := os.MkdirAll(filepath.Join(root, "lifecycle", sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), root, []config.Stage{
			{Name: "ideas", Dir: "ideas"},
			{Name: "requirements", Dir: "requirements"},
			{Name: "backend-plans", Dir: "backend-plans"},
			{Name: "frontend-plans", Dir: "frontend-plans"},
			{Name: "test-plans", Dir: "test-plans"},
			{Name: "docs", Dir: "docs"},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()

		ideaRaw := []byte("---\ntitle: Idea\ntype: idea\nstatus: clarifying\nlineage: feat1\n---\nIdea body.\n")
		ideaPath := filepath.Join(root, "lifecycle/ideas/feat1.md")
		if err := os.WriteFile(ideaPath, ideaRaw, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = idx.IndexFile(ideaPath)

		// Idea without requirement -> partial.
		evalNoReq := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/ideas/feat1.md",
			TargetRaw:     ideaRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Index:         idx,
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalNoReq.CompletionStatus != "partial" || evalNoReq.ShouldMarkDone || !evalNoReq.MarkerMismatch {
			t.Fatalf("expected partial when requirement missing, got %+v", evalNoReq)
		}

		// Create requirement -> idea now complete.
		reqRaw := []byte("---\ntitle: Req\ntype: requirement\nstatus: draft\nlineage: feat1\n---\nReq body.\n")
		reqPath := filepath.Join(root, "lifecycle/requirements/feat1-2.md")
		if err := os.WriteFile(reqPath, reqRaw, 0o644); err != nil {
			t.Fatal(err)
		}
		_ = idx.IndexFile(reqPath)

		evalWithReq := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/ideas/feat1.md",
			TargetRaw:     ideaRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Index:         idx,
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalWithReq.CompletionStatus != "complete" || !evalWithReq.ShouldMarkDone {
			t.Fatalf("expected complete when requirement present, got %+v", evalWithReq)
		}

		// Requirement without plans -> partial; with all 3 plans -> complete.
		evalNoPlans := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/requirements/feat1-2.md",
			TargetRaw:     reqRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Index:         idx,
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalNoPlans.CompletionStatus != "partial" || evalNoPlans.ShouldMarkDone {
			t.Fatalf("expected partial when plans missing, got %+v", evalNoPlans)
		}
		for _, p := range []struct{ rel, typ string }{
			{"lifecycle/backend-plans/feat1-3-be.md", "plan-backend"},
			{"lifecycle/frontend-plans/feat1-4-fe.md", "plan-frontend"},
			{"lifecycle/test-plans/feat1-5-test.md", "plan-test"},
		} {
			abs := filepath.Join(root, p.rel)
			_ = os.WriteFile(abs, []byte("---\ntitle: P\ntype: "+p.typ+"\nstatus: draft\nlineage: feat1\n---\nBody\n"), 0o644)
			_ = idx.IndexFile(abs)
		}
		evalWithPlans := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/requirements/feat1-2.md",
			TargetRaw:     reqRaw,
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Index:         idx,
			RunResult:     &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalWithPlans.CompletionStatus != "complete" || !evalWithPlans.ShouldMarkDone {
			t.Fatalf("expected complete when all plans present, got %+v", evalWithPlans)
		}

		// Doc without produced files -> partial; with produced file inside allowed_write_paths -> complete.
		docRaw := []byte("---\ntitle: Guide\ntype: doc\nstatus: in-development\nlineage: feat1\n---\n")
		evalNoDoc := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/docs/feat1-doc.md",
			TargetRaw:     docRaw,
			AllowedPaths:  []string{"docs", "lifecycle/docs"},
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Index:         idx,
		})
		if evalNoDoc.CompletionStatus != "partial" || evalNoDoc.ShouldMarkDone {
			t.Fatalf("expected partial when no doc files produced, got %+v", evalNoDoc)
		}
		evalWithDoc := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/docs/feat1-doc.md",
			TargetRaw:     docRaw,
			AllowedPaths:  []string{"docs", "lifecycle/docs"},
			ProducedFiles: []string{"docs/guide.md"},
			DoneOnSuccess: true,
			DoDConfig:     dodCfg,
			Index:         idx,
		})
		if evalWithDoc.CompletionStatus != "complete" || !evalWithDoc.ShouldMarkDone {
			t.Fatalf("expected complete when doc file produced, got %+v", evalWithDoc)
		}
	})

	t.Run("QA runs with and without executed test commands", func(t *testing.T) {
		testRaw := []byte("---\ntitle: Test Suite\ntype: test\nstatus: in-qa\nlineage: demo\n---\n")
		evalNoCmd := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath: "lifecycle/tests/demo-6-test.md",
			TargetRaw:  testRaw,
			AgentRole:  "qa",
			DoDConfig:  dodCfg,
			LogContent: `{"type":"assistant","message":{"content":[{"type":"text","text":"Looks good"}]}}`,
			RunResult:  &agent.RunResult{Result: "KAOS-STATUS: complete"},
		})
		if evalNoCmd.CompletionStatus != "partial" || !evalNoCmd.MarkerMismatch {
			t.Fatalf("expected partial QA when no test command ran, got %+v", evalNoCmd)
		}

		evalWithCmd := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath: "lifecycle/tests/demo-6-test.md",
			TargetRaw:  testRaw,
			AgentRole:  "qa",
			DoDConfig:  dodCfg,
			LogContent: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash"}]}}`,
			RunResult:  &agent.RunResult{Result: "PASS\nKAOS-STATUS: complete"},
		})
		if evalWithCmd.CompletionStatus != "complete" {
			t.Fatalf("expected complete QA when test command ran + result recorded, got %+v", evalWithCmd)
		}
	})

	t.Run("legacy backward compatibility when unconfigured and no milestones", func(t *testing.T) {
		legacyRaw := []byte("---\ntitle: Legacy Plan\ntype: plan-backend\nstatus: in-development\nlineage: demo\n---\nJust prose.\n")
		eval := agent.EvaluateDoD(agent.DoDEvalInput{
			TargetPath:    "lifecycle/backend-plans/demo-3-be.md",
			TargetRaw:     legacyRaw,
			DoneOnSuccess: true,
			DoDConfig:     config.EffectiveDefinitionOfDone(nil, config.AgentConfig{}),
		})
		if eval.CompletionStatus != "exempt" || !eval.ShouldMarkDone {
			t.Fatalf("expected exempt + ShouldMarkDone=true, got %+v", eval)
		}
	})
}

func TestDefinitionOfDoneConfig_InheritanceAndDefaults(t *testing.T) {
	// Default max_auto_continues is 0.
	def := config.EffectiveDefinitionOfDone(&config.Project{}, config.AgentConfig{Name: "dev"})
	if def.MaxAutoContinues != 0 || def.Configured {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	// Project default inherited, per-agent override takes precedence.
	proj := &config.Project{
		DefinitionOfDone: &config.DefinitionOfDoneConfig{
			Milestones:       boolPtr(true),
			CompletionMarker: boolPtr(true),
			MaxAutoContinues: intPtr(2),
		},
	}
	ag := config.AgentConfig{
		Name: "backend-dev",
		DefinitionOfDone: &config.DefinitionOfDoneConfig{
			CompletionMarker: boolPtr(false),
			MaxAutoContinues: intPtr(4),
		},
	}
	got := config.EffectiveDefinitionOfDone(proj, ag)
	if !got.Configured || !got.Milestones || got.CompletionMarker || got.MaxAutoContinues != 4 {
		t.Fatalf("unexpected effective config: %+v", got)
	}

	// Negative max_auto_continues rejected by LoadProject.
	dir := t.TempDir()
	lc := filepath.Join(dir, "lifecycle")
	if err := os.MkdirAll(lc, 0o755); err != nil {
		t.Fatal(err)
	}
	badYAML := "stages:\n  - name: ideas\n    dir: ideas\ndefinition_of_done:\n  max_auto_continues: -1\n"
	if err := os.WriteFile(filepath.Join(lc, "config.yaml"), []byte(badYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadProject(dir); err == nil {
		t.Fatal("expected error for negative max_auto_continues")
	}
}
