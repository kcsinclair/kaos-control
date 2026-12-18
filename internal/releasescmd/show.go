// SPDX-License-Identifier: AGPL-3.0-or-later

package releasescmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/release"
)

const showUsage = `Usage: kaos-control releases show [flags] <release-id>

Display release metadata, days remaining, completion percentage, artifact
counts grouped by status, and any open blockers. <release-id> may be a release
name (e.g. KC-Release6), slug (kc-release6), or numeric ID.

Flags:
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>         Assert local identity email (loopback only)
  --json               Emit structured JSON summary on stdout
`

// nowFunc is a test seam for deterministic days_remaining calculation.
var nowFunc = time.Now

type releaseShowOutput struct {
	Release           *release.Release     `json:"release"`
	DaysRemaining     *int                 `json:"days_remaining"`
	TotalArtifacts    int                  `json:"total_artifacts"`
	DoneArtifacts     int                  `json:"done_artifacts"`
	CompletionPercent float64              `json:"completion_percent"`
	ByStatus          map[string]int       `json:"by_status"`
	Blockers          []*index.ArtifactRow `json:"blockers"`
	Artifacts         []*index.ArtifactRow `json:"artifacts"`
}

func computeDaysRemaining(endDate *time.Time, now time.Time) *int {
	if endDate == nil {
		return nil
	}
	todayUTC := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	endUTC := time.Date(endDate.UTC().Year(), endDate.UTC().Month(), endDate.UTC().Day(), 0, 0, 0, 0, time.UTC)
	days := int(math.Round(endUTC.Sub(todayUTC).Hours() / 24))
	return &days
}

func runShow(args []string) int {
	fs := flag.NewFlagSet("releases show", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, showUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "releases show requires exactly 1 <release-id> argument\n\n%s", showUsage)
		return cliclient.ExitUsage
	}

	releaseRef := fs.Arg(0)

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}
	entry, proj, code := cliclient.SelectProject(cf, appCfg)
	if code != cliclient.ExitOK {
		return code
	}
	auth, code := cliclient.ResolveIdentity(cf, proj)
	if code != cliclient.ExitOK {
		return code
	}

	c := cliclient.New(appCfg, auth)
	projEsc := url.PathEscape(entry.Name)
	refEsc := url.PathEscape(releaseRef)

	relBody, code := c.Get(fmt.Sprintf("/api/p/%s/releases/%s", projEsc, refEsc))
	if code != cliclient.ExitOK {
		return code
	}
	var relResp struct {
		Release *release.Release `json:"release"`
	}
	if err := json.Unmarshal(relBody, &relResp); err != nil || relResp.Release == nil {
		fmt.Fprintf(os.Stderr, "error decoding release response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	artBody, code := c.Get(fmt.Sprintf("/api/p/%s/releases/%s/artifacts", projEsc, refEsc))
	if code != cliclient.ExitOK {
		return code
	}
	var artResp struct {
		Items []*index.ArtifactRow `json:"items"`
	}
	if err := json.Unmarshal(artBody, &artResp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding release artifacts: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if artResp.Items == nil {
		artResp.Items = []*index.ArtifactRow{}
	}

	byStatus := make(map[string]int)
	blockers := []*index.ArtifactRow{}
	doneCount := 0
	for _, it := range artResp.Items {
		byStatus[it.Status]++
		if it.Status == "done" {
			doneCount++
		}
		if it.Status == "blocked" {
			blockers = append(blockers, it)
		}
	}

	total := len(artResp.Items)
	pct := 0.0
	if total > 0 {
		pct = math.Round(float64(doneCount)/float64(total)*1000) / 10 // 1 decimal place
	}

	out := releaseShowOutput{
		Release:           relResp.Release,
		DaysRemaining:     computeDaysRemaining(relResp.Release.EndDate, nowFunc()),
		TotalArtifacts:    total,
		DoneArtifacts:     doneCount,
		CompletionPercent: pct,
		ByStatus:          byStatus,
		Blockers:          blockers,
		Artifacts:         artResp.Items,
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, out); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	rel := out.Release
	fmt.Printf("Release:     %s\n", rel.Name)
	fmt.Printf("Status:      %s\n", rel.Status)
	if rel.StartDate != nil {
		fmt.Printf("Start Date:  %s\n", rel.StartDate.UTC().Format("2006-01-02"))
	}
	if rel.EndDate != nil {
		fmt.Printf("Target Date: %s (%s)\n", rel.EndDate.UTC().Format("2006-01-02"), formatDaysRemaining(out.DaysRemaining))
	} else {
		fmt.Println("Target Date: unscheduled")
	}
	if rel.Goal != "" {
		fmt.Printf("Goal:        %s\n", rel.Goal)
	}
	if rel.Description != "" {
		fmt.Printf("Description: %s\n", rel.Description)
	}
	fmt.Printf("Progress:    %d/%d done (%.1f%%)\n", out.DoneArtifacts, out.TotalArtifacts, out.CompletionPercent)

	if len(out.ByStatus) > 0 {
		fmt.Println("\nArtifacts by Status:")
		statuses := make([]string, 0, len(out.ByStatus))
		for st := range out.ByStatus {
			statuses = append(statuses, st)
		}
		sort.Strings(statuses)
		rows := make([][]string, 0, len(statuses))
		for _, st := range statuses {
			rows = append(rows, []string{st, strconv.Itoa(out.ByStatus[st])})
		}
		_ = cliclient.WriteTable(os.Stdout, []string{"STATUS", "COUNT"}, rows)
	}

	if len(out.Blockers) > 0 {
		fmt.Println("\nOpen Blockers:")
		rows := make([][]string, 0, len(out.Blockers))
		for _, b := range out.Blockers {
			rows = append(rows, []string{b.Path, b.Type, b.Title})
		}
		_ = cliclient.WriteTable(os.Stdout, []string{"PATH", "TYPE", "TITLE"}, rows)
	} else {
		fmt.Println("\nOpen Blockers: none")
	}

	return cliclient.ExitOK
}

func formatDaysRemaining(days *int) string {
	if days == nil {
		return "unscheduled"
	}
	switch {
	case *days > 1:
		return fmt.Sprintf("%d days remaining", *days)
	case *days == 1:
		return "1 day remaining"
	case *days == 0:
		return "due today"
	case *days == -1:
		return "1 day overdue"
	default:
		return fmt.Sprintf("%d days overdue", -*days)
	}
}
