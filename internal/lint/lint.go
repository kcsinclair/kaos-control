// SPDX-License-Identifier: AGPL-3.0-or-later

// Package lint implements project-level diagnostic checks and safe auto-fixes
// backing `kaos-control doctor` / `kaos-control lint` (FR-7, FR-8).
package lint

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/directives"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/release"
	"github.com/kaos-control/kaos-control/internal/sandbox"
)

// Severity classifies a lint finding.
type Severity string

const (
	SeverityError   Severity = "ERROR"
	SeverityWarning Severity = "WARNING"
)

// Rule names.
const (
	RuleMissingFrontmatter      = "missing-frontmatter"
	RuleBrokenParent            = "broken-parent"
	RuleInvalidLineageIndex     = "invalid-lineage-index"
	RuleMisplacedArtifact       = "misplaced-artifact"
	RuleUnintendedOpenQuestions = "unintended-open-questions"
	RuleUnparseableOpenQuestions = "unparseable-open-questions"
	RuleDirectiveWritePathsDrift = "directive-write-paths-drift"
)

// Finding is a single diagnostic issue reported by Run.
type Finding struct {
	Rule        string   `json:"rule"`
	Severity    Severity `json:"severity"`
	Path        string   `json:"path"`
	Message     string   `json:"message"`
	Remediation string   `json:"remediation,omitempty"`
	Fixable     bool     `json:"fixable"`
}

// FixAction describes an auto-fix attempt performed by Fix.
type FixAction struct {
	Rule    string `json:"rule"`
	Path    string `json:"path"`
	Action  string `json:"action"`
	Applied bool   `json:"applied"`
	Detail  string `json:"detail,omitempty"`
}

// Report is the structured result returned by Run and Fix.
type Report struct {
	Project      string      `json:"project"`
	Findings     []Finding   `json:"findings"`
	FixesApplied []FixAction `json:"fixes_applied,omitempty"`
	ErrorCount   int         `json:"error_count"`
	WarningCount int         `json:"warning_count"`
	FilesScanned int         `json:"files_scanned"`
}

// typeToStage maps artifact types to their canonical lifecycle/<stage>/ directory.
var typeToStage = map[string]string{
	"idea":          "ideas",
	"requirement":   "requirements",
	"plan-backend":  "backend-plans",
	"plan-frontend": "frontend-plans",
	"plan-test":     "test-plans",
	"test":          "tests",
	"prototype":     "prototypes",
	"defect":        "defects",
	"doc":           "docs",
}

// standingQuestionTypes are standing/explanatory artifact types that should not
// contain an "## Open Questions" heading (which would trigger unintended auto-blocking).
var standingQuestionTypes = map[string]bool{
	"doc":          true,
	"feature":      true,
	"architecture": true,
	"tech-stack":   true,
	"adr":          true,
}

func isReleasePath(relPath string) bool {
	return strings.HasPrefix(filepath.ToSlash(relPath), "lifecycle/releases/")
}

func isStandingPath(relPath string) bool {
	return artifact.IsArchitecturePath(relPath) || artifact.IsFeaturePath(relPath) || isReleasePath(relPath)
}

func isCatalogReadme(relPath string) bool {
	slash := filepath.ToSlash(relPath)
	return artifact.IsArchitecturePath(slash) && strings.EqualFold(filepath.Base(slash), "README.md")
}

// parsedFile holds fast-parsed metadata for a single markdown file under lifecycle/.
type parsedFile struct {
	relPath      string
	absPath      string
	stage        string
	slug         string
	index        int
	fm           artifact.Frontmatter
	body         string
	hasFM        bool
	fmParseErr   error
	standing     bool
	resolvedPar  string // resolved project-relative parent path if valid & exists
}

// splitFrontmatter separates a markdown document's YAML frontmatter block from
// its body. Returns (fmBytes, body, hasFence, closed).
func splitFrontmatter(raw []byte) ([]byte, string, bool, bool) {
	// Support both \n and \r\n line endings.
	norm := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if !bytes.HasPrefix(norm, []byte("---\n")) && !bytes.Equal(norm, []byte("---")) {
		return nil, string(norm), false, false
	}
	rest := norm[3:]
	if len(rest) > 0 && rest[0] == '\n' {
		rest = rest[1:]
	}
	idx := bytes.Index(rest, []byte("\n---"))
	if idx < 0 {
		// Check for empty frontmatter right at the start ("---\n---").
		if bytes.HasPrefix(rest, []byte("---")) {
			after := rest[3:]
			if len(after) > 0 && after[0] == '\n' {
				after = after[1:]
			}
			return nil, string(after), true, true
		}
		return nil, string(norm), true, false
	}
	fmBytes := rest[:idx]
	after := rest[idx+4:]
	if len(after) > 0 && after[0] == '\n' {
		after = after[1:]
	}
	return fmBytes, string(after), true, true
}

