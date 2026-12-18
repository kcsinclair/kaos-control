// SPDX-License-Identifier: AGPL-3.0-or-later

// Package reportscmd implements the `kaos-control reports` subcommand group
// (FR-15).
package reportscmd

import (
	"fmt"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const reportsUsage = `Usage: kaos-control reports <subcommand> [flags]

Subcommands:
  usage              Show aggregated agent run counts, costs, and token usage

Common flags:
  --project <name>    Select project by name (default: inferred from cwd)
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert local identity email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control reports <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control reports`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, reportsUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(reportsUsage)
		return cliclient.ExitOK
	case "usage":
		return runUsage(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown reports subcommand %q\n\n%s", args[0], reportsUsage)
		return cliclient.ExitUsage
	}
}
