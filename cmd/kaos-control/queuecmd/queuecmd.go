// SPDX-License-Identifier: AGPL-3.0-or-later

// Package queuecmd implements the `kaos-control queue` subcommand group
// (FR-1 through FR-6).
package queuecmd

import (
	"fmt"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const queueUsage = `Usage: kaos-control queue <subcommand> [flags]

Subcommands:
  status                    Show queue dispatch state, active job, and pending counts
  list                      List queue jobs with optional project, state, and limit filters
  add <artifact-path>       Enqueue an artifact for agent execution
  cancel <job-id>           Cancel a pending queue job
  pause                     Pause queue dispatching
  resume                    Resume queue dispatching

Common flags (accepted before or after positional arguments):
  --project <name>    Select project by name (default: inferred from cwd when applicable)
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert identity as this email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control queue <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control queue`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, queueUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(queueUsage)
		return cliclient.ExitOK
	case "status":
		return runStatus(args[1:])
	case "list":
		return runList(args[1:])
	case "add":
		return runAdd(args[1:])
	case "cancel":
		return runCancel(args[1:])
	case "pause":
		return runPause(args[1:])
	case "resume":
		return runResume(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown queue subcommand %q\n\n%s", args[0], queueUsage)
		return cliclient.ExitUsage
	}
}

// connectProject resolves app config, strict project context, and identity.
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

// connectOptionalProject resolves app config, optional project context, and identity.
// When --project is omitted and cwd is outside any registered project, projName is ""
// and identity falls back to ResolveAppIdentity.
func connectOptionalProject(cf cliclient.CommonFlags) (string, *cliclient.Client, int) {
	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return "", nil, code
	}
	entry, proj, code := cliclient.SelectProjectOptional(cf, appCfg)
	if code != cliclient.ExitOK {
		return "", nil, code
	}
	var auth cliclient.AuthMode
	if proj != nil {
		auth, code = cliclient.ResolveIdentity(cf, proj)
	} else {
		hintPath := ""
		if entry != nil {
			hintPath = entry.Path
		}
		auth, code = cliclient.ResolveAppIdentity(cf, appCfg, hintPath)
	}
	if code != cliclient.ExitOK {
		return "", nil, code
	}
	projName := ""
	if entry != nil {
		projName = entry.Name
	}
	return projName, cliclient.New(appCfg, auth), cliclient.ExitOK
}
