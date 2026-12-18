// SPDX-License-Identifier: AGPL-3.0-or-later

package lint

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/directives"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/sandbox"
)

// Fix applies only safe auto-fixes (misplaced-artifact, unparseable-open-questions,
// and directive-write-paths-drift) to p, re-runs Run afterward, and returns the
// updated Report populated with FixesApplied and any remaining findings.
func Fix(p *project.Project) (*Report, error) {
	if p == nil || p.Entry == nil {
		return nil, fmt.Errorf("lint fix: project is nil")
	}

	initial, err := Run(p)
	if err != nil {
		return nil, err
	}

	projectRoot := p.Entry.Path
	var actions []FixAction
	var gitChanged []string
	relocated := make(map[string]string) // oldRelPath → newRelPath
	needDirectivePatch := false

	// 1. Safe auto-fix: misplaced-artifact
	for _, f := range initial.Findings {
		if f.Rule != RuleMisplacedArtifact || !f.Fixable {
			continue
		}
		act, newRel, changed := fixMisplacedArtifact(p, f.Path)
		actions = append(actions, act)
		if act.Applied {
			relocated[f.Path] = newRel
			gitChanged = append(gitChanged, changed...)
		}
	}

	// 2. Safe auto-fix: unparseable-open-questions
	seenOQ := make(map[string]bool)
	for _, f := range initial.Findings {
		if f.Rule != RuleUnparseableOpenQuestions || !f.Fixable {
			continue
		}
		curPath := f.Path
		if moved, ok := relocated[curPath]; ok {
			curPath = moved
		}
		if seenOQ[curPath] {
			continue
		}
		seenOQ[curPath] = true

		act := fixUnparseableOpenQuestions(p, curPath)
		actions = append(actions, act)
		if act.Applied {
			gitChanged = append(gitChanged, curPath)
		}
	}

	// 3. Safe auto-fix: directive-write-paths-drift
	for _, f := range initial.Findings {
		if f.Rule == RuleDirectiveWritePathsDrift && f.Fixable {
			needDirectivePatch = true
			break
		}
	}
	if needDirectivePatch {
		model, merr := directives.BuildModel(projectRoot)
		if merr != nil {
			actions = append(actions, FixAction{
				Rule:    RuleDirectiveWritePathsDrift,
				Path:    "lifecycle/config.yaml",
				Action:  "sync agent allowed_write_paths",
				Applied: false,
				Detail:  merr.Error(),
			})
		} else {
			res, perr := directives.PatchAgentConfig(projectRoot, model)
			if perr != nil {
				actions = append(actions, FixAction{
					Rule:    RuleDirectiveWritePathsDrift,
					Path:    "lifecycle/config.yaml",
					Action:  "sync agent allowed_write_paths",
					Applied: false,
					Detail:  perr.Error(),
				})
			} else {
				if rerr := p.ReloadConfig(); rerr != nil {
					actions = append(actions, FixAction{
						Rule:    RuleDirectiveWritePathsDrift,
						Path:    "lifecycle/config.yaml",
						Action:  "sync agent allowed_write_paths",
						Applied: res.Changed,
						Detail:  "patched config.yaml but reload failed: " + rerr.Error(),
					})
				} else {
					actions = append(actions, FixAction{
						Rule:    RuleDirectiveWritePathsDrift,
						Path:    "lifecycle/config.yaml",
						Action:  "synced agent allowed_write_paths from promoted stack and reloaded config",
						Applied: res.Changed,
					})
				}
				if res.Changed {
					gitChanged = append(gitChanged, "lifecycle/config.yaml")
				}
			}
		}
	}

	// Commit auto-fixed files if git is configured on the project.
	if len(gitChanged) > 0 && p.Git != nil {
		deduped := dedupOrdered(gitChanged)
		authorName, authorEmail := p.Git.ResolveIdentity()
		if _, gerr := p.Git.AddAndCommit(deduped, "chore(lint): apply safe auto-fixes", authorName, authorEmail); gerr == nil {
			if p.Hub != nil {
				if summary, serr := p.Git.Status(); serr == nil {
					p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
				}
			}
		}
	}

	// Re-run lint so the returned report reflects remaining findings.
	after, err := Run(p)
	if err != nil {
		return nil, err
	}
	after.FixesApplied = actions
	return after, nil
}

