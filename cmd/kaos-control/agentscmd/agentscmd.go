// SPDX-License-Identifier: AGPL-3.0-or-later

// Package agentscmd implements the `kaos-control agents` subcommand group
// (FR-7 through FR-12).
package agentscmd

import (
	"fmt"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const agentsUsage = `Usage: kaos-control agents <subcommand> [flags]

Subcommands:
  list                                  List configured agents, providers, models, and ready counts
  run <agent> <artifact-path>           Start an immediate agent run on an artifact
  runs                                  List recent agent runs with status, duration, and cost
  show <run-id>                         Show run metadata, token usage, commits, denials, and result
  log <run-id>                          Display or stream (--follow/-f) human-readable run logs
  kill <run-id>                         Terminate an active agent run gracefully

Common flags (accepted before or after positional arguments):
  --project <name>    Select project by name (default: inferred from cwd)
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert identity as this email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control agents <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control agents`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, agentsUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(agentsUsage)
		return cliclient.ExitOK
	case "list":
		return runList(args[1:])
	case "run":
		return runStart(args[1:])
	case "runs":
		return runRuns(args[1:])
	case "show":
		return runShow(args[1:])
	case "log":
		return runLog(args[1:])
	case "kill":
		return runKill(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown agents subcommand %q\n\n%s", args[0], agentsUsage)
		return cliclient.ExitUsage
	}
}

// connectProject resolves app config, project context, and identity, returning
// the project name and an authenticated HTTP/WS client.
func connectProject(cf cliclient.CommonFlags) (string, *cliclient.Client, int) {
	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return "", nil, code
	}
	entry, proj, code := cliclient.SelectProject(cf, appCfg)
	if code != cliclient.ExitOK {
		return "", nil, code
	}
	auth, code := cliclient.ResolveIdentity(cf, proj)
	if code != cliclient.ExitOK {
		return "", nil, code
	}
	return entry.Name, cliclient.New(appCfg, auth), cliclient.ExitOK
}
