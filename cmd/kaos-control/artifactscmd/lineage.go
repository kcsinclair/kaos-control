// SPDX-License-Identifier: AGPL-3.0-or-later

package artifactscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const lineageUsage = `Usage: kaos-control artifacts lineage [flags] <slug>

Render the chronological chain of artifacts in a lineage from originating idea
through requirements, plans, tests, defects, and release.

Flags:
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit ordered JSON array of lineage artifacts on stdout
`

func runLineage(args []string) int {
	fs := flag.NewFlagSet("artifacts lineage", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, lineageUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "artifacts lineage requires exactly 1 <slug> argument\n\n%s", lineageUsage)
		return cliclient.ExitUsage
	}

	slug := fs.Arg(0)
	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	endpoint := fmt.Sprintf("/api/p/%s/artifacts?lineage=%s&limit=0", url.PathEscape(projName), url.QueryEscape(slug))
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
	if len(resp.Items) == 0 {
		fmt.Fprintf(os.Stderr, "no artifacts found for lineage %q\n", slug)
		return cliclient.ExitOpFailed
	}

	sort.Slice(resp.Items, func(i, j int) bool {
		if resp.Items[i].Index != resp.Items[j].Index {
			return resp.Items[i].Index < resp.Items[j].Index
		}
		return resp.Items[i].Path < resp.Items[j].Path
	})

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, resp.Items); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Items))
	for _, it := range resp.Items {
		rows = append(rows, []string{
			strconv.Itoa(it.Index),
			it.Path,
			it.Type,
			it.Status,
			it.Title,
		})
	}
	if err := cliclient.WriteTable(os.Stdout, []string{"INDEX", "PATH", "TYPE", "STATUS", "TITLE"}, rows); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}
