// SPDX-License-Identifier: AGPL-3.0-or-later

// Package agent implements the agent runner: driver interface, CLI drivers,
// run lifecycle management, and scope enforcement.
package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
	"github.com/kaos-control/kaos-control/internal/sandbox"
)

// processKiller abstracts graceful process termination for testability.
// The production implementation sends SIGTERM and, after a 2-second grace
// period, SIGKILL. Tests can inject a no-op or recording implementation.
type processKiller interface {
	Kill(proc Process)
}

// defaultProcessKiller is the production processKiller: SIGTERM → 2 s → SIGKILL.
type defaultProcessKiller struct{}

// unwrapCLIProcess returns the underlying *cliProcess for proc, unwrapping
// driver wrappers such as *mediatedProcess.
func unwrapCLIProcess(proc Process) *cliProcess {
	if cp, ok := proc.(*cliProcess); ok {
		return cp
	}
	if mp, ok := proc.(*mediatedProcess); ok {
		if cp, ok := mp.Process.(*cliProcess); ok {
			return cp
		}
	}
	return nil
}

func (defaultProcessKiller) Kill(proc Process) {
	cp := unwrapCLIProcess(proc)
	if cp == nil || cp.cmd.Process == nil {
		_ = proc.Kill()
		return
	}
	// Best-effort SIGTERM; ignore error (process may have already exited).
	_ = cp.cmd.Process.Signal(syscall.SIGTERM)
	go func() {
		if cp.exited != nil {
			select {
			case <-cp.exited:
				return
			case <-time.After(2 * time.Second):
			}
		} else {
			time.Sleep(2 * time.Second)
		}
		_ = cp.cmd.Process.Kill() // SIGKILL if still alive
	}()
}

// WorkflowEngine is the subset of workflow.Engine used by the agent Manager.
// The interface avoids an import cycle: agent → workflow → (none), but
// workflow → index → (none) while index → workflow would be circular.
type WorkflowEngine interface {
	CanTransition(from, to string, userRoles []string, artifactType string) bool
}

// ErrBusy is returned when the global semaphore is full.
var ErrBusy = errors.New("max_concurrent_agents limit reached")

// ErrNotFound is returned when an agent name is unknown.
var ErrNotFound = errors.New("agent not found")

// Run holds everything a driver needs to start one agent execution.
type Run struct {
	RunID        string
	AgentName    string
	Role         string
	Driver       string // "claude-code-cli", "codex-cli", "ollama", … — controls supervisor behaviour (e.g. precheck applicability)
	Model        string // empty → CLI default
	PromptText   string
	ProjectRoot  string
	AllowedPaths []string
	GitIdentity  config.GitIdentity
	LogPath      string // absolute path; if empty, no log file is written
	// Status lifecycle fields (copied from AgentConfig).
	TargetPath     string // project-relative path to the target artifact
	ActiveStatus   string // status to set on target when run starts (empty = no change)
	DoneOnSuccess  bool   // if true, set target status to "done" on successful completion
	TimeoutMinutes int    // 0 = driver default
	// RelatedTestPath is set when the target artifact is a test artifact.
	// It is passed to the agent prompt via the {related_test} placeholder so
	// the agent can reference the test in defect frontmatter (related_to field).
	RelatedTestPath string
	ShellCommand    string // shell-stub driver: command to run (empty = default stub behavior)
	// claude-env driver fields (only used when Driver == "claude-env").
	BaseURL   string // ANTHROPIC_BASE_URL override for the subprocess
	AuthToken string // ANTHROPIC_AUTH_TOKEN override — secret, must never be logged or echoed

	// Per-run MCP identity/auth propagation (mcp-interface BE-1).
	// RunSecret is a secret and must NEVER be logged, echoed, or written into
	// run logs, audit payloads, or API responses.
	RunSecret   string
	ProjectName string
	ServerURL   string
	// OpenAI-compatible driver fields.
	ProviderName      string // resolved from AgentConfig.Provider
	MaxToolIterations int    // per-agent override; 0 = default (25)
	// BashAllowlist gates the openai-compatible driver's bash tool: the tool is
	// only advertised to the model when this is non-empty, so shell access is
	// opt-in per agent rather than granted to every local agent by default.
	BashAllowlist []string
	// BashDenylist is the merged (DefaultBashDenylist + per-agent) denylist,
	// checked before the allowlist.
	BashDenylist []string
	// ObserveOnly logs policy decisions but allows them (dry-run).
	ObserveOnly bool
	// OnBashDenial is invoked for each refused bash tool call so the run record
	// carries denied_tool_calls, matching the mediated driver.
	OnBashDenial func(d Decision, toolName string, toolInput map[string]any)
	// ModelLoadingTimeout bounds how long the openai-compatible driver waits
	// for the first streamed content token before aborting as a load timeout
	// (local-model-operability Milestone 3). 0 = driver default (60s).
	ModelLoadingTimeout time.Duration
	// OnTTFT, when non-nil, is called once with the wall-clock milliseconds
	// between process start and the first streamed content token. Set by the
	// Manager for streaming drivers; nil for batch-mode drivers.
	OnTTFT func(ms int64)
	// OnProviderDisconnect, when non-nil, is called once per detected
	// mid-stream disconnect — before any in-loop retry — so the caller can
	// record it in operations.yaml for the rolling-hour pause threshold
	// (agent-switchover-and-failover FR-6.3/6.4). A run that retries and
	// eventually succeeds still reports every disconnect it hit along the
	// way (FR-6.3).
	OnProviderDisconnect func(providerName string, at time.Time)

	// effectiveTimeout and timeoutSource record the timeout actually applied by
	// StartRun ("agent_timeout" vs "hard_ceiling") so supervise can distinguish
	// per-agent timeout_minutes from the app-level max_run_duration_minutes
	// ceiling in error_details and remediation.
	effectiveTimeout time.Duration
	timeoutSource    string

	// Definition of Done tracking (agent-definition-of-done BE-4).
	AgentRoles                []string
	AutoContinueCount         int
	DoDConfig                 config.ResolvedDefinitionOfDone
	PreRunHeadSHA             string
	PreRunCompletedMilestones []string
}

// StartRunOptions carries optional parameters for Manager.StartRunWithOptions.
type StartRunOptions struct {
	Role              string
	ResumePrompt      string // prepended to rendered prompt when non-empty
	AutoContinueCount int    // 0 for initial runs; incremented on auto-continue
}

// Process is a handle to a running agent.
type Process interface {
	// Wait blocks until the agent exits and returns any error.
	Wait() error
	// Kill sends SIGTERM to the running process.
	Kill() error
	// Progress returns a channel of structured output events (closed on exit).
	Progress() <-chan ProgressEvent
	// StderrTail returns the last 4 KB of stderr output.
	StderrTail() string
}

// Driver is the pluggable execution interface.
type Driver interface {
	Start(ctx context.Context, run Run) (Process, error)
}

// ----- ring buffer -----

type ringBuf struct {
	mu   sync.Mutex
	data []byte
	cap  int
}

func newRingBuf(capacity int) *ringBuf { return &ringBuf{cap: capacity} }

func (rb *ringBuf) Write(p []byte) (int, error) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	rb.data = append(rb.data, p...)
	if len(rb.data) > rb.cap {
		rb.data = rb.data[len(rb.data)-rb.cap:]
	}
	return len(p), nil
}

func (rb *ringBuf) String() string {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return string(rb.data)
}

// ----- claude-code-cli driver -----

// ClaudeCodeDriver spawns `claude --permission-mode bypassPermissions
// --dangerously-skip-permissions -p "<prompt>"` (dual-flag invocation so that
// both current and legacy Claude Code binaries enable bypass mode).
type ClaudeCodeDriver struct{}

type cliProcess struct {
	cmd      *exec.Cmd
	progress chan ProgressEvent
	stderr   *ringBuf
	logFile  *runLogWriter // nil if no log path was configured

	// waitErr, when non-nil, makes Wait() return the value read from this
	// channel instead of calling cmd.Wait() directly. Drivers whose binary
	// detaches grandchildren that hold stdout/stderr open (agy via the
	// gemini-cli driver, codex via codex-cli) must call cmd.Wait()
	// asynchronously to close the pipes and stash the result here so
	// Wait() can be safely called later by the supervisor without
	// double-calling cmd.Wait.
	waitErr <-chan error

	// exited, when non-nil, is closed by reapAfterDrain as soon as cmd.Wait()
	// returns, so defaultProcessKiller's SIGKILL escalation goroutine exits
	// promptly once the process responds to SIGTERM.
	exited <-chan struct{}
}

// ProgressEvent is one structured update from the agent. raw is the original
// stdout line; event is the parsed JSON payload (nil if the line wasn't valid
// JSON — e.g. when stream-json is disabled or the line is partial).
type ProgressEvent struct {
	Raw   string         `json:"raw"`
	Event map[string]any `json:"event,omitempty"`
}

// buildArgs constructs the CLI argument slice for a claude invocation.
// It is exported for use by tests that want to inspect the argument list
// without starting a real subprocess.
func (d *ClaudeCodeDriver) buildArgs(run Run) []string {
	args := []string{
		"--permission-mode", "bypassPermissions",
		"--dangerously-skip-permissions", // legacy alias; older binaries ignore --permission-mode
		"-p", run.PromptText,
		"--output-format", "stream-json",
		"--verbose",
		"--disallowedTools", scheduleWakeupTool,
	}
	if run.Model != "" {
		args = append(args, "--model", run.Model)
	}
	return args
}

// scheduleWakeupTool is denied on every claude-code-cli invocation (and, by
// extension, claude-env, which reuses this buildArgs, and claude-mediated,
// which denies it via its own buildArgs). Agent runs in kaos-control are
// one-shot: once the process exits the run is terminal and nothing
// re-invokes it, so a scheduled wakeup the agent depends on is silently
// dropped and its deferred work is lost. Denying the tool makes calling it
// return a tool-result error instead, forcing the agent to finish inline
// within the run's timeout.
const scheduleWakeupTool = "ScheduleWakeup"

func (d *ClaudeCodeDriver) Start(ctx context.Context, run Run) (Process, error) {
	args := d.buildArgs(run)
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Dir = run.ProjectRoot
	if mcpEnv := runMCPEnv(run); len(mcpEnv) > 0 {
		cmd.Env = append(os.Environ(), mcpEnv...)
	}
	return startCommandProcess(ctx, cmd, run, args, "claude")
}

// runMCPEnv constructs the KAOS_CONTROL_* environment variables injected into
// every spawned agent subprocess so `kaos-control mcp` authenticates as the
// active run automatically. Never log the returned slice (contains RunSecret).
func runMCPEnv(run Run) []string {
	var env []string
	if run.RunID != "" {
		env = append(env, "KAOS_CONTROL_RUN_ID="+run.RunID)
	}
	if run.RunSecret != "" {
		env = append(env, "KAOS_CONTROL_RUN_SECRET="+run.RunSecret)
	}
	if run.ProjectName != "" {
		env = append(env, "KAOS_CONTROL_PROJECT="+run.ProjectName)
	}
	if run.ServerURL != "" {
		env = append(env, "KAOS_CONTROL_SERVER="+run.ServerURL)
	}
	return env
}

// loopbackServerURL converts a server listen address (e.g. ":8080",
// "0.0.0.0:9600", "127.0.0.1:9600", or "http://127.0.0.1:9600") into a
// loopback HTTP URL suitable for KAOS_CONTROL_SERVER.
func loopbackServerURL(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	host, port, err := net.SplitHostPort(addr)
	if err == nil {
		switch host {
		case "", "0.0.0.0", "::":
			host = "127.0.0.1"
		}
		return "http://" + net.JoinHostPort(host, port)
	}
	return "http://" + addr
}

// writeRunLogHeader writes the canonical per-run log header — agent, role,
// driver, provider, and model — shared by every driver so the fields never
// drift out of sync across drivers again. args is omitted from the header
// when nil (drivers that don't build a CLI arg list don't fabricate one).
func writeRunLogHeader(w io.Writer, run Run, args any) {
	fmt.Fprintf(w, "# kaos-control agent run %s\n# agent=%s role=%s driver=%s provider=%s model=%s\n",
		run.RunID, run.AgentName, run.Role, run.Driver, run.ProviderName, run.Model)
	if args != nil {
		fmt.Fprintf(w, "# args=%v\n", args)
	}
	fmt.Fprintf(w, "# started=%s\n\n", time.Now().Format(time.RFC3339))
}

// defaultPostResultGrace bounds how long the supervisor waits for a process to
// exit after emitting its terminal result event before terminating it. Var so
// tests can shorten it; overridden by AppAgentConfig.PostResultGraceSeconds.
var defaultPostResultGrace = 10 * time.Second

// defaultMaxRunDuration is the app-level hard ceiling applied to every run
// (including agents with timeout_minutes: 0) so a hung process cannot hold a
// concurrency slot and lineage lock forever. Var so tests can shorten it;
// overridden by AppAgentConfig.MaxRunDurationMinutes.
var defaultMaxRunDuration = 240 * time.Minute

// readerDrainGrace bounds how long the process-reaper waits AFTER the child
// process exits for the stdout/stderr readers to hit EOF before closing the
// pipe read ends. Normal runs drain in well under a millisecond; the grace
// only bites the abnormal case of a detached grandchild holding a write end
// open after the parent has exited.
var readerDrainGrace = 5 * time.Second // var so tests can shorten it

// attachPipes wires cmd.Stdout and cmd.Stderr to caller-owned os.Pipe pairs
// instead of cmd.StdoutPipe/StderrPipe. Unlike StdoutPipe/StderrPipe,
// cmd.Wait() does not close caller-owned read ends when the child exits, so
// reapAfterDrain can wait for cmd.Wait() first and then let the stdout/stderr
// readers finish draining all buffered output before closing the pipes.
//
// Callers must call closeChildEnds immediately after a successful cmd.Start()
// (so the parent does not hold the write ends open and prevent EOF), or
// closeAll if cmd.Start() fails.
func attachPipes(cmd *exec.Cmd) (stdoutR, stderrR *os.File, closeChildEnds, closeAll func(), err error) {
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, nil, nil, nil, fmt.Errorf("stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	closeChildEnds = func() {
		_ = stdoutW.Close()
		_ = stderrW.Close()
	}
	closeAll = func() {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
	}
	return stdoutR, stderrR, closeChildEnds, closeAll, nil
}

// It takes an already-configured exec.Cmd (with Dir and Env set by the caller)
// plus the arg list (only used for the log-file header) and returns a process
// with stdout/stderr piped, progress events streaming, and the log file open
// (FR3).
func startCommandProcess(ctx context.Context, cmd *exec.Cmd, run Run, args []string, commandName string) (Process, error) {
	stdout, stderr, closeChildEnds, closeAllPipes, err := attachPipes(cmd)
	if err != nil {
		return nil, err
	}

	rb := newRingBuf(4 * 1024)
	progressCh := make(chan ProgressEvent, 64)

	// Open the per-run log file if configured.
	logWriter := openRunLog(run.LogPath, run, args)

	if err := cmd.Start(); err != nil {
		closeAllPipes()
		logWriter.Close()
		return nil, fmt.Errorf("starting %s: %w", commandName, err)
	}
	closeChildEnds()

	waitErr := make(chan error, 1)
	exited := make(chan struct{})
	p := &cliProcess{cmd: cmd, progress: progressCh, stderr: rb, logFile: logWriter, waitErr: waitErr, exited: exited}

	// runStart is captured here (after cmd.Start succeeds) for TTFT measurement.
	runStart := time.Now()

	var wg sync.WaitGroup
	wg.Add(2)

	// Pipe stdout: tee to log file with per-event wall-clock timestamps, parse
	// each line as JSON, send progress events.
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stdout)
		// stream-json events can be larger than the default 64 KiB buffer.
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		var firstTokenSeen bool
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
				// Record TTFT on the first assistant event with text content.
				if !firstTokenSeen && run.OnTTFT != nil {
					if isFirstContentToken(parsed) {
						firstTokenSeen = true
						run.OnTTFT(time.Since(runStart).Milliseconds())
					}
				}
			}
			select {
			case progressCh <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()

	// Pipe stderr: tee to log file and ring buffer.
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

	// Watcher goroutine: wait for the process to exit, then let the stdout/
	// stderr readers finish draining buffered bytes before closing the pipe
	// read ends and delivering cmd.Wait()'s result on waitErr.
	go reapAfterDrain(cmd, &wg, run.RunID, waitErr, exited, stdout, stderr)

	// Cleanup goroutine: wait for the readers to drain, write the run-log
	// footer, then close the progress channel so the supervisor exits.
	go func() {
		wg.Wait()
		logWriter.WriteFinishedAndClose(time.Now())
		close(progressCh)
	}()

	return p, nil
}

