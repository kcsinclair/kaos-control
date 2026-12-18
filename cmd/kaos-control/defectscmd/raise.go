// SPDX-License-Identifier: AGPL-3.0-or-later

package defectscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const raiseUsage = `Usage: kaos-control defects raise --from-run <run-id> [flags]

Generate and submit a defect artifact under lifecycle/defects/ linked to the
specified agent run, its target artifact, and its error output/logs.

Flags:
  --from-run <run-id>  Source agent run ID (required)
  --title <title>      Defect title (default: derived from run & target artifact)
  --severity <sev>     Defect priority/severity (default: high)
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit server creation response JSON on stdout
`

const (
	maxLogLines = 100
	maxLogBytes = 8 * 1024
)

func runRaise(args []string) int {
	fs := flag.NewFlagSet("defects raise", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fromRun := fs.String("from-run", "", "agent run ID to raise a defect from (required)")
	titleFlag := fs.String("title", "", "defect title")
	severityFlag := fs.String("severity", "high", "defect severity / priority")
	fs.Usage = func() { fmt.Fprint(os.Stderr, raiseUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), raiseUsage)
		return cliclient.ExitUsage
	}
	runID := strings.TrimSpace(*fromRun)
	if runID == "" {
		fmt.Fprintf(os.Stderr, "--from-run <run-id> is required\n\n%s", raiseUsage)
		return cliclient.ExitUsage
	}

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	projEsc := url.PathEscape(projName)
	runEsc := url.PathEscape(runID)

	// 1. Fetch run record.
	runBody, code := c.Get(fmt.Sprintf("/api/p/%s/agents/runs/%s", projEsc, runEsc))
	if code != cliclient.ExitOK {
		return code
	}
	var runResp struct {
		Run *index.AgentRunRow `json:"run"`
	}
	if err := json.Unmarshal(runBody, &runResp); err != nil || runResp.Run == nil {
		fmt.Fprintf(os.Stderr, "error decoding run response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	run := runResp.Run

	// 2. Best-effort fetch run result and log excerpt.
	silent := *c
	silent.SetStderr(io.Discard)

	var runResult *agent.RunResult
	if resBody, rcode := silent.Get(fmt.Sprintf("/api/p/%s/agents/runs/%s/result", projEsc, runEsc)); rcode == cliclient.ExitOK {
		var resResp struct {
			Result *agent.RunResult `json:"result"`
		}
		if json.Unmarshal(resBody, &resResp) == nil {
			runResult = resResp.Result
		}
	}

	var logExcerpt string
	if logBody, lcode := silent.Get(fmt.Sprintf("/api/p/%s/agents/runs/%s/log", projEsc, runEsc)); lcode == cliclient.ExitOK {
		logExcerpt = tailLogExcerpt(string(logBody), maxLogLines, maxLogBytes)
	}

	// 3. Best-effort fetch target artifact to inherit lineage.
	var lineage, targetTitle string
	if run.TargetPath != "" {
		if artBody, acode := silent.Get(fmt.Sprintf("/api/p/%s/artifacts/%s", projEsc, escapeArtifactPath(run.TargetPath))); acode == cliclient.ExitOK {
			var artResp struct {
				Artifact *index.ArtifactRow `json:"artifact"`
			}
			if json.Unmarshal(artBody, &artResp) == nil && artResp.Artifact != nil {
				lineage = artResp.Artifact.Lineage
				if lineage == "" {
					lineage = artResp.Artifact.FM.Lineage
				}
				targetTitle = artResp.Artifact.Title
			}
		}
	}

	title := strings.TrimSpace(*titleFlag)
	if title == "" {
		if targetTitle != "" {
			title = fmt.Sprintf("Defect from run %s (%s)", runID, targetTitle)
		} else {
			title = fmt.Sprintf("Defect from run %s", runID)
		}
	}

	slugBase := lineage
	if slugBase == "" {
		slugBase = "defect-" + runID
	}
	slug := makeValidSlug(slugBase)
	if lineage == "" {
		lineage = slug
	}

	assigneeRole := inferAssigneeRole(run.TargetPath)
	severity := strings.TrimSpace(*severityFlag)
	if severity == "" {
		severity = "high"
	}

	body := buildDefectBody(run, runResult, logExcerpt)

	createReq := map[string]any{
		"stage": "defects",
		"slug":  slug,
		"frontmatter": artifact.Frontmatter{
			Title:    title,
			Type:     "defect",
			Status:   "draft",
			Lineage:  lineage,
			Parent:   run.TargetPath,
			Priority: severity,
			Labels:   []string{"defect"},
			Assignees: []artifact.Assignee{
				{Role: assigneeRole, Who: "agent"},
			},
		},
		"body": body,
	}

	respBody, code := c.Post(fmt.Sprintf("/api/p/%s/artifacts", projEsc), createReq)
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(respBody, &raw); err == nil {
			_ = cliclient.WriteJSON(os.Stdout, raw)
		} else {
			fmt.Println(string(respBody))
		}
		return cliclient.ExitOK
	}

	var created struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(respBody, &created); err == nil && created.Path != "" {
		fmt.Printf("Created defect %s (assigned to %s)\n", created.Path, assigneeRole)
	} else {
		fmt.Println("Created defect.")
	}
	return cliclient.ExitOK
}

func inferAssigneeRole(targetPath string) string {
	slash := filepath.ToSlash(targetPath)
	switch {
	case strings.Contains(slash, "frontend-plans"):
		return "frontend-developer"
	case strings.Contains(slash, "test-plans") || strings.Contains(slash, "lifecycle/tests/"):
		return "test-developer"
	default:
		return "backend-developer"
	}
}

var nonSlugCharRe = regexp.MustCompile(`[^a-z0-9]+`)

func makeValidSlug(input string) string {
	s := strings.ToLower(strings.TrimSpace(input))
	s = nonSlugCharRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "defect"
	}
	return s
}

