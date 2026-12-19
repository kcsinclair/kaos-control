// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const runUsage = `Usage: kaos-control agents run <agent> <artifact-path> [flags]

Start an immediate agent run on an artifact, bypassing the queue.

Flags:
  --role <role>       Role/prompt template override (default: agent's first configured role)
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON response on stdout
`

func runStart(args []string) int {
	fs := flag.NewFlagSet("agents run", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	roleFlag := fs.String("role", "", "role override")
	fs.Usage = func() { fmt.Fprint(os.Stderr, runUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 2 {
		fmt.Fprintf(os.Stderr, "expected 2 arguments (<agent> <artifact-path>), got %d\n\n%s", fs.NArg(), runUsage)
		return cliclient.ExitUsage
	}
	agentName := fs.Arg(0)
	artifactPath := fs.Arg(1)

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	payload := map[string]string{
		"target_path": artifactPath,
	}
	if r := strings.TrimSpace(*roleFlag); r != "" {
		payload["role"] = r
	}

	endpoint := fmt.Sprintf("/api/p/%s/agents/%s/run", url.PathEscape(projName), url.PathEscape(agentName))
	resp, code := c.DoSilent(http.MethodPost, endpoint, payload)
	if code != cliclient.ExitOK {
		errCode, errMsg := cliclient.DecodeAPIError(resp.Body)
		switch resp.StatusCode {
		case http.StatusServiceUnavailable:
			if errCode == "busy" || strings.Contains(strings.ToLower(errMsg), "concurrency") {
				fmt.Fprintf(os.Stderr, "agent concurrency limit reached; queue this work instead with:\n  kaos-control queue add %s --agent %s\n", artifactPath, agentName)
				return cliclient.ExitOpFailed
			}
		case http.StatusConflict:
			if errMsg != "" {
				fmt.Fprintf(os.Stderr, "run conflict: %s\n", errMsg)
				return cliclient.ExitOpFailed
			}
		}
		c.PrintError(resp)
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(resp.Body, &raw); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
			return cliclient.ExitOpFailed
		}
		if err := cliclient.WriteJSON(os.Stdout, raw); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	var out struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	fmt.Printf("Started agent run %s (agent=%s, artifact=%s)\n", out.RunID, agentName, artifactPath)
	return cliclient.ExitOK
}
