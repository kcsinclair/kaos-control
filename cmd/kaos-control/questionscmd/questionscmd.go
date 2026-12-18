// SPDX-License-Identifier: AGPL-3.0-or-later

// Package questionscmd implements the `kaos-control questions` subcommand group
// (FR-5, FR-6).
package questionscmd

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const questionsUsage = `Usage: kaos-control questions <subcommand> [flags]

Subcommands:
  list                                        List blocked artifacts and their open questions
  answer <path> <question-index> "<answer>"   Record a blockquote answer (1-based index)

Common flags (accepted before or after positional arguments):
  --project <name>    Select project by name (default: inferred from cwd)
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert identity as this email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control questions <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control questions`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, questionsUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(questionsUsage)
		return cliclient.ExitOK
	case "list":
		return runList(args[1:])
	case "answer":
		return runAnswer(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown questions subcommand %q\n\n%s", args[0], questionsUsage)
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
