// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const listUsage = `Usage: kaos-control agents list [flags]

List configured agents for a project, including their roles, driver, provider,
model, failover indicator, ready artifact counts, and active status.

Flags:
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON array of agent summaries on stdout
`

type agentListItem struct {
	Name         string   `json:"name"`
	Roles        []string `json:"roles"`
	Driver       string   `json:"driver"`
	Provider     string   `json:"provider"`
	Model        string   `json:"model"`
	ReadyCount   int      `json:"ready_count"`
	ActiveStatus string   `json:"active_status"`
	IsFailover   bool     `json:"is_failover"`
}

func runList(args []string) int {
	fs := flag.NewFlagSet("agents list", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, listUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), listUsage)
		return cliclient.ExitUsage
	}

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	endpoint := fmt.Sprintf("/api/p/%s/agents", url.PathEscape(projName))
	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw struct {
			Agents []json.RawMessage `json:"agents"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
			return cliclient.ExitOpFailed
		}
		if raw.Agents == nil {
			raw.Agents = []json.RawMessage{}
		}
		if err := cliclient.WriteJSON(os.Stdout, raw.Agents); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	var resp struct {
		Agents []agentListItem `json:"agents"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	if len(resp.Agents) == 0 {
		fmt.Println("No agents configured.")
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Agents))
	for _, ag := range resp.Agents {
		roles := strings.Join(ag.Roles, ",")
		if roles == "" {
			roles = "-"
		}
		driver := ag.Driver
		if driver == "" {
			driver = "-"
		}
		provider := ag.Provider
		if provider == "" {
			provider = "-"
		}
		model := ag.Model
		if model == "" {
			model = "-"
		}
		if ag.IsFailover {
			if ag.Model != "" {
				model += " (failover)"
			} else if ag.Provider != "" {
				provider += " (failover)"
			} else {
				model = "(failover)"
			}
		}
		activeStatus := ag.ActiveStatus
		if activeStatus == "" {
			activeStatus = "-"
		}
		rows = append(rows, []string{
			ag.Name,
			roles,
			driver,
			provider,
			model,
			strconv.Itoa(ag.ReadyCount),
			activeStatus,
		})
	}

	if err := cliclient.WriteTable(os.Stdout,
		[]string{"Name", "Roles", "Driver", "Provider", "Model", "Ready Count", "Active Status"},
		rows,
	); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}
