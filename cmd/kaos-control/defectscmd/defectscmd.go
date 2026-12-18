// SPDX-License-Identifier: AGPL-3.0-or-later

// Package defectscmd implements the `kaos-control defects` subcommand group
// (FR-13, FR-14).
package defectscmd

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const defectsUsage = `Usage: kaos-control defects <subcommand> [flags]

Subcommands:
  list                          List defect artifacts with optional status/severity filters
  raise --from-run <run-id>     Raise a defect artifact from a completed/failed agent run

Common flags:
  --project <name>    Select project by name (default: inferred from cwd)
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert local identity email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control defects <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control defects`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, defectsUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(defectsUsage)
		return cliclient.ExitOK
	case "list":
		return runList(args[1:])
	case "raise":
		return runRaise(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown defects subcommand %q\n\n%s", args[0], defectsUsage)
		return cliclient.ExitUsage
	}
}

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

func escapeArtifactPath(relPath string) string {
	clean := strings.TrimPrefix(relPath, "/")
	parts := strings.Split(clean, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
