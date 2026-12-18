// SPDX-License-Identifier: AGPL-3.0-or-later

package questionscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const listUsage = `Usage: kaos-control questions list [flags]

List blocked artifacts that have an active "## Open Questions" section along
with each question numbered 1..N.

Flags:
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit JSON array of {path, title, assignees, questions}
`

type questionEntry struct {
	Number int    `json:"number"`
	Index  int    `json:"index"`
	Text   string `json:"text"`
	Answer string `json:"answer"`
}

type artifactQuestionsEntry struct {
	Path      string              `json:"path"`
	Title     string              `json:"title"`
	Assignees []artifact.Assignee `json:"assignees"`
	Questions []questionEntry     `json:"questions"`
}

func runList(args []string) int {
	fs := flag.NewFlagSet("questions list", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, listUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), listUsage)
		return cliclient.ExitUsage
	}

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	projEsc := url.PathEscape(projName)
	body, code := c.Get(fmt.Sprintf("/api/p/%s/artifacts?awaiting_answers=true&limit=0", projEsc))
	if code != cliclient.ExitOK {
		return code
	}

	var listResp struct {
		Items []*index.ArtifactRow `json:"items"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding artifacts response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	entries := make([]artifactQuestionsEntry, 0, len(listResp.Items))
	for _, it := range listResp.Items {
		oqBody, qcode := c.Get(fmt.Sprintf("/api/p/%s/artifacts/%s/open-questions", projEsc, escapeArtifactPath(it.Path)))
		if qcode != cliclient.ExitOK {
			return qcode
		}
		var oqResp struct {
			Questions []artifact.Question `json:"questions"`
		}
		if err := json.Unmarshal(oqBody, &oqResp); err != nil {
			fmt.Fprintf(os.Stderr, "error decoding open questions for %s: %v\n", it.Path, err)
			return cliclient.ExitOpFailed
		}

		qs := make([]questionEntry, 0, len(oqResp.Questions))
		for i, q := range oqResp.Questions {
			num := q.Index + 1
			if num <= 0 {
				num = i + 1
			}
			qs = append(qs, questionEntry{
				Number: num,
				Index:  q.Index,
				Text:   q.Text,
				Answer: q.Answer,
			})
		}

		assignees := it.Assignees
		if len(assignees) == 0 {
			assignees = it.FM.Assignees
		}
		if assignees == nil {
			assignees = []artifact.Assignee{}
		}

		entries = append(entries, artifactQuestionsEntry{
			Path:      it.Path,
			Title:     it.Title,
			Assignees: assignees,
			Questions: qs,
		})
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, entries); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if len(entries) == 0 {
		fmt.Println("No blocked artifacts with open questions.")
		return cliclient.ExitOK
	}

	for i, e := range entries {
		if i > 0 {
			fmt.Println()
		}
		unanswered := 0
		for _, q := range e.Questions {
			if strings.TrimSpace(q.Answer) == "" {
				unanswered++
			}
		}
		assigneeStr := "unassigned"
		if len(e.Assignees) > 0 {
			parts := make([]string, len(e.Assignees))
			for j, a := range e.Assignees {
				parts[j] = a.Role + ":" + a.Who
			}
			assigneeStr = strings.Join(parts, ", ")
		}
		fmt.Printf("%s — %s\n", e.Path, e.Title)
		fmt.Printf("  Assignees: %s | Questions: %d total (%d unanswered)\n", assigneeStr, len(e.Questions), unanswered)
		for _, q := range e.Questions {
			marker := "[open]"
			if strings.TrimSpace(q.Answer) != "" {
				marker = "[answered]"
			}
			fmt.Printf("  %d. %s %s\n", q.Number, marker, q.Text)
			if strings.TrimSpace(q.Answer) != "" {
				fmt.Printf("     > %s\n", strings.ReplaceAll(q.Answer, "\n", "\n     > "))
			}
		}
	}
	return cliclient.ExitOK
}
