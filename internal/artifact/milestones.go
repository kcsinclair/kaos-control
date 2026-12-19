// SPDX-License-Identifier: AGPL-3.0-or-later

package artifact

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Milestone is a single parsed milestone heading from a plan artifact.
type Milestone struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Manual   bool   `json:"manual"`
	Approved bool   `json:"approved"`
}

// ParsedMilestones holds the extracted milestones for a plan markdown file.
type ParsedMilestones struct {
	All         []Milestone
	Automated   []Milestone
	Manual      []Milestone
	ParseFailed bool
	ParseError  string
}

var (
	milestoneHeadingRe = regexp.MustCompile(`^#{2,3}\s+(?i:(BE-\d+|FE-\d+|TEST-\d+|M\d+))\.?(?:\s+|[—:\-]\s*)(.*)$`)
	manualTagRe        = regexp.MustCompile(`(?i)(\[manual\]|\(manual\))`)
	fenceLineRe        = regexp.MustCompile(`^\s{0,3}(` + "`{3,}" + `|~{3,})`)
	milestoneIDPartsRe = regexp.MustCompile(`^([A-Za-z]+-?)(\d+)$`)
)

// ParsePlanMilestones extracts milestone headings from a plan markdown file's
// raw bytes. Headings inside fenced code blocks are ignored. Milestones tagged
// with [manual]/(manual) in their heading or listed in frontmatter
// manual_milestones are flagged Manual=true; milestones listed in frontmatter
// manual_milestones_approved are flagged Approved=true.
//
// NFR-2 fail-safe: if frontmatter is malformed or artifact.Parse reports parse
// errors, ParseFailed is set to true with ParseError populated so callers never
// treat an unparseable plan as complete.
func ParsePlanMilestones(raw []byte, relPath string) ParsedMilestones {
	parsed := Parse(raw, relPath, time.Time{})
	if len(parsed.ParseErrs) > 0 {
		return ParsedMilestones{
			ParseFailed: true,
			ParseError:  strings.Join(parsed.ParseErrs, "; "),
		}
	}

	manualSet := make(map[string]bool, len(parsed.FM.ManualMilestones))
	for _, id := range parsed.FM.ManualMilestones {
		if norm := strings.ToUpper(strings.TrimSpace(id)); norm != "" {
			manualSet[norm] = true
		}
	}

	approvedSet := make(map[string]bool, len(parsed.FM.ManualMilestonesApproved))
	for _, id := range parsed.FM.ManualMilestonesApproved {
		if norm := strings.ToUpper(strings.TrimSpace(id)); norm != "" {
			approvedSet[norm] = true
		}
	}

	var result ParsedMilestones
	seen := make(map[string]bool)

	lines := strings.Split(parsed.Body, "\n")
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if m := fenceLineRe.FindStringSubmatch(line); m != nil {
			marker := m[1]
			ch := marker[0]
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = len(marker)
				continue
			}
			// Closing fence must use the same character, be at least as long,
			// and contain only optional trailing whitespace.
			rest := strings.TrimSpace(strings.TrimLeft(line, " \t")[len(marker):])
			if ch == fenceChar && len(marker) >= fenceLen && rest == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				continue
			}
		}
		if inFence {
			continue
		}

		m := milestoneHeadingRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id := strings.ToUpper(strings.TrimSpace(m[1]))
		if seen[id] {
			continue
		}
		seen[id] = true

		title := strings.TrimSpace(m[2])
		isManual := manualTagRe.MatchString(title) || manualSet[id]
		isApproved := approvedSet[id]

		ms := Milestone{
			ID:       id,
			Title:    title,
			Manual:   isManual,
			Approved: isApproved,
		}
		result.All = append(result.All, ms)
		if isManual {
			result.Manual = append(result.Manual, ms)
		} else {
			result.Automated = append(result.Automated, ms)
		}
	}

	return result
}

// ParsePlanMilestonesFile reads absPath from disk and parses its milestones.
// On read failure, ParseFailed is set to true (NFR-2 fail-safe).
func ParsePlanMilestonesFile(absPath, relPath string) ParsedMilestones {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return ParsedMilestones{
			ParseFailed: true,
			ParseError:  fmt.Sprintf("reading plan file %s: %v", relPath, err),
		}
	}
	return ParsePlanMilestones(raw, relPath)
}

// FormatMilestoneRange collapses consecutive milestone IDs sharing the same
// prefix into compact ranges (e.g. ["BE-1","BE-2","BE-3"] -> "BE-1..BE-3";
// ["BE-1","BE-3","BE-4"] -> "BE-1, BE-3..BE-4").
func FormatMilestoneRange(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	type parsedID struct {
		raw    string
		prefix string
		num    int
		hasNum bool
	}
	parse := func(id string) parsedID {
		m := milestoneIDPartsRe.FindStringSubmatch(strings.TrimSpace(id))
		if m == nil {
			return parsedID{raw: id}
		}
		n, err := strconv.Atoi(m[2])
		if err != nil {
			return parsedID{raw: id}
		}
		return parsedID{raw: id, prefix: strings.ToUpper(m[1]), num: n, hasNum: true}
	}

	var parts []string
	i := 0
	for i < len(ids) {
		start := parse(ids[i])
		j := i
		if start.hasNum {
			prev := start
			for j+1 < len(ids) {
				next := parse(ids[j+1])
				if next.hasNum && next.prefix == prev.prefix && next.num == prev.num+1 {
					j++
					prev = next
				} else {
					break
				}
			}
		}
		if j == i {
			parts = append(parts, ids[i])
		} else {
			parts = append(parts, ids[i]+".."+ids[j])
		}
		i = j + 1
	}
	return strings.Join(parts, ", ")
}

// BuildResumePrompt constructs the canonical FR-4.2 resume preamble for a
// partial plan run.
func BuildResumePrompt(completed, remaining []string) string {
	next := ""
	if len(remaining) > 0 {
		next = remaining[0]
	}
	completedSummary := FormatMilestoneRange(completed)
	remainingSummary := FormatMilestoneRange(remaining)

	if completedSummary == "" {
		if next == "" {
			return "RESUME INSTRUCTION: Previous run stopped before completing all required work. Review remaining tasks and finish implementation."
		}
		return fmt.Sprintf(
			"RESUME INSTRUCTION: Previous run completed no milestones. Resume implementation at milestone %s. Remaining milestones: [%s].",
			next, remainingSummary,
		)
	}
	if next == "" {
		return fmt.Sprintf(
			"RESUME INSTRUCTION: Previous run completed milestones [%s]. Verify any remaining tasks and finish implementation.",
			completedSummary,
		)
	}
	return fmt.Sprintf(
		"RESUME INSTRUCTION: Previous run completed milestones [%s]. Resume implementation at milestone %s. Remaining milestones: [%s].",
		completedSummary, next, remainingSummary,
	)
}