func stageFromRelPath(relPath string) string {
	parts := strings.Split(filepath.ToSlash(relPath), "/")
	if len(parts) >= 2 && parts[0] == "lifecycle" {
		return parts[1]
	}
	return ""
}

// Run executes all 7 project lint rules against p and returns a deterministic Report.
func Run(p *project.Project) (*Report, error) {
	if p == nil || p.Entry == nil {
		return nil, fmt.Errorf("lint: project is nil")
	}
	projectRoot := p.Entry.Path
	report := &Report{
		Project:  p.Entry.Name,
		Findings: []Finding{},
	}

	lcAbs, err := sandbox.Resolve(projectRoot, "lifecycle")
	if err != nil {
		return nil, fmt.Errorf("lint: resolving lifecycle directory: %w", err)
	}

	var ignorePatterns []string
	if cfg := p.Config(); cfg != nil {
		ignorePatterns = cfg.Ignore
	}

	files, err := scanLifecycleMarkdown(projectRoot, lcAbs, ignorePatterns)
	if err != nil {
		return nil, err
	}
	report.FilesScanned = len(files)

	byRelPath := make(map[string]*parsedFile, len(files))
	for _, f := range files {
		byRelPath[f.relPath] = f
	}

	// Pass 1: per-file checks (rules 1, 2, 4, 5, 6) + collect lineage groups.
	type lineageEntry struct {
		file *parsedFile
	}
	byLineage := make(map[string][]lineageEntry)

	for _, f := range files {
		// Rule 1: missing-frontmatter
		if !f.hasFM {
			if isCatalogReadme(f.relPath) {
				continue
			}
			report.add(Finding{
				Rule:        RuleMissingFrontmatter,
				Severity:    SeverityError,
				Path:        f.relPath,
				Message:     "missing YAML frontmatter block (--- ... ---)",
				Remediation: "add YAML frontmatter with title, type, status, lineage, and created fields",
			})
			continue
		}
		if f.fmParseErr != nil {
			report.add(Finding{
				Rule:        RuleMissingFrontmatter,
				Severity:    SeverityError,
				Path:        f.relPath,
				Message:     fmt.Sprintf("invalid YAML frontmatter: %v", f.fmParseErr),
				Remediation: "fix YAML syntax between the --- frontmatter fences",
			})
			continue
		}

		var missingReq []string
		if strings.TrimSpace(f.fm.Title) == "" {
			missingReq = append(missingReq, "title")
		}
		if strings.TrimSpace(f.fm.Type) == "" {
			missingReq = append(missingReq, "type")
		}
		if strings.TrimSpace(f.fm.Status) == "" {
			missingReq = append(missingReq, "status")
		}
		if strings.TrimSpace(f.fm.Lineage) == "" && !f.standing {
			missingReq = append(missingReq, "lineage")
		}
		if len(missingReq) > 0 {
			report.add(Finding{
				Rule:        RuleMissingFrontmatter,
				Severity:    SeverityError,
				Path:        f.relPath,
				Message:     "missing required frontmatter field(s): " + strings.Join(missingReq, ", "),
				Remediation: "populate the missing frontmatter fields",
			})
		}

		if f.fm.Type != "" && !artifact.KnownTypes[f.fm.Type] {
			report.add(Finding{
				Rule:        RuleMissingFrontmatter,
				Severity:    SeverityError,
				Path:        f.relPath,
				Message:     fmt.Sprintf("unknown artifact type %q", f.fm.Type),
				Remediation: "set type to a supported value (e.g. idea, requirement, plan-backend, plan-frontend, plan-test, test, defect, doc)",
			})
		}
		if f.fm.Status != "" {
			validStatus := artifact.KnownStatuses[f.fm.Status]
			if f.fm.Type == "release" || isReleasePath(f.relPath) {
				validStatus = release.ValidStatuses[f.fm.Status]
			}
			if !validStatus {
				report.add(Finding{
					Rule:        RuleMissingFrontmatter,
					Severity:    SeverityError,
					Path:        f.relPath,
					Message:     fmt.Sprintf("unknown status %q", f.fm.Status),
					Remediation: "set status to a valid workflow status",
				})
			}
		}
		if strings.TrimSpace(f.fm.Created) == "" {
			report.add(Finding{
				Rule:        RuleMissingFrontmatter,
				Severity:    SeverityWarning,
				Path:        f.relPath,
				Message:     "missing created timestamp in frontmatter",
				Remediation: "run: kaos-control backfill-created",
			})
		}

		// Rule 2: broken-parent
		if parent := strings.TrimSpace(f.fm.Parent); parent != "" {
			resolvedRel, ok := resolveParentTarget(projectRoot, parent)
			if !ok {
				report.add(Finding{
					Rule:        RuleBrokenParent,
					Severity:    SeverityError,
					Path:        f.relPath,
					Message:     fmt.Sprintf("parent %q does not exist or escapes project root", parent),
					Remediation: "update parent: to an existing project-relative artifact path under lifecycle/",
				})
			} else {
				f.resolvedPar = resolvedRel
			}
		}

		// Collect non-standing artifacts for Rule 3 (invalid-lineage-index)
		if !f.standing {
			if f.index == 1 {
				report.add(Finding{
					Rule:        RuleInvalidLineageIndex,
					Severity:    SeverityError,
					Path:        f.relPath,
					Message:     "invalid lineage index -1 (originating artifacts omit the suffix; descendants start at -2)",
					Remediation: "rename the file without -1 (if originating) or to the next unused index >= 2",
				})
			}
			if lin := strings.TrimSpace(f.fm.Lineage); lin != "" {
				byLineage[lin] = append(byLineage[lin], lineageEntry{file: f})
			}
		}

		// Rule 4: misplaced-artifact
		if !f.standing {
			if expectedStage, ok := typeToStage[f.fm.Type]; ok && f.stage != expectedStage {
				dest := filepath.ToSlash(filepath.Join("lifecycle", expectedStage, filepath.Base(f.relPath)))
				report.add(Finding{
					Rule:        RuleMisplacedArtifact,
					Severity:    SeverityWarning,
					Path:        f.relPath,
					Message:     fmt.Sprintf("artifact of type %q is under lifecycle/%s/ instead of lifecycle/%s/", f.fm.Type, f.stage, expectedStage),
					Remediation: fmt.Sprintf("move to %s (or run kaos-control lint --fix)", dest),
					Fixable:     true,
				})
			}
		}

		// Rules 5 & 6: open questions
		if artifact.HasOpenQuestions(f.body) {
			if standingQuestionTypes[f.fm.Type] {
				// Rule 5: unintended-open-questions
				report.add(Finding{
					Rule:        RuleUnintendedOpenQuestions,
					Severity:    SeverityWarning,
					Path:        f.relPath,
					Message:     fmt.Sprintf("standing %q document contains an '## Open Questions' heading which triggers unintended auto-blocking", f.fm.Type),
					Remediation: "rename the '## Open Questions' heading (e.g. to '## Design Considerations' or '## Discussion')",
				})
			} else if hasUnparseableOpenQuestions(f.body) {
				// Rule 6: unparseable-open-questions
				report.add(Finding{
					Rule:        RuleUnparseableOpenQuestions,
					Severity:    SeverityError,
					Path:        f.relPath,
					Message:     "'## Open Questions' section contains content that cannot be parsed as standard list items ('- ' or '1. ')",
					Remediation: "format each question as a numbered list item ('1. ...', '2. ...') or run kaos-control lint --fix",
					Fixable:     true,
				})
			}
		}
	}

	// Pass 2: cross-file lineage index rules (Rule 3: duplicate index + child <= parent)
	for _, f := range files {
		if f.standing || !f.hasFM || f.fmParseErr != nil {
			continue
		}
		if f.resolvedPar != "" {
			if par, ok := byRelPath[f.resolvedPar]; ok && !par.standing && par.hasFM && par.fmParseErr == nil {
				if f.index <= par.index {
					report.add(Finding{
						Rule:        RuleInvalidLineageIndex,
						Severity:    SeverityError,
						Path:        f.relPath,
						Message:     fmt.Sprintf("lineage index %d must be greater than parent %s index %d", f.index, par.relPath, par.index),
						Remediation: fmt.Sprintf("rename with a monotonic lineage index greater than %d", par.index),
					})
				}
			}
		}
	}

	lineageKeys := make([]string, 0, len(byLineage))
	for k := range byLineage {
		lineageKeys = append(lineageKeys, k)
	}
	sort.Strings(lineageKeys)
	for _, lin := range lineageKeys {
		entries := byLineage[lin]
		byIdx := make(map[int][]*parsedFile)
		for _, e := range entries {
			byIdx[e.file.index] = append(byIdx[e.file.index], e.file)
		}
		var dupIdxs []int
		for idx, list := range byIdx {
			if len(list) > 1 {
				dupIdxs = append(dupIdxs, idx)
			}
		}
		sort.Ints(dupIdxs)
		for _, idx := range dupIdxs {
			list := byIdx[idx]
			paths := make([]string, len(list))
			for i, f := range list {
				paths[i] = f.relPath
			}
			sort.Strings(paths)
			for _, f := range list {
				report.add(Finding{
					Rule:        RuleInvalidLineageIndex,
					Severity:    SeverityError,
					Path:        f.relPath,
					Message:     fmt.Sprintf("duplicate lineage index %d in lineage %q (shared by %s)", idx, lin, strings.Join(paths, ", ")),
					Remediation: "assign each artifact in the lineage a unique monotonic index",
				})
			}
		}
	}

	// Rule 7: directive-write-paths-drift
	checkDirectiveWritePathsDrift(p, report)

	// Sort findings deterministically by path, severity (ERROR before WARNING), rule.
	sort.Slice(report.Findings, func(i, j int) bool {
		a, b := report.Findings[i], report.Findings[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Severity != b.Severity {
			return a.Severity == SeverityError
		}
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		return a.Message < b.Message
	})

	return report, nil
}

func (r *Report) add(f Finding) {
	r.Findings = append(r.Findings, f)
	switch f.Severity {
	case SeverityError:
		r.ErrorCount++
	case SeverityWarning:
		r.WarningCount++
	}
}

func scanLifecycleMarkdown(projectRoot, lcAbs string, ignorePatterns []string) ([]*parsedFile, error) {
	if _, err := os.Stat(lcAbs); os.IsNotExist(err) {
		return nil, nil
	}

	resolvedRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		resolvedRoot = filepath.Clean(projectRoot)
	}

	rootFS, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return nil, fmt.Errorf("lint: opening project root: %w", err)
	}
	defer rootFS.Close()

	var out []*parsedFile
	err = filepath.WalkDir(lcAbs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			if config.ShouldIgnore(path, ignorePatterns) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(name), ".md") || strings.HasPrefix(name, ".") {
			return nil
		}
		if config.ShouldIgnore(path, ignorePatterns) {
			return nil
		}

		rel, rerr := filepath.Rel(resolvedRoot, path)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)

		abs, serr := sandbox.Resolve(projectRoot, relSlash)
		if serr != nil {
			return nil
		}
		raw, rerr := rootFS.ReadFile(relSlash)
		if rerr != nil {
			return nil
		}

		stem := strings.TrimSuffix(filepath.Base(relSlash), ".md")
		slug, idx, _ := artifact.ParseFilename(stem)

		pf := &parsedFile{
			relPath:  relSlash,
			absPath:  abs,
			stage:    stageFromRelPath(relSlash),
			slug:     slug,
			index:    idx,
			standing: isStandingPath(relSlash),
		}

		fmBytes, body, hasFence, closed := splitFrontmatter(raw)
		if hasFence && !closed {
			pf.hasFM = true
			pf.fmParseErr = fmt.Errorf("unclosed YAML frontmatter fence")
		} else if hasFence {
			pf.hasFM = true
			pf.body = body
			if len(bytes.TrimSpace(fmBytes)) > 0 {
				if yerr := yaml.Unmarshal(fmBytes, &pf.fm); yerr != nil {
					pf.fmParseErr = yerr
				}
			}
		} else {
			pf.body = body
		}

		out = append(out, pf)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("lint: walking lifecycle/: %w", err)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].relPath < out[j].relPath
	})
	return out, nil
}

