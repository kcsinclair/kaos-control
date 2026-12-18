// SPDX-License-Identifier: AGPL-3.0-or-later

package reportscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/reports"
)

const usageSubUsage = `Usage: kaos-control reports usage [flags]

Summarize agent runs, failures, USD cost, and token consumption over a relative
time window.

Flags:
  --since <duration>   Relative lookback window (default: 7d; e.g. 24h, 7d, 2w, 30m)
  --by-agent           Show per-agent breakdown table
  --by-model           Show per-model breakdown table
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit the raw server JSON report on stdout
`

func runUsage(args []string) int {
	fs := flag.NewFlagSet("reports usage", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	since := fs.String("since", "7d", "relative lookback duration (e.g. 7d, 24h, 2w)")
	byAgent := fs.Bool("by-agent", false, "show per-agent breakdown")
	byModel := fs.Bool("by-model", false, "show per-model breakdown")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usageSubUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), usageSubUsage)
		return cliclient.ExitUsage
	}

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}
	entry, proj, code := cliclient.SelectProject(cf, appCfg)
	if code != cliclient.ExitOK {
		return code
	}
	auth, code := cliclient.ResolveIdentity(cf, proj)
	if code != cliclient.ExitOK {
		return code
	}

	c := cliclient.New(appCfg, auth)
	q := url.Values{}
	if *since != "" {
		q.Set("since", *since)
	}
	endpoint := fmt.Sprintf("/api/p/%s/reports/agent-usage?%s", url.PathEscape(entry.Name), q.Encode())
	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(body, &raw); err == nil {
			_ = cliclient.WriteJSON(os.Stdout, raw)
		} else {
			fmt.Println(string(body))
		}
		return cliclient.ExitOK
	}

	var rep reports.AgentUsageReport
	if err := json.Unmarshal(body, &rep); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding usage report: %v\n", err)
		return cliclient.ExitOpFailed
	}

	ov := rep.Summary.Overall
	fmt.Printf("Agent Usage Report — %s (since %s)\n", entry.Name, *since)
	fmt.Printf("  Total Runs:        %s (succeeded: %s, failed: %s)\n",
		cliclient.FormatIntComma(ov.RunCount),
		cliclient.FormatIntComma(ov.SuccessCount),
		cliclient.FormatIntComma(ov.FailureCount))
	fmt.Printf("  Total Cost:        %s\n", cliclient.FormatUSD(ov.TotalCostUSD))
	fmt.Printf("  Input Tokens:      %s\n", cliclient.FormatIntComma(ov.TotalInputTokens))
	fmt.Printf("  Output Tokens:     %s\n", cliclient.FormatIntComma(ov.TotalOutputTokens))

	showAgent := *byAgent || (!*byAgent && !*byModel)
	showModel := *byModel || (!*byAgent && !*byModel)

	if showAgent {
		fmt.Println("\nBy Agent:")
		if len(rep.Summary.PerAgent) == 0 {
			fmt.Println("  (no runs)")
		} else {
			rows := make([][]string, 0, len(rep.Summary.PerAgent))
			for _, a := range rep.Summary.PerAgent {
				rows = append(rows, []string{
					a.AgentName,
					cliclient.FormatIntComma(a.RunCount),
					cliclient.FormatIntComma(a.SuccessCount),
					cliclient.FormatIntComma(a.FailureCount),
					cliclient.FormatUSD(a.TotalCostUSD),
					cliclient.FormatIntComma(a.TotalInputTokens),
					cliclient.FormatIntComma(a.TotalOutputTokens),
				})
			}
			_ = cliclient.WriteTable(os.Stdout, []string{"AGENT", "RUNS", "OK", "FAILED", "COST", "INPUT TOKENS", "OUTPUT TOKENS"}, rows)
		}
	}

	if showModel {
		fmt.Println("\nBy Model:")
		if len(rep.Summary.PerModel) == 0 {
			fmt.Println("  (no runs)")
		} else {
			rows := make([][]string, 0, len(rep.Summary.PerModel))
			for _, m := range rep.Summary.PerModel {
				rows = append(rows, []string{
					m.Model,
					cliclient.FormatIntComma(m.RunCount),
					cliclient.FormatIntComma(m.SuccessCount),
					cliclient.FormatIntComma(m.FailureCount),
					cliclient.FormatUSD(m.TotalCostUSD),
					cliclient.FormatIntComma(m.TotalInputTokens),
					cliclient.FormatIntComma(m.TotalOutputTokens),
				})
			}
			_ = cliclient.WriteTable(os.Stdout, []string{"MODEL", "RUNS", "OK", "FAILED", "COST", "INPUT TOKENS", "OUTPUT TOKENS"}, rows)
		}
	}

	return cliclient.ExitOK
}