// reapAfterDrain waits for cmd to exit, then lets the stdout/stderr reader
// goroutines tracked by wg drain any remaining buffered output (bounded by
// readerDrainGrace) before closing pipes and delivering cmd.Wait()'s result on
// waitErr.
//
// Because callers use attachPipes (caller-owned os.Pipe), cmd.Wait() waits for
// the child process to exit without prematurely closing the pipe read ends.
// The readerDrainGrace timer therefore starts only AFTER the child exits —
// never while a healthy long-running agent is still executing — and only trips
// if a detached grandchild keeps the inherited write ends open after the
// parent has exited. Shared by every CLI driver.
func reapAfterDrain(cmd *exec.Cmd, wg *sync.WaitGroup, runID string, waitErr chan<- error, exited chan<- struct{}, pipes ...io.Closer) {
	err := cmd.Wait()
	if exited != nil {
		close(exited)
	}

	closePipes := func() {
		for _, p := range pipes {
			if p != nil {
				_ = p.Close()
			}
		}
	}

	readersDone := make(chan struct{})
	go func() { wg.Wait(); close(readersDone) }()
	timer := time.NewTimer(readerDrainGrace)
	defer timer.Stop()
	select {
	case <-readersDone:
		closePipes()
	case <-timer.C:
		slog.Warn("agent: pipe readers did not drain within grace after process exit; force-closing pipes",
			"run_id", runID, "grace", readerDrainGrace)
		closePipes()
		<-readersDone
	}
	waitErr <- err
	close(waitErr)
}

func (p *cliProcess) Wait() error {
	if p.waitErr != nil {
		return <-p.waitErr
	}
	return p.cmd.Wait()
}
func (p *cliProcess) Progress() <-chan ProgressEvent { return p.progress }
func (p *cliProcess) StderrTail() string             { return p.stderr.String() }

func (p *cliProcess) Kill() error {
	if p.cmd.Process != nil {
		return p.cmd.Process.Kill()
	}
	return nil
}

// ----- active run record -----

type activeRun struct {
	proc       Process
	cancel     context.CancelFunc
	userKilled bool
}

// ----- Manager -----

// DenialRecord stores details about a single denied tool call.
type DenialRecord struct {
	ToolName string `json:"tool_name"`
	Path     string `json:"path,omitempty"`
	Command  string `json:"command,omitempty"`
	Reason   string `json:"reason"`
	Rule     string `json:"rule"`
}

// Manager runs agents with lineage locking and a global concurrency semaphore.
type Manager struct {
	agentsMu sync.RWMutex // guards agents, so SetAgents can hot-swap the roster
	agents   []config.AgentConfig
	drivers  map[string]Driver
	sem      chan struct{}

	mu     sync.Mutex
	active map[string]*activeRun

	// Per-run permission state (claude-mediated driver).
	runSecrets  map[string]string        // runID → per-run secret
	runPolicies map[string]*PolicyConfig // runID → policy config
	deniedCalls map[string][]DenialRecord

	// runQuota caches the most recent parsed rate_limit_info per run_id. It
	// backs both the agent.quota_status debounce comparison and the Mode-2
	// queue.rate_limit resets_at_unix lookup. Guarded by mu.
	runQuota map[string]RateLimitInfo

	// PauseQueue is an optional callback invoked when a run completes with
	// denied tool calls (FR16). Typically set to queueDispatcher.Pause().
	// nil means queue pausing is not configured.
	PauseQueue func(reason string)

	// EffectiveProvider resolves an agent's operations.yaml active-provider
	// override, if any (agent-switchover-and-failover Milestone 2). Returns
	// ok=false when the agent has no recorded override, in which case the
	// agent's config-declared provider/model apply unchanged. nil means no
	// operations store is wired (e.g. in tests) — declared config always
	// applies.
	EffectiveProvider func(agentName string) (provider, model string, ok bool)

	// OnProviderDisconnect, when non-nil, records a mid-stream provider
	// disconnect in operations.yaml (agent-switchover-and-failover
	// Milestone 5). Wired onto every openai-compatible Run started by
	// StartRun.
	OnProviderDisconnect func(providerName string, at time.Time)

	idx     *index.Index
	git     *kgit.Repo
	hub     *hub.Hub
	locks   *lock.Manager
	wf      WorkflowEngine // may be nil; used for type-aware transition validation
	root    string
	logsDir string // per-run log files go in <logsDir>/<run_id>.log

	// MCP in-run environment metadata (guarded by mu).
	hookServerAddr string
	projectName    string

	// projectCfg holds the latest project config snapshot (guarded by agentsMu)
	// for resolving project-level definition_of_done and required_plans.
	projectCfg *config.Project

	// providers is the app-level list of registered LLM providers, used by
	// the model-availability preflight (local-model-operability FR-2) to
	// resolve an openai-compatible agent's provider config before starting
	// its run.
	providers []config.Provider

	// Precheck configuration (from AppAgentConfig).
	initEventTimeout   time.Duration // how long to wait for the system/init event
	requireBypassPerms bool          // whether to reject non-bypassPermissions runs
	killer             processKiller // injectable for tests

	// modelLoadingTimeout bounds how long the openai-compatible driver waits
	// for the first streamed token before aborting as a load timeout
	// (local-model-operability Milestone 3). Default 60s.
	modelLoadingTimeout time.Duration

	// postResultGrace bounds how long supervise waits for a process to exit
	// after emitting its terminal result event before terminating it.
	postResultGrace time.Duration

	// maxRunDuration is the app-level hard ceiling applied to every run so a
	// hung process with timeout_minutes=0 cannot hold a slot/lock forever.
	maxRunDuration time.Duration

	// Lifecycle management for the background Claude Code hooks-API version
	// probe (checkClaudeVersion). Cancelled and awaited by Close() so no
	// helper subprocess outlives the Manager.
	versionMu      sync.Mutex
	versionCtx     context.Context
	versionCancel  context.CancelFunc
	versionStarted bool
	versionClosed  bool
	versionDone    chan struct{}
}

