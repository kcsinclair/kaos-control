// SPDX-License-Identifier: AGPL-3.0-or-later

// Package artifact parses kaos-control lifecycle markdown files.
package artifact

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
	"go.abhg.dev/goldmark/frontmatter"
	"gopkg.in/yaml.v3"
)

// KnownTypes is the allowed vocabulary for the type field.
var KnownTypes = map[string]bool{
	"idea": true, "requirement": true,
	"plan-backend": true, "plan-frontend": true, "plan-test": true,
	"test": true, "prototype": true, "defect": true,
	"doc": true, "release": true,
	// Catalog artifacts shipped for project onboarding (see
	// lifecycle/ideas/architecture-templates.md): selectable high-level
	// architectures and the tech stacks that suit them. Promoted copies of
	// these, the architecture summary, and ADRs are standing reference
	// artefacts under lifecycle/architecture/ — see IsArchitecturePath.
	"architecture": true, "tech-stack": true, "adr": true,
	// feature: a standing-reference record of a shipped capability under
	// lifecycle/features/ — a cross-cutting rollup, not a lineage stage (see
	// IsFeaturePath). Replaces the hand-maintained FEATURES.md.
	"feature": true,
}

// Edge kinds used in GraphEdge.Kind and the links table.
const (
	EdgeKindParent    = "parent"
	EdgeKindDependsOn = "depends_on"
	EdgeKindBlocks    = "blocks"
	EdgeKindRelatedTo = "related_to"
	EdgeKindMembers   = "members"
	EdgeKindWiki      = "wiki"
	EdgeKindAssigned  = "assigned"
	EdgeKindTimeline  = "timeline"
	// Typed architecture-relationship edge kinds (parse-ready; see
	// lifecycle/backend-plans/architecture-relationship-map-3-be.md milestone 1).
	EdgeKindEvolvesInto   = "evolves_into"
	EdgeKindAlternativeTo = "alternative_to"
	EdgeKindComposedWith  = "composed_with"
)

// KnownStatuses is the allowed vocabulary for the status field.
var KnownStatuses = map[string]bool{
	"raw": true, "draft": true, "clarifying": true, "planning": true,
	"in-development": true, "in-qa": true, "approved": true,
	"rejected": true, "abandoned": true, "done": true,
	"blocked": true,
}

// Artifact is a fully parsed lifecycle markdown file.
type Artifact struct {
	Path        string // relative to project root, e.g. "lifecycle/ideas/login.md"
	Slug        string // derived from filename stem before any -N suffix
	Index       int    // 0 = originating file; >=2 for descendants
	StageSuffix string // e.g. "be", "fe" from filename
	Stage       string // lifecycle stage dir name, e.g. "ideas"
	RelPath     string // path under the stage dir, e.g. "login.md" or "done/login.md"
	FM          Frontmatter
	Body        string // raw markdown body (after frontmatter)
	Links       []Link
	Mtime       time.Time
	// CreatedAt holds the artifact creation time for index storage.
	// Set from FM.Created when present; otherwise backfilled by the indexer
	// from git history or filesystem mtime. The on-disk file is never modified
	// during backfill.
	CreatedAt     time.Time
	SHA256        [32]byte
	Raw           []byte   // full file content; not stored in index
	ParseErrs     []string // non-fatal validation messages
	NoFrontmatter bool     // true when the file has no YAML frontmatter fence
}

