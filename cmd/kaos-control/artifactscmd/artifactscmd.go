// SPDX-License-Identifier: AGPL-3.0-or-later

// Package artifactscmd implements the `kaos-control artifacts` subcommand group
// (FR-1 through FR-4).
package artifactscmd

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const artifactsUsage = `Usage: kaos-control artifacts <subcommand> [flags]

Subcommands:
  list                          List artifacts with optional filters
  show <path>                   Show frontmatter, relations, runs, and history
  lineage <slug>                Display the chronological artifact chain for a lineage
  status <path> <target-status> Transition an artifact's workflow status

Common flags (accepted before or after positional arguments):
  --project <name>    Select project by name (default: inferred from cwd)
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert identity as this email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control artifacts <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control artifacts`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, artifactsUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(artifactsUsage)
		return cliclient.ExitOK
	case "list":
		return runList(args[1:])
	case "show":
		return runShow(args[1:])
	case "lineage":
		return runLineage(args[1:])
	case "status":
		return runStatus(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown artifacts subcommand %q\n\n%s", args[0], artifactsUsage)
		return cliclient.ExitUsage
	}
}

// connectProject resolves app config, project context, and identity, returning
// the project name and a configured HTTP client.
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

// escapeArtifactPath URL-escapes each segment of a project-relative artifact path
// while preserving "/" separators for chi wildcard routes.
func escapeArtifactPath(relPath string) string {
	clean := strings.TrimPrefix(relPath, "/")
	parts := strings.Split(clean, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
