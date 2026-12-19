// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const addUsage = `Usage: kaos-control queue add <artifact-path> [flags]

Enqueue an artifact for agent execution. When --agent is omitted, the default
agent is inferred from the artifact's frontmatter type (and first assignee
role for defects).

Flags:
  --agent <name>      Explicit agent name override
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON response on stdout
`

// canonicalTypeToAgent maps lifecycle artifact types to their default agent.
var canonicalTypeToAgent = map[string]string{
	"idea":          "requirements-analyst",
	"ticket":        "planning-analyst",
	"requirement":   "planning-analyst",
	"plan-backend":  "backend-developer",
	"plan-frontend": "frontend-developer",
	"plan-test":     "test-developer",
	"test":          "qa",
	"doc":           "tech-writer",
}

func runAdd(args []string) int {
	fs := flag.NewFlagSet("queue add", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	agentFlag := fs.String("agent", "", "agent name override")
	fs.Usage = func() { fmt.Fprint(os.Stderr, addUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "expected exactly 1 argument (<artifact-path>), got %d\n\n%s", fs.NArg(), addUsage)
		return cliclient.ExitUsage
	}
	artifactPath := fs.Arg(0)

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	agentName := strings.TrimSpace(*agentFlag)
	if agentName == "" {
		resolved, rcode := resolveAgentForArtifact(c, projName, artifactPath)
		if rcode != cliclient.ExitOK {
			return rcode
		}
		agentName = resolved
	}

	payload := map[string]string{
		"project":       projName,
		"artifact_path": artifactPath,
		"agent":         agentName,
	}
	resp, code := c.DoSilent(http.MethodPost, "/api/queue", payload)
	if code != cliclient.ExitOK {
		if resp.StatusCode == http.StatusConflict {
			_, msg := cliclient.DecodeAPIError(resp.Body)
			if msg == "" {
				msg = "an active job for this artifact already exists"
			}
			fmt.Fprintf(os.Stderr, "cannot enqueue %s: %s\n", artifactPath, msg)
			return cliclient.ExitOpFailed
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

	var created struct {
		ID       string `json:"id"`
		Position int64  `json:"position"`
	}
	if err := json.Unmarshal(resp.Body, &created); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	fmt.Printf("Enqueued job %s at position %d (project=%s, agent=%s, artifact=%s)\n",
		created.ID, created.Position, projName, agentName, artifactPath)
	return cliclient.ExitOK
}

// resolveAgentForArtifact fetches the artifact's frontmatter from the daemon
// and resolves the default agent name per FR-3.
func resolveAgentForArtifact(c *cliclient.Client, projName, artifactPath string) (string, int) {
	endpoint := fmt.Sprintf("/api/p/%s/artifacts/%s", url.PathEscape(projName), cliclient.EscapeArtifactPath(artifactPath))
	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return "", code
	}

	var resp struct {
		Artifact struct {
			Type        string `json:"type"`
			Frontmatter struct {
				Type      string `json:"type"`
				Assignees []struct {
					Role string `json:"role"`
					Who  string `json:"who"`
				} `json:"assignees"`
			} `json:"frontmatter"`
		} `json:"artifact"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding artifact response: %v\n", err)
		return "", cliclient.ExitOpFailed
	}

	artType := resp.Artifact.Type
	if artType == "" {
		artType = resp.Artifact.Frontmatter.Type
	}

	if mapped, ok := canonicalTypeToAgent[artType]; ok {
		return mapped, cliclient.ExitOK
	}

	if artType == "defect" {
		if len(resp.Artifact.Frontmatter.Assignees) == 0 || resp.Artifact.Frontmatter.Assignees[0].Role == "" {
			fmt.Fprintf(os.Stderr, "defect %q has no assignee role; specify --agent <name>\n", artifactPath)
			return "", cliclient.ExitOpFailed
		}
		role := resp.Artifact.Frontmatter.Assignees[0].Role
		agentsEndpoint := fmt.Sprintf("/api/p/%s/agents", url.PathEscape(projName))
		agentsBody, acode := c.Get(agentsEndpoint)
		if acode != cliclient.ExitOK {
			return "", acode
		}
		var agentsResp struct {
			Agents []struct {
				Name  string   `json:"name"`
				Roles []string `json:"roles"`
			} `json:"agents"`
		}
		if err := json.Unmarshal(agentsBody, &agentsResp); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding agents response: %v\n", err)
			return "", cliclient.ExitOpFailed
		}
		for _, ag := range agentsResp.Agents {
			if slices.Contains(ag.Roles, role) {
				return ag.Name, cliclient.ExitOK
			}
		}
		fmt.Fprintf(os.Stderr, "no configured agent matches defect assignee role %q; specify --agent <name>\n", role)
		return "", cliclient.ExitOpFailed
	}

	fmt.Fprintf(os.Stderr, "cannot infer default agent for artifact type %q; specify --agent <name>\n", artType)
	return "", cliclient.ExitOpFailed
}
