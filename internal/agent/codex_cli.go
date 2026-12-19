// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// CodexCLIDriver spawns `codex exec` for a non-interactive agent run.
type CodexCLIDriver struct {
	// BinaryPath is the absolute path to the codex binary. Defaults to "codex" if empty.
	BinaryPath string
}

func (d *CodexCLIDriver) buildArgs(run Run) []string {
	return d.buildArgsWithOptions(run, false)
}

func (d *CodexCLIDriver) buildArgsWithOptions(run Run, supportsTimeout bool) []string {
	args := []string{"exec", "--json", "--dangerously-bypass-approvals-and-sandbox"}
	if run.ProjectRoot != "" {
		args = append(args, "--cd", run.ProjectRoot)
	}
	if run.Model != "" {
		args = append(args, "--model", run.Model)
	}
	if supportsTimeout {
		timeoutSeconds := 24 * 60 * 60
		if run.TimeoutMinutes > 0 {
			timeoutSeconds = run.TimeoutMinutes * 60
		}
		args = append(args, "--timeout", strconv.Itoa(timeoutSeconds))
	}
	args = append(args, run.PromptText)
	return args
}

func (d *CodexCLIDriver) Start(ctx context.Context, run Run) (Process, error) {
	binary := d.BinaryPath
	if binary == "" {
		binary = "codex"
	}

	supportsTimeout := d.BinaryPath == "" && codexExecSupportsTimeout(ctx, binary)
	args := d.buildArgsWithOptions(run, supportsTimeout)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = run.ProjectRoot
	if mcpEnv := runMCPEnv(run); len(mcpEnv) > 0 {
		cmd.Env = append(os.Environ(), mcpEnv...)
	}

	stdout, stderr, closeChildEnds, closeAllPipes, err := attachPipes(cmd)
	if err != nil {
		return nil, err
	}

	rb := newRingBuf(4 * 1024)
	progressCh := make(chan ProgressEvent, 64)

	logWriter := openRunLog(run.LogPath, run, args)

	if err := cmd.Start(); err != nil {
		closeAllPipes()
		logWriter.Close()
		return nil, fmt.Errorf("starting codex: %w", err)
	}
	closeChildEnds()

	waitErr := make(chan error, 1)
	exited := make(chan struct{})
	p := &cliProcess{cmd: cmd, progress: progressCh, stderr: rb, logFile: logWriter, waitErr: waitErr, exited: exited}

	select {
	case progressCh <- ProgressEvent{
		Raw: "started",
		Event: map[string]any{
			"type": "started",
		},
	}:
	default:
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			now := time.Now()
			line := sc.Text()
			logWriter.WriteEventLine(now, line)
			ev := ProgressEvent{Raw: line}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(line), &parsed); err == nil {
				ev.Event = parsed
				if isResultEventMap(parsed) {
					logWriter.WriteResultReceived(now)
				}
			} else {
				ev.Event = map[string]any{
					"type": "output",
					"text": line + "\n",
				}
			}
			select {
			case progressCh <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, 1024)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				rb.Write(buf[:n])
				logWriter.WriteStderr(buf[:n])
			}
			if err != nil {
				break
			}
		}
	}()

	go reapAfterDrain(cmd, &wg, run.RunID, waitErr, exited, stdout, stderr)

	go func() {
		wg.Wait()
		logWriter.WriteFinishedAndClose(time.Now())
		close(progressCh)
	}()

	return p, nil
}

func codexExecSupportsTimeout(ctx context.Context, binary string) bool {
	// 10 s rather than 2 s — the probe is one-shot at driver startup, not
	// perf-critical, and the smaller budget flaked in concurrent test runs
	// where fork+exec of a shell shim missed the deadline. The wider window
	// still bounds the worst case if the real codex binary genuinely hangs.
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	out, err := exec.CommandContext(probeCtx, binary, "exec", "--help").CombinedOutput()
	if err != nil {
		return false
	}
	return bytes.Contains(out, []byte("--timeout"))
}