// Frontmatter holds the structured YAML header fields.
type Frontmatter struct {
	Title          string     `yaml:"title"               json:"title"`
	Type           string     `yaml:"type"                json:"type"`
	Status         string     `yaml:"status"              json:"status"`
	Lineage        string     `yaml:"lineage"             json:"lineage"`
	Created        string     `yaml:"created,omitempty"   json:"created,omitempty"`
	Priority       string     `yaml:"priority,omitempty"  json:"priority,omitempty"`
	Parent         string     `yaml:"parent,omitempty"    json:"parent,omitempty"`
	Labels         []string   `yaml:"labels,omitempty"    json:"labels,omitempty"`
	DependsOn      []string   `yaml:"depends_on,omitempty" json:"depends_on,omitempty"`
	Blocks         []string   `yaml:"blocks,omitempty"    json:"blocks,omitempty"`
	Related        []string   `yaml:"related_to,omitempty" json:"related_to,omitempty"`
	Members        []string   `yaml:"members,omitempty"   json:"members,omitempty"`
	EvolvesInto    []string   `yaml:"evolves_into,omitempty"   json:"evolves_into,omitempty"`
	AlternativeTo  []string   `yaml:"alternative_to,omitempty" json:"alternative_to,omitempty"`
	ComposedWith   []string   `yaml:"composed_with,omitempty"  json:"composed_with,omitempty"`
	Release        string     `yaml:"release,omitempty"      json:"release,omitempty"`
	Sprint         string     `yaml:"sprint,omitempty"       json:"sprint,omitempty"`
	Assignees      []Assignee `yaml:"assignees,omitempty"    json:"assignees,omitempty"`
	Summary        string     `yaml:"summary,omitempty"      json:"summary,omitempty"`
	// Function is the functional area a feature belongs to; the Features view
	// groups by it (e.g. "Architecture", "Agents", "Workflow").
	Function       string     `yaml:"function,omitempty"     json:"function,omitempty"`
	Description    string     `yaml:"description,omitempty"  json:"description,omitempty"`
	RiceReach                *float64   `yaml:"rice_reach,omitempty"      json:"rice_reach,omitempty"`
	RiceImpact               *float64   `yaml:"rice_impact,omitempty"     json:"rice_impact,omitempty"`
	RiceConfidence           *float64   `yaml:"rice_confidence,omitempty" json:"rice_confidence,omitempty"`
	RiceEffort               *float64   `yaml:"rice_effort,omitempty"     json:"rice_effort,omitempty"`
	ManualMilestones         []string   `yaml:"manual_milestones,omitempty" json:"manual_milestones,omitempty"`
	ManualMilestonesApproved []string   `yaml:"manual_milestones_approved,omitempty" json:"manual_milestones_approved,omitempty"`
}

// Assignee is a role/who binding from the assignees field.
type Assignee struct {
	Role string `yaml:"role" json:"role"`
	Who  string `yaml:"who"  json:"who"`
}

// Link is a directed relationship extracted from the artifact.
type Link struct {
	From   string // relative path from project root
	To     string // relative path from project root
	Kind   string // parent | depends_on | blocks | related_to | members | wiki
	Source string // e.g. "frontmatter:parent" or "body:wiki"
}

var md = goldmark.New(
	goldmark.WithExtensions(&frontmatter.Extender{}),
	goldmark.WithRendererOptions(html.WithUnsafe()),
)

// Parse parses the raw bytes of a lifecycle markdown file.
// relPath is relative to the project root (e.g. "lifecycle/ideas/login.md").
func Parse(raw []byte, relPath string, mtime time.Time) *Artifact {
	sum := sha256.Sum256(raw)
	stage, rel, slug, idx, sfx := parsePathComponents(relPath)

	a := &Artifact{
		Path:        relPath,
		Slug:        slug,
		Index:       idx,
		StageSuffix: sfx,
		Stage:       stage,
		RelPath:     rel,
		Mtime:       mtime,
		SHA256:      sum,
		Raw:         raw,
	}

	// Files without a frontmatter fence are not lifecycle artifacts — skip
	// validation entirely so callers can distinguish "no frontmatter" from
	// "malformed frontmatter" and log at the appropriate severity.
	if !bytes.HasPrefix(raw, []byte("---")) {
		a.NoFrontmatter = true
		a.Body = strings.TrimSpace(string(raw))
		return a
	}

	ctx := parser.NewContext()
	var bodyBuf bytes.Buffer
	if err := md.Convert(raw, &bodyBuf, parser.WithContext(ctx)); err != nil {
		a.ParseErrs = append(a.ParseErrs, fmt.Sprintf("goldmark parse error: %v", err))
		return a
	}

	// Extract frontmatter.
	d := frontmatter.Get(ctx)
	if d != nil {
		if err := d.Decode(&a.FM); err != nil {
			a.ParseErrs = append(a.ParseErrs, fmt.Sprintf("frontmatter decode error: %v", err))
		}
	}

	// Derive body from raw by stripping the frontmatter block.
	a.Body = stripFrontmatter(raw)

	// Validate required fields; record errors but still index.
	if a.FM.Title == "" {
		a.ParseErrs = append(a.ParseErrs, "missing required field: title")
		// Best-effort: use first heading or filename.
		a.FM.Title = derivedTitle(a.Body, slug)
	}
	if a.FM.Type == "" {
		a.ParseErrs = append(a.ParseErrs, "missing required field: type")
		a.FM.Type = stageToType(stage)
	}
	if a.FM.Status == "" {
		a.ParseErrs = append(a.ParseErrs, "missing required field: status")
		a.FM.Status = "draft"
	}
	if a.FM.Lineage == "" && !IsArchitecturePath(relPath) && !IsFeaturePath(relPath) {
		a.ParseErrs = append(a.ParseErrs, "missing required field: lineage")
		a.FM.Lineage = slug
	}
	if !KnownTypes[a.FM.Type] {
		a.ParseErrs = append(a.ParseErrs, fmt.Sprintf("unknown type %q", a.FM.Type))
	}
	if !KnownStatuses[a.FM.Status] {
		a.ParseErrs = append(a.ParseErrs, fmt.Sprintf("unknown status %q", a.FM.Status))
	}

	a.Links = extractLinks(a.FM, a.Body, relPath)
	return a
}

