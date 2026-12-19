// SPDX-License-Identifier: AGPL-3.0-or-later

package queuecmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/queue"
)

const statusUsage = `Usage: kaos-control queue status [flags]

Display current queue dispatch state, pause metadata, active running job,
and pending job counts.

Flags:
  --project <name>    Project name for scoped pending counts (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit raw JSON queue state snapshot on stdout
`

type queueStatusSnapshot struct {
	Running     *queue.Job   `json:"running"`
	Pending     []*queue.Job `json:"pending"`
	Recent      []*queue.Job `json:"recent"`
	Paused      bool         `json:"paused"`
	PausedUntil *string      `json:"paused_until"`
	PauseReason string       `json:"pause_reason"`
}

func runStatus(args []string) int {
	fs := flag.NewFlagSet("queue status", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, statusUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), statusUsage)
		return cliclient.ExitUsage
	}

	projName, c, code := connectOptionalProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	body, code := c.Get("/api/queue")
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(body, &raw); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
			return cliclient.ExitOpFailed
		}
		if err := cliclient.WriteJSON(os.Stdout, raw); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	var snap queueStatusSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	stateStr := "Active"
	if snap.Paused {
		stateStr = "Paused"
	}
	fmt.Printf("Dispatch State:  %s\n", stateStr)
	if snap.Paused {
		if snap.PauseReason != "" {
			fmt.Printf("Pause Reason:    %s\n", snap.PauseReason)
		}
		if snap.PausedUntil != nil && *snap.PausedUntil != "" {
			if t, err := time.Parse(time.RFC3339, *snap.PausedUntil); err == nil {
				fmt.Printf("Paused Until:    %s\n", cliclient.FormatLocalTime(t))
			} else {
				fmt.Printf("Paused Until:    %s\n", *snap.PausedUntil)
			}
		}
	}

	if snap.Running != nil {
		elapsed := "-"
		if !snap.Running.StartedAt.IsZero() {
			elapsed = cliclient.FormatDuration(time.Since(snap.Running.StartedAt))
		}
		fmt.Println("\nRunning Job:")
		_ = cliclient.WriteTable(os.Stdout,
			[]string{"ID", "PROJECT", "AGENT", "ARTIFACT", "STARTED", "ELAPSED"},
			[][]string{{
				snap.Running.ID,
				snap.Running.Project,
				snap.Running.AgentName,
				snap.Running.ArtifactPath,
				cliclient.FormatLocalTime(snap.Running.StartedAt),
				elapsed,
			}},
		)
	} else {
		fmt.Println("Running Job:     None")
	}

	if projName != "" {
		scoped := 0
		for _, j := range snap.Pending {
			if j.Project == projName {
				scoped++
			}
		}
		fmt.Printf("Pending Jobs:    %d (%d in %s)\n", len(snap.Pending), scoped, projName)
	} else {
		fmt.Printf("Pending Jobs:    %d\n", len(snap.Pending))
	}
	return cliclient.ExitOK
}
