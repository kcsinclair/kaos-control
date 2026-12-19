// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/cliclient"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
)

const showUsage = `Usage: kaos-control agents show <run-id> [flags]

Display detailed metadata, model/token usage, produced artifacts, associated
Git commits, tool denials, and parsed result summary for an agent run.

Flags:
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit combined JSON object {run, result, commits} on stdout
`

func runShow(args []string) int {
	fs := flag.NewFlagSet("agents show", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, showUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "expected 1 argument (<run-id>), got %d\n\n%s", fs.NArg(), showUsage)
		return cliclient.ExitUsage
	}
	runID := fs.Arg(0)

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	runEndpoint := fmt.Sprintf("/api/p/%s/agents/runs/%s", url.PathEscape(projName), url.PathEscape(runID))
	body, code := c.Get(runEndpoint)
	if code != cliclient.ExitOK {
		return code
	}

	var runResp struct {
		Run     *index.AgentRunRow `json:"run"`
		Commits []*kgit.CommitInfo `json:"commits"`
	}
	if err := json.Unmarshal(body, &runResp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding run response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if runResp.Run == nil {
		fmt.Fprintf(os.Stderr, "run %q not found\n", runID)
		return cliclient.ExitOpFailed
	}
	if runResp.Commits == nil {
		runResp.Commits = []*kgit.CommitInfo{}
	}

	var parsedResult *agent.RunResult
	if runResp.Run.Status != "running" {
		resResp, resCode := c.DoSilent(http.MethodGet, runEndpoint+"/result", nil)
		if resCode == cliclient.ExitOK {
			var rr struct {
				Result *agent.RunResult `json:"result"`
			}
			if err := json.Unmarshal(resResp.Body, &rr); err == nil {
				parsedResult = rr.Result
			}
		} else if resResp.StatusCode == http.StatusUnauthorized || resResp.StatusCode == http.StatusForbidden {
			c.PrintError(resResp)
			return resCode
		}
	}

	if cf.JSON {
		out := map[string]any{
			"run":     runResp.Run,
			"result":  parsedResult,
			"commits": runResp.Commits,
		}
		if err := cliclient.WriteJSON(os.Stdout, out); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	printRunShow(runResp.Run, parsedResult, runResp.Commits)
	return cliclient.ExitOK
}

func printRunShow(run *index.AgentRunRow, res *agent.RunResult, commits []*kgit.CommitInfo) {
	dur := "-"
	if !run.StartedAt.IsZero() {
		if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
			dur = cliclient.FormatDuration(run.FinishedAt.Sub(run.StartedAt))
		} else if run.Status == "running" {
			dur = cliclient.FormatDuration(time.Since(run.StartedAt))
		}
	}
	finishedStr := "-"
	if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		finishedStr = cliclient.FormatLocalTime(*run.FinishedAt)
	}
	exitCodeStr := "-"
	if run.ExitCode != nil {
		exitCodeStr = fmt.Sprintf("%d", *run.ExitCode)
	}

	fmt.Println("Run Metadata:")
	fmt.Printf("  Run ID:          %s\n", run.RunID)
	fmt.Printf("  Agent:           %s\n", run.AgentName)
	fmt.Printf("  Role:            %s\n", valueOrDash(run.Role))
	fmt.Printf("  Target Path:     %s\n", valueOrDash(run.TargetPath))
	fmt.Printf("  Status:          %s\n", run.Status)
	fmt.Printf("  Exit Code:       %s\n", exitCodeStr)
	if run.FailureReason != nil && *run.FailureReason != "" {
		fmt.Printf("  Failure Reason:  %s\n", *run.FailureReason)
	}
	if len(run.Remediation) > 0 {
		fmt.Println("  Remediation:")
		for _, step := range run.Remediation {
			fmt.Printf("    - %s\n", step)
		}
	}
	fmt.Printf("  Started:         %s\n", cliclient.FormatLocalTime(run.StartedAt))
	fmt.Printf("  Finished:        %s\n", finishedStr)
	fmt.Printf("  Duration:        %s\n", dur)

	fmt.Println("\nModel & Token Usage:")
	model := "-"
	if run.Model != nil && *run.Model != "" {
		model = *run.Model
	}
	cost := "-"
	if run.TotalCostUSD != nil {
		cost = cliclient.FormatCostUSD(*run.TotalCostUSD)
	} else if res != nil && res.TotalCostUSD > 0 {
		cost = cliclient.FormatCostUSD(res.TotalCostUSD)
	}
	fmt.Printf("  Primary Model:   %s\n", model)
	fmt.Printf("  Total Cost:      %s\n", cost)
	fmt.Printf("  Input Tokens:    %s\n", optIntComma(run.InputTokens))
	fmt.Printf("  Cache Read:      %s\n", optIntComma(run.CacheReadTokens))
	fmt.Printf("  Cache Write:     %s\n", optIntComma(run.CacheCreationTokens))
	fmt.Printf("  Output Tokens:   %s\n", optIntComma(run.OutputTokens))
	fmt.Printf("  TTFT (ms):       %s\n", optIntComma(run.TtftMs))

	fmt.Println("\nProduced Artifacts:")
	if len(run.ArtifactsProduced) == 0 {
		fmt.Println("  None")
	} else {
		for _, a := range run.ArtifactsProduced {
			fmt.Printf("  - %s\n", a)
		}
	}

	fmt.Println("\nAssociated Git Commits:")
	if len(commits) == 0 {
		fmt.Println("  None")
	} else {
		for _, c := range commits {
			sha := c.SHA
			if len(sha) > 7 {
				sha = sha[:7]
			}
			firstLine := strings.SplitN(c.Message, "\n", 2)[0]
			fmt.Printf("  - %s %s\n", sha, firstLine)
		}
	}

	fmt.Println("\nTool Denials:")
	if len(run.DeniedToolCalls) == 0 {
		fmt.Println("  None")
	} else {
		for _, d := range run.DeniedToolCalls {
			tool, _ := d["tool_name"].(string)
			cmd, _ := d["command"].(string)
			path, _ := d["path"].(string)
			rule, _ := d["rule"].(string)
			var parts []string
			if tool != "" {
				parts = append(parts, "tool="+tool)
			}
			if cmd != "" {
				parts = append(parts, fmt.Sprintf("command=%q", cmd))
			}
			if path != "" {
				parts = append(parts, "path="+path)
			}
			if rule != "" {
				parts = append(parts, "rule="+rule)
			}
			if len(parts) == 0 {
				parts = append(parts, fmt.Sprintf("%v", d))
			}
			fmt.Printf("  - %s\n", strings.Join(parts, " "))
		}
	}

	fmt.Println("\nResult Summary:")
	summary := ""
	if res != nil && strings.TrimSpace(res.Result) != "" {
		summary = strings.TrimSpace(res.Result)
	} else if msg, _ := run.ErrorDetails["message"].(string); strings.TrimSpace(msg) != "" {
		summary = strings.TrimSpace(msg)
	} else if strings.TrimSpace(run.StderrTail) != "" {
		summary = strings.TrimSpace(run.StderrTail)
	}
	if summary == "" {
		fmt.Println("  None")
	} else {
		for _, line := range strings.Split(summary, "\n") {
			fmt.Printf("  %s\n", line)
		}
	}
}

func valueOrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func optIntComma(v *int64) string {
	if v == nil {
		return "-"
	}
	return cliclient.FormatIntComma(*v)
}