// resolveParentTarget resolves fm.Parent through sandbox.Resolve and verifies
// the target file exists. Returns (projectRelativeSlashPath, true) when valid.
func resolveParentTarget(projectRoot, parent string) (string, bool) {
	parent = strings.TrimSpace(parent)
	if parent == "" {
		return "", false
	}

	candidates := []string{parent}
	if !strings.HasSuffix(parent, ".md") {
		candidates = append(candidates, parent+".md")
	}
	if !strings.HasPrefix(filepath.ToSlash(parent), "lifecycle/") && !strings.Contains(parent, "..") && !filepath.IsAbs(parent) {
		p2 := filepath.ToSlash(filepath.Join("lifecycle", parent))
		candidates = append(candidates, p2)
		if !strings.HasSuffix(p2, ".md") {
			candidates = append(candidates, p2+".md")
		}
	}

	resolvedRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		resolvedRoot = filepath.Clean(projectRoot)
	}

	for _, cand := range candidates {
		abs, serr := sandbox.Resolve(projectRoot, cand)
		if serr != nil {
			// Fail closed on traversal or absolute paths immediately.
			return "", false
		}
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			rel, rerr := filepath.Rel(resolvedRoot, abs)
			if rerr == nil {
				return filepath.ToSlash(rel), true
			}
			return filepath.ToSlash(cand), true
		}
	}
	return "", false
}