func tailLogExcerpt(raw string, maxLines, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	joined := strings.Join(lines, "\n")
	if len(joined) > maxBytes {
		joined = joined[len(joined)-maxBytes:]
	}
	return joined
}

func buildDefectBody(run *index.AgentRunRow, res *agent.RunResult, logExcerpt string) string {
	var b strings.Builder

	b.WriteString("## Reproduction Steps\n\n")
	fmt.Fprintf(&b, "1. Trigger agent `%s` (role `%s`) on target `%s`.\n", run.AgentName, run.Role, run.TargetPath)
	fmt.Fprintf(&b, "2. Inspect agent run `%s` (status: `%s`).\n\n", run.RunID, run.Status)

	b.WriteString("## Expected Behaviour\n\n")
	b.WriteString("The agent run completes cleanly without errors or failed verification checks.\n\n")

	b.WriteString("## Actual Behaviour\n\n")
	fmt.Fprintf(&b, "- Run ID: `%s`\n", run.RunID)
	fmt.Fprintf(&b, "- Agent: `%s` (role: `%s`)\n", run.AgentName, run.Role)
	fmt.Fprintf(&b, "- Status: `%s`\n", run.Status)
	if run.ExitCode != nil {
		fmt.Fprintf(&b, "- Exit code: `%d`\n", *run.ExitCode)
	}
	if res != nil && strings.TrimSpace(res.Result) != "" {
		fmt.Fprintf(&b, "- Result message: %s\n", strings.TrimSpace(res.Result))
	}
	if strings.TrimSpace(run.StderrTail) != "" {
		fmt.Fprintf(&b, "\nStderr tail:\n\n```\n%s\n```\n", strings.TrimSpace(run.StderrTail))
	}
	b.WriteString("\n## Logs / Output\n\n")
	if logExcerpt != "" {
		fmt.Fprintf(&b, "```\n%s\n```\n", logExcerpt)
	} else {
		b.WriteString("_No run log excerpt was available._\n")
	}

	return b.String()
}