// New creates an agent Manager. maxConcurrent caps parallel runs across the project.
// logsDir is where per-run .log files are written; empty disables log files.
// providers is the app-level list of registered LLM providers.
// wf is the optional workflow engine used for type-aware transition validation.
// agentCfg supplies the precheck timeout and bypass-permissions requirement.
// serverAddr is the listen address used by the HTTP server (for hook-helper).
func New(
	agents []config.AgentConfig,
	maxConcurrent int,
	idx *index.Index,
	git *kgit.Repo,
	h *hub.Hub,
	locks *lock.Manager,
	wf WorkflowEngine,
	root string,
	logsDir string,
	providers []config.Provider,
	agentCfg config.AppAgentConfig,
) *Manager {
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	timeout := time.Duration(agentCfg.InitEventTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	requireBypass := true
	if agentCfg.RequireBypassPermissions != nil {
		requireBypass = *agentCfg.RequireBypassPermissions
	}
	modelLoadingTimeout := time.Duration(agentCfg.ModelLoadingTimeoutSeconds) * time.Second
	if modelLoadingTimeout <= 0 {
		modelLoadingTimeout = 60 * time.Second
	}
	postResultGrace := time.Duration(agentCfg.PostResultGraceSeconds) * time.Second
	if postResultGrace <= 0 {
		postResultGrace = defaultPostResultGrace
	}
	maxRunDuration := time.Duration(agentCfg.MaxRunDurationMinutes) * time.Minute
	if maxRunDuration <= 0 {
		maxRunDuration = defaultMaxRunDuration
	}
	// #nosec G118 -- versionCancel is stored on Manager and called in Manager.Close
	versionCtx, versionCancel := context.WithCancel(context.Background())

	m := &Manager{
		agents:              agents,
		sem:                 make(chan struct{}, maxConcurrent),
		active:              make(map[string]*activeRun),
		runSecrets:          make(map[string]string),
		runPolicies:         make(map[string]*PolicyConfig),
		deniedCalls:         make(map[string][]DenialRecord),
		runQuota:            make(map[string]RateLimitInfo),
		idx:                 idx,
		git:                 git,
		hub:                 h,
		locks:               locks,
		wf:                  wf,
		root:                root,
		logsDir:             logsDir,
		providers:           providers,
		initEventTimeout:    timeout,
		requireBypassPerms:  requireBypass,
		killer:              defaultProcessKiller{},
		modelLoadingTimeout: modelLoadingTimeout,
		postResultGrace:     postResultGrace,
		maxRunDuration:      maxRunDuration,
		versionCtx:          versionCtx,
		versionCancel:       versionCancel,
	}

	// Build hook driver with a StoreSecret callback into this Manager.
	hookDriver := &ClaudeHooksDriver{
		StoreSecret: m.StoreRunSecret,
	}
	openAIDriver := &OpenAICompatibleDriver{
		Providers: providers,
	}
	m.drivers = map[string]Driver{
		"claude-code-cli":   &ClaudeCodeDriver{},
		"claude-mediated":   hookDriver,
		"claude-env":        &ClaudeEnvDriver{},
		"codex-cli":         &CodexCLIDriver{},
		"openai-compatible": openAIDriver,
		"gemini":            &GeminiDriver{},
		"gemini-cli":        &GeminiCliDriver{},
		"shell-stub":        &ShellStubDriver{},
	}
	// Crash recovery: any run still marked running from a prior process is now failed.
	if err := idx.RecoverRunningRuns(FailureReasonInterruptedByRestart, interruptedByRestartRemediation); err != nil {
		slog.Warn("agent manager: error recovering running runs", "err", err)
	}
	// Crash recovery: reset orphaned test artifacts left in-qa from a prior crash.
	if err := m.recoverOrphanedTests(); err != nil {
		slog.Warn("agent manager: error recovering orphaned test artifacts", "err", err)
	}

	// Non-blocking version check: warn if Claude Code is below the minimum
	// version required for hooks API support (NFR5), only when a claude-mediated
	// agent is configured.
	m.maybeCheckClaudeVersion(agents)

	return m
}

// Close cancels background Manager tasks (such as the Claude Code version
// probe) and waits for them to exit so no helper subprocesses outlive the
// Manager. Safe to call multiple times or on partially-constructed Managers.
func (m *Manager) Close() {
	m.versionMu.Lock()
	m.versionClosed = true
	cancel := m.versionCancel
	done := m.versionDone
	m.versionMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// hasMediatedAgent reports whether any configured agent uses the
// claude-mediated driver, which is the only driver that depends on Claude
// Code's PreToolUse hooks API.
func hasMediatedAgent(agents []config.AgentConfig) bool {
	for _, a := range agents {
		if a.Driver == "claude-mediated" {
			return true
		}
	}
	return false
}

// maybeCheckClaudeVersion starts checkClaudeVersion at most once per Manager
// when at least one configured agent uses claude-mediated.
func (m *Manager) maybeCheckClaudeVersion(agents []config.AgentConfig) {
	if !hasMediatedAgent(agents) {
		return
	}
	m.versionMu.Lock()
	if m.versionStarted || m.versionClosed || m.versionCtx == nil {
		m.versionMu.Unlock()
		return
	}
	m.versionStarted = true
	done := make(chan struct{})
	m.versionDone = done
	ctx := m.versionCtx
	m.versionMu.Unlock()

	go func() {
		defer close(done)
		checkClaudeVersion(ctx)
	}()
}

// LogPath returns the absolute path to the per-run log file, or "" when logging
// is disabled (no logsDir was configured).
func (m *Manager) LogPath(runID string) string {
	if m.logsDir == "" {
		return ""
	}
	return filepath.Join(m.logsDir, runID+".log")
}

// Agents returns the configured agent list (read-only).
func (m *Manager) Agents() []config.AgentConfig {
	m.agentsMu.RLock()
	defer m.agentsMu.RUnlock()
	return m.agents
}

// GetAgent returns the named agent config.
func (m *Manager) GetAgent(name string) (*config.AgentConfig, bool) {
	m.agentsMu.RLock()
	defer m.agentsMu.RUnlock()
	for i := range m.agents {
		if m.agents[i].Name == name {
			ag := m.agents[i]
			return &ag, true
		}
	}
	return nil, false
}

// SetAgents hot-swaps the configured agent roster, e.g. after a config.yaml
// reload. Existing runs are unaffected; new runs and roster queries
// (Agents/GetAgent) observe the new list immediately.
func (m *Manager) SetAgents(agents []config.AgentConfig) {
	m.agentsMu.Lock()
	m.agents = agents
	m.agentsMu.Unlock()
	m.maybeCheckClaudeVersion(agents)
}

// SetProjectConfig updates the cached project configuration used to resolve
// project-level definition_of_done and required_plans policies.
func (m *Manager) SetProjectConfig(cfg *config.Project) {
	m.agentsMu.Lock()
	m.projectCfg = cfg
	m.agentsMu.Unlock()
}

func (m *Manager) projectConfig() *config.Project {
	m.agentsMu.RLock()
	defer m.agentsMu.RUnlock()
	return m.projectCfg
}

// StartRun initiates an agent run and returns the run_id.
// agentName must match a configured agent. targetPath is the artifact to operate on.
// role selects the prompt template; if empty, the agent's first role is used.
func (m *Manager) StartRun(ctx context.Context, agentName, targetPath, role string, user *auth.User) (string, error) {
	return m.StartRunWithOptions(ctx, agentName, targetPath, StartRunOptions{Role: role}, user)
}

// StartRunWithOptions initiates an agent run with optional resume preamble and
// auto-continue attempt counter.
func (m *Manager) StartRunWithOptions(ctx context.Context, agentName, targetPath string, opts StartRunOptions, user *auth.User) (string, error) {
	role := opts.Role
	ag, ok := m.GetAgent(agentName)
	if !ok {
		return "", ErrNotFound
	}

	// target_path comes from the API caller and is later written through
	// setArtifactStatus and committed, so it must stay inside the project.
	if targetPath != "" {
		if _, err := sandbox.Resolve(m.root, targetPath); err != nil {
			return "", fmt.Errorf("invalid target_path %q: %w", targetPath, err)
		}
	}

	// Pick role and prompt template.
	if role == "" && len(ag.Roles) > 0 {
		role = ag.Roles[0]
	}
	promptTpl, ok := ag.PromptTemplates[role]
	if !ok {
		// Local-model-tuned fallback (local-model-operability Milestone 1):
		// agents that omit a prompt_templates entry for the active role still
		// get a concise, deterministic brief instead of a hard failure.
		promptTpl, ok = LocalModelPromptDefaults[agentName]
	}
	if !ok {
		return "", fmt.Errorf("agent %q has no prompt template for role %q", agentName, role)
	}
	prompt := strings.NewReplacer(
		"{target_path}", targetPath,
		"{related_test}", targetPath, // populated for test artifacts; harmless for others
	).Replace(promptTpl)

	dodCfg := config.EffectiveDefinitionOfDone(m.projectConfig(), *ag)
	if dodCfg.CompletionMarker {
		prompt = EnsureCompletionMarkerDirective(prompt)
	}
	if resume := strings.TrimSpace(opts.ResumePrompt); resume != "" {
		prompt = resume + "\n\n" + prompt
	}

	// Determine lineage and previous status from the target artifact (if present in index).
	lineage := targetPath
	prevStatus := ""
	var targetArtifactType string
	if row, err := m.idx.Get(targetPath); err == nil && row != nil {
		lineage = row.FM.Lineage
		prevStatus = row.Status
		targetArtifactType = row.Type

		// Milestone 4: concurrent run guard for test artifacts.
		// If the test is already in-qa, reject immediately before acquiring any resources.
		if row.Type == "test" && row.Status == "in-qa" {
			return "", fmt.Errorf("test artifact is already in-qa; another QA run may be active")
		}
	}

	// Check lineage lock.
	if existing, err := m.locks.Get(lineage); err != nil {
		return "", fmt.Errorf("checking lock: %w", err)
	} else if existing != nil {
		return "", fmt.Errorf("lineage %q is locked by %s (%s): %w", lineage, existing.Holder, existing.Kind, lock.ErrLocked)
	}

	// Fail fast: reject removed ollama driver, and look up driver before acquiring any resources.
	if ag.Driver == "ollama" {
		return "", fmt.Errorf("driver \"ollama\" is no longer supported; please configure a provider with driver \"openai-compatible\" and reference it via provider: <name>")
	}
	drv, drvOK := m.drivers[ag.Driver]
	if !drvOK {
		return "", fmt.Errorf("unknown driver %q for agent %q", ag.Driver, agentName)
	}

	// Proactive model-availability preflight (local-model-operability
	// Milestone 2): for provider-backed agents, confirm the model is present
	// on the provider before acquiring any resources (semaphore or lineage
	// lock). A missing model or unreachable endpoint fails fast (<3s) with a
	// classified run record instead of hanging or corrupting artifact state.
	// Resolve the effective active provider/model: an operations.yaml
	// failover/switch override when one is recorded, else the agent's
	// config-declared provider/model (agent-switchover-and-failover
	// Milestone 2) — so a run dispatched for a failed-over agent uses its
	// secondary, not the primary named in lifecycle/config.yaml.
	var overrideProvider, overrideModel string
	if m.EffectiveProvider != nil {
		overrideProvider, overrideModel, _ = m.EffectiveProvider(agentName)
	}
	effProvider, effModel := config.EffectiveProvider(*ag, overrideProvider, overrideModel)

	if ag.Driver == "openai-compatible" {
		if err := m.preflightModelAvailability(ctx, effProvider, effModel, agentName, targetPath, role, ag.Driver); err != nil {
			return "", err
		}
	}

	// Try semaphore (non-blocking).
	select {
	case m.sem <- struct{}{}:
	default:
		return "", ErrBusy
	}

	runID := randomHex(8)
	runSecret, err := GenerateRunSecret()
	if err != nil {
		<-m.sem
		return "", fmt.Errorf("generating run secret: %w", err)
	}
	m.StoreRunSecret(runID, runSecret)

	m.mu.Lock()
	projectName := m.projectName
	serverURL := loopbackServerURL(m.hookServerAddr)
	m.mu.Unlock()

	identity := ag.GitIdentity
	if identity.Name == "" {
		identity.Name = agentName
		identity.Email = agentName + "@kaos-control.local"
	}

	// For test artifacts, set RelatedTestPath so the agent prompt can reference it.
	relatedTestPath := ""
	if targetArtifactType == "test" {
		relatedTestPath = targetPath
	}

	providerName := effProvider

	run := Run{
		RunID:               runID,
		AgentName:           agentName,
		Role:                role,
		Driver:              ag.Driver,
		Model:               effModel,
		PromptText:          prompt,
		ProjectRoot:         m.root,
		AllowedPaths:        ag.AllowedPaths,
		GitIdentity:         identity,
		LogPath:             m.LogPath(runID),
		TargetPath:          targetPath,
		ActiveStatus:        ag.ActiveStatus,
		DoneOnSuccess:       ag.DoneOnSuccess,
		TimeoutMinutes:      ag.TimeoutMinutes,
		RelatedTestPath:     relatedTestPath,
		ProviderName:        providerName,
		MaxToolIterations:   ag.MaxToolIterations,
		ShellCommand:        ag.ShellCommand,
		BaseURL:             ag.BaseURL,
		AuthToken:           ag.AuthToken,
		RunSecret:           runSecret,
		ProjectName:         projectName,
		ServerURL:           serverURL,
		ModelLoadingTimeout: m.modelLoadingTimeout,
		BashAllowlist:       ag.BashAllowlist,
		BashDenylist:        mergeDenylist(ag.BashDenylist),
		ObserveOnly:         ag.ObserveOnly,
		AgentRoles:          append([]string(nil), ag.Roles...),
		AutoContinueCount:   opts.AutoContinueCount,
		DoDConfig:           dodCfg,
	}

	// Refused bash calls are recorded on the run (denied_tool_calls) exactly as
	// the mediated driver does, so an opt-in shell is auditable.
	if ag.Driver == "openai-compatible" && len(ag.BashAllowlist) > 0 {
		runIDCopy := runID
		mgr := m
		run.OnBashDenial = func(d Decision, toolName string, toolInput map[string]any) {
			mgr.RecordDenial(runIDCopy, d, toolName, toolInput)
		}
	}

	// Wire TTFT recording for streaming drivers. The callback is called from
	// the stdout/stream goroutine; errors are logged but never abort the run.
	if driverEmitsResultEvent(ag.Driver) || ag.Driver == "openai-compatible" {
		runIDCopy := runID
		idx := m.idx
		run.OnTTFT = func(ms int64) {
			if err := idx.SetAgentRunTTFT(runIDCopy, ms); err != nil {
				slog.Warn("agent: recording ttft_ms", "run_id", runIDCopy, "err", err)
			}
		}
	}

	// Wire provider-disconnect recording (Milestone 5) for the
	// openai-compatible driver, the only driver with an in-loop retry path.
	if ag.Driver == "openai-compatible" && m.OnProviderDisconnect != nil {
		run.OnProviderDisconnect = m.OnProviderDisconnect
	}

	// Acquire lineage lock.
	if _, err := m.locks.Acquire(lineage, runID, "agent"); err != nil {
		m.cleanupRunState(runID)
		<-m.sem
		return "", fmt.Errorf("acquiring lock: %w", err)
	}

	// Insert run record.
	now := time.Now()
	runRow := &index.AgentRunRow{
		RunID:             runID,
		AgentName:         agentName,
		Role:              role,
		TargetPath:        targetPath,
		StartedAt:         now,
		Status:            "running",
		Driver:            run.Driver,
		Provider:          run.ProviderName,
		AutoContinueCount: opts.AutoContinueCount,
	}
	if err := m.idx.InsertAgentRun(runRow); err != nil {
		m.cleanupRunState(runID)
		_ = m.locks.Release(lineage)
		<-m.sem
		return "", fmt.Errorf("inserting run record: %w", err)
	}

	// Stamp the requested model immediately so it is visible before the run finishes.
	if run.Model != "" {
		if err := m.idx.SetAgentRunModel(runID, run.Model); err != nil {
			slog.Warn("agent: stamping model on run record", "run_id", runID, "err", err)
		}
	}

	// If configured, mark the target artifact as active before launching.
	if ag.ActiveStatus != "" && targetPath != "" {
		// For test artifacts transitioning to in-qa, validate via the workflow
		// engine rather than bypassing it with the raw setArtifactStatus call.
		if targetArtifactType == "test" && ag.ActiveStatus == "in-qa" {
			if m.wf != nil && !m.wf.CanTransition(prevStatus, "in-qa", ag.Roles, "test") {
				m.cleanupRunState(runID)
				_ = m.locks.Release(lineage)
				<-m.sem
				finishedAt := time.Now()
				runRow.Status = "failed"
				runRow.FinishedAt = &finishedAt
				_ = m.idx.UpdateAgentRun(runRow)
				return "", fmt.Errorf("workflow: transition %q → in-qa not permitted for test artifact %q (current status: %q)", prevStatus, targetPath, prevStatus)
			}
		}

		if _, changed, err := m.setArtifactStatusIfChanged(targetPath, ag.ActiveStatus); err != nil {
			slog.Warn("agent: setting active status", "target", targetPath, "status", ag.ActiveStatus, "err", err)
		} else if changed && m.git != nil {
			authorName, authorEmail := m.git.ResolveIdentity()
			msg := fmt.Sprintf("status(%s): %s → %s [run:%s]", lineage, prevStatus, ag.ActiveStatus, runID)
			if _, commitErr := m.git.AddAndCommit([]string{targetPath}, msg, authorName, authorEmail); commitErr != nil {
				slog.Error("agent: committing active status failed",
					"run_id", runID, "target", targetPath, "status", ag.ActiveStatus, "err", commitErr)
			}
		}
	}

	// Capture pre-run baseline AFTER the active_status bookkeeping commit so
	// the FR-4.2 zero-progress guard only counts commits/milestones produced
	// by the agent run itself.
	if m.git != nil {
		if sha, err := m.git.HeadSHA(); err == nil {
			run.PreRunHeadSHA = sha
		}
		if targetPath != "" && (targetArtifactType == "plan-backend" || targetArtifactType == "plan-frontend" || targetArtifactType == "plan-test") {
			if absTarget, err := sandbox.Resolve(m.root, targetPath); err == nil {
				if pm := artifact.ParsePlanMilestonesFile(absTarget, targetPath); !pm.ParseFailed && len(pm.Automated) > 0 {
					since := m.inDevSinceTime(targetPath)
					if commits, err := m.git.CommitsSinceFull(since); err == nil {
						completed, _ := MatchMilestoneCommits(pm.Automated, commits)
						run.PreRunCompletedMilestones = completed
					}
				}
			}
		}
	}

	// For claude-mediated runs, build and store the PolicyConfig before
	// starting the driver so the permission endpoint is ready immediately.
	if ag.Driver == "claude-mediated" {
		bashDenylist := mergeDenylist(ag.BashDenylist)
		policy := &PolicyConfig{
			ProjectRoot:   m.root,
			AllowedPaths:  ag.AllowedPaths,
			BashAllowlist: ag.BashAllowlist,
			BashDenylist:  bashDenylist,
			ObserveOnly:   ag.ObserveOnly,
		}
		m.StoreRunPolicy(runID, policy)
	}

	// Start the driver process. timeout_minutes=0 falls back to the app-level
	// hard ceiling (m.maxRunDuration) so a hung process cannot hold a
	// concurrency slot and lineage lock forever.
	effectiveTimeout, timeoutSource := resolveRunTimeout(ag.TimeoutMinutes, m.maxRunDuration)
	run.effectiveTimeout = effectiveTimeout
	run.timeoutSource = timeoutSource
	var runCtx context.Context
	var cancel context.CancelFunc
	if effectiveTimeout > 0 {
		runCtx, cancel = context.WithTimeout(context.Background(), effectiveTimeout)
	} else {
		runCtx, cancel = context.WithCancel(context.Background())
	}
	// Register the active run before drv.Start so fast subprocesses that
	// immediately authenticate via MCP see the run as active without racing.
	ar := &activeRun{cancel: cancel}
	m.mu.Lock()
	m.active[runID] = ar
	m.mu.Unlock()

	proc, err := drv.Start(runCtx, run)
	if err != nil {
		cancel()
		m.mu.Lock()
		delete(m.active, runID)
		m.mu.Unlock()
		m.cleanupRunState(runID)
		_ = m.locks.Release(lineage)
		<-m.sem
		finishedAt := time.Now()
		runRow.Status = "failed"
		runRow.FinishedAt = &finishedAt
		// Record why: a driver preflight can fail here (e.g. HTTP 402 from an
		// account with no credit) before there is any process or run log.
		runRow.StderrTail = maskSecretsInText(err.Error())
		if reason, remediation, details := ClassifyRunError(err, "", nil); reason != "" {
			runRow.FailureReason = &reason
			runRow.Remediation = remediation
			runRow.ErrorDetails = details
		}
		_ = m.idx.UpdateAgentRun(runRow)
		return "", fmt.Errorf("starting process: %w", err)
	}

	m.mu.Lock()
	ar.proc = proc
	m.mu.Unlock()

	m.hub.Broadcast(hub.Event{
		Type:    "agent.started",
		Payload: map[string]any{"run_id": runID, "agent": agentName, "lineage": lineage, "target_path": targetPath},
	})

	// Record feed event and broadcast feed.new.
	{
		runIDCopy := runID
		summary := fmt.Sprintf("Agent %s started on %s", agentName, targetPath)
		feedEvent := &index.EventRow{
			EventType: "agent_started",
			Timestamp: time.Now().Unix(),
			Actor:     agentName,
			RunID:     &runIDCopy,
			Summary:   summary,
		}
		if err := m.idx.InsertEvent(feedEvent); err == nil {
			m.hub.Broadcast(hub.Event{Type: "feed.new", Payload: feedEvent})
		}
	}

	// Supervisor goroutine.
	go m.supervise(runCtx, cancel, run, runRow, lineage)

	return runID, nil
}

// preflightModelAvailability resolves the given provider and checks that
// model is present on it, before any resource (semaphore, lineage lock) is
// acquired (local-model-operability FR-2, NFR-1, NFR-3). provider/model are
// the agent's *effective* active values (operations.yaml override, falling
// back to config-declared) — see the EffectiveProvider resolution in
// StartRun — so a failed-over agent is preflighted against its secondary,
// not its primary. On a classifiable failure (model missing, endpoint
// unreachable) it records a failed run row and broadcasts agent.failed so
// the failure is visible in the UI, then returns an error so the caller
// aborts the run — without ever touching locks or artifact status. When the
// model is present but the provider reports it as not yet resident in
// memory (llama.cpp-style lazy loading), it broadcasts an informational
// agent.status model_loading event and lets the run proceed normally.
func (m *Manager) preflightModelAvailability(ctx context.Context, provider, model, agentName, targetPath, role, driver string) error {
	if model == "" {
		return nil
	}

	var prov *config.Provider
	for i := range m.providers {
		if m.providers[i].Name == provider {
			prov = &m.providers[i]
			break
		}
	}
	if prov == nil {
		return fmt.Errorf("provider %q not found for agent %q", provider, agentName)
	}

	status, err := probeModelAvailability(ctx, nil, *prov, model)
	if err != nil {
		reason := FailureReasonEndpointUnreachable
		remediation := endpointUnreachableRemediation
		if errors.Is(err, ErrModelNotFound) {
			reason = FailureReasonModelNotFound
			remediation = modelNotFoundRemediation
		}
		m.recordPreflightFailure(agentName, targetPath, role, driver, provider, reason, remediation, err)
		return fmt.Errorf("preflight: %s: %w", reason, err)
	}

	if status.LoadState == "unloaded" || status.LoadState == "loading" {
		m.hub.Broadcast(hub.Event{
			Type: "agent.status",
			Payload: map[string]any{
				"agent":       agentName,
				"target_path": targetPath,
				"state":       "model_loading",
				"details":     "Loading model weights into memory...",
			},
		})
	}

	return nil
}

// recordPreflightFailure creates and immediately fails a run record for a
// preflight rejection, so the failure is visible in run history and the
// live feed exactly like any other agent.failed run — without a process
// ever having started, and without acquiring the semaphore or lineage lock.
func (m *Manager) recordPreflightFailure(agentName, targetPath, role, driver, provider, reason string, remediation []string, cause error) {
	runID := randomHex(8)
	now := time.Now()
	row := &index.AgentRunRow{
		RunID:      runID,
		AgentName:  agentName,
		Role:       role,
		TargetPath: targetPath,
		StartedAt:  now,
		Status:     "running",
		Driver:     driver,
		Provider:   provider,
	}
	if err := m.idx.InsertAgentRun(row); err != nil {
		slog.Warn("agent: inserting preflight-failure run record", "run_id", runID, "err", err)
		return
	}

	finishedAt := time.Now()
	exitCode := -1
	row.Status = "failed"
	row.FinishedAt = &finishedAt
	row.ExitCode = &exitCode
	row.FailureReason = &reason
	row.Remediation = remediation
	if cause != nil {
		row.StderrTail = cause.Error()
		row.ErrorDetails = map[string]any{"message": maskSecretsInText(cause.Error())}
	}
	if err := m.idx.UpdateAgentRun(row); err != nil {
		slog.Warn("agent: updating preflight-failure run record", "run_id", runID, "err", err)
	}

	m.hub.Broadcast(hub.Event{
		Type: "agent.failed",
		Payload: map[string]any{
			"run_id":         runID,
			"agent":          agentName,
			"status":         "failed",
			"target_path":    targetPath,
			"failure_reason": reason,
			"remediation":    remediation,
			"error_details":  row.ErrorDetails,
		},
	})

	feedEvent := &index.EventRow{
		EventType: "agent_failed",
		Timestamp: now.Unix(),
		Actor:     agentName,
		RunID:     &runID,
		Summary:   fmt.Sprintf("Agent %s preflight failed: %s", agentName, reason),
	}
	if err := m.idx.InsertEvent(feedEvent); err == nil {
		m.hub.Broadcast(hub.Event{Type: "feed.new", Payload: feedEvent})
	}
}

func (m *Manager) supervise(ctx context.Context, cancel context.CancelFunc, run Run, row *index.AgentRunRow, lineage string) {
	defer cancel()
	proc := m.getProc(run.RunID)
	if proc == nil {
		return
	}

	// Result-event tracker — for stream-json drivers (claude-code-cli,
	// claude-mediated) Claude guarantees a closing `{"type":"result",...}`
	// event when the agent task completes. If the process exits with code 0
	// but no result event was ever observed, the stream was truncated mid-run
	// (Claude binary crashed, network dropped, etc.) and the agent's task
	// wasn't actually finished — silently marking it "done" hides real
	// failures. Tracked via the broadcast closure; checked after proc.Wait().
	var resultEventSeen bool
	// resultEventSuccess is true when the terminal result event carried
	// is_error:false — i.e. the agent task completed successfully. Used to stop a
	// non-zero process exit code from overriding a clean success (GitHub #14).
	var resultEventSuccess bool
	// resultEventText captures the terminal message from an error result event
	// so failed runs with empty stderr still preserve an explanation.
	var resultEventText string
	var resultReceivedAt time.Time

	// Post-result exit watchdog: once a process emits its terminal result
	// event, waiting indefinitely for it to exit is never correct. If it does
	// not exit within m.postResultGrace we terminate it and record why.
	var (
		postResultMu           sync.Mutex
		processExited          bool
		postResultTerminated   bool
		postResultTerminatedAt time.Time
		postResultTimer        *time.Timer
	)
	stopPostResultWatchdog := func() (terminated bool, terminatedAt time.Time) {
		postResultMu.Lock()
		processExited = true
		if postResultTimer != nil {
			postResultTimer.Stop()
		}
		terminated = postResultTerminated
		terminatedAt = postResultTerminatedAt
		postResultMu.Unlock()
		return terminated, terminatedAt
	}
	defer stopPostResultWatchdog()

	// Auth-error tracker: counts consecutive api_retry/401 events; once the
	// threshold is reached the run is killed early and queue.auth_error is
	// broadcast so the dispatcher can re-enqueue without pausing the queue.
	var authErrCount int
	var authErrKilled bool

	// Event-forwarding closure shared by the precheck (Claude) and the plain
	// drain loop (Ollama and any other non-Claude driver). Also detects
	// rate-limit payloads (M4) and re-broadcasts them as queue.rate_limit so
	// the queue dispatcher can pause and re-enqueue the job.
	broadcast := func(e hub.Event) {
		m.hub.Broadcast(e)
		if e.Type == "agent.progress" {
			if payload, ok := e.Payload.(map[string]any); ok {
				if rawText, kind, isRL := extractRateLimitText(payload); isRL {
					rlPayload := map[string]any{
						"run_id":   run.RunID,
						"raw_text": rawText,
						"kind":     string(kind),
					}
					// FR6/Mode-2: prefer the precise typed reset from the most
					// recent rate_limit_event over the dispatcher's regex parse
					// of rawText, when one has been observed for this run.
					// agent-switchover-and-failover FR-3.3: also surface the
					// reset bucket ("five_hour" | "weekly") so a project-wide
					// failover can record it alongside resets_at_unix.
					if cached, hadCache := m.getRunQuota(run.RunID); hadCache {
						if cached.ResetsAtUnix > 0 {
							rlPayload["resets_at_unix"] = cached.ResetsAtUnix
						}
						if cached.Bucket != "" {
							rlPayload["bucket"] = cached.Bucket
						}
					}
					m.hub.Broadcast(hub.Event{
						Type:    "queue.rate_limit",
						Payload: rlPayload,
					})
				}
				// Mode-1 observability (FR3/FR4): broadcast agent.quota_status on
				// every mid-stream rate_limit_event, but only when its debounce
				// tuple differs from the last broadcast for this run. The cache is
				// updated on every parse, even when the broadcast is suppressed, so
				// the M4 Mode-2 lookup below always sees the latest signal.
				if info, isQuota := extractRateLimitInfo(payload); isQuota {
					if prev, hadPrev := m.getRunQuota(run.RunID); !hadPrev || prev != info {
						m.hub.Broadcast(hub.Event{
							Type:    "agent.quota_status",
							Payload: quotaStatusPayload(run.RunID, info),
						})
					}
					m.setRunQuota(run.RunID, info)
				}
				// Auth-error fast-fail: kill the run after authErrorThreshold
				// consecutive api_retry/401 events and signal the dispatcher to
				// re-enqueue without pausing. The guard prevents double-kill on
				// both mid-stream retries and the terminal "Not logged in" result.
				if !authErrKilled && extractAuthError(payload) {
					authErrCount++
					if authErrCount >= authErrorThreshold {
						authErrKilled = true
						slog.Warn("agent: auth failure detected; killing run for re-enqueue",
							"run_id", run.RunID, "auth_err_count", authErrCount)
						m.hub.Broadcast(hub.Event{
							Type:    "queue.auth_error",
							Payload: map[string]any{"run_id": run.RunID},
						})
						m.killer.Kill(proc)
					}
				}
				// Track terminal result events so we can detect truncated streams,
				// whether the result was a success (is_error:false), and arm the
				// post-result exit watchdog.
				if isResultEvent(payload) {
					resultEventSeen = true
					resultEventSuccess = !resultEventIsError(payload)
					if txt := resultEventErrorText(payload); txt != "" {
						resultEventText = txt
					}
					if resultReceivedAt.IsZero() {
						resultReceivedAt = time.Now()
						if grace := m.postResultGrace; grace > 0 && !authErrKilled {
							postResultMu.Lock()
							if !processExited && postResultTimer == nil {
								postResultTimer = time.AfterFunc(grace, func() {
									postResultMu.Lock()
									if processExited {
										postResultMu.Unlock()
										return
									}
									postResultTerminated = true
									postResultTerminatedAt = time.Now()
									postResultMu.Unlock()
									slog.Warn("agent: process did not exit within grace after terminal result event; terminating",
										"run_id", run.RunID, "agent", run.AgentName, "driver", run.Driver,
										"grace", grace)
									m.killer.Kill(proc)
								})
							}
							postResultMu.Unlock()
						}
					}
				}
			}
		}
	}

	// Branch on driver type for the init-event precheck.
	switch run.Driver {
	case "claude-code-cli":
		// Full bypass-permissions check: fail if mode is not bypassPermissions.
		precheckResult, observedMode := runPrecheck(
			proc.Progress(),
			m.initEventTimeout,
			m.requireBypassPerms,
			run.RunID,
			broadcast,
			func() { m.killer.Kill(proc) },
		)
		if precheckResult == precheckFailedMode || precheckResult == precheckFailedTimeout {
			m.killAndFail(run, row, proc, lineage, precheckResult, observedMode)
			return
		}

	case "claude-mediated":
		// Mediated precheck: fail if mode IS bypassPermissions (hooks not active).
		precheckResult, observedMode := runMediatedPrecheck(
			proc.Progress(),
			m.initEventTimeout,
			run.RunID,
			broadcast,
			func() { m.killer.Kill(proc) },
		)
		if precheckResult == precheckFailedMode || precheckResult == precheckFailedTimeout {
			m.killAndFail(run, row, proc, lineage, precheckResult, observedMode)
			return
		}

	default:
		// Non-Claude drivers: just drain and forward events.
		for ev := range proc.Progress() {
			broadcast(hub.Event{Type: "agent.progress", Payload: progressPayload(run.RunID, ev)})
		}
	}

	// Drain any events emitted after the precheck returned. For Claude drivers
	// (claude-code-cli / claude-mediated) the precheck stops reading the moment
	// it sees the system/init event, so every later event — including the
	// terminal `{"type":"result",...}` — would otherwise sit unread in the
	// buffered progress channel. Leaving it undrained (a) keeps resultEventSeen
	// false and trips the truncated-stream check below on perfectly healthy
	// runs, (b) stalls any run that emits more than the channel's buffer of
	// events once that buffer fills, and (c) drops post-init events from the
	// live WebSocket view. For non-Claude drivers the default case above
	// already drained to close, so this ranges over a closed channel and
	// returns immediately.
	for ev := range proc.Progress() {
		broadcast(hub.Event{Type: "agent.progress", Payload: progressPayload(run.RunID, ev)})
	}

	// Precheck passed (or was not applicable — process exited before init).
	// Wait for the process to fully exit.
	waitErr := proc.Wait()
	finishedAt := time.Now()
	wasPostResultTerminated, postResultKilledAt := stopPostResultWatchdog()

	// Transient-failure classification (switch-provider-3-be Milestone 3): the
	// openai-compatible driver wraps HTTP 529/429/gateway-unreachable failures
	// in a *RunError (Claude drivers detect these mid-stream instead — see
	// extractRateLimitText). Re-broadcast as queue.rate_limit, the same signal
	// the dispatcher already reacts to, so failover/pause logic is uniform
	// across drivers.
	if waitErr != nil {
		var rerr *RunError
		if errors.As(waitErr, &rerr) && rerr.Kind != "" {
			m.hub.Broadcast(hub.Event{
				Type: "queue.rate_limit",
				Payload: map[string]any{
					"run_id":   run.RunID,
					"raw_text": rerr.Error(),
					"kind":     string(rerr.Kind),
				},
			})
		}
	}

	m.mu.Lock()
	ar, wasActive := m.active[run.RunID]
	userKilled := wasActive && ar.userKilled
	delete(m.active, run.RunID)
	m.mu.Unlock()

	// Release per-run secret and policy state (denial records handled later).
	m.cleanupRunState(run.RunID)

	// Release semaphore.
	<-m.sem

	// Determine exit status. User kills take precedence (even if a process
	// caught SIGTERM and exited 0); timeouts are distinct from user kills.
	exitCode := 0
	status := "done"
	failureReason := ""
	if userKilled {
		status = "killed"
	} else if waitErr != nil {
		status = "failed"
		if wasActive {
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				status = "killed-timeout"
			case errors.Is(ctx.Err(), context.Canceled):
				status = "killed"
			}
		}
	}

	// Success reconciliation (GitHub #14): a non-zero exit code alone must not
	// override a clean success. If the stream emitted a terminal result event
	// with is_error:false, the agent task completed — record it as done. Scoped
	// to a plain "failed" (a non-zero exit that was not a user kill or timeout),
	// so explicit kills and error results (is_error:true, incl. auth) are
	// unaffected.
	if status == "failed" && resultEventSeen && resultEventSuccess {
		slog.Warn("agent: process exited non-zero but emitted a successful result event — recording done",
			"run_id", run.RunID, "agent", run.AgentName, "driver", run.Driver)
		status = "done"
	}

	// Auth-error override: if we broadcast queue.auth_error and the process
	// had already exited cleanly (e.g. terminal "Not logged in" result), force
	// status to failed so the run is not incorrectly recorded as successful.
	if authErrKilled && status == "done" {
		status = "failed"
		failureReason = FailureReasonAuthError
	}

	// Truncated-stream detection (claude-code-cli / claude-mediated only).
	// Claude's stream-json contract emits a closing `{"type":"result",...}`
	// event when the agent task completes. If we never saw one despite a
	// clean exit, the stream was truncated — Claude binary crashed, network
	// dropped, etc. — and the agent's task did NOT actually complete. Mark
	// as failed so it can be re-run rather than silently passing. Reported
	// 2026-06-02 from a batch where two of 28 runs exhibited this: a
	// 10-second run that died mid-tool_use, and a 30-second run that died
	// after 5× 529 retries.
	if status == "done" && driverEmitsResultEvent(run.Driver) && !resultEventSeen {
		slog.Warn("agent: stream-json run exited cleanly without emitting a terminal result event — marking failed (truncated stream)",
			"run_id", run.RunID, "agent", run.AgentName, "driver", run.Driver)
		status = "failed"
		failureReason = "truncated_stream"
	}

	// Check for denied tool calls from claude-mediated runs (FR15/FR16).
	denials := m.DeniedCalls(run.RunID)
	hasDenials := len(denials) > 0

	// Read the flushed run log and parse the terminal result event BEFORE DoD
	// evaluation (NFR-4) so completion markers, token metrics, and test
	// execution evidence reflect the complete run output.
	var logContent string
	var parsedRunResult *RunResult
	var runResult any
	if run.LogPath != "" {
		if logData, readErr := os.ReadFile(run.LogPath); readErr == nil {
			logContent = string(logData)
			if parsed, parseErr := ParseRunResult(run.Driver, logContent); parseErr == nil {
				parsedRunResult = parsed
				runResult = parsed
				metrics := index.AgentRunMetrics{
					Model:               parsed.Model,
					TotalCostUSD:        parsed.TotalCostUSD,
					DurationApiMs:       parsed.DurationApiMs,
					NumTurns:            int(parsed.NumTurns),
					InputTokens:         parsed.Usage.InputTokens,
					CacheCreationTokens: parsed.Usage.CacheCreationInputTokens,
					CacheReadTokens:     parsed.Usage.CacheReadInputTokens,
					OutputTokens:        parsed.Usage.OutputTokens,
				}
				if err := m.idx.UpdateAgentRunMetrics(run.RunID, metrics); err != nil {
					slog.Warn("agent: persisting run metrics", "run_id", run.RunID, "err", err)
				}
			} else if run.Driver == "gemini-cli" {
				slog.Warn("agent: gemini-cli run finished with no parseable agy result event",
					"run_id", run.RunID, "agent", run.AgentName, "err", parseErr)
			}
		}
	}

	// Files the agent created or modified, derived from its own tool-use log.
	// This is git-independent (works in non-git projects) and reflects exactly
	// what the agent did — the source of truth for "output recorded".
	produced := filesFromRunLog(run.LogPath, m.root)

	// NFR-4: Commit any files produced within allowed paths BEFORE DoD
	// evaluation so git log and the SQLite index reflect the true final state
	// of the run. Skip auto-commit when the run had denied tool calls (FR15).
	var gitErr error
	var gitOp string
	if m.git != nil && !hasDenials {
		files, err := m.git.ModifiedFiles(run.AllowedPaths)
		if err != nil {
			gitOp = "status"
			gitErr = err
			slog.Error("agent: git status failed; run changes left uncommitted",
				"run_id", run.RunID, "agent", run.AgentName, "err", err)
		} else if len(files) > 0 {
			produced = unionStrings(produced, files)

			// Backfill parent: on any child lifecycle artifact that omitted it.
			// We patch disk before AddAndCommit so the correction lands in the
			// same commit as the artifact itself.
			if run.TargetPath != "" {
				for _, f := range files {
					if !strings.HasPrefix(f, "lifecycle/") || !strings.HasSuffix(f, ".md") {
						continue
					}
					if f == run.TargetPath {
						continue // never add parent to the input artifact itself
					}
					absPath := filepath.Join(m.root, f)
					raw, readErr := os.ReadFile(absPath)
					if readErr != nil {
						slog.Warn("agent: cannot read for parent backfill", "file", f, "err", readErr)
						continue
					}
					patched, ok := artifact.EnsureFrontmatterField(raw, "parent", run.TargetPath)
					if !ok {
						continue
					}
					if writeErr := os.WriteFile(absPath, patched, 0644); writeErr != nil {
						slog.Warn("agent: cannot write parent backfill", "file", f, "err", writeErr)
					}
				}
			}

			commitMsg := fmt.Sprintf("agent(%s): run %s [%s]", run.AgentName, run.RunID, status)
			if _, commitErr := m.git.AddAndCommit(files, commitMsg, run.GitIdentity.Name, run.GitIdentity.Email); commitErr != nil {
				gitOp = "commit"
				gitErr = commitErr
				slog.Error("agent: git commit failed; run changes left uncommitted",
					"run_id", run.RunID, "agent", run.AgentName, "files", files, "err", commitErr)
			} else {
				// Only re-index lifecycle markdown — code files committed by
				// developer agents are not artifacts.
				for _, f := range files {
					if !strings.HasPrefix(f, "lifecycle/") || !strings.HasSuffix(f, ".md") {
						continue
					}
					_ = m.idx.IndexFile(m.root + "/" + f)
				}
				m.hub.Broadcast(hub.Event{
					Type:    "git.committed",
					Payload: map[string]any{"run_id": run.RunID, "files": files},
				})

				// Record feed event and broadcast feed.new.
				runIDCopy := run.RunID
				summary := fmt.Sprintf("Agent %s committed %d file(s)", run.AgentName, len(files))
				feedEvent := &index.EventRow{
					EventType: "git_committed",
					Timestamp: time.Now().Unix(),
					Actor:     run.AgentName,
					RunID:     &runIDCopy,
					Summary:   summary,
				}
				if err := m.idx.InsertEvent(feedEvent); err == nil {
					m.hub.Broadcast(hub.Event{Type: "feed.new", Payload: feedEvent})
				}
			}
		}
	}

	// Snapshot HEAD right after agent work (and before any post-DoD status
	// bookkeeping commit) so the FR-4.2 zero-progress guard only counts actual
	// work committed by the agent run.
	var postAgentHeadSHA string
	if m.git != nil {
		if sha, err := m.git.HeadSHA(); err == nil {
			postAgentHeadSHA = sha
		}
	}

	// Definition of Done evaluation (FR-1, FR-2, FR-3, FR-5, NFR-4).
	var dodEval *DoDEvaluation
	var forwardProgress bool
	if status == "done" && run.TargetPath != "" {
		targetRow, _ := m.idx.Get(run.TargetPath)
		isTestArtifact := targetRow != nil && targetRow.Type == "test"

		var commits []*kgit.CommitInfo
		if m.git != nil {
			since := m.inDevSinceTime(run.TargetPath)
			if found, err := m.git.CommitsSinceFull(since); err == nil {
				commits = found
			}
		}
		var reqPlans config.RequiredPlans
		if pcfg := m.projectConfig(); pcfg != nil {
			reqPlans = pcfg.RequiredPlans
		}
		absTarget, resolveErr := sandbox.Resolve(m.root, run.TargetPath)
		var eval DoDEvaluation
		if resolveErr != nil {
			eval = DoDEvaluation{
				CompletionStatus: "partial",
				ShouldMarkDone:   false,
				Reason:           fmt.Sprintf("invalid target path %q: %v", run.TargetPath, resolveErr),
			}
		} else {
			eval = EvaluateDoD(DoDEvalInput{
				TargetPath:    run.TargetPath,
				TargetAbsPath: absTarget,
				AgentRole:     run.Role,
				AgentRoles:    run.AgentRoles,
				AllowedPaths:  run.AllowedPaths,
				DoneOnSuccess: run.DoneOnSuccess,
				DoDConfig:     run.DoDConfig,
				RequiredPlans: reqPlans,
				Commits:       commits,
				LogContent:    logContent,
				RunResult:     parsedRunResult,
				ProducedFiles: produced,
				Index:         m.idx,
			})
		}
		dodEval = &eval

		// Stamp DoD outcomes onto the run record.
		cs := eval.CompletionStatus
		row.CompletionStatus = &cs
		if eval.MilestonesTotal > 0 {
			mt := eval.MilestonesTotal
			row.MilestonesTotal = &mt
			completed := eval.MilestonesCompleted
			if completed == nil {
				completed = []string{}
			}
			remaining := eval.MilestonesRemaining
			if remaining == nil {
				remaining = []string{}
			}
			row.MilestonesCompleted = completed
			row.MilestonesRemaining = remaining
		}
		if len(eval.MilestonesManual) > 0 {
			row.MilestonesManual = eval.MilestonesManual
		}
		row.AutoContinueCount = run.AutoContinueCount

		if eval.MarkerMismatch {
			warnMsg := fmt.Sprintf("# dod_warning: %s", maskSecretsInText(eval.Reason))
			if run.LogPath != "" {
				appendRunLogLine(run.LogPath, warnMsg)
			}
			if row.ErrorDetails == nil {
				row.ErrorDetails = make(map[string]any)
			}
			row.ErrorDetails["marker_mismatch"] = true
			row.ErrorDetails["dod_reason"] = maskSecretsInText(eval.Reason)
		}

		// Compute FR-4.2 forward-progress signal: either HEAD advanced from
		// agent work or at least one new milestone was satisfied.
		forwardProgress = computeForwardProgress(run.PreRunHeadSHA, postAgentHeadSHA, run.PreRunCompletedMilestones, eval.MilestonesCompleted)

		// Apply artifact status transition (never clobbering self-blocked artifacts).
		if !eval.PreserveBlocked {
			desiredStatus := ""
			if isTestArtifact {
				if eval.CompletionStatus != "partial" {
					desiredStatus = "approved"
				}
			} else if eval.ShouldMarkDone {
				desiredStatus = "done"
			} else if eval.CompletionStatus == "partial" && run.DoneOnSuccess {
				desiredStatus = "in-development"
			}

			if desiredStatus != "" {
				prevStat, changed, statusErr := m.setArtifactStatusIfChanged(run.TargetPath, desiredStatus)
				if statusErr != nil {
					slog.Warn("agent: updating artifact status after DoD",
						"target", run.TargetPath, "status", desiredStatus, "err", statusErr)
				} else if changed {
					if isTestArtifact && desiredStatus == "approved" {
						slog.Info("agent: test artifact reset to approved after successful QA run",
							"target", run.TargetPath, "run_id", run.RunID)
					}
					if m.git != nil && !hasDenials {
						authorName, authorEmail := m.git.ResolveIdentity()
						msg := fmt.Sprintf("status(%s): %s → %s [run:%s]", lineage, prevStat, desiredStatus, run.RunID)
						if _, commitErr := m.git.AddAndCommit([]string{run.TargetPath}, msg, authorName, authorEmail); commitErr != nil {
							slog.Error("agent: committing post-DoD status change failed",
								"run_id", run.RunID, "target", run.TargetPath, "status", desiredStatus, "err", commitErr)
						}
					}
				}
			}
		}
	}

	// Persist denial records in the run row (FR21).
	if hasDenials {
		denialMaps := make([]map[string]any, len(denials))
		for i, d := range denials {
			denialMaps[i] = map[string]any{
				"tool_name": d.ToolName,
				"path":      d.Path,
				"command":   d.Command,
				"reason":    d.Reason,
				"rule":      d.Rule,
			}
		}
		row.DeniedToolCalls = denialMaps
	}
	m.clearDeniedCalls(run.RunID)

	// Update run record. Extract the real exit code and terminating signal (if
	// any) from *exec.ExitError instead of collapsing every error to -1.
	row.Status = status
	row.FinishedAt = &finishedAt
	var signalName string
	if waitErr != nil {
		exitCode, signalName = extractExitInfo(waitErr)
	}
	row.ExitCode = &exitCode
	row.StderrTail = proc.StderrTail()
	row.ArtifactsProduced = produced

	// Post-result hang recording: if the process lingered past the post-result
	// grace period and we had to terminate it, annotate the run log and record
	// structured details (and a distinct failure_reason when the run failed).
	var remediation []string
	if wasPostResultTerminated {
		postResultWaitMs := finishedAt.Sub(resultReceivedAt).Milliseconds()
		if postResultWaitMs < 0 {
			postResultWaitMs = 0
		}
		if run.LogPath != "" {
			appendRunLogLine(run.LogPath, fmt.Sprintf(
				"# post_result_terminated=%s grace=%s post_result_wait_ms=%d",
				postResultKilledAt.Format(runLogTimestampFormat),
				m.postResultGrace,
				postResultWaitMs,
			))
		}
		if row.ErrorDetails == nil {
			row.ErrorDetails = make(map[string]any)
		}
		row.ErrorDetails["post_result_terminated"] = true
		row.ErrorDetails["result_received_at"] = resultReceivedAt.Format(runLogTimestampFormat)
		row.ErrorDetails["post_result_wait_ms"] = postResultWaitMs
		row.ErrorDetails["post_result_grace_ms"] = m.postResultGrace.Milliseconds()
		if waitErr != nil {
			row.ErrorDetails["wait_error"] = maskSecretsInText(waitErr.Error())
		}
		if signalName != "" {
			row.ErrorDetails["signal"] = signalName
		}
		if resultEventText != "" {
			row.ErrorDetails["result_error"] = maskSecretsInText(resultEventText)
		}
		if failureReason == "" && status == "failed" {
			failureReason = FailureReasonPostResultHang
			remediation = postResultHangRemediation
			msg := fmt.Sprintf("process did not exit within %s after emitting terminal result event", m.postResultGrace)
			if resultEventText != "" {
				msg += ": " + maskSecretsInText(resultEventText)
			}
			row.ErrorDetails["message"] = msg
		}
	}

	// Timeout classification: CLI drivers terminated via exec.CommandContext
	// report waitErr="signal: killed" rather than context.DeadlineExceeded, so
	// ClassifyRunError alone misses them. Classify killed-timeout explicitly.
	if failureReason == "" && status == "killed-timeout" {
		failureReason = FailureReasonTimeout
		if row.ErrorDetails == nil {
			row.ErrorDetails = make(map[string]any)
		}
		if run.timeoutSource == "hard_ceiling" {
			remediation = hardCeilingTimeoutRemediation
			row.ErrorDetails["timeout_source"] = "hard_ceiling"
			if run.effectiveTimeout > 0 {
				row.ErrorDetails["timeout_ms"] = run.effectiveTimeout.Milliseconds()
				if mins := int(run.effectiveTimeout / time.Minute); mins > 0 {
					row.ErrorDetails["max_run_duration_minutes"] = mins
				}
				row.ErrorDetails["message"] = fmt.Sprintf("run exceeded app-level hard run-duration ceiling (%s)", run.effectiveTimeout)
			} else {
				row.ErrorDetails["message"] = "run exceeded app-level hard run-duration ceiling"
			}
		} else {
			remediation = runTimeoutRemediation
			row.ErrorDetails["timeout_source"] = "agent_timeout"
			if run.TimeoutMinutes > 0 {
				row.ErrorDetails["timeout_minutes"] = run.TimeoutMinutes
			}
			if waitErr != nil {
				row.ErrorDetails["message"] = maskSecretsInText(waitErr.Error())
			} else {
				row.ErrorDetails["message"] = "run exceeded configured timeout"
			}
		}
		if signalName != "" {
			row.ErrorDetails["signal"] = signalName
		}
	}

	// Structured error taxonomy (local-model-operability FR-3/NFR-2): when
	// nothing above already classified the failure (auth_error,
	// truncated_stream, post_result_hang, timeout), try to classify it from
	// the driver error, captured stderr, and any terminal result error text
	// (killed processes often leave stderr_tail empty). Skip a plain user
	// Kill — that's an intentional action, not a failure to explain.
	if failureReason == "" && status == "failed" {
		classifyText := row.StderrTail
		if resultEventText != "" {
			if classifyText != "" {
				classifyText += "\n" + resultEventText
			} else {
				classifyText = resultEventText
			}
		}
		var classified string
		var details map[string]any
		classified, remediation, details = ClassifyRunError(waitErr, classifyText, nil)
		if classified != "" {
			failureReason = classified
			if row.ErrorDetails == nil {
				row.ErrorDetails = details
			} else {
				for k, v := range details {
					row.ErrorDetails[k] = v
				}
			}
			if signalName != "" {
				row.ErrorDetails["signal"] = signalName
			}
			if resultEventText != "" {
				row.ErrorDetails["result_error"] = maskSecretsInText(resultEventText)
			}
		} else if signalName != "" || exitCode == -1 {
			// Process was killed by a signal or failed with exit_code -1 and
			// left no classified stderr: record process_killed so the run row
			// explains the failure rather than leaving stderr_tail and
			// failure_reason both empty.
			failureReason = FailureReasonProcessKilled
			remediation = processKilledRemediation
			if row.ErrorDetails == nil {
				row.ErrorDetails = make(map[string]any)
			}
			row.ErrorDetails["exit_code"] = exitCode
			if signalName != "" {
				row.ErrorDetails["signal"] = signalName
			}
			if resultEventText != "" {
				row.ErrorDetails["result_error"] = maskSecretsInText(resultEventText)
			}
			switch {
			case signalName != "":
				msg := fmt.Sprintf("agent process terminated by signal %s (exit code %d)", signalName, exitCode)
				if resultEventText != "" {
					msg += ": " + maskSecretsInText(resultEventText)
				}
				row.ErrorDetails["message"] = msg
			case waitErr != nil:
				row.ErrorDetails["message"] = maskSecretsInText(waitErr.Error())
			default:
				row.ErrorDetails["message"] = "agent process exited abnormally (exit code -1)"
			}
		} else if resultEventSeen && !resultEventSuccess {
			// Process exited with a non-zero exit code after emitting an
			// is_error:true terminal result whose text didn't match a specific
			// provider/taxonomy pattern.
			failureReason = FailureReasonAgentError
			remediation = agentErrorRemediation
			if row.ErrorDetails == nil {
				row.ErrorDetails = make(map[string]any)
			}
			row.ErrorDetails["exit_code"] = exitCode
			if resultEventText != "" {
				masked := maskSecretsInText(resultEventText)
				row.ErrorDetails["result_error"] = masked
				row.ErrorDetails["message"] = masked
			} else if waitErr != nil {
				row.ErrorDetails["message"] = maskSecretsInText(waitErr.Error())
			}
		}
	} else if failureReason == FailureReasonAuthError {
		remediation = authErrorFailureRemediation
	}
	if failureReason != "" {
		row.FailureReason = &failureReason
		row.Remediation = remediation
	}
	if gitErr != nil {
		maskedGitErr := maskSecretsInText(gitErr.Error())
		if row.ErrorDetails == nil {
			row.ErrorDetails = make(map[string]any)
		}
		row.ErrorDetails["git_operation"] = gitOp
		row.ErrorDetails["git_error"] = maskedGitErr
		row.ErrorDetails["uncommitted_changes"] = true
		if _, exists := row.ErrorDetails["message"]; !exists {
			row.ErrorDetails["message"] = fmt.Sprintf("git %s failed; run changes were left uncommitted: %s", gitOp, maskedGitErr)
		}
		row.Remediation = append(row.Remediation,
			fmt.Sprintf("The run's changes were left uncommitted because git %s failed (%s). Inspect `git status` in the project directory and commit or revert them manually.", gitOp, maskedGitErr),
		)
	}
	_ = m.idx.UpdateAgentRun(row)

	// Release the lineage lock after the run record and post-DoD artifact
	// transitions have been persisted (NFR-4).
	_ = m.locks.Release(lineage)

	// Pause queue if there were denials (FR16).
	// Pausing the whole queue on ANY denial proved too blunt: an allowlist miss
	// is routine — the agent guesses a command, is refused, adapts, and finishes
	// (run 4d4f8110dbb59ee3 completed successfully yet halted all work). Local
	// models guess constantly, so that stops the queue continually for a policy
	// working exactly as intended.
	//
	// Pause only when a human is genuinely needed:
	//   - a DENYLIST hit — the agent attempted something explicitly forbidden,
	//     which warrants review whether or not the run then succeeded; or
	//   - the run FAILED while denials occurred — the refusal plausibly
	//     contributed, so continuing would likely repeat it.
	// A plain allowlist miss on a successful run is logged and recorded on the
	// run, but does not stop other work.
	if hasDenials && m.PauseQueue != nil {
		runFailed := status != "done"
		if deniedByDenylist(denials) || runFailed {
			m.PauseQueue("denied_tool_calls: run " + run.RunID + " — " + summariseDenials(denials))
		} else {
			slog.Info("agent: allowlist denials on a successful run — not pausing the queue",
				"run_id", run.RunID, "agent", run.AgentName, "denials", len(denials),
				"detail", summariseDenials(denials))
		}
	}

	eventType := "agent.finished"
	feedEventType := "agent_finished"
	if status == "failed" || status == "killed" || status == "killed-timeout" {
		eventType = "agent.failed"
		feedEventType = "agent_failed"
	}

	// Broadcast milestone progress update when milestone data is present (FR-6.2).
	if dodEval != nil && (dodEval.MilestonesTotal > 0 || len(dodEval.MilestonesManual) > 0) {
		m.hub.Broadcast(hub.Event{
			Type: "agent.milestone_update",
			Payload: map[string]any{
				"run_id":               run.RunID,
				"agent":                run.AgentName,
				"target_path":          row.TargetPath,
				"completion_status":    dodEval.CompletionStatus,
				"milestones_total":     dodEval.MilestonesTotal,
				"milestones_completed": nonNilStrings(dodEval.MilestonesCompleted),
				"milestones_remaining": nonNilStrings(dodEval.MilestonesRemaining),
				"milestones_manual":    nonNilStrings(dodEval.MilestonesManual),
				"auto_continue_count":  run.AutoContinueCount,
				"marker_mismatch":      dodEval.MarkerMismatch,
			},
		})
	}

	failedPayload := map[string]any{
		"run_id":            run.RunID,
		"agent":             run.AgentName,
		"lineage":           lineage,
		"status":            status,
		"artifacts":         produced,
		"target_path":       row.TargetPath,
		"result":            runResult,
		"denied_tool_calls": row.DeniedToolCalls,
	}
	if dodEval != nil {
		failedPayload["completion_status"] = dodEval.CompletionStatus
		failedPayload["milestones_total"] = dodEval.MilestonesTotal
		failedPayload["milestones_completed"] = nonNilStrings(dodEval.MilestonesCompleted)
		failedPayload["milestones_remaining"] = nonNilStrings(dodEval.MilestonesRemaining)
		failedPayload["milestones_manual"] = nonNilStrings(dodEval.MilestonesManual)
		failedPayload["auto_continue_count"] = run.AutoContinueCount
		failedPayload["marker_mismatch"] = dodEval.MarkerMismatch
		if dodEval.NextMilestone != "" {
			failedPayload["next_milestone"] = dodEval.NextMilestone
		}
		failedPayload["forward_progress"] = forwardProgress
	}
	if failureReason != "" {
		failedPayload["failure_reason"] = failureReason
	}
	if len(row.Remediation) > 0 {
		failedPayload["remediation"] = row.Remediation
	}
	if len(row.ErrorDetails) > 0 {
		failedPayload["error_details"] = row.ErrorDetails
	}
	if gitErr != nil {
		failedPayload["git_error"] = maskSecretsInText(gitErr.Error())
		failedPayload["uncommitted_changes"] = true
	}
	m.hub.Broadcast(hub.Event{
		Type:    eventType,
		Payload: failedPayload,
	})

	// Record feed event and broadcast feed.new.
	{
		runIDCopy := run.RunID
		summary := fmt.Sprintf("Agent %s finished with status %s; produced %d artifact(s)", run.AgentName, status, len(produced))
		if gitErr != nil {
			summary += fmt.Sprintf(" — uncommitted changes (git %s failed: %s)", gitOp, maskSecretsInText(gitErr.Error()))
		}
		feedEvent := &index.EventRow{
			EventType: feedEventType,
			Timestamp: time.Now().Unix(),
			Actor:     run.AgentName,
			RunID:     &runIDCopy,
			Summary:   summary,
		}
		if err := m.idx.InsertEvent(feedEvent); err == nil {
			m.hub.Broadcast(hub.Event{Type: "feed.new", Payload: feedEvent})
		}
	}
}

// killAndFail handles the full precheck failure path:
//  1. Waits for the process to exit (the kill was already initiated by the
//     processKiller inside runPrecheck).
//  2. Releases the semaphore and lineage lock.
//  3. Appends a JSON precheck_failure line to the on-disk run log.
//  4. Updates the run record to status=failed.
//  5. Broadcasts agent.failed with precheck details and a remediation list.
//  6. Records a feed event.
func (m *Manager) killAndFail(
	run Run,
	row *index.AgentRunRow,
	proc Process,
	lineage string,
	state precheckState,
	observedMode string,
) {
	// Drain proc.Progress() concurrently while waiting for the process to exit.
	// The stdout reader goroutine sends every line on progressCh and is tracked
	// by reapAfterDrain's wg.Wait(); if the killed process emitted more lines
	// than progressCh's buffer before terminating, leaving progressCh unread
	// would block the reader and deadlock proc.Wait(). Waiting on drainDone
	// after proc.Wait() also ensures the cleanup goroutine has flushed and
	// closed the run log file before we append the precheck_failure line below.
	var drainDone chan struct{}
	if ch := proc.Progress(); ch != nil {
		drainDone = make(chan struct{})
		go func() {
			defer close(drainDone)
			for range ch {
			}
		}()
	}

	// Wait for the process to exit (kill was initiated by runPrecheck).
	_ = proc.Wait()
	if drainDone != nil {
		<-drainDone
	}

	m.mu.Lock()
	delete(m.active, run.RunID)
	delete(m.deniedCalls, run.RunID)
	m.mu.Unlock()
	m.cleanupRunState(run.RunID)
	<-m.sem

	var reason string
	var remediation []string
	switch state {
	case precheckFailedMode:
		if run.Driver == "claude-mediated" && observedMode == "bypassPermissions" {
			reason = "precheck_mediated_bypass"
			remediation = mediatedBypassRemediation
		} else {
			reason = "permission_mode_default"
			if observedMode == "acceptEdits" {
				reason = "permission_mode_accept_edits"
			}
			remediation = modeRemediation
		}
	case precheckFailedTimeout:
		reason = "precheck_timeout"
		remediation = timeoutRemediation
	default:
		reason = "precheck_unknown"
		remediation = modeRemediation
	}

	// Append precheck failure line to the on-disk run log (Milestone 4).
	if run.LogPath != "" {
		line := precheckFailureLogLine(run.RunID, reason, observedMode, remediation)
		if f, err := os.OpenFile(run.LogPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			_, _ = f.Write(line)
			_ = f.Close()
		}
	}

	// Update run record.
	finishedAt := time.Now()
	code := -1
	row.Status = "failed"
	row.FinishedAt = &finishedAt
	row.ExitCode = &code
	row.StderrTail = fmt.Sprintf("precheck failed: %s (observed_permission_mode=%q)", reason, observedMode)
	row.FailureReason = &reason
	row.Remediation = remediation
	row.ErrorDetails = map[string]any{"observed_permission_mode": observedMode}
	_ = m.idx.UpdateAgentRun(row)

	// Release the lineage lock after the run record and post-DoD artifact
	// transitions have been persisted (NFR-4).
	_ = m.locks.Release(lineage)

	// Release lineage lock.
	_ = m.locks.Release(lineage)

	// Broadcast agent.failed with structured precheck payload. "reason" is
	// kept for backwards compatibility with existing consumers;
	// "failure_reason" mirrors the rest of the FR-3 taxonomy payloads.
	m.hub.Broadcast(hub.Event{
		Type: "agent.failed",
		Payload: map[string]any{
			"run_id":                   run.RunID,
			"agent":                    run.AgentName,
			"lineage":                  lineage,
			"status":                   "failed",
			"reason":                   reason,
			"failure_reason":           reason,
			"observed_permission_mode": observedMode,
			"remediation":              remediation,
			"error_details":            row.ErrorDetails,
			"target_path":              row.TargetPath,
		},
	})

	// Record feed event.
	runIDCopy := run.RunID
	summary := fmt.Sprintf("Agent %s precheck failed: %s", run.AgentName, reason)
	feedEvent := &index.EventRow{
		EventType: "agent_failed",
		Timestamp: time.Now().Unix(),
		Actor:     run.AgentName,
		RunID:     &runIDCopy,
		Summary:   summary,
	}
	if err := m.idx.InsertEvent(feedEvent); err == nil {
		m.hub.Broadcast(hub.Event{Type: "feed.new", Payload: feedEvent})
	}
}

// Kill signals graceful termination (SIGTERM → 2s grace → SIGKILL) to the
// running agent with the given run_id and marks the run as user-killed.
func (m *Manager) Kill(runID string) error {
	m.mu.Lock()
	ar, ok := m.active[runID]
	var proc Process
	var cancel context.CancelFunc
	if ok {
		ar.userKilled = true
		proc = ar.proc
		cancel = ar.cancel
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("run %q is not active", runID)
	}
	// For CLI processes, invoke m.killer.Kill (SIGTERM → 2s grace → SIGKILL)
	// without immediately cancelling runCtx, which would race exec.CommandContext
	// straight into SIGKILL before SIGTERM has a chance to run.
	// For non-CLI processes (e.g. HTTP streaming drivers or stub/test processes
	// driven by context cancellation), cancel runCtx as well.
	if proc == nil || unwrapCLIProcess(proc) == nil {
		if cancel != nil {
			cancel()
		}
	}
	if proc != nil {
		m.killer.Kill(proc)
	}
	return nil
}

// GetRun returns the run record from the index.
func (m *Manager) GetRun(runID string) (*index.AgentRunRow, error) {
	return m.idx.GetAgentRun(runID)
}

// ListRuns returns run records from the index.
func (m *Manager) ListRuns(status string, limit int) ([]*index.AgentRunRow, error) {
	return m.idx.ListAgentRuns(status, limit)
}

// ListRunsByTargetPath returns run records for a given target path, newest first.
func (m *Manager) ListRunsByTargetPath(targetPath string) ([]*index.AgentRunRow, error) {
	return m.idx.ListAgentRunsByTargetPath(targetPath)
}

// ListRunsFiltered returns run records matching the optional agentName,
// status, targetPath, and limit filters, newest first.
func (m *Manager) ListRunsFiltered(agentName, status, targetPath string, limit int) ([]*index.AgentRunRow, error) {
	return m.idx.ListAgentRunsFiltered(agentName, status, targetPath, limit)
}

func (m *Manager) getProc(runID string) Process {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ar, ok := m.active[runID]; ok {
		return ar.proc
	}
	return nil
}

// StoreRunSecret records the per-run secret generated for an active run so
// both the claude-mediated hook endpoint and the MCP server can validate
// incoming requests.
func (m *Manager) StoreRunSecret(runID, secret string) {
	m.mu.Lock()
	m.runSecrets[runID] = secret
	m.mu.Unlock()
}

// StoreRunPolicy records the PolicyConfig for an active claude-mediated run.
func (m *Manager) StoreRunPolicy(runID string, cfg *PolicyConfig) {
	m.mu.Lock()
	m.runPolicies[runID] = cfg
	m.mu.Unlock()
}

// ValidateRunSecret reports whether secret matches the stored per-run secret
// for runID using constant-time comparison. Returns false if the run is unknown.
func (m *Manager) ValidateRunSecret(runID, secret string) bool {
	if runID == "" || secret == "" {
		return false
	}
	m.mu.Lock()
	stored, ok := m.runSecrets[runID]
	m.mu.Unlock()
	return ok && stored != "" && subtle.ConstantTimeCompare([]byte(stored), []byte(secret)) == 1
}

// ValidateActiveRunSecret verifies that runID is currently active and that
// secret matches the run's per-run secret using constant-time comparison.
// Returns the live run record and agent configuration when valid.
func (m *Manager) ValidateActiveRunSecret(runID, secret string) (*index.AgentRunRow, *config.AgentConfig, bool) {
	if runID == "" || secret == "" {
		return nil, nil, false
	}
	m.mu.Lock()
	_, isActive := m.active[runID]
	stored, hasSecret := m.runSecrets[runID]
	m.mu.Unlock()
	if !isActive || !hasSecret || stored == "" {
		return nil, nil, false
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(secret)) != 1 {
		return nil, nil, false
	}
	row, err := m.idx.GetAgentRun(runID)
	if err != nil || row == nil {
		return nil, nil, false
	}
	agCfg, ok := m.GetAgent(row.AgentName)
	if !ok {
		return nil, nil, false
	}
	return row, agCfg, true
}

// MilestoneUpdate is the structured payload returned by ReportProgress and
// broadcast as the `agent.milestone_update` WebSocket event (FR-21).
type MilestoneUpdate struct {
	RunID               string   `json:"run_id"`
	Agent               string   `json:"agent"`
	TargetPath          string   `json:"target_path"`
	Milestone           string   `json:"milestone"`
	Next                string   `json:"next,omitempty"`
	Note                string   `json:"note,omitempty"`
	MilestonesTotal     int      `json:"milestones_total"`
	MilestonesCompleted []string `json:"milestones_completed"`
	MilestonesRemaining []string `json:"milestones_remaining"`
	Timestamp           string   `json:"timestamp"`
}

var planMilestoneHeadingRe = regexp.MustCompile(`(?m)^#{2,3}\s+(BE-\d+|FE-\d+|TEST-\d+|M\d+)[.:]?\s+`)

// parsePlanMilestones reads a target plan artifact safely through the sandbox
// and extracts ordered, deduplicated milestone IDs (e.g. BE-1, FE-2, TEST-1, M1).
func (m *Manager) parsePlanMilestones(targetPath string) []string {
	if targetPath == "" || m.root == "" {
		return nil
	}
	absPath, err := sandbox.Resolve(m.root, targetPath)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil
	}
	matches := planMilestoneHeadingRe.FindAllSubmatch(data, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	out := make([]string, 0, len(matches))
	for _, sub := range matches {
		if len(sub) < 2 {
			continue
		}
		id := string(sub[1])
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// ReportProgress records a milestone completion reported by an active agent
// run via MCP (FR-21), persists it to agent_runs, and broadcasts an
// `agent.milestone_update` WebSocket event.
func (m *Manager) ReportProgress(runID, milestone, next, note string) (*MilestoneUpdate, error) {
	milestone = strings.TrimSpace(milestone)
	if runID == "" {
		return nil, fmt.Errorf("run_id is required")
	}
	if milestone == "" {
		return nil, fmt.Errorf("milestone is required")
	}

	m.mu.Lock()
	_, isActive := m.active[runID]
	m.mu.Unlock()
	if !isActive {
		return nil, fmt.Errorf("run %q is not active", runID)
	}

	row, err := m.idx.GetAgentRun(runID)
	if err != nil {
		return nil, fmt.Errorf("loading run %q: %w", runID, err)
	}
	if row == nil {
		return nil, fmt.Errorf("run %q not found", runID)
	}

	allMilestones := m.parsePlanMilestones(row.TargetPath)
	completedSet := make(map[string]bool, len(row.MilestonesCompleted)+1)
	for _, c := range row.MilestonesCompleted {
		completedSet[c] = true
	}
	completedSet[milestone] = true

	remaining := make([]string, 0, len(allMilestones))
	for _, id := range allMilestones {
		if !completedSet[id] {
			remaining = append(remaining, id)
		}
	}

	updated, err := m.idx.RecordRunMilestone(runID, milestone, next, note, len(allMilestones), remaining)
	if err != nil {
		return nil, err
	}

	completedOut := updated.MilestonesCompleted
	if completedOut == nil {
		completedOut = []string{}
	}
	remainingOut := updated.MilestonesRemaining
	if remainingOut == nil {
		remainingOut = []string{}
	}
	total := len(allMilestones)
	if updated.MilestonesTotal != nil {
		total = *updated.MilestonesTotal
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	if len(updated.MilestoneReports) > 0 {
		ts = updated.MilestoneReports[len(updated.MilestoneReports)-1].Timestamp
	}

	update := &MilestoneUpdate{
		RunID:               runID,
		Agent:               updated.AgentName,
		TargetPath:          updated.TargetPath,
		Milestone:           milestone,
		Next:                next,
		Note:                note,
		MilestonesTotal:     total,
		MilestonesCompleted: completedOut,
		MilestonesRemaining: remainingOut,
		Timestamp:           ts,
	}

	if m.hub != nil {
		m.hub.Broadcast(hub.Event{
			Type:    "agent.milestone_update",
			Payload: update,
		})
	}
	return update, nil
}

// PolicyForRun returns the PolicyConfig for the given run, or an error if the
// run is unknown or has no policy (e.g. non-mediated driver).
func (m *Manager) PolicyForRun(runID string) (*PolicyConfig, error) {
	m.mu.Lock()
	p, ok := m.runPolicies[runID]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no policy for run %q", runID)
	}
	return p, nil
}

// RecordDenial appends a denial record for the given run.
func (m *Manager) RecordDenial(runID string, d Decision, toolName string, toolInput map[string]any) {
	rec := DenialRecord{
		ToolName: toolName,
		Reason:   d.Reason,
		Rule:     d.Rule,
	}
	if p, _ := toolInput["file_path"].(string); p != "" {
		rec.Path = p
	}
	if c, _ := toolInput["command"].(string); c != "" {
		rec.Command = c
	}
	m.mu.Lock()
	m.deniedCalls[runID] = append(m.deniedCalls[runID], rec)
	m.mu.Unlock()

	// Log at the moment of denial. Previously this only accumulated in memory,
	// so a denial that paused the queue left nothing in the server log naming
	// the tool — the operator saw "paused: denied_tool_calls" with no way to
	// tell what had been refused or why.
	slog.Warn("agent: tool call denied",
		"run_id", runID,
		"tool", toolName,
		"rule", d.Rule,
		"reason", d.Reason,
		"command", rec.Command,
		"path", rec.Path,
	)
}

// DeniedCalls returns a copy of all denial records for the given run.
func (m *Manager) DeniedCalls(runID string) []DenialRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.deniedCalls[runID]
	if len(src) == 0 {
		return nil
	}
	out := make([]DenialRecord, len(src))
	copy(out, src)
	return out
}

// cleanupRunState removes all per-run secret/policy/denial/quota state for
// runID. Called by supervise() after the run completes.
func (m *Manager) cleanupRunState(runID string) {
	m.mu.Lock()
	delete(m.runSecrets, runID)
	delete(m.runPolicies, runID)
	delete(m.runQuota, runID)
	// deniedCalls is retained until after supervise reads it; caller is
	// responsible for deleting it once the data has been persisted.
	m.mu.Unlock()
}

// setRunQuota stores the most recent parsed rate_limit_info for runID.
func (m *Manager) setRunQuota(runID string, info RateLimitInfo) {
	m.mu.Lock()
	m.runQuota[runID] = info
	m.mu.Unlock()
}

// getRunQuota returns the most recent parsed rate_limit_info for runID, if
// any has been observed.
func (m *Manager) getRunQuota(runID string) (RateLimitInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.runQuota[runID]
	return info, ok
}

// clearDeniedCalls removes denial state after it has been consumed.
func (m *Manager) clearDeniedCalls(runID string) {
	m.mu.Lock()
	delete(m.deniedCalls, runID)
	m.mu.Unlock()
}

// recoverOrphanedTests is called at startup to reset test artifacts that were
// left in in-qa status by a previous crash (i.e. there is no active agent run
// for them). Each recovered artifact is patched back to approved and committed.
func (m *Manager) recoverOrphanedTests() error {
	rows, _, err := m.idx.List(index.Filter{Type: "test", Status: "in-qa", Unlimited: true})
	if err != nil {
		return fmt.Errorf("listing in-qa test artifacts: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}

	// Fetch running agent runs to distinguish orphans from legitimately active ones.
	activeRuns, err := m.idx.ListAgentRuns("running", 500)
	if err != nil {
		return fmt.Errorf("listing active agent runs: %w", err)
	}
	activeTargets := make(map[string]bool, len(activeRuns))
	for _, r := range activeRuns {
		activeTargets[r.TargetPath] = true
	}

	for _, row := range rows {
		if activeTargets[row.Path] {
			// Legitimate in-qa with an active run — leave it alone.
			continue
		}

		slog.Warn("agent: orphaned test artifact found in in-qa; resetting to approved",
			"path", row.Path, "lineage", row.Lineage)

		if err := m.setArtifactStatus(row.Path, "approved"); err != nil {
			slog.Warn("agent: failed to reset orphaned test artifact", "path", row.Path, "err", err)
			continue
		}

		if m.git != nil {
			authorName, authorEmail := m.git.ResolveIdentity()
			msg := fmt.Sprintf("recover(%s): in-qa → approved [orphan recovery]", row.FM.Lineage)
			_, _ = m.git.AddAndCommit([]string{row.Path}, msg, authorName, authorEmail)
		}
	}
	return nil
}

// setArtifactStatus patches the status field of an artifact on disk and re-indexes it.
func (m *Manager) setArtifactStatus(relPath, status string) error {
	absPath, err := sandbox.Resolve(m.root, relPath)
	if err != nil {
		return fmt.Errorf("resolving %s: %w", relPath, err)
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", relPath, err)
	}
	patched, ok := artifact.PatchFrontmatterField(raw, "status", status)
	if !ok {
		return fmt.Errorf("status field not found in frontmatter of %s", relPath)
	}
	if err := os.WriteFile(absPath, patched, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", relPath, err)
	}
	_ = m.idx.IndexFile(absPath)
	return nil
}

// setArtifactStatusIfChanged updates an artifact's frontmatter status only
// when its current status differs from status, returning the previous status
// and whether the file changed on disk.
func (m *Manager) setArtifactStatusIfChanged(relPath, status string) (prevStatus string, changed bool, err error) {
	absPath, err := sandbox.Resolve(m.root, relPath)
	if err != nil {
		return "", false, fmt.Errorf("resolving %s: %w", relPath, err)
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return "", false, fmt.Errorf("reading %s: %w", relPath, err)
	}
	parsed := artifact.Parse(raw, relPath, time.Time{})
	prevStatus = parsed.FM.Status
	if prevStatus == status {
		return prevStatus, false, nil
	}
	patched, ok := artifact.PatchFrontmatterField(raw, "status", status)
	if !ok {
		return prevStatus, false, fmt.Errorf("status field not found in frontmatter of %s", relPath)
	}
	if string(patched) == string(raw) {
		return prevStatus, false, nil
	}
	if err := os.WriteFile(absPath, patched, 0o644); err != nil {
		return prevStatus, false, fmt.Errorf("writing %s: %w", relPath, err)
	}
	_ = m.idx.IndexFile(absPath)
	return prevStatus, true, nil
}

// inDevSinceTime returns the commit lookback timestamp for milestone DoD
// verification: earliest commit transitioning relPath to in-development,
// falling back to earliest recorded run start for relPath in agent_runs.
func (m *Manager) inDevSinceTime(relPath string) time.Time {
	if m.git != nil {
		if t, err := m.git.FirstInDevelopmentTime(relPath); err == nil && !t.IsZero() {
			return t
		}
	}
	if m.idx != nil {
		if t, err := m.idx.EarliestRunStartForTargetPath(relPath); err == nil && !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// computeForwardProgress reports whether the agent run made forward progress
// for the FR-4.2 auto-continue zero-progress guard: either HEAD moved after
// pre-run setup or at least one new milestone was satisfied.
func computeForwardProgress(preSHA, postSHA string, preCompleted, postCompleted []string) bool {
	if preSHA != "" && postSHA != "" && postSHA != preSHA {
		return true
	}
	if len(postCompleted) > 0 {
		seen := make(map[string]bool, len(preCompleted))
		for _, id := range preCompleted {
			seen[id] = true
		}
		for _, id := range postCompleted {
			if !seen[id] {
				return true
			}
		}
	}
	return false
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// mergeDenylist returns the union of DefaultBashDenylist and perAgent entries
// (duplicates are harmless — each pattern is checked independently).
func mergeDenylist(perAgent []string) []string {
	merged := make([]string, len(DefaultBashDenylist), len(DefaultBashDenylist)+len(perAgent))
	copy(merged, DefaultBashDenylist)
	return append(merged, perAgent...)
}

// MinClaudeVersion is the minimum Claude Code version required for the hooks
// API (PreToolUse) used by the claude-mediated driver (NFR5).
const MinClaudeVersion = "1.9.0"

// claudeVersionTimeout bounds how long checkClaudeVersion waits for
// `claude --version` before killing the subprocess. Var so tests can shorten it.
var claudeVersionTimeout = 5 * time.Second

// checkClaudeVersion runs `claude --version`, parses the output, and logs a
// warning if the version is below MinClaudeVersion. It is called in a
// goroutine so it never blocks startup, and is bounded by both parentCtx
// (cancelled on Manager.Close) and claudeVersionTimeout so a hanging binary
// cannot leak processes or goroutines.
func checkClaudeVersion(parentCtx context.Context) {
	ctx, cancel := context.WithTimeout(parentCtx, claudeVersionTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "claude", "--version")
	cmd.WaitDelay = 500 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		if parentCtx.Err() != nil {
			// Manager is shutting down; avoid noisy warnings.
			return
		}
		slog.Warn("agent: could not determine Claude Code version; hooks may be unavailable",
			"err", err, "min_version", MinClaudeVersion)
		return
	}
	verStr := strings.TrimSpace(string(out))
	if compareVersions(verStr, MinClaudeVersion) < 0 {
		slog.Warn("agent: Claude Code version may not support hooks API",
			"detected", verStr, "min_required", MinClaudeVersion,
			"hint", "upgrade Claude Code to enable the claude-mediated driver")
	} else {
		slog.Debug("agent: Claude Code version check passed", "version", verStr, "min_required", MinClaudeVersion)
	}
}

// compareVersions compares two "MAJOR.MINOR.PATCH" version strings.
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
// Non-numeric version strings (e.g. "claude 1.9.0") are parsed leniently —
// we scan for the first numeric segment.
func compareVersions(a, b string) int {
	return cmpSemver(parseVersion(a), parseVersion(b))
}

func parseVersion(s string) [3]int {
	// Find first digit in the string to handle "claude/1.9.0" or "Claude Code 1.9.0".
	start := strings.IndexAny(s, "0123456789")
	if start < 0 {
		return [3]int{}
	}
	s = s[start:]
	// Trim anything after the first space or non-semver character.
	if idx := strings.IndexAny(s, " \t\n"); idx >= 0 {
		s = s[:idx]
	}
	var v [3]int
	parts := strings.SplitN(s, ".", 3)
	for i, p := range parts {
		if i >= 3 {
			break
		}
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				break
			}
			n = n*10 + int(c-'0')
		}
		// #nosec G602 -- guarded by `if i >= 3 { break }` above; v is [3]int
		v[i] = n
	}
	return v
}

func cmpSemver(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// ConfigureHookDriver sets the ServerAddr and BinaryPath on the
// ClaudeHooksDriver registered under the "claude-mediated" key, and records
// serverAddr on the Manager so spawned agents receive KAOS_CONTROL_SERVER.
// Must be called before runs are started. Typically invoked after New() once
// the HTTP server's listen address is known.
func (m *Manager) ConfigureHookDriver(serverAddr, binaryPath string) {
	m.mu.Lock()
	m.hookServerAddr = serverAddr
	m.mu.Unlock()
	if drv, ok := m.drivers["claude-mediated"]; ok {
		if hd, ok := drv.(*ClaudeHooksDriver); ok {
			hd.ServerAddr = serverAddr
			hd.BinaryPath = binaryPath
		}
	}
}

// SetProjectName records the registered project name on the Manager so
// spawned agent processes receive KAOS_CONTROL_PROJECT in their environment.
func (m *Manager) SetProjectName(name string) {
	m.mu.Lock()
	m.projectName = name
	m.mu.Unlock()
}

// RateLimitKind classifies the underlying transient-error event so the
// queue dispatcher can pick an appropriate pause duration. "rate_limit"
// is the conservative default (long pause); "overloaded" is the shorter
// pause for HTTP 529 / overloaded_error (transient server pressure that
// typically clears within minutes).
type RateLimitKind string

const (
	RateLimitKindRateLimit  RateLimitKind = "rate_limit"
	RateLimitKindOverloaded RateLimitKind = "overloaded"
	// RateLimitKindUnreachable classifies a connection-level failure
	// (refused/DNS/timeout) or a gateway error (502/503/504) from an
	// openai-compatible provider — the upstream itself is unreachable,
	// distinct from a throttling response. See classifyHTTPFailure.
	RateLimitKindUnreachable RateLimitKind = "unreachable"
	// RateLimitKindInsufficientCredits classifies a provider account that has
	// run out of credit (HTTP 402, or OpenAI's 429 insufficient_quota). Unlike
	// a rate limit it does not clear by itself: someone has to add credit or
	// switch provider.
	RateLimitKindInsufficientCredits RateLimitKind = FailureReasonInsufficientCredits
)

// extractRateLimitText inspects a decoded agent.progress event payload and
// returns (rawText, kind, true) when the underlying stream event signals a
// rate-limit / quota-exhausted / overloaded error. It handles three Claude
// Code stream-json shapes:
//
//  1. Top-level "error" == "rate_limit" with message.content[0].text
//     {"error":"rate_limit","message":{"content":[{"type":"text","text":"..."}]}}
//
//  2. Nested error object with type containing "rate_limit"
//     {"type":"error","error":{"type":"rate_limit_error","message":"..."}}
//
//  3. Terminal "type":"result" event with is_error:true and a usage-exhausted
//     message in the "result" field. The model exited normally but the API
//     replied with a quota message:
//     {"type":"result","is_error":true,
//     "result":"You're out of extra usage · resets 11:10pm (Australia/Brisbane)"}
//
// The raw text is used by the queue dispatcher to parse the reset time; an
// empty raw_text causes the dispatcher to fall back to the configured
// fallback_pause_minutes.
func extractRateLimitText(payload map[string]any) (rawText string, kind RateLimitKind, ok bool) {
	ev, _ := payload["event"].(map[string]any)
	if ev == nil {
		return "", "", false
	}

	// Format 1: top-level error field is the string "rate_limit".
	if errStr, _ := ev["error"].(string); errStr == "rate_limit" {
		rawText = extractMessageText(ev)
		return rawText, RateLimitKindRateLimit, true
	}

	// Format 2: nested error object whose type contains "rate_limit" or
	// "overloaded".
	if errObj, ok2 := ev["error"].(map[string]any); ok2 {
		errType, _ := errObj["type"].(string)
		if strings.Contains(errType, "rate_limit") || strings.Contains(errType, "overloaded") {
			// Prefer nested message text; fall back to the error message string.
			rawText = extractMessageText(ev)
			if rawText == "" {
				rawText, _ = errObj["message"].(string)
			}
			if strings.Contains(errType, "overloaded") {
				return rawText, RateLimitKindOverloaded, true
			}
			return rawText, RateLimitKindRateLimit, true
		}
	}

	// Format 3: terminal "result" event with is_error:true that carries a
	// quota-exhausted message in the result field. The run completed without
	// emitting a rate_limit stream event; the verdict is only visible in the
	// wrap-up result line. Match the result text against a small set of
	// phrases that indicate a usage/quota/overload condition.
	if evType, _ := ev["type"].(string); evType == "result" {
		if isErr, _ := ev["is_error"].(bool); isErr {
			result, _ := ev["result"].(string)
			if strings.Contains(strings.ToLower(result), "credit balance is too low") {
				return result, RateLimitKindInsufficientCredits, true
			}
			if result != "" && looksLikeQuotaExhausted(result) {
				return result, classifyTransient(result), true
			}
		}
	}

	return "", "", false
}

// classifyTransient inspects the raw text and picks the right pause profile.
// Overload (HTTP 529, "overloaded_error") gets the shorter pause; everything
// else (rate-limit, quota) gets the conservative long pause. Defaults to
// RateLimitKindRateLimit when ambiguous.
var overloadedRE = regexp.MustCompile(`(?i)(overloaded|\b529\b)`)

func classifyTransient(text string) RateLimitKind {
	if overloadedRE.MatchString(text) {
		return RateLimitKindOverloaded
	}
	return RateLimitKindRateLimit
}

// looksLikeQuotaExhausted returns true when text contains a phrase that
// indicates a rate-limit, quota, or transient-overload condition that should
// trigger a queue pause-and-retry. Matched case-insensitively.
//
// Conservative on purpose: only matches phrases that signal "retry the
// same job later". Generic API errors (4xx that aren't 429, 5xx that isn't
// 529, malformed responses) are NOT matched, so they fail through as hard
// failures.
//
// Patterns covered:
//   - Quota / usage exhausted: "out of usage", "usage … resets", "message limit",
//     "exceeded … quota|limit"
//   - Rate limited: "rate limit", "rate-limit" — and HTTP 429
//   - Anthropic 529 "Overloaded" — transient server-overload, retry-after.
//     Includes both the structured "overloaded_error" type and the bare word.
var quotaExhaustedRE = regexp.MustCompile(`(?i)(out of (extra )?usage|usage[\s\S]*resets?|rate.?limit|message limit|exceeded[\s\S]{0,40}(quota|limit)|overloaded|\b(429|529)\b)`)

func looksLikeQuotaExhausted(text string) bool {
	return quotaExhaustedRE.MatchString(text)
}

// RateLimitInfo is the normalised, defensively-parsed content of a
// mid-stream Claude Code `rate_limit_event`. See extractRateLimitInfo.
type RateLimitInfo struct {
	Bucket                string // "five_hour" | "weekly" | "unknown"
	Status                string // "allowed" | "warning" | "rejected" | "unknown"
	ResetsAtUnix          int64  // Unix UTC seconds; 0 if absent
	OverageAvailable      bool   // best-effort: isUsingOverage OR overageStatus != "rejected"
	OverageDisabledReason string // free-form, may be empty
}

func normalizeRateLimitBucket(v string) string {
	switch v {
	case "five_hour", "weekly":
		return v
	default:
		return "unknown"
	}
}

func normalizeRateLimitStatus(v string) string {
	switch v {
	case "allowed", "warning", "rejected":
		return v
	default:
		return "unknown"
	}
}

// extractRateLimitInfo inspects a decoded agent.progress event payload and,
// when it carries a mid-stream `rate_limit_event`, returns its normalised
// RateLimitInfo and true. Returns ok=false for any event whose inner
// event.type != "rate_limit_event" or that lacks a rate_limit_info object.
// Parsing is defensive (NFR4): unrecognised rateLimitType/status values map
// to "unknown" and missing numeric fields default to 0; malformed shapes
// never panic.
func extractRateLimitInfo(payload map[string]any) (RateLimitInfo, bool) {
	ev, _ := payload["event"].(map[string]any)
	if ev == nil {
		return RateLimitInfo{}, false
	}
	if evType, _ := ev["type"].(string); evType != "rate_limit_event" {
		return RateLimitInfo{}, false
	}
	rli, _ := ev["rate_limit_info"].(map[string]any)
	if rli == nil {
		return RateLimitInfo{}, false
	}

	var resetsAt int64
	if v, ok := rli["resetsAt"].(float64); ok {
		resetsAt = int64(v)
	}
	isUsingOverage, _ := rli["isUsingOverage"].(bool)
	overageStatus, _ := rli["overageStatus"].(string)
	overageDisabledReason, _ := rli["overageDisabledReason"].(string)
	bucket, _ := rli["rateLimitType"].(string)
	status, _ := rli["status"].(string)

	return RateLimitInfo{
		Bucket:                normalizeRateLimitBucket(bucket),
		Status:                normalizeRateLimitStatus(status),
		ResetsAtUnix:          resetsAt,
		OverageAvailable:      isUsingOverage || overageStatus != "rejected",
		OverageDisabledReason: overageDisabledReason,
	}, true
}

// quotaStatusPayload builds the agent.quota_status broadcast payload (FR3)
// for a parsed RateLimitInfo. resets_at is rendered RFC3339-UTC and omitted
// when ResetsAtUnix is 0 (NFR2 — never localised).
func quotaStatusPayload(runID string, info RateLimitInfo) map[string]any {
	payload := map[string]any{
		"run_id":                  runID,
		"bucket":                  info.Bucket,
		"status":                  info.Status,
		"overage_available":       info.OverageAvailable,
		"overage_disabled_reason": info.OverageDisabledReason,
	}
	if info.ResetsAtUnix != 0 {
		payload["resets_at"] = time.Unix(info.ResetsAtUnix, 0).UTC().Format(time.RFC3339)
	}
	return payload
}

// authErrorThreshold is the number of api_retry/401 events that must be seen
// before the supervisor kills the run and signals re-enqueue. A threshold of 2
// avoids reacting to a single transient blip while still killing far earlier
// than Claude's internal 10-attempt retry budget.
const authErrorThreshold = 2

// authErrorRE matches terminal result strings that indicate an expired or
// missing OAuth token ("Not logged in · Please run /login").
var authErrorRE = regexp.MustCompile(`(?i)(not logged in|please run /login|authentication.?failed)`)

// extractAuthError inspects a decoded agent.progress event payload and returns
// true when the stream event signals a transient OAuth token failure:
//
//   - {"type":"system","subtype":"api_retry","error":"authentication_failed",...}
//   - {"type":"result","is_error":true,"result":"Not logged in ..."}
func extractAuthError(payload map[string]any) bool {
	ev, _ := payload["event"].(map[string]any)
	if ev == nil {
		return false
	}
	// api_retry with authentication_failed: the OAuth token was rejected mid-run.
	if t, _ := ev["type"].(string); t == "system" {
		if sub, _ := ev["subtype"].(string); sub == "api_retry" {
			if errStr, _ := ev["error"].(string); errStr == "authentication_failed" {
				return true
			}
			// Also match on numeric error_status 401 as a secondary signal.
			if status, _ := ev["error_status"].(float64); status == 401 {
				return true
			}
		}
	}
	// Terminal result event: Claude exhausted its retry budget with a login error.
	if t, _ := ev["type"].(string); t == "result" {
		if isErr, _ := ev["is_error"].(bool); isErr {
			if result, _ := ev["result"].(string); authErrorRE.MatchString(result) {
				return true
			}
		}
	}
	return false
}

// driverEmitsResultEvent reports whether the given driver emits a terminal
// result event (Claude's `{"type":"result",...}` or agy's
// `{"event":"result",...}`) when the agent task completes. Drivers that do
// can have their runs validated for stream truncation: a clean exit without
// a result event means the stream was cut mid-run and the task didn't
// actually complete.
func driverEmitsResultEvent(driver string) bool {
	switch driver {
	case "claude-code-cli", "claude-mediated", "claude-env", "gemini-cli":
		return true
	default:
		return false
	}
}

// progressPayload builds the agent.progress event payload broadcast for a
// single streamed line. Shared by the precheck loops and the supervisor drain
// so the payload shape stays identical across every forwarding path.
func progressPayload(runID string, ev ProgressEvent) map[string]any {
	payload := map[string]any{
		"run_id": runID,
		"line":   ev.Raw,
		"raw":    ev.Raw,
	}
	if ev.Event != nil {
		payload["event"] = ev.Event
	}
	return payload
}

// isResultEventMap reports whether a decoded JSON event map is a terminal
// result event, in either the Claude stream-json shape (`{"type":"result",...}`)
// or agy's (`{"event":"result",...}` — agy's discriminator is the "event" key,
// not "type").
func isResultEventMap(ev map[string]any) bool {
	if ev == nil {
		return false
	}
	if t, _ := ev["type"].(string); t == "result" {
		return true
	}
	if e, _ := ev["event"].(string); e == "result" {
		return true
	}
	return false
}

// isResultEvent reports whether the decoded agent.progress payload's `event`
// field is a terminal result event.
func isResultEvent(payload map[string]any) bool {
	ev, _ := payload["event"].(map[string]any)
	return isResultEventMap(ev)
}

// resultEventIsError reports whether a terminal result event signals failure:
// Claude's is_error:true, or agy's nested result.status != "SUCCESS". Only
// meaningful when isResultEvent(payload) is true.
func resultEventIsError(payload map[string]any) bool {
	ev, _ := payload["event"].(map[string]any)
	if ev == nil {
		return false
	}
	// agy shape: {"event":"result","result":{"status":"SUCCESS",...}}.
	if result, ok := ev["result"].(map[string]any); ok {
		status, _ := result["status"].(string)
		return status != "SUCCESS"
	}
	// Claude shape: {"type":"result","is_error":bool,...}.
	isErr, _ := ev["is_error"].(bool)
	return isErr
}

// resolveRunTimeout returns the effective timeout duration and source
// ("agent_timeout" or "hard_ceiling") for a run. An agent with
// timeout_minutes=0 inherits hardCeiling so no run is completely unbounded;
// an agent whose timeout_minutes exceeds hardCeiling is capped at hardCeiling.
func resolveRunTimeout(agentTimeoutMinutes int, hardCeiling time.Duration) (time.Duration, string) {
	if agentTimeoutMinutes > 0 {
		d := time.Duration(agentTimeoutMinutes) * time.Minute
		if hardCeiling > 0 && d > hardCeiling {
			return hardCeiling, "hard_ceiling"
		}
		return d, "agent_timeout"
	}
	if hardCeiling > 0 {
		return hardCeiling, "hard_ceiling"
	}
	return 0, ""
}

// extractExitInfo inspects waitErr and returns the subprocess's exit code and
// terminating signal name (empty if the process exited normally rather than
// via a signal). Non-ExitError errors return (-1, "").
func extractExitInfo(waitErr error) (exitCode int, signalName string) {
	if waitErr == nil {
		return 0, ""
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code := exitErr.ExitCode()
		if exitErr.ProcessState != nil {
			if ws, ok := exitErr.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return code, ws.Signal().String()
			}
		}
		return code, ""
	}
	return -1, ""
}

// resultEventErrorText extracts the terminal message carried by an error result
// event (Claude's `result` string when `is_error:true`, or agy's
// `status + ": " + response` when `status != "SUCCESS"`). Returns "" for
// successful or empty result events.
func resultEventErrorText(payload map[string]any) string {
	if !resultEventIsError(payload) {
		return ""
	}
	ev, _ := payload["event"].(map[string]any)
	if ev == nil {
		return ""
	}
	if result, ok := ev["result"].(map[string]any); ok {
		status, _ := result["status"].(string)
		resp, _ := result["response"].(string)
		if resp != "" && status != "" {
			return status + ": " + resp
		}
		if resp != "" {
			return resp
		}
		return status
	}
	txt, _ := ev["result"].(string)
	return strings.TrimSpace(txt)
}

// isFirstContentToken reports whether a decoded stream-json event represents
// the first streamed content token from the assistant. The Claude stream-json
// protocol emits {"type":"assistant","message":{"content":[{"type":"text","text":"..."}]}};
// we match any assistant event that carries a non-empty text block.
func isFirstContentToken(ev map[string]any) bool {
	t, _ := ev["type"].(string)
	if t != "assistant" {
		return false
	}
	msg, _ := ev["message"].(map[string]any)
	if msg == nil {
		return false
	}
	content, _ := msg["content"].([]any)
	for _, block := range content {
		b, _ := block.(map[string]any)
		if b == nil {
			continue
		}
		if btype, _ := b["type"].(string); btype == "text" {
			if text, _ := b["text"].(string); text != "" {
				return true
			}
		}
	}
	return false
}

// extractMessageText attempts to read a human-readable string from
// ev["message"]["content"][0]["text"], as used in the Claude stream-json format.
func extractMessageText(ev map[string]any) string {
	msg, _ := ev["message"].(map[string]any)
	if msg == nil {
		return ""
	}
	content, _ := msg["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	return text
}

// splitPrompt splits a prompt on the ---SYSTEM--- / ---USER--- delimiter
// convention. If the delimiter is absent the entire text is the user prompt.
func splitPrompt(text string) (system, user string) {
	const delim = "---SYSTEM---"
	const userDelim = "---USER---"

	sysIdx := strings.Index(text, delim)
	if sysIdx < 0 {
		return "", text
	}

	after := text[sysIdx+len(delim):]
	userIdx := strings.Index(after, userDelim)
	if userIdx < 0 {
		// Everything after ---SYSTEM--- is the system prompt; no user section.
		return strings.TrimSpace(after), ""
	}

	return strings.TrimSpace(after[:userIdx]), strings.TrimSpace(after[userIdx+len(userDelim):])
}

// summariseDenials renders denial records into a short, human-readable reason
// suitable for a queue-pause message: the tool, what it tried, and the rule that
// refused it. Truncated so one pathological run cannot produce an unreadable
// pause banner.
func summariseDenials(denials []DenialRecord) string {
	if len(denials) == 0 {
		return "no details recorded"
	}
	const maxShown = 3
	parts := make([]string, 0, maxShown)
	for i, d := range denials {
		if i == maxShown {
			parts = append(parts, fmt.Sprintf("and %d more", len(denials)-maxShown))
			break
		}
		target := d.Command
		if target == "" {
			target = d.Path
		}
		if len(target) > 80 {
			target = target[:80] + "…"
		}
		switch {
		case target != "" && d.Rule != "":
			parts = append(parts, fmt.Sprintf("%s: %q (rule: %s)", d.ToolName, target, d.Rule))
		case target != "":
			parts = append(parts, fmt.Sprintf("%s: %q", d.ToolName, target))
		default:
			parts = append(parts, d.ToolName)
		}
	}
	return strings.Join(parts, "; ")
}

// deniedByDenylist reports whether any denial was an explicit denylist hit, as
// opposed to a command simply not appearing on the allowlist. The distinction
// matters for escalation: an allowlist miss is an agent guessing, whereas a
// denylist hit is an agent reaching for something deliberately forbidden.
func deniedByDenylist(denials []DenialRecord) bool {
	for _, d := range denials {
		if strings.Contains(strings.ToLower(d.Rule), "denylist") {
			return true
		}
	}
	return false
}
