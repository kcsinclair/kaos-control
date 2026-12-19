// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const killUsage = `Usage: kaos-control agents kill <run-id> [flags]

Gracefully terminate an active agent run (SIGTERM followed by SIGKILL after
grace period) and mark the run as killed.

Flags:
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON response on stdout
`

func runKill(args []string) int {
	fs := flag.NewFlagSet("agents kill", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, killUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "expected 1 argument (<run-id>), got %d\n\n%s", fs.NArg(), killUsage)
		return cliclient.ExitUsage
	}
	runID := fs.Arg(0)

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	endpoint := fmt.Sprintf("/api/p/%s/agents/runs/%s/kill", url.PathEscape(projName), url.PathEscape(runID))
	resp, code := c.DoSilent(http.MethodPost, endpoint, nil)
	if code != cliclient.ExitOK {
		c.PrintError(resp)
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(resp.Body, &raw); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
			return cliclient.ExitOpFailed
		}
		if err := cliclient.WriteJSON(os.Stdout, raw); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	fmt.Printf("Killed agent run %s\n", runID)
	return cliclient.ExitOK
}