func fixMisplacedArtifact(p *project.Project, oldRel string) (FixAction, string, []string) {
	projectRoot := p.Entry.Path
	oldAbs, err := sandbox.Resolve(projectRoot, oldRel)
	if err != nil {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "relocate", Applied: false, Detail: err.Error()}, "", nil
	}
	raw, err := os.ReadFile(oldAbs)
	if err != nil {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "relocate", Applied: false, Detail: err.Error()}, "", nil
	}

	fmBytes, _, hasFence, closed := splitFrontmatter(raw)
	if !hasFence || !closed {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "relocate", Applied: false, Detail: "missing or invalid frontmatter"}, "", nil
	}
	var fm artifact.Frontmatter
	if err := parseYAMLStrict(fmBytes, &fm); err != nil {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "relocate", Applied: false, Detail: err.Error()}, "", nil
	}
	expectedStage, ok := typeToStage[fm.Type]
	if !ok {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "relocate", Applied: false, Detail: "no canonical stage for type " + fm.Type}, "", nil
	}

	newRel := filepath.ToSlash(filepath.Join("lifecycle", expectedStage, filepath.Base(oldRel)))
	newAbs, err := sandbox.Resolve(projectRoot, newRel)
	if err != nil {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "move to " + newRel, Applied: false, Detail: err.Error()}, "", nil
	}
	if _, err := os.Stat(newAbs); err == nil {
		return FixAction{
			Rule:    RuleMisplacedArtifact,
			Path:    oldRel,
			Action:  "move to " + newRel,
			Applied: false,
			Detail:  "skipped: destination already exists at " + newRel,
		}, "", nil
	}

	if err := os.MkdirAll(filepath.Dir(newAbs), 0o755); err != nil {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "move to " + newRel, Applied: false, Detail: err.Error()}, "", nil
	}

	// Collect candidate referencing files from index and lifecycle scan.
	inboundSet := make(map[string]struct{})
	if p.Idx != nil {
		if inbound, ierr := p.Idx.InboundLinks(oldRel); ierr == nil {
			for _, src := range inbound {
				inboundSet[src] = struct{}{}
			}
		}
	}
	// Also scan lifecycle/ so references not yet in SQLite (e.g. cold index) are rewritten.
	if lcAbs, serr := sandbox.Resolve(projectRoot, "lifecycle"); serr == nil {
		var ignore []string
		if cfg := p.Config(); cfg != nil {
			ignore = cfg.Ignore
		}
		if files, ferr := scanLifecycleMarkdown(projectRoot, lcAbs, ignore); ferr == nil {
			for _, f := range files {
				if f.relPath != oldRel {
					inboundSet[f.relPath] = struct{}{}
				}
			}
		}
	}

	oldStem := strings.TrimSuffix(filepath.Base(oldRel), ".md")
	oldSlug, _, _ := artifact.ParseFilename(oldStem)

	var changed []string
	for srcRel := range inboundSet {
		srcAbs, serr := sandbox.Resolve(projectRoot, srcRel)
		if serr != nil {
			continue
		}
		srcRaw, rerr := os.ReadFile(srcAbs)
		if rerr != nil {
			continue
		}
		rewritten := artifact.RewriteLinks(srcRaw, oldRel, newRel, oldSlug, oldSlug)
		if !bytes.Equal(srcRaw, rewritten) {
			if werr := writeFileAtomic(srcAbs, rewritten); werr == nil {
				changed = append(changed, srcRel)
				if p.Idx != nil {
					_ = p.Idx.IndexFile(srcAbs)
				}
			}
		}
	}

	if err := os.Rename(oldAbs, newAbs); err != nil {
		return FixAction{Rule: RuleMisplacedArtifact, Path: oldRel, Action: "move to " + newRel, Applied: false, Detail: err.Error()}, "", nil
	}

	if p.Idx != nil {
		_ = p.Idx.DeletePath(oldRel)
		_ = p.Idx.IndexFile(newAbs)
	}
	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{
			Type:    "artifact.indexed",
			Payload: map[string]any{"old_path": oldRel, "new_path": newRel, "action": "relocated"},
		})
	}
	changed = append(changed, oldRel, newRel)

	return FixAction{
		Rule:    RuleMisplacedArtifact,
		Path:    oldRel,
		Action:  "moved to " + newRel,
		Applied: true,
	}, newRel, changed
}

