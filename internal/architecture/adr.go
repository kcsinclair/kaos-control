// SPDX-License-Identifier: AGPL-3.0-or-later

package architecture

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"gopkg.in/yaml.v3"
)

// SelectionADRLabel is the durable frontmatter label stamped on every
// architecture-selection ADR authored by the Architecture Wizard (both
// initial adoption and re-adoption). Prior-selection detection looks for
// this label rather than assuming the selection ADR is numbered 0001.
const SelectionADRLabel = "architecture-selection"

// adrFileRe matches an ADR filename and captures its zero-padded number.
var adrFileRe = regexp.MustCompile(`^adr-(\d{4})-.*\.md$`)

// adrReadoptFileRe matches a wizard-authored re-adoption ADR filename.
var adrReadoptFileRe = regexp.MustCompile(`^adr-\d{4}-readopt-.+\.md$`)

// adrLegacyFirstRunFileRe matches the pre-marker greenfield ADR-0001 filename
// written by older versions of WriteADR0001.
var adrLegacyFirstRunFileRe = regexp.MustCompile(`^adr-0001-adopt-.+\.md$`)

// slugNonAlnumRe collapses runs of non-alphanumeric characters for slugify.
var slugNonAlnumRe = regexp.MustCompile(`[^a-z0-9]+`)

// NextADRNumber returns the next monotonic ADR number for the project: one
// greater than the highest numeric prefix found among files in
// lifecycle/architecture/decisions/ (including status: superseded/rejected
// ones — numbers are never reused, FR-14), or 1 when the directory is
// empty or absent. Numbering derives from files present on disk: deleting
// the highest-numbered file lowers the next allocation.
func NextADRNumber(projectRoot string) (int, error) {
	dir := filepath.Join(projectRoot, filepath.FromSlash(architectureDir), "decisions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 1, nil
		}
		return 0, err
	}

	max := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := adrFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if n > max {
			max = n
		}
	}
	return max + 1, nil
}

// ADRRequest is the input to CreateADR. Status defaults to "draft" when empty.
type ADRRequest struct {
	Slug   string
	Title  string
	Status string
	Labels []string
	Body   string
}

// CreateADR allocates the next ADR number, writes
// lifecycle/architecture/decisions/adr-<NNNN>-<slug>.md, and returns its
// repo-relative path. Allocate-then-write is not atomic across processes, so
// on a collision (a file already claimed the allocated number by the time we
// write) the number is re-allocated once before giving up.
func CreateADR(projectRoot string, req ADRRequest) (string, error) {
	status := req.Status
	if status == "" {
		status = "draft"
	}
	// The slug becomes part of the filename and arrives from the API, so
	// normalise it: slugify maps everything outside [a-z0-9] to "-", which
	// rules out path separators and ".." (a slug like "x/../../evil" would
	// otherwise escape decisions/ once filepath.Join cleans the path).
	slug := slugify(req.Slug)

	decisionsDir := filepath.Join(projectRoot, filepath.FromSlash(architectureDir), "decisions")
	if err := os.MkdirAll(decisionsDir, 0o755); err != nil {
		return "", err
	}

	for attempt := 0; attempt < 2; attempt++ {
		n, err := NextADRNumber(projectRoot)
		if err != nil {
			return "", err
		}
		filename := fmt.Sprintf("adr-%04d-%s.md", n, slug)
		absPath := filepath.Join(decisionsDir, filename)

		if _, statErr := os.Stat(absPath); statErr == nil {
			// Another writer claimed this number since we scanned — retry once.
			continue
		} else if !os.IsNotExist(statErr) {
			return "", statErr
		}

		content, cerr := buildADRContent(req.Title, status, createdFor(absPath), req.Labels, req.Body)
		if cerr != nil {
			return "", cerr
		}
		if werr := writeAtomic(absPath, content); werr != nil {
			return "", werr
		}
		return path.Join(architectureDir, "decisions", filename), nil
	}
	return "", fmt.Errorf("could not allocate a free ADR number after retry")
}