// PatchFrontmatterField replaces the value of key within the YAML frontmatter.
// Only the region between the opening and closing --- fences is modified; the
// document body is left untouched. Returns (patched, true) on success or
// (raw, false) if the key is not present or the file has no frontmatter fence.
func PatchFrontmatterField(raw []byte, key, value string) ([]byte, bool) {
	s := string(raw)
	if !strings.HasPrefix(s, "---") {
		return raw, false
	}
	closeIdx := strings.Index(s[3:], "\n---")
	if closeIdx < 0 {
		return raw, false
	}
	fmEnd := 3 + closeIdx
	fmSection := s[3:fmEnd]
	lineRe := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `:\s*.*$`)
	if !lineRe.MatchString(fmSection) {
		// Field is genuinely absent — distinct from "field present, same value".
		return raw, false
	}
	replaced := lineRe.ReplaceAllLiteralString(fmSection, key+": "+value)
	// replaced may equal fmSection here when the field is already at `value` —
	// that's a successful no-op patch, not a missing field, so still return true.
	return []byte("---" + replaced + s[fmEnd:]), true
}

// EnsureFrontmatterField adds key: value to the YAML frontmatter if the key
// is absent. If the key is already present (with any value, including empty),
// the file is returned unchanged and ok is false. Returns (patched, true) when
// the field was inserted. Only the region between the opening and closing ---
// fences is modified; the document body is left untouched.
func EnsureFrontmatterField(raw []byte, key, value string) ([]byte, bool) {
	s := string(raw)
	if !strings.HasPrefix(s, "---") {
		return raw, false
	}
	closeIdx := strings.Index(s[3:], "\n---")
	if closeIdx < 0 {
		return raw, false
	}
	fmEnd := 3 + closeIdx
	fmSection := s[3:fmEnd]
	lineRe := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `:\s*.*$`)
	if lineRe.MatchString(fmSection) {
		// Field already present — leave it unchanged.
		return raw, false
	}
	newFm := fmSection + "\n" + key + ": " + value
	return []byte("---" + newFm + s[fmEnd:]), true
}

// RemoveFrontmatterListItem removes a single `- item` entry from the block
// sequence under key within the YAML frontmatter (e.g. dropping `catalog` from
// labels:). Only the region between the --- fences is touched, and only the
// sequence block immediately under key is scanned, so an identically-named item
// under a different key is left alone. Returns (patched, true) when an entry was
// removed, or (raw, false) when key, its block, or the item is not present.
// Block style only (`key:` on its own line, `- x` entries beneath) — the format
// the catalog uses; inline `key: [a, b]` is not handled.
func RemoveFrontmatterListItem(raw []byte, key, item string) ([]byte, bool) {
	s := string(raw)
	if !strings.HasPrefix(s, "---") {
		return raw, false
	}
	closeIdx := strings.Index(s[3:], "\n---")
	if closeIdx < 0 {
		return raw, false
	}
	fmEnd := 3 + closeIdx
	fmSection := s[3:fmEnd]

	keyRe := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `:\s*$`)
	itemRe := regexp.MustCompile(`^[ \t]+-[ \t]*` + regexp.QuoteMeta(item) + `[ \t]*$`)

	lines := strings.Split(fmSection, "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	removed := false
	for _, ln := range lines {
		if inBlock {
			trimmed := strings.TrimLeft(ln, " \t")
			if strings.HasPrefix(trimmed, "-") {
				if !removed && itemRe.MatchString(ln) {
					removed = true
					continue // drop this entry
				}
				out = append(out, ln)
				continue
			}
			inBlock = false // a non-sequence line ends the block
		}
		if keyRe.MatchString(ln) {
			inBlock = true
		}
		out = append(out, ln)
	}
	if !removed {
		return raw, false
	}
	return []byte("---" + strings.Join(out, "\n") + s[fmEnd:]), true
}