var (
	topLevelQuestionItemRe = regexp.MustCompile(`^(?:-|\d+\.)\s+(.*)$`)
	altBulletItemRe        = regexp.MustCompile(`^[*+]\s+(.*)$`)
)

func isOpenQuestionsHeadingLine(line string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "##")
	if !ok {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(rest), "Open Questions")
}

// locateOpenQuestionsBounds finds the line index of the "## Open Questions"
// heading and the exclusive end index of the section (next "## " heading or EOF).
func locateOpenQuestionsBounds(lines []string) (int, int) {
	headingIdx := -1
	for i, line := range lines {
		if isOpenQuestionsHeadingLine(line) {
			headingIdx = i
			break
		}
	}
	if headingIdx == -1 {
		return -1, -1
	}
	sectionEnd := len(lines)
	for i := headingIdx + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			sectionEnd = i
			break
		}
	}
	return headingIdx, sectionEnd
}

// hasUnparseableOpenQuestions checks whether a body with an "## Open Questions"
// section contains content that artifact.ParseOpenQuestions cannot parse or
// would silently drop / misclassify.
func hasUnparseableOpenQuestions(body string) bool {
	qs, ok := artifact.ParseOpenQuestions(body)
	if !ok || len(qs) == 0 {
		return true
	}

	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	headingIdx, sectionEnd := locateOpenQuestionsBounds(lines)
	if headingIdx == -1 {
		return false
	}
	section := lines[headingIdx+1 : sectionEnd]

	firstItem := -1
	for i, l := range section {
		if topLevelQuestionItemRe.MatchString(l) {
			firstItem = i
			break
		}
	}
	if firstItem == -1 {
		return true
	}

	// Non-blank lines before the first top-level list item are silently dropped
	// by artifact.ParseOpenQuestions and artifact.ApplyAnswers.
	for i := 0; i < firstItem; i++ {
		if strings.TrimSpace(section[i]) != "" {
			return true
		}
	}

	// Unindented * / + bullets or unindented prose after a blank line are not
	// recognized as separate questions by ParseOpenQuestions.
	prevBlank := false
	for i := firstItem + 1; i < len(section); i++ {
		l := section[i]
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			prevBlank = true
			continue
		}
		if altBulletItemRe.MatchString(l) {
			return true
		}
		isIndented := strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t")
		isTopItem := topLevelQuestionItemRe.MatchString(l)
		isBlockquote := strings.HasPrefix(strings.TrimLeft(l, " "), ">")
		if prevBlank && !isTopItem && !isBlockquote && !isIndented {
			return true
		}
		prevBlank = false
	}

	return false
}

