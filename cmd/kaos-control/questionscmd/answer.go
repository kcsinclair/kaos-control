// SPDX-License-Identifier: AGPL-3.0-or-later

package questionscmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/index"
)

const answerUsage = `Usage: kaos-control questions answer [flags] <path> <question-index> "<answer-text>"

Record a blockquote answer for the 1-based <question-index> under the
artifact's "## Open Questions" section. When the final unanswered question is
answered, the heading is renamed to "## Resolved Questions" and the server
automatically unblocks the artifact from blocked to draft.

Flags:
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit JSON {path, question_index, resolved, status}
`

func runAnswer(args []string) int {
	fs := flag.NewFlagSet("questions answer", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, answerUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 3 {
		fmt.Fprintf(os.Stderr, "questions answer requires <path>, <question-index>, and <answer-text>\n\n%s", answerUsage)
		return cliclient.ExitUsage
	}

	relPath := filepath.ToSlash(strings.TrimPrefix(fs.Arg(0), "/"))
	qIndex, err := strconv.Atoi(strings.TrimSpace(fs.Arg(1)))
	if err != nil || qIndex < 1 {
		fmt.Fprintf(os.Stderr, "invalid question-index %q: must be a positive 1-based integer\n", fs.Arg(1))
		return cliclient.ExitUsage
	}
	answerText := strings.TrimSpace(fs.Arg(2))
	if answerText == "" {
		fmt.Fprintln(os.Stderr, "answer-text must not be empty")
		return cliclient.ExitUsage
	}

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	projEsc := url.PathEscape(projName)
	pathEsc := escapeArtifactPath(relPath)

	// 1. Fetch artifact frontmatter and optimistic-concurrency file_sha.
	artBody, code := c.Get(fmt.Sprintf("/api/p/%s/artifacts/%s", projEsc, pathEsc))
	if code != cliclient.ExitOK {
		return code
	}
	var artResp struct {
		Artifact *index.ArtifactRow `json:"artifact"`
		FileSHA  string             `json:"file_sha"`
	}
	if err := json.Unmarshal(artBody, &artResp); err != nil || artResp.Artifact == nil {
		fmt.Fprintf(os.Stderr, "error decoding artifact response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	// 2. Fetch parsed open questions.
	oqBody, code := c.Get(fmt.Sprintf("/api/p/%s/artifacts/%s/open-questions", projEsc, pathEsc))
	if code != cliclient.ExitOK {
		return code
	}
	var oqResp struct {
		Questions []artifact.Question `json:"questions"`
	}
	if err := json.Unmarshal(oqBody, &oqResp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding open questions: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if len(oqResp.Questions) == 0 {
		fmt.Fprintf(os.Stderr, "artifact %s has no parseable open questions\n", relPath)
		return cliclient.ExitOpFailed
	}
	if qIndex > len(oqResp.Questions) {
		fmt.Fprintf(os.Stderr, "question-index %d is out of range (artifact has %d open question(s))\n", qIndex, len(oqResp.Questions))
		return cliclient.ExitOpFailed
	}

	serverIdx := qIndex - 1

	// Determine whether answering serverIdx leaves all questions answered.
	complete := true
	for i, q := range oqResp.Questions {
		if i == serverIdx {
			continue
		}
		if strings.TrimSpace(q.Answer) == "" {
			complete = false
			break
		}
	}

	// 3. Preview updated body via server (enforces product-owner role → 403 maps to exit 4).
	previewReq := map[string]any{
		"answers":  map[string]string{strconv.Itoa(serverIdx): answerText},
		"complete": complete,
	}
	previewBody, code := c.Post(fmt.Sprintf("/api/p/%s/artifacts/%s/open-questions/preview", projEsc, pathEsc), previewReq)
	if code != cliclient.ExitOK {
		return code
	}
	var previewResp struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(previewBody, &previewResp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding preview response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	// 4. Persist via PUT /api/p/{project}/artifacts/*path with expected_sha.
	putReq := map[string]any{
		"frontmatter":  artResp.Artifact.FM,
		"body":         previewResp.Body,
		"expected_sha": artResp.FileSHA,
	}
	putBody, code := c.Put(fmt.Sprintf("/api/p/%s/artifacts/%s", projEsc, pathEsc), putReq)
	if code != cliclient.ExitOK {
		return code
	}
	var putResp struct {
		Artifact *index.ArtifactRow `json:"artifact"`
	}
	_ = json.Unmarshal(putBody, &putResp)

	finalStatus := artResp.Artifact.Status
	if putResp.Artifact != nil && putResp.Artifact.Status != "" {
		finalStatus = putResp.Artifact.Status
	}

	if cf.JSON {
		out := map[string]any{
			"path":           relPath,
			"question_index": qIndex,
			"resolved":       complete,
			"status":         finalStatus,
		}
		if err := cliclient.WriteJSON(os.Stdout, out); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if complete {
		fmt.Printf("Answered question %d on %s — all questions resolved (status: %s)\n", qIndex, relPath, finalStatus)
	} else {
		fmt.Printf("Answered question %d on %s (remaining unanswered questions; status: %s)\n", qIndex, relPath, finalStatus)
	}
	return cliclient.ExitOK
}