// FindLatestSelectionADR scans lifecycle/architecture/decisions/ and returns
// the repo-relative path of the highest-numbered active (non-superseded)
// architecture-selection ADR, or "" when none exists.
//
// Selection ADRs are identified by the durable SelectionADRLabel frontmatter
// label. For backwards compatibility with projects whose wizard ADR predates
// the label, pre-marker wizard ADRs matching the wizard's own slug/title shape
// (adr-NNNN-readopt-* "Re-adopt … with …" or approved/superseded
// adr-0001-adopt-* "Adopt … with …") are also recognised; unrelated ADRs
// (including a hand-authored adr-0001-* on another topic) are ignored.
func FindLatestSelectionADR(projectRoot string) (string, error) {
	decisionsDir := filepath.Join(projectRoot, filepath.FromSlash(architectureDir), "decisions")
	entries, err := os.ReadDir(decisionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}

	bestNum := 0
	bestPath := ""
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := adrFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, perr := strconv.Atoi(m[1])
		if perr != nil {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(decisionsDir, e.Name()))
		if rerr != nil {
			continue
		}
		relPath := path.Join(architectureDir, "decisions", e.Name())
		a := artifact.Parse(raw, relPath, time.Time{})
		if !isSelectionADR(e.Name(), a) {
			continue
		}
		if strings.EqualFold(a.FM.Status, "superseded") {
			continue
		}
		if n > bestNum || (n == bestNum && relPath > bestPath) {
			bestNum = n
			bestPath = relPath
		}
	}
	return bestPath, nil
}

// isSelectionADR reports whether the parsed ADR file represents an
// Architecture Wizard selection decision.
func isSelectionADR(filename string, a *artifact.Artifact) bool {
	if a.FM.Type != "adr" {
		return false
	}
	for _, l := range a.FM.Labels {
		if l == SelectionADRLabel {
			return true
		}
	}
	// Back-compat fallback for wizard selection ADRs written before
	// SelectionADRLabel was introduced.
	if adrReadoptFileRe.MatchString(filename) &&
		strings.HasPrefix(a.FM.Title, "Re-adopt ") &&
		strings.Contains(a.FM.Title, " with ") {
		return true
	}
	if adrLegacyFirstRunFileRe.MatchString(filename) &&
		strings.HasPrefix(a.FM.Title, "Adopt ") &&
		strings.Contains(a.FM.Title, " with ") &&
		(a.FM.Status == "approved" || a.FM.Status == "superseded") {
		return true
	}
	return false
}

