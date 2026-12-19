// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const runsUsage = `Usage: kaos-control agents runs [flags]

List recent agent runs for a project, with status, execution duration, cost,
model, and start timestamp.

Flags:
  --status <status>   Filter by run status (running|done|failed|killed|killed-timeout)
  --target <path>     Filter by target artifact path
  --limit <N>         Maximum number of runs to return (default: 20; 0 = all)
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON array of run records on stdout
`

func isValidRunStatus(s string) bool {
	switch s {
	case "running", "done", "failed", "killed", "killed-timeout":
		return true
	default:
		return false
	}
}

func runRuns(args []string) int {
	fs := flag.NewFlagSet("agents runs", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	statusFlag := fs.String("status", "", "filter by run status")
	targetFlag := fs.String("target", "", "filter by target artifact path")
	limitFlag := fs.Int("limit", 20, "maximum number of runs to return")
	fs.Usage = func() { fmt.Fprint(os.Stderr, runsUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), runsUsage)
		return cliclient.ExitUsage
	}
	if *statusFlag != "" && !isValidRunStatus(*statusFlag) {
		fmt.Fprintf(os.Stderr, "invalid --status %q: must be one of running, done, failed, killed, killed-timeout\n", *statusFlag)
		return cliclient.ExitUsage
	}
	if *limitFlag < 0 {
		fmt.Fprintf(os.Stderr, "invalid --limit %d: must be >= 0\n", *limitFlag)
		return cliclient.ExitUsage
	}

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	q := url.Values{}
	if *statusFlag != "" {
		q.Set("status", *statusFlag)
	}
	if *targetFlag != "" {
		q.Set("target_path", *targetFlag)
	}
	if *limitFlag > 0 {
		q.Set("limit", strconv.Itoa(*limitFlag))
	}

	endpoint := fmt.Sprintf("/api/p/%s/agents/runs", url.PathEscape(projName))
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}

	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return code
	}

	var resp struct {
		Runs []*index.AgentRunRow `json:"runs"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if resp.Runs == nil {
		resp.Runs = []*index.AgentRunRow{}
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, resp.Runs); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if len(resp.Runs) == 0 {
		fmt.Println("No agent runs matched.")
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Runs))
	for _, r := range resp.Runs {
		dur := "-"
		if !r.StartedAt.IsZero() {
			if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
				dur = cliclient.FormatDuration(r.FinishedAt.Sub(r.StartedAt))
			} else if r.Status == "running" {
				dur = cliclient.FormatDuration(time.Since(r.StartedAt))
			}
		}
		cost := "-"
		if r.TotalCostUSD != nil {
			cost = cliclient.FormatCostUSD(*r.TotalCostUSD)
		}
		model := "-"
		if r.Model != nil && *r.Model != "" {
			model = *r.Model
		}
		target := r.TargetPath
		if target == "" {
			target = "-"
		}
		rows = append(rows, []string{
			r.RunID,
			r.AgentName,
			target,
			r.Status,
			dur,
			cost,
			model,
			cliclient.FormatLocalTime(r.StartedAt),
		})
	}

	if err := cliclient.WriteTable(os.Stdout,
		[]string{"Run ID", "Agent", "Target Artifact", "Status", "Duration", "Cost ($)", "Model", "Started"},
		rows,
	); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}