// AddFrontmatterListValue appends value to the YAML list under key in the
// frontmatter of raw without disturbing other frontmatter fields or the
// document body. If value is already present (exact match after YAML scalar
// decoding), it returns (raw, false, nil) idempotently. Supports absent keys,
// block sequences, empty/null keys, and inline flow sequences ([a, b]).
func AddFrontmatterListValue(raw []byte, key, value string) ([]byte, bool, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return raw, false, fmt.Errorf("frontmatter list value must not be empty")
	}
	s := string(raw)
	if !strings.HasPrefix(s, "---") {
		return raw, false, fmt.Errorf("missing YAML frontmatter opening fence")
	}
	closeIdx := strings.Index(s[3:], "\n---")
	if closeIdx < 0 {
		return raw, false, fmt.Errorf("missing YAML frontmatter closing fence")
	}
	fmEnd := 3 + closeIdx
	fmSection := s[3:fmEnd]

	// Validate existing frontmatter is parseable YAML and check if value already exists.
	var fmMap map[string]any
	if err := yaml.Unmarshal([]byte(fmSection), &fmMap); err != nil {
		return raw, false, fmt.Errorf("invalid YAML frontmatter: %w", err)
	}
	if existing, ok := fmMap[key]; ok && existing != nil {
		switch seq := existing.(type) {
		case []any:
			for _, item := range seq {
				if fmt.Sprint(item) == value {
					return raw, false, nil
				}
			}
		case string:
			if seq == value {
				return raw, false, nil
			}
		}
	}

	formattedVal := formatYAMLScalar(value)
	lines := strings.Split(fmSection, "\n")
	keyPrefixRe := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `:(.*)$`)

	for i, ln := range lines {
		m := keyPrefixRe.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		rest := strings.TrimSpace(m[1])
		// Case 1: inline sequence, e.g. `key: [a, b]` or `key: []`
		if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
			inner := strings.TrimSpace(rest[1 : len(rest)-1])
			var newLine string
			if inner == "" {
				newLine = key + ": [" + formattedVal + "]"
			} else {
				newLine = key + ": [" + inner + ", " + formattedVal + "]"
			}
			lines[i] = newLine
			return []byte("---" + strings.Join(lines, "\n") + s[fmEnd:]), true, nil
		}
		// Case 2: empty, null, or block sequence following this line.
		if rest == "null" || rest == "~" {
			lines[i] = key + ":"
		}
		indent := "  "
		insertAt := i + 1
		for insertAt < len(lines) {
			next := lines[insertAt]
			trimmed := strings.TrimLeft(next, " \t")
			if trimmed == "" {
				break
			}
			if strings.HasPrefix(trimmed, "-") && (len(next) > len(trimmed) || strings.HasPrefix(next, "-")) {
				if len(next) > len(trimmed) {
					indent = next[:len(next)-len(trimmed)]
				} else {
					indent = ""
				}
				insertAt++
				continue
			}
			break
		}
		newLines := make([]string, 0, len(lines)+1)
		newLines = append(newLines, lines[:insertAt]...)
		newLines = append(newLines, indent+"- "+formattedVal)
		newLines = append(newLines, lines[insertAt:]...)
		return []byte("---" + strings.Join(newLines, "\n") + s[fmEnd:]), true, nil
	}

	// Case 3: key absent — append block sequence at end of frontmatter.
	newFm := fmSection + "\n" + key + ":\n  - " + formattedVal
	return []byte("---" + newFm + s[fmEnd:]), true, nil
}

// formatYAMLScalar renders a single YAML scalar cleanly (unquoted for plain safe
// tokens like milestone IDs, YAML-quoted otherwise).
var safeYAMLTokenRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func formatYAMLScalar(s string) string {
	if safeYAMLTokenRe.MatchString(s) {
		return s
	}
	b, err := yaml.Marshal(s)
	if err != nil {
		return strconv.Quote(s)
	}
	return strings.TrimSpace(string(b))
}