// WriteADR0001 deterministically authors (or re-authors) the wizard's
// "Adopt <arch> with <stack>" selection ADR, including the Q&A trail,
// rejected alternatives, and the durable SelectionADRLabel marker.
//
// It is idempotent (FR-12, NFR-3): if an active architecture-selection ADR
// already exists, that same file is overwritten in place rather than
// allocating a new number. When no prior selection ADR exists, it allocates
// the next free ADR number (0001 on a greenfield project, or the next
// available number on a retrofit project that already has unrelated ADRs) so
// it never collides with or overwrites an unrelated adr-0001-*.md.
//
// Unlike agent-proposed ADRs (CreateADR, which default to status: draft,
// OQ-4), a wizard selection ADR records a decision the wizard has already
// made — a fait accompli — so it is authored as status: approved.
func WriteADR0001(projectRoot, arch, stack, qaTrail string, rejected []string) (string, error) {
	decisionsDir := filepath.Join(projectRoot, filepath.FromSlash(architectureDir), "decisions")
	if err := os.MkdirAll(decisionsDir, 0o755); err != nil {
		return "", err
	}

	existingRel, err := FindLatestSelectionADR(projectRoot)
	if err != nil {
		return "", err
	}

	var body strings.Builder
	body.WriteString(strings.TrimSpace(qaTrail))
	if len(rejected) > 0 {
		body.WriteString("\n\n## Rejected alternatives\n\n")
		for _, r := range rejected {
			body.WriteString("- " + r + "\n")
		}
	}

	if existingRel != "" {
		filename := filepath.Base(existingRel)
		absPath := filepath.Join(decisionsDir, filename)

		title := fmt.Sprintf("Adopt %s with %s", arch, stack)
		labels := []string{SelectionADRLabel}
		if raw, rerr := os.ReadFile(absPath); rerr == nil {
			a := artifact.Parse(raw, existingRel, time.Time{})
			labels = ensureLabel(a.FM.Labels, SelectionADRLabel)
			if adrReadoptFileRe.MatchString(filename) {
				title = fmt.Sprintf("Re-adopt %s with %s", arch, stack)
				if sup := extractSupersedesLine(a.Body); sup != "" {
					body.WriteString("\n\n" + sup + "\n")
				}
			}
		}

		content, cerr := buildADRContent(title, "approved", createdFor(absPath), labels, body.String())
		if cerr != nil {
			return "", cerr
		}
		if werr := writeAtomic(absPath, content); werr != nil {
			return "", werr
		}
		return existingRel, nil
	}

	title := fmt.Sprintf("Adopt %s with %s", arch, stack)
	slug := "adopt-" + slugify(arch)
	labels := []string{SelectionADRLabel}

	for attempt := 0; attempt < 2; attempt++ {
		n, nerr := NextADRNumber(projectRoot)
		if nerr != nil {
			return "", nerr
		}
		filename := fmt.Sprintf("adr-%04d-%s.md", n, slug)
		absPath := filepath.Join(decisionsDir, filename)

		if _, statErr := os.Stat(absPath); statErr == nil {
			// Another writer claimed this number since we scanned — retry once.
			continue
		} else if !os.IsNotExist(statErr) {
			return "", statErr
		}

		content, cerr := buildADRContent(title, "approved", createdFor(absPath), labels, body.String())
		if cerr != nil {
			return "", cerr
		}
		if werr := writeAtomic(absPath, content); werr != nil {
			return "", werr
		}
		return path.Join(architectureDir, "decisions", filename), nil
	}
	return "", fmt.Errorf("could not allocate a free ADR number after retry")
}

func ensureLabel(labels []string, want string) []string {
	for _, l := range labels {
		if l == want {
			return labels
		}
	}
	out := make([]string, 0, len(labels)+1)
	out = append(out, labels...)
	out = append(out, want)
	return out
}

func extractSupersedesLine(body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Supersedes: ") {
			return trimmed
		}
	}
	return ""
}

// adrFrontmatter is the minimal frontmatter shape written for ADR files. The
// date field is intentionally omitted — this primitive is deterministic and
// carries no clock; callers/UI stamp a date if wanted.
type adrFrontmatter struct {
	Title   string   `yaml:"title"`
	Type    string   `yaml:"type"`
	Status  string   `yaml:"status"`
	Created string   `yaml:"created,omitempty"`
	Labels  []string `yaml:"labels,omitempty"`
}

func buildADRContent(title, status, created string, labels []string, body string) ([]byte, error) {
	fmBytes, err := yaml.Marshal(adrFrontmatter{
		Title:   title,
		Type:    "adr",
		Status:  status,
		Created: created,
		Labels:  labels,
	})
	if err != nil {
		return nil, fmt.Errorf("marshalling ADR frontmatter: %w", err)
	}
	var sb strings.Builder
	sb.WriteString("---\n")
	sb.Write(fmBytes)
	sb.WriteString("---\n")
	if body = strings.TrimSpace(body); body != "" {
		sb.WriteString("\n")
		sb.WriteString(body)
		sb.WriteString("\n")
	}
	return []byte(sb.String()), nil
}

// slugify derives a kebab-case slug from an arbitrary string.
func slugify(s string) string {
	s = strings.ToLower(s)
	s = slugNonAlnumRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "adr"
	}
	return s
}