func checkDirectiveWritePathsDrift(p *project.Project, report *Report) {
	cfg := p.Config()
	if cfg == nil || len(cfg.Agents) == 0 {
		return
	}
	model, err := directives.BuildModel(p.Entry.Path)
	if err != nil {
		// No promoted tech stack yet — nothing to compare against.
		return
	}

	expected := directives.ExpectedAgentWritePaths(model)
	agentByName := make(map[string]config.AgentConfig, len(cfg.Agents))
	for _, a := range cfg.Agents {
		agentByName[a.Name] = a
	}

	names := make([]string, 0, len(expected))
	for name := range expected {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		ag, ok := agentByName[name]
		if !ok {
			continue
		}
		want := normalisePathSet(expected[name])
		got := normalisePathSet(ag.AllowedPaths)
		if !equalStringSlices(want, got) {
			report.add(Finding{
				Rule:        RuleDirectiveWritePathsDrift,
				Severity:    SeverityWarning,
				Path:        "lifecycle/config.yaml",
				Message:     fmt.Sprintf("agent %q allowed_write_paths drifted from promoted stack %q (got %v, expected %v)", name, model.StackTitle, got, want),
				Remediation: "run kaos-control lint --fix (or refresh directives via POST /api/p/:project/directives/refresh)",
				Fixable:     true,
			})
		}
	}
}

func normalisePathSet(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		n := strings.TrimRight(filepath.ToSlash(strings.TrimSpace(p)), "/")
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func decodeFrontmatterYAML(fmBytes []byte, out *artifact.Frontmatter) error {
	return yaml.Unmarshal(fmBytes, out)
}
