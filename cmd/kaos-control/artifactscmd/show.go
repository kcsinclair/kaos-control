// SPDX-License-Identifier: AGPL-3.0-or-later

package artifactscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/index"
)

const showUsage = `Usage: kaos-control artifacts show [flags] <path>

Show frontmatter metadata, parent/child relationships, recent agent runs, and
git history for an artifact.

Flags:
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit structured JSON on stdout
`

type showPayload struct {
	Artifact *index.ArtifactRow   `json:"artifact"`
	Parent   string               `json:"parent"`
	Children []*index.ArtifactRow `json:"children"`
	Runs     []*index.AgentRunRow `json:"runs"`
	History  []*git.CommitInfo    `json:"history"`
}

func runShow(args []string) int {
	fs := flag.NewFlagSet("artifacts show", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, showUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "artifacts show requires exactly 1 <path> argument\n\n%s", showUsage)
		return cliclient.ExitUsage
	}

	relPath := filepath.ToSlash(strings.TrimPrefix(fs.Arg(0), "/"))
	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	projEsc := url.PathEscape(projName)
	pathEsc := escapeArtifactPath(relPath)

	artBody, code := c.Get(fmt.Sprintf("/api/p/%s/artifacts/%s", projEsc, pathEsc))
	if code != cliclient.ExitOK {
		return code
	}
	var artResp struct {
		Artifact *index.ArtifactRow `json:"artifact"`
	}
	if err := json.Unmarshal(artBody, &artResp); err != nil || artResp.Artifact == nil {
		fmt.Fprintf(os.Stderr, "error decoding artifact response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	// Best-effort secondary calls: history, agent runs, and immediate children.
	silent := *c
	silent.SetStderr(io.Discard)

	history := []*git.CommitInfo{}
	if histBody, hcode := silent.Get(fmt.Sprintf("/api/p/%s/artifacts/%s/history", projEsc, pathEsc)); hcode == cliclient.ExitOK {
		var hResp struct {
			Commits []*git.CommitInfo `json:"commits"`
		}
		if json.Unmarshal(histBody, &hResp) == nil && hResp.Commits != nil {
			history = hResp.Commits
		}
	}

	runs := []*index.AgentRunRow{}
	if runsBody, rcode := silent.Get(fmt.Sprintf("/api/p/%s/agents/runs?target_path=%s", projEsc, url.QueryEscape(relPath))); rcode == cliclient.ExitOK {
		var rResp struct {
			Runs []*index.AgentRunRow `json:"runs"`
		}
		if json.Unmarshal(runsBody, &rResp) == nil && rResp.Runs != nil {
			runs = rResp.Runs
		}
	}

	children := []*index.ArtifactRow{}
	lineage := artResp.Artifact.Lineage
	if lineage == "" {
		lineage = artResp.Artifact.FM.Lineage
	}
	if lineage != "" {
		linURL := fmt.Sprintf("/api/p/%s/artifacts?lineage=%s&limit=0", projEsc, url.QueryEscape(lineage))
		if linBody, lcode := silent.Get(linURL); lcode == cliclient.ExitOK {
			var lResp struct {
				Items []*index.ArtifactRow `json:"items"`
			}
			if json.Unmarshal(linBody, &lResp) == nil {
				for _, item := range lResp.Items {
					if matchesParentPath(item.FM.Parent, relPath) {
						children = append(children, item)
					}
				}
				sort.Slice(children, func(i, j int) bool {
					if children[i].Index != children[j].Index {
						return children[i].Index < children[j].Index
					}
					return children[i].Path < children[j].Path
				})
			}
		}
	}

	out := showPayload{
		Artifact: artResp.Artifact,
		Parent:   artResp.Artifact.FM.Parent,
		Children: children,
		Runs:     runs,
		History:  history,
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, out); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	a := out.Artifact
	fm := a.FM
	fmt.Printf("Path:      %s\n", a.Path)
	fmt.Printf("Title:     %s\n", a.Title)
	fmt.Printf("Type:      %s\n", a.Type)
	fmt.Printf("Status:    %s\n", a.Status)
	if a.Lineage != "" {
		fmt.Printf("Lineage:   %s (index %d)\n", a.Lineage, a.Index)
	}
	if fm.Parent != "" {
		fmt.Printf("Parent:    %s\n", fm.Parent)
	}
	if fm.Priority != "" {
		fmt.Printf("Priority:  %s\n", fm.Priority)
	}
	if fm.Release != "" {
		fmt.Printf("Release:   %s\n", fm.Release)
	}
	if len(fm.Assignees) > 0 {
		parts := make([]string, len(fm.Assignees))
		for i, as := range fm.Assignees {
			parts[i] = as.Role + ":" + as.Who
		}
		fmt.Printf("Assignees: %s\n", strings.Join(parts, ", "))
	}
	if len(fm.Labels) > 0 {
		fmt.Printf("Labels:    %s\n", strings.Join(fm.Labels, ", "))
	}

	if len(out.Children) > 0 {
		fmt.Println("\nChildren:")
		rows := make([][]string, 0, len(out.Children))
		for _, ch := range out.Children {
			rows = append(rows, []string{ch.Path, ch.Type, ch.Status, ch.Title})
		}
		_ = cliclient.WriteTable(os.Stdout, []string{"PATH", "TYPE", "STATUS", "TITLE"}, rows)
	}

	if len(out.Runs) > 0 {
		fmt.Println("\nRecent Agent Runs:")
		rows := make([][]string, 0, len(out.Runs))
		for _, run := range out.Runs {
			rows = append(rows, []string{
				run.RunID,
				run.AgentName,
				run.Role,
				run.Status,
				run.StartedAt.UTC().Format("2006-01-02 15:04:05Z"),
			})
		}
		_ = cliclient.WriteTable(os.Stdout, []string{"RUN ID", "AGENT", "ROLE", "STATUS", "STARTED"}, rows)
	}

	if len(out.History) > 0 {
		fmt.Println("\nGit History:")
		rows := make([][]string, 0, len(out.History))
		for _, cm := range out.History {
			sha := cm.SHA
			if len(sha) > 8 {
				sha = sha[:8]
			}
			rows = append(rows, []string{
				sha,
				cm.When.UTC().Format("2006-01-02 15:04Z"),
				cm.Author,
				cm.Message,
			})
		}
		_ = cliclient.WriteTable(os.Stdout, []string{"SHA", "WHEN", "AUTHOR", "MESSAGE"}, rows)
	}

	return cliclient.ExitOK
}

func matchesParentPath(parent, target string) bool {
	p := filepath.ToSlash(strings.TrimSpace(parent))
	t := filepath.ToSlash(strings.TrimSpace(target))
	if p == "" || t == "" {
		return false
	}
	if p == t {
		return true
	}
	if !strings.HasPrefix(p, "lifecycle/") {
		p = "lifecycle/" + p
	}
	if !strings.HasSuffix(p, ".md") {
		p += ".md"
	}
	return p == t
}