// openQuestionSentinels are placeholder section contents that mean "there are
// no open questions". Agents sometimes emit one of these instead of omitting
// the section entirely; they must NOT trip the auto-block gate. Compared
// case-insensitively after stripping list markers and surrounding punctuation.
var openQuestionSentinels = map[string]bool{
	"none":              true,
	"n/a":               true,
	"na":                true,
	"nil":               true,
	"no open questions": true,
	"no questions":      true,
	"tbd":               true,
}

// HasOpenQuestions reports whether the markdown body contains a "## Open
// Questions" section with genuine, unresolved questions. The heading is matched
// case-sensitively. The section is treated as empty (returns false) when it has
// no content before the next "## " heading or end-of-file, OR when its only
// content is "no questions" sentinels (e.g. "None", "- N/A") — see
// openQuestionSentinels. Any other non-whitespace line is a real open question.
func HasOpenQuestions(body string) bool {
	lines := strings.Split(body, "\n")
	inSection := false
	sawRealQuestion := false
	for _, line := range lines {
		if inSection {
			if strings.HasPrefix(line, "## ") {
				break // next H2 heading ends the section
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			if !isOpenQuestionSentinel(line) {
				sawRealQuestion = true
			}
		} else if isOpenQuestionsHeading(line) {
			inSection = true
		}
	}
	return sawRealQuestion
}

// isOpenQuestionSentinel reports whether a section content line is a placeholder
// meaning "no open questions" (e.g. "None", "- N/A", "_none_.").
func isOpenQuestionSentinel(line string) bool {
	s := strings.TrimSpace(line)
	s = strings.TrimLeft(s, "-*+") // drop a leading list marker
	s = strings.Trim(s, " \t_*`.,!()[]")
	return openQuestionSentinels[strings.ToLower(strings.TrimSpace(s))]
}

// RenderHTML renders markdown source to HTML using goldmark.
func RenderHTML(src string) string {
	var buf bytes.Buffer
	if err := goldmark.New(
		goldmark.WithRendererOptions(html.WithUnsafe()),
	).Convert([]byte(src), &buf); err != nil {
		return "<p>render error</p>"
	}
	return buf.String()
}

// IsArchitecturePath reports whether relPath falls under lifecycle/architecture/,
// the standing reference zone (catalog entries, promoted choices, ADRs, the
// architecture summary) that is exempt from lineage/index validation.
// filepath.ToSlash normalises Windows separators before the prefix check.
func IsArchitecturePath(relPath string) bool {
	return strings.HasPrefix(filepath.ToSlash(relPath), "lifecycle/architecture/")
}

// IsFeaturePath reports whether relPath falls under lifecycle/features/, the
// standing-reference zone of shipped-capability records. Like the architecture
// zone it is a cross-cutting rollup, not a lineage stage, so it is exempt from
// lineage/index validation.
func IsFeaturePath(relPath string) bool {
	return strings.HasPrefix(filepath.ToSlash(relPath), "lifecycle/features/")
}

// ----- filename / path helpers -----

// indexSuffixRe matches an optional -N(-suffix) at the end of a filename stem.
// Group 1 = slug, group 2 = index digits, group 3 = optional alpha suffix.
var indexSuffixRe = regexp.MustCompile(`^(.+)-(\d+)(?:-([a-zA-Z]+))?$`)

// parsePathComponents extracts stage, root-relative path, slug, index, and
// stage-suffix from a project-relative path like
// "lifecycle/backend-plans/login-3-be.md". Stage is always the top-level
// directory under lifecycle/, never a nested one; rel is everything below the
// stage directory, joined with "/" (a bare filename for flat artifacts).
// relPath must already use "/" separators — callers pass filepath.ToSlash'd paths.
func parsePathComponents(relPath string) (stage, rel, slug string, idx int, sfx string) {
	parts := strings.Split(relPath, "/")
	if len(parts) >= 2 && parts[0] == "lifecycle" {
		stage = parts[1]
		rel = strings.Join(parts[2:], "/")
	}
	stem := strings.TrimSuffix(filepath.Base(relPath), ".md")
	slug, idx, sfx = ParseFilename(stem)
	return
}

// ParseFilename extracts (slug, index, stageSuffix) from a filename stem.
// "login" → ("login", 0, "")
// "login-3-be" → ("login", 3, "be")
func ParseFilename(stem string) (slug string, idx int, sfx string) {
	m := indexSuffixRe.FindStringSubmatch(stem)
	if m == nil {
		return stem, 0, ""
	}
	n, _ := strconv.Atoi(m[2])
	return m[1], n, m[3]
}

// ----- link extraction -----

var wikiLinkRe = regexp.MustCompile(`\[\[([^\]]+)\]\]`)

func extractLinks(fm Frontmatter, body, fromPath string) []Link {
	var links []Link

	addFM := func(kind string, targets []string) {
		for _, t := range targets {
			links = append(links, Link{
				From:   fromPath,
				To:     normaliseLinkTarget(t, fromPath),
				Kind:   kind,
				Source: "frontmatter:" + kind,
			})
		}
	}

	if fm.Parent != "" {
		links = append(links, Link{
			From:   fromPath,
			To:     normaliseLinkTarget(fm.Parent, fromPath),
			Kind:   EdgeKindParent,
			Source: "frontmatter:parent",
		})
	}
	addFM(EdgeKindDependsOn, fm.DependsOn)
	addFM(EdgeKindBlocks, fm.Blocks)
	addFM(EdgeKindRelatedTo, fm.Related)
	addFM(EdgeKindMembers, fm.Members)
	addFM(EdgeKindEvolvesInto, fm.EvolvesInto)
	addFM(EdgeKindAlternativeTo, fm.AlternativeTo)
	addFM(EdgeKindComposedWith, fm.ComposedWith)

	// Wiki-style body links.
	for _, m := range wikiLinkRe.FindAllStringSubmatch(body, -1) {
		content := m[1]
		target := content
		if i := strings.Index(content, "|"); i >= 0 {
			target = strings.TrimSpace(content[:i])
		}
		links = append(links, Link{
			From:   fromPath,
			To:     normaliseLinkTarget(target, fromPath),
			Kind:   EdgeKindWiki,
			Source: "body:wiki",
		})
	}
	return links
}

// normaliseLinkTarget resolves a link target to a project-relative path.
// Targets are relative to lifecycle/ root; we add the "lifecycle/" prefix
// and ensure the .md extension is present.
func normaliseLinkTarget(target, fromPath string) string {
	target = strings.TrimSpace(target)
	// If already has lifecycle/ prefix, keep it.
	if strings.HasPrefix(target, "lifecycle/") {
		return ensureMD(target)
	}
	// If the target already looks like an absolute path in the project, keep it.
	if strings.Contains(target, "/") {
		return ensureMD("lifecycle/" + target)
	}
	// Single-component: treat as relative to the same stage dir.
	stage := filepath.Dir(fromPath)
	return ensureMD(filepath.Join(stage, target))
}

func ensureMD(p string) string {
	if !strings.HasSuffix(p, ".md") {
		return p + ".md"
	}
	return p
}

// ----- body / title helpers -----

var fmFenceRe = regexp.MustCompile(`(?s)^---\n.*?\n---\n?`)

// stripFrontmatter returns the markdown body after the YAML frontmatter block.
func stripFrontmatter(raw []byte) string {
	s := string(raw)
	if strings.HasPrefix(s, "---") {
		if loc := fmFenceRe.FindStringIndex(s); loc != nil {
			return strings.TrimSpace(s[loc[1]:])
		}
	}
	return strings.TrimSpace(s)
}

var h1Re = regexp.MustCompile(`(?m)^#\s+(.+)$`)

// derivedTitle extracts the first H1 heading from the body, or falls back to slug.
func derivedTitle(body, slug string) string {
	if m := h1Re.FindStringSubmatch(body); m != nil {
		return strings.TrimSpace(m[1])
	}
	return slug
}

// stageToType maps a lifecycle stage directory name to a default artifact type.
func stageToType(stage string) string {
	switch stage {
	case "ideas":
		return "idea"
	case "requirements":
		return "requirement"
	case "backend-plans":
		return "plan-backend"
	case "frontend-plans":
		return "plan-frontend"
	case "test-plans":
		return "plan-test"
	case "tests":
		return "test"
	case "prototypes":
		return "prototype"
	case "defects":
		return "defect"
	case "docs":
		return "doc"
	case "features":
		return "feature"
	case "releases":
		return "release"
	default:
		return "requirement"
	}
}
