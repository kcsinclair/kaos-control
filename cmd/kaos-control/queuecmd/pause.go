// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const pauseUsage = `Usage: kaos-control queue pause [flags]

Manually pause queue dispatching. Requires product-owner or devops role.

Flags:
  --reason <text>     Optional pause reason (default: "manual")
  --project <name>    Project name (optional; used for identity resolution)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit machine-readable JSON on stdout
`

func runPause(args []string) int {
	fs := flag.NewFlagSet("queue pause", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	reasonFlag := fs.String("reason", "", "optional pause reason")
	fs.Usage = func() { fmt.Fprint(os.Stderr, pauseUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), pauseUsage)
		return cliclient.ExitUsage
	}

	_, c, code := connectOptionalProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	trimmed := strings.TrimSpace(*reasonFlag)
	effectiveReason := "manual"
	payload := map[string]string{}
	if trimmed != "" {
		effectiveReason = trimmed
		payload["reason"] = trimmed
	}

	resp, code := c.DoSilent(http.MethodPost, "/api/queue/pause", payload)
	if code != cliclient.ExitOK {
		c.PrintError(resp)
		return code
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, map[string]any{
			"paused": true,
			"reason": effectiveReason,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if trimmed != "" {
		fmt.Printf("Queue paused (reason: %s)\n", trimmed)
	} else {
		fmt.Println("Queue paused.")
	}
	return cliclient.ExitOK
}
