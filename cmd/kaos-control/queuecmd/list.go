// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/queue"
)

const listUsage = `Usage: kaos-control queue list [flags]

List queue jobs across all projects or filtered by project, state, and limit.

Flags:
  --project <name>    Filter by project name (default: all projects)
  --state <state>     Filter by job state (pending|running|failed|completed|skipped|cancelled)
  --limit <N>         Maximum number of jobs to return (0 = no limit)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON array of jobs on stdout
`

func runList(args []string) int {
	fs := flag.NewFlagSet("queue list", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	stateFlag := fs.String("state", "", "filter by job state")
	limitFlag := fs.Int("limit", 0, "maximum number of jobs to return")
	fs.Usage = func() { fmt.Fprint(os.Stderr, listUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), listUsage)
		return cliclient.ExitUsage
	}
	if *stateFlag != "" && !queue.IsValidState(queue.JobState(*stateFlag)) {
		fmt.Fprintf(os.Stderr, "invalid --state %q: must be one of pending, running, failed, completed, skipped, cancelled\n", *stateFlag)
		return cliclient.ExitUsage
	}
	if *limitFlag < 0 {
		fmt.Fprintf(os.Stderr, "invalid --limit %d: must be >= 0\n", *limitFlag)
		return cliclient.ExitUsage
	}

	// Only apply --project as a filter when explicitly supplied; still resolve
	// identity via optional project / app identity so cwd disambiguates linux_user.
	_, c, code := connectOptionalProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	q := url.Values{}
	if cf.Project != "" {
		q.Set("project", cf.Project)
	}
	if *stateFlag != "" {
		q.Set("state", *stateFlag)
	}
	if *limitFlag > 0 {
		q.Set("limit", strconv.Itoa(*limitFlag))
	}

	endpoint := "/api/queue/jobs"
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}

	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return code
	}

	var resp struct {
		Jobs []*queue.Job `json:"jobs"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if resp.Jobs == nil {
		resp.Jobs = []*queue.Job{}
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, resp.Jobs); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if len(resp.Jobs) == 0 {
		fmt.Println("No queue jobs matched.")
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Jobs))
	for _, j := range resp.Jobs {
		reason := j.Reason
		if reason == "" {
			reason = "-"
		}
		rows = append(rows, []string{
			j.ID,
			strconv.FormatInt(j.Position, 10),
			j.Project,
			j.AgentName,
			j.ArtifactPath,
			string(j.State),
			reason,
			cliclient.FormatLocalTime(j.EnqueuedAt),
			cliclient.FormatLocalTime(j.StartedAt),
			cliclient.FormatLocalTime(j.FinishedAt),
		})
	}
	if err := cliclient.WriteTable(os.Stdout,
		[]string{"ID", "Pos", "Project", "Agent", "Artifact", "State", "Reason", "Enqueued", "Started", "Finished"},
		rows,
	); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}
