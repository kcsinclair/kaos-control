// SPDX-License-Identifier: AGPL-3.0-or-later

package artifactscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const listUsage = `Usage: kaos-control artifacts list [flags]

List project artifacts from the daemon index.

Flags:
  --type <type>        Filter by artifact type (idea, requirement, plan-backend, ...)
  --status <status>    Filter by status (draft, planning, in-development, done, ...)
  --release <name>     Filter by release name
  --lineage <slug>     Filter by lineage slug
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit raw JSON array of artifacts on stdout
`

func runList(args []string) int {
	fs := flag.NewFlagSet("artifacts list", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	typeArg := fs.String("type", "", "filter by artifact type")
	statusArg := fs.String("status", "", "filter by workflow status")
	releaseArg := fs.String("release", "", "filter by release")
	lineageArg := fs.String("lineage", "", "filter by lineage slug")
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
	q.Set("limit", "0")
	if *typeArg != "" {
		q.Set("type", *typeArg)
	}
	if *statusArg != "" {
		q.Set("status", *statusArg)
	}
	if *releaseArg != "" {
		q.Set("release", *releaseArg)
	}
	if *lineageArg != "" {
		q.Set("lineage", *lineageArg)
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
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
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
		fmt.Println("No artifacts matched.")
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Items))
	for _, it := range resp.Items {
		rows = append(rows, []string{
			it.Path,
			it.Type,
			it.Status,
			it.Lineage,
			it.FM.Priority,
			it.FM.Release,
			it.Title,
		})
	}
	if err := cliclient.WriteTable(os.Stdout, []string{"PATH", "TYPE", "STATUS", "LINEAGE", "PRIORITY", "RELEASE", "TITLE"}, rows); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}