func fixUnparseableOpenQuestions(p *project.Project, relPath string) FixAction {
	abs, err := sandbox.Resolve(p.Entry.Path, relPath)
	if err != nil {
		return FixAction{Rule: RuleUnparseableOpenQuestions, Path: relPath, Action: "reformat open questions", Applied: false, Detail: err.Error()}
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return FixAction{Rule: RuleUnparseableOpenQuestions, Path: relPath, Action: "reformat open questions", Applied: false, Detail: err.Error()}
	}

	reformatted, changed := reformatOpenQuestionsBytes(raw)
	if !changed {
		return FixAction{Rule: RuleUnparseableOpenQuestions, Path: relPath, Action: "reformat open questions", Applied: false, Detail: "no reformat changes needed"}
	}
	if err := writeFileAtomic(abs, reformatted); err != nil {
		return FixAction{Rule: RuleUnparseableOpenQuestions, Path: relPath, Action: "reformat open questions", Applied: false, Detail: err.Error()}
	}
	if p.Idx != nil {
		_ = p.Idx.IndexFile(abs)
	}
	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{
			Type:    "artifact.indexed",
			Payload: map[string]any{"path": relPath, "action": "updated"},
		})
	}

	return FixAction{
		Rule:    RuleUnparseableOpenQuestions,
		Path:    relPath,
		Action:  "reformatted ## Open Questions into numbered list items",
		Applied: true,
	}
}

// reformatOpenQuestionsBytes reformats only the lines inside the
// "## Open Questions" section into canonical numbered list items ("1. ...",
// "2. ..."), preserving frontmatter and every other section byte-for-byte.
func reformatOpenQuestionsBytes(raw []byte) ([]byte, bool) {
	// Detect line ending style so surrounding sections stay byte-for-byte identical.
	crlf := bytes.Contains(raw, []byte("\r\n"))
	sep := "\n"
	text := string(raw)
	if crlf {
		sep = "\r\n"
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}

	lines := strings.Split(text, "\n")
	headingIdx, sectionEnd := locateOpenQuestionsBounds(lines)
	if headingIdx == -1 {
		return raw, false
	}

	section := lines[headingIdx+1 : sectionEnd]

	type qItem struct {
		text        string
		answerLines []string
	}
	var items []qItem

	for _, line := range section {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		// Preserve blockquote lines attached to an already-seen question as answers.
		if strings.HasPrefix(trimmed, ">") && len(items) > 0 {
			ans := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
			items[len(items)-1].answerLines = append(items[len(items)-1].answerLines, ans)
			continue
		}

		// Strip any stray leading markers: "1. ", "- ", "* ", "+ ", "> ", "### ".
		qText := trimmed
		if m := topLevelQuestionItemRe.FindStringSubmatch(trimmed); m != nil {
			qText = strings.TrimSpace(m[1])
		} else if m := altBulletItemRe.FindStringSubmatch(trimmed); m != nil {
			qText = strings.TrimSpace(m[1])
		} else if strings.HasPrefix(trimmed, ">") {
			qText = strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
		}
		if qText == "" {
			continue
		}
		items = append(items, qItem{text: qText})
	}

	if len(items) == 0 {
		return raw, false
	}

	rebuilt := make([]string, 0, len(items)*3)
	for i, it := range items {
		rebuilt = append(rebuilt, fmt.Sprintf("%d. %s", i+1, it.text))
		if len(it.answerLines) > 0 {
			rebuilt = append(rebuilt, "")
			for _, al := range it.answerLines {
				rebuilt = append(rebuilt, "> "+al)
			}
		}
		if i < len(items)-1 {
			rebuilt = append(rebuilt, "")
		}
	}

	outLines := make([]string, 0, headingIdx+2+len(rebuilt)+1+(len(lines)-sectionEnd))
	outLines = append(outLines, lines[:headingIdx+1]...)
	outLines = append(outLines, "")
	outLines = append(outLines, rebuilt...)
	if sectionEnd < len(lines) {
		outLines = append(outLines, "")
		outLines = append(outLines, lines[sectionEnd:]...)
	} else {
		// Ensure trailing newline at EOF if original had one.
		if strings.HasSuffix(text, "\n") {
			outLines = append(outLines, "")
		}
	}

	result := strings.Join(outLines, sep)
	outBytes := []byte(result)
	if bytes.Equal(raw, outBytes) {
		return raw, false
	}
	return outBytes, true
}

func parseYAMLStrict(fmBytes []byte, out *artifact.Frontmatter) error {
	if len(bytes.TrimSpace(fmBytes)) == 0 {
		return nil
	}
	// Reuse yaml.v3 via helper in lint.go? Import gopkg.in/yaml.v3 directly isn't needed if we call a helper in lint.go.
	return decodeFrontmatterYAML(fmBytes, out)
}

func writeFileAtomic(absPath string, data []byte) error {
	dir := filepath.Dir(absPath)
	tmp, err := os.CreateTemp(dir, ".kaos-lint-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func dedupOrdered(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if _, ok := seen[it]; ok {
			continue
		}
		seen[it] = struct{}{}
		out = append(out, it)
	}
	return out
}
