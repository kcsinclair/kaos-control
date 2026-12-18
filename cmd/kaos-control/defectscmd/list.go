// SPDX-License-Identifier: AGPL-3.0-or-later

package defectscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const listUsage = `Usage: kaos-control defects list [flags]

List defect artifacts in the project index.

Flags:
  --status <status>    Filter by defect workflow status
  --severity <sev>     Filter by severity/priority (e.g. critical, high, normal, low)
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit raw JSON array of defects on stdout
`

func runList(args []string) int {
	fs := flag.NewFlagSet("defects list", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	statusArg := fs.String("status", "", "filter by workflow status")
	severityArg := fs.String("severity", "", "filter by severity/priority")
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

	q := url.Values{}
	q.Set("type", "defect")
	q.Set("limit", "0")
	if *statusArg != "" {
		q.Set("status", *statusArg)
	}
	if *severityArg != "" {
		q.Set("priority", *severityArg)
	}

	endpoint := fmt.Sprintf("/api/p/%s/artifacts?%s", url.PathEscape(projName), q.Encode())
	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return code
	}

	var resp struct {
		Items []*index.ArtifactRow `json:"items"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding defects response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if resp.Items == nil {
		resp.Items = []*index.ArtifactRow{}
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, resp.Items); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if len(resp.Items) == 0 {
		fmt.Println("No defects matched.")
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Items))
	for _, it := range resp.Items {
		assignees := it.Assignees
		if len(assignees) == 0 {
			assignees = it.FM.Assignees
		}
		roles := make([]string, 0, len(assignees))
		for _, a := range assignees {
			if a.Role != "" {
				roles = append(roles, a.Role)
			}
		}
		rows = append(rows, []string{
			it.Path,
			it.Title,
			it.Status,
			it.FM.Priority,
			strings.Join(roles, ", "),
		})
	}
	if err := cliclient.WriteTable(os.Stdout, []string{"PATH", "TITLE", "STATUS", "PRIORITY", "ASSIGNED ROLE"}, rows); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}
