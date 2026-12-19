// SPDX-License-Identifier: AGPL-3.0-or-later

package agentscmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/coder/websocket"
	"github.com/kaos-control/kaos-control/internal/cliclient"
)

const logUsage = `Usage: kaos-control agents log <run-id> [flags]

Display the log of an agent run in human-readable format, or stream live
progress events with --follow / -f until the run reaches a terminal status.

Flags:
  --follow, -f        Stream live progress over WebSocket until completion
  --raw               Output verbatim log lines without formatting
  --project <name>    Project name (default: inferred from cwd)
  --token <token>     Bearer API token
  --as <email>        Assert local identity email
  --json              Emit structured JSON output on stdout
`

func runLog(args []string) int {
	fs := flag.NewFlagSet("agents log", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	var follow bool
	fs.BoolVar(&follow, "follow", false, "stream live run progress over WebSocket")
	fs.BoolVar(&follow, "f", false, "shorthand for --follow")
	rawFlag := fs.Bool("raw", false, "emit raw log content verbatim")
	fs.Usage = func() { fmt.Fprint(os.Stderr, logUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "expected 1 argument (<run-id>), got %d\n\n%s", fs.NArg(), logUsage)
		return cliclient.ExitUsage
	}
	runID := fs.Arg(0)

	projName, c, code := connectProject(cf)
	if code != cliclient.ExitOK {
		return code
	}

	if !follow {
		return runLogSnapshot(c, projName, runID, *rawFlag, cf.JSON)
	}
	return runLogFollow(c, projName, runID, *rawFlag, cf.JSON)
}

func runLogSnapshot(c *cliclient.Client, projName, runID string, rawMode, jsonMode bool) int {
	endpoint := fmt.Sprintf("/api/p/%s/agents/runs/%s/log", url.PathEscape(projName), url.PathEscape(runID))
	body, code := c.Get(endpoint)
	if code != cliclient.ExitOK {
		return code
	}

	if rawMode {
		_, _ = os.Stdout.Write(body)
		return cliclient.ExitOK
	}
	if jsonMode {
		if err := cliclient.WriteJSON(os.Stdout, map[string]any{
			"run_id": runID,
			"lines":  parseLogLinesForJSON(string(body)),
		}); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	formatted := formatLogText(string(body))
	if formatted != "" {
		_, _ = os.Stdout.WriteString(formatted)
	}
	return cliclient.ExitOK
}

func runLogFollow(c *cliclient.Client, projName, runID string, rawMode, jsonMode bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Subscribe to project WebSocket BEFORE checking status / reading snapshot
	// to eliminate the race where a run finishes between REST fetch and WS connect.
	wsPath := fmt.Sprintf("/api/p/%s/ws", url.PathEscape(projName))
	conn, _, err := c.DialWS(ctx, wsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error connecting to WebSocket %s: %v\n", wsPath, err)
		return cliclient.ExitOpFailed
	}
	defer conn.CloseNow()

	// Check run status (also validates run existence -> 404).
	runEndpoint := fmt.Sprintf("/api/p/%s/agents/runs/%s", url.PathEscape(projName), url.PathEscape(runID))
	runResp, runCode := c.DoSilent(http.MethodGet, runEndpoint, nil)
	if runCode != cliclient.ExitOK {
		c.PrintError(runResp)
		return runCode
	}
	var runEnvelope struct {
		Run struct {
			Status string `json:"status"`
		} `json:"run"`
	}
	if err := json.Unmarshal(runResp.Body, &runEnvelope); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding run response: %v\n", err)
		return cliclient.ExitOpFailed
	}

	// Best-effort initial log snapshot: tolerate 404 no_log for freshly started runs.
	logResp, logCode := c.DoSilent(http.MethodGet, runEndpoint+"/log", nil)
	if logCode == cliclient.ExitOK && len(logResp.Body) > 0 {
		emitSnapshotForFollow(string(logResp.Body), runID, rawMode, jsonMode)
	} else if logCode != cliclient.ExitOK {
		errCode, _ := cliclient.DecodeAPIError(logResp.Body)
		if logResp.StatusCode == http.StatusUnauthorized || logResp.StatusCode == http.StatusForbidden {
			c.PrintError(logResp)
			return logCode
		}
		if !(logResp.StatusCode == http.StatusNotFound && errCode == "no_log") && logResp.StatusCode != http.StatusNotFound {
			c.PrintError(logResp)
			return logCode
		}
	}

	// If run already finished, close WS cleanly and exit 0 without hanging.
	if runEnvelope.Run.Status != "running" {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return cliclient.ExitOK
	}

	// Stream live WS events until terminal event for runID or interrupt.
	for {
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			if ctx.Err() != nil {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return cliclient.ExitOK
			}
			var closeErr websocket.CloseError
			if errors.As(readErr, &closeErr) && closeErr.Code == websocket.StatusNormalClosure {
				return cliclient.ExitOK
			}
			if errors.As(readErr, &closeErr) && closeErr.Code == 4401 {
				fmt.Fprintln(os.Stderr, "unauthorized: WebSocket authentication failed")
				return cliclient.ExitIdentityUnresolved
			}
			fmt.Fprintf(os.Stderr, "WebSocket read error: %v\n", readErr)
			return cliclient.ExitOpFailed
		}

		var evt struct {
			Type    string `json:"type"`
			Payload struct {
				RunID  string `json:"run_id"`
				Raw    string `json:"raw"`
				Line   string `json:"line"`
				Status string `json:"status"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(data, &evt); err != nil {
			continue
		}
		if evt.Payload.RunID != runID {
			continue
		}

		switch evt.Type {
		case "agent.progress":
			rawLine := evt.Payload.Raw
			if rawLine == "" {
				rawLine = evt.Payload.Line
			}
			if rawMode {
				fmt.Fprintln(os.Stdout, rawLine)
			} else if jsonMode {
				_, _ = os.Stdout.Write(append(data, '\n'))
			} else if formatted := formatLogLine(rawLine); formatted != "" {
				fmt.Fprintln(os.Stdout, formatted)
			}

		case "agent.finished", "agent.failed":
			if !rawMode {
				st := evt.Payload.Status
				if st == "" {
					if evt.Type == "agent.finished" {
						st = "done"
					} else {
						st = "failed"
					}
				}
				fmt.Fprintf(os.Stderr, "Run %s ended with status: %s\n", runID, st)
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return cliclient.ExitOK
		}
	}
}

func emitSnapshotForFollow(content, runID string, rawMode, jsonMode bool) {
	if rawMode {
		_, _ = os.Stdout.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			_, _ = os.Stdout.WriteString("\n")
		}
		return
	}
	if jsonMode {
		for _, item := range parseLogLinesForJSON(content) {
			b, err := json.Marshal(map[string]any{"run_id": runID, "line": item})
			if err == nil {
				_, _ = os.Stdout.Write(append(b, '\n'))
			}
		}
		return
	}
	if formatted := formatLogText(content); formatted != "" {
		_, _ = os.Stdout.WriteString(formatted)
	}
}

func parseLogLinesForJSON(content string) []any {
	lines := strings.Split(content, "\n")
	out := make([]any, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "{") {
			var obj any
			if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
				out = append(out, obj)
				continue
			}
		}
		out = append(out, trimmed)
	}
	return out
}
