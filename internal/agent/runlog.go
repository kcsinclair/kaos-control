// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// runLogTimestampFormat is RFC3339 with millisecond resolution in the host's
// local offset (matching the existing # started= / # finished= lines) so both
// sub-second stalls and multi-minute gaps between events are immediately
// visible in the run log.
const runLogTimestampFormat = "2006-01-02T15:04:05.000Z07:00"

// runLogWriter synchronizes writes to a per-run log file across the stdout
// reader, stderr reader, and cleanup goroutines. All metadata annotations are
// emitted as `# key=value` comment lines so raw stdout JSON lines remain
// untouched NDJSON for ParseResultLine, ParseAgyResultLine, filesFromRunLog,
// and the frontend turn parser.
type runLogWriter struct {
	mu           sync.Mutex
	f            *os.File
	closed       bool
	resultLogged bool
}

// openRunLog opens (or creates/truncates) logPath and writes the standard run
// log header. Returns nil if logPath is empty or opening the file fails (errors
// are logged as warnings, matching prior best-effort log behaviour).
func openRunLog(logPath string, run Run, args any) *runLogWriter {
	if logPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		slog.Warn("agent: creating log dir failed", "path", logPath, "err", err)
		return nil
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		slog.Warn("agent: opening log file failed", "path", logPath, "err", err)
		return nil
	}
	w := &runLogWriter{f: f}
	writeRunLogHeader(f, run, args)
	return w
}

// WriteEventLine writes a `# ts=<timestamp>` comment line followed by line +
// newline as a single locked write so concurrent stderr writes cannot split the
// timestamp from its event payload.
func (w *runLogWriter) WriteEventLine(now time.Time, line string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.f == nil {
		return
	}
	_, _ = fmt.Fprintf(w.f, "# ts=%s\n%s\n", now.Format(runLogTimestampFormat), line)
}

// WriteResultReceived records the wall-clock time at which the terminal result
// event arrived on stdout. Emitted at most once per run log so post-result
// exit stalls can be distinguished from pre-result stalls directly from disk.
func (w *runLogWriter) WriteResultReceived(now time.Time) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.f == nil || w.resultLogged {
		return
	}
	w.resultLogged = true
	_, _ = fmt.Fprintf(w.f, "# result_received=%s\n", now.Format(runLogTimestampFormat))
}

// WriteStderr writes raw stderr bytes under the log mutex.
func (w *runLogWriter) WriteStderr(p []byte) {
	if w == nil || len(p) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.f == nil {
		return
	}
	_, _ = w.f.Write(p)
}

// WriteFinishedAndClose appends the `# finished=` footer and closes the log
// file. Safe to call multiple times; subsequent calls are no-ops.
func (w *runLogWriter) WriteFinishedAndClose(now time.Time) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.f == nil {
		return
	}
	w.closed = true
	_, _ = fmt.Fprintf(w.f, "\n# finished=%s\n", now.Format(time.RFC3339))
	_ = w.f.Close()
}

// Close closes the log file without writing a footer (used on cmd.Start failure).
func (w *runLogWriter) Close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.f == nil {
		return
	}
	w.closed = true
	_ = w.f.Close()
}

// appendRunLogLine appends a single newline-terminated comment line to an
// already-closed run log on disk. Best-effort: errors are ignored.
func appendRunLogLine(logPath, line string) {
	if logPath == "" {
		return
	}
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "%s\n", line)
	_ = f.Close()
}
