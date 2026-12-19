// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// ShellStubDriver is a test-only agent driver that runs a configurable shell
// command. It is intentionally minimal: stdout lines are forwarded as progress
// events; the process is treated as succeeded when it exits 0.
//
// Configure via Run.ShellCommand. If ShellCommand is empty, the driver emits
// one synthetic result event and exits immediately.
type ShellStubDriver struct{}

type stubProcess struct {
	cmd       *exec.Cmd
	progress  chan ProgressEvent
	stderrBuf *ringBuf
	logFile   *runLogWriter // nil if no log path was configured
}

func (d *ShellStubDriver) Start(ctx context.Context, run Run) (Process, error) {
	command := run.ShellCommand
	if command == "" {
		command = `printf '{"type":"result","subtype":"success","is_error":false}\n'`
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = run.ProjectRoot
	if mcpEnv := runMCPEnv(run); len(mcpEnv) > 0 {
		cmd.Env = append(os.Environ(), mcpEnv...)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("shell-stub stdout pipe: %w", err)
	}
	rb := newRingBuf(4 * 1024)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("shell-stub stderr pipe: %w", err)
	}

	progressCh := make(chan ProgressEvent, 64)

	// Open the per-run log file if configured, mirroring startCommandProcess.
	logWriter := openRunLog(run.LogPath, run, nil)

	if err := cmd.Start(); err != nil {
		logWriter.Close()
		return nil, fmt.Errorf("shell-stub start: %w", err)
	}

	p := &stubProcess{cmd: cmd, progress: progressCh, stderrBuf: rb, logFile: logWriter}

	// Both reader goroutines below only ever write to progressCh (the stdout
	// scanner) or read from stderr (never touching progressCh). Neither may
	// close progressCh until the other has finished, or a send on the
	// already-closed channel panics. A WaitGroup lets a third goroutine close
	// it exactly once, after both readers are done — mirroring the pattern in
	// startCommandProcess (agent.go).
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			now := time.Now()
			line := sc.Text()
			logWriter.WriteEventLine(now, line)
			ev := ProgressEvent{Raw: line}
			var parsed map[string]any
			if json.Unmarshal([]byte(line), &parsed) == nil {
				ev.Event = parsed
				if isResultEventMap(parsed) {
					logWriter.WriteResultReceived(now)
				}
			}
			select {
			case progressCh <- ev:
			default:
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, 1024)
		for {
			n, readErr := stderr.Read(buf)
			if n > 0 {
				rb.Write(buf[:n])
				logWriter.WriteStderr(buf[:n])
			}
			if readErr != nil {
				break
			}
		}
	}()

	go func() {
		wg.Wait()
		logWriter.WriteFinishedAndClose(time.Now())
		close(progressCh)
	}()

	return p, nil
}

func (p *stubProcess) Wait() error                    { return p.cmd.Wait() }
func (p *stubProcess) Progress() <-chan ProgressEvent { return p.progress }
func (p *stubProcess) StderrTail() string             { return p.stderrBuf.String() }

func (p *stubProcess) Kill() error {
	if p.cmd.Process != nil {
		return p.cmd.Process.Kill()
	}
	return nil
}
