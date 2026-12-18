// SPDX-License-Identifier: AGPL-3.0-or-later

package artifactscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const statusUsage = `Usage: kaos-control artifacts status [flags] <path> <target-status>

Transition an artifact to <target-status> through the server's workflow state
machine, enforcing role permissions and required-plan gates.

Flags:
  --note <text>        Optional transition comment / rejection reason
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit raw server JSON response on stdout
`

func runStatus(args []string) int {
	fs := flag.NewFlagSet("artifacts status", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	note := fs.String("note", "", "optional transition note or comment")
	fs.Usage = func() { fmt.Fprint(os.Stderr, statusUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 2 {
		fmt.Fprintf(os.Stderr, "artifacts status requires <path> and <target-status> arguments\n\n%s", statusUsage)
		return cliclient.ExitUsage
	}

	relPath := filepath.ToSlash(strings.TrimPrefix(fs.Arg(0), "/"))
	targetStatus := strings.TrimSpace(fs.Arg(1))
	if targetStatus == "" {
		fmt.Fprintf(os.Stderr, "target-status must not be empty\n\n%s", statusUsage)
		return cliclient.ExitUsage
	}

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	endpoint := fmt.Sprintf("/api/p/%s/artifacts/%s/transition", url.PathEscape(projName), escapeArtifactPath(relPath))
	payload := map[string]string{
		"to":      targetStatus,
		"comment": *note,
	}
	body, code := c.Post(endpoint, payload)
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(body, &raw); err == nil {
			_ = cliclient.WriteJSON(os.Stdout, raw)
		} else {
			fmt.Println(string(body))
		}
		return cliclient.ExitOK
	}

	var resp struct {
		Artifact          *index.ArtifactRow `json:"artifact"`
		RejectionArtifact string             `json:"rejection_artifact"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.Artifact == nil {
		fmt.Printf("Transitioned %s → %s\n", relPath, targetStatus)
		return cliclient.ExitOK
	}

	fmt.Printf("Transitioned %s → %s (%s)\n", resp.Artifact.Path, resp.Artifact.Status, resp.Artifact.Title)
	if resp.RejectionArtifact != "" {
		fmt.Printf("Rejection artifact: %s\n", resp.RejectionArtifact)
	}
	return cliclient.ExitOK
}
