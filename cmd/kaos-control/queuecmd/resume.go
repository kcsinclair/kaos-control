// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

import (
	"flag"
	"fmt"
	"net/http"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const resumeUsage = `Usage: kaos-control queue resume [flags]

Resume queue dispatching, clearing both manual and rate-limit pauses.
Requires product-owner or devops role.

Flags:
  --project <name>    Project name (optional; used for identity resolution)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit machine-readable JSON on stdout
`

func runResume(args []string) int {
	fs := flag.NewFlagSet("queue resume", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, resumeUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), resumeUsage)
		return cliclient.ExitUsage
	}

	_, c, code := connectOptionalProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	resp, code := c.DoSilent(http.MethodPost, "/api/queue/resume", nil)
	if code != cliclient.ExitOK {
		c.PrintError(resp)
		return code
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, map[string]any{
			"paused":  false,
			"resumed": true,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	fmt.Println("Queue dispatching resumed.")
	return cliclient.ExitOK
}
