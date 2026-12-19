// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const cancelUsage = `Usage: kaos-control queue cancel <job-id> [flags]

Cancel a pending queue job. Running jobs cannot be cancelled and must be
stopped via 'kaos-control agents kill <run-id>'.

Flags:
  --project <name>    Project name (optional; used for identity resolution)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit machine-readable JSON on stdout
`

func runCancel(args []string) int {
	fs := flag.NewFlagSet("queue cancel", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, cancelUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "expected exactly 1 argument (<job-id>), got %d\n\n%s", fs.NArg(), cancelUsage)
		return cliclient.ExitUsage
	}
	jobID := fs.Arg(0)

	_, c, code := connectOptionalProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	resp, code := c.DoSilent(http.MethodDelete, "/api/queue/"+url.PathEscape(jobID), nil)
	if code != cliclient.ExitOK {
		if resp.StatusCode == http.StatusConflict {
			fmt.Fprintf(os.Stderr, "cannot cancel queue job %s: job is already running (use 'kaos-control agents kill <run-id>' to stop a running agent)\n", jobID)
			return cliclient.ExitOpFailed
		}
		c.PrintError(resp)
		return code
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, map[string]any{
			"id":        jobID,
			"cancelled": true,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	fmt.Printf("Cancelled queue job %s\n", jobID)
	return cliclient.ExitOK
}
