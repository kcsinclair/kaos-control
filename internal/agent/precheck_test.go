// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
)

// ----- helpers ---------------------------------------------------------------

// makeEventsCh creates a buffered channel pre-loaded with the given progress events.
// Closing the channel simulates the process exiting after those events.
func makeEventsCh(events ...ProgressEvent) <-chan ProgressEvent {
	ch := make(chan ProgressEvent, len(events)+1)
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

// resultEvent builds a ProgressEvent that looks like a Claude stream-json
// terminal result event.
func resultEvent(subtype string) ProgressEvent {
	ev := map[string]any{
		"type":     "result",
		"subtype":  subtype,
		"is_error": subtype != "success",
	}
	b, _ := json.Marshal(ev)
	return ProgressEvent{Raw: string(b), Event: ev}
}

// initEvent builds a ProgressEvent that looks like a system/init event.
func initEvent(permissionMode string) ProgressEvent {
	ev := map[string]any{
		"type":    "system",
		"subtype": "init",
	}
	if permissionMode != "" {
		ev["permissionMode"] = permissionMode
	}
	b, _ := json.Marshal(ev)
	return ProgressEvent{Raw: string(b), Event: ev}
}

// ----- runPrecheck unit tests ------------------------------------------------

// TestPrecheck_BypassPasses verifies that a system/init event with
// permissionMode=bypassPermissions advances the state to precheckPassed
// and does not invoke the kill function.
func TestPrecheck_BypassPasses(t *testing.T) {
	killCalled := false
	state, mode := runPrecheck(
		makeEventsCh(initEvent("bypassPermissions")),
		5*time.Second,
		true,
		"run-test-1",
		nil,
		func() { killCalled = true },
	)
	if state != precheckPassed {
		t.Errorf("state = %v, want precheckPassed", state)
	}
	if mode != "bypassPermissions" {
		t.Errorf("observedMode = %q, want \"bypassPermissions\"", mode)
	}
	if killCalled {
		t.Error("kill was called unexpectedly")
	}
}

// TestPrecheck_DefaultFails verifies that an init event with permissionMode=default
// transitions to precheckFailedMode and calls the kill function.
func TestPrecheck_DefaultFails(t *testing.T) {
	killCalled := false
	state, mode := runPrecheck(
		makeEventsCh(initEvent("default")),
		5*time.Second,
		true,
		"run-test-2",
		nil,
		func() { killCalled = true },
	)
	if state != precheckFailedMode {
		t.Errorf("state = %v, want precheckFailedMode", state)
	}
	if mode != "default" {
		t.Errorf("observedMode = %q, want \"default\"", mode)
	}
	if !killCalled {
		t.Error("kill was not called for default permission mode")
	}
}

// TestPrecheck_AcceptEditsFails verifies that permissionMode=acceptEdits also fails.
func TestPrecheck_AcceptEditsFails(t *testing.T) {
	killCalled := false
	state, mode := runPrecheck(
		makeEventsCh(initEvent("acceptEdits")),
		5*time.Second,
		true,
		"run-test-3",
		nil,
		func() { killCalled = true },
	)
	if state != precheckFailedMode {
		t.Errorf("state = %v, want precheckFailedMode", state)
	}
	if mode != "acceptEdits" {
		t.Errorf("observedMode = %q, want \"acceptEdits\"", mode)
	}
	if !killCalled {
		t.Error("kill was not called for acceptEdits permission mode")
	}
}

// TestPrecheck_MissingFieldWarnsAndPasses verifies that an init event with no
// permissionMode field is treated as passed (with a warning log).
func TestPrecheck_MissingFieldWarnsAndPasses(t *testing.T) {
	killCalled := false
	state, _ := runPrecheck(
		makeEventsCh(initEvent("")), // empty string → field omitted from event
		5*time.Second,
		true,
		"run-test-4",
		nil,
		func() { killCalled = true },
	)
	if state != precheckPassed {
		t.Errorf("state = %v, want precheckPassed", state)
	}
	if killCalled {
		t.Error("kill was called unexpectedly for missing permissionMode")
	}
}

// TestPrecheck_Timeout verifies that when no init event is received within the
// timeout window, the state becomes precheckFailedTimeout and kill is called.
func TestPrecheck_Timeout(t *testing.T) {
	// Create a channel that never sends (simulates a process that never emits init).
	neverCh := make(chan ProgressEvent)

	killCalled := false
	done := make(chan struct{})
	var state precheckState
	go func() {
		defer close(done)
		state, _ = runPrecheck(
			neverCh,
			50*time.Millisecond, // very short timeout for testing
			true,
			"run-test-5",
			nil,
			func() { killCalled = true },
		)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runPrecheck did not return after timeout")
	}

	if state != precheckFailedTimeout {
		t.Errorf("state = %v, want precheckFailedTimeout", state)
	}
	if !killCalled {
		t.Error("kill was not called after timeout")
	}
}

// TestPrecheck_EscapeHatch verifies that when requireBypass=false, a non-bypass
// mode is accepted with a warning log and does NOT call kill.
func TestPrecheck_EscapeHatch(t *testing.T) {
	killCalled := false
	state, mode := runPrecheck(
		makeEventsCh(initEvent("default")),
		5*time.Second,
		false, // escape hatch: bypass not required
		"run-test-6",
		nil,
		func() { killCalled = true },
	)
	if state != precheckPassed {
		t.Errorf("state = %v, want precheckPassed", state)
	}
	if mode != "default" {
		t.Errorf("observedMode = %q, want \"default\"", mode)
	}
	if killCalled {
		t.Error("kill was called unexpectedly when escape hatch is enabled")
	}
}

// ----- killAndFail / log-line tests ------------------------------------------

// mockKiller records whether Kill was called and satisfies processKiller.
type mockKiller struct {
	killed int32 // atomic
}

func (mk *mockKiller) Kill(_ Process) {
	atomic.AddInt32(&mk.killed, 1)
}

// mockProcess is a minimal Process implementation for tests.
type mockProcess struct {
	progress chan ProgressEvent
	waitErr  error
}

func newMockProcess(events ...ProgressEvent) *mockProcess {
	ch := make(chan ProgressEvent, len(events)+1)
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return &mockProcess{progress: ch}
}

func (mp *mockProcess) Wait() error                    { return mp.waitErr }
func (mp *mockProcess) Kill() error                    { return nil }
func (mp *mockProcess) Progress() <-chan ProgressEvent { return mp.progress }
func (mp *mockProcess) StderrTail() string             { return "" }

// newTestManager builds a minimal Manager backed by a temp SQLite index for use
// in unit tests that exercise killAndFail and related methods.
func newTestManager(t *testing.T) (*Manager, func()) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	idx, err := index.Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	h := hub.New()
	locks := lock.New(idx, h)
	mk := &mockKiller{}
	m := &Manager{
		agents:             nil,
		drivers:            map[string]Driver{},
		sem:                make(chan struct{}, 4),
		active:             make(map[string]*activeRun),
		idx:                idx,
		hub:                h,
		locks:              locks,
		initEventTimeout:   5 * time.Second,
		requireBypassPerms: true,
		killer:             mk,
		logsDir:            dir,
	}
	// Fill semaphore slot (simulates a run acquired the semaphore).
	m.sem <- struct{}{}
	cleanup := func() { _ = idx.Close() }
	return m, cleanup
}

// TestPrecheck_LogLineAppended verifies that killAndFail appends a
// precheck_failure JSON line to the run's on-disk log file.
func TestPrecheck_LogLineAppended(t *testing.T) {
	m, cleanup := newTestManager(t)
	defer cleanup()

	runID := "logtest-run-01"
	logPath := filepath.Join(t.TempDir(), runID+".log")

	// Insert a run record so UpdateAgentRun can find it.
	now := time.Now()
	row := &index.AgentRunRow{
		RunID:     runID,
		AgentName: "test-agent",
		Role:      "backend-developer",
		StartedAt: now,
		Status:    "running",
	}
	if err := m.idx.InsertAgentRun(row); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}

	// Pre-populate m.active so killAndFail can remove the entry.
	proc := newMockProcess()
	m.mu.Lock()
	m.active[runID] = &activeRun{proc: proc, cancel: func() {}}
	m.mu.Unlock()

	// Acquire the lineage lock so killAndFail can release it.
	lineage := "test-lineage"
	if _, err := m.locks.Acquire(lineage, runID, "agent"); err != nil {
		t.Fatalf("Acquire lock: %v", err)
	}

	run := Run{
		RunID:     runID,
		AgentName: "test-agent",
		LogPath:   logPath,
	}

	m.killAndFail(run, row, proc, lineage, precheckFailedMode, "default")

	// Read and verify the log file.
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	logContent := string(data)
	if !strings.Contains(logContent, `"type":"precheck_failure"`) {
		t.Errorf("log file missing precheck_failure type, got: %s", logContent)
	}
	if !strings.Contains(logContent, `"reason":"permission_mode_default"`) {
		t.Errorf("log file missing reason field, got: %s", logContent)
	}
	if !strings.Contains(logContent, `"observed_permission_mode":"default"`) {
		t.Errorf("log file missing observed_permission_mode, got: %s", logContent)
	}
	if !strings.Contains(logContent, `"run_id":"logtest-run-01"`) {
		t.Errorf("log file missing run_id, got: %s", logContent)
	}
}

// ----- supervise: truncated-stream detection --------------------------------

// superviseTestRun wires up a Manager run record, active-process entry, and
// lineage lock, then drives supervise to completion with the given driver and
// pre-loaded stream events. It returns the final run-row status.
func superviseTestRun(t *testing.T, driver string, events ...ProgressEvent) string {
	return superviseTestRunErr(t, driver, nil, events...)
}

// superviseTestRunErr is superviseTestRun with a controllable process exit: when
// waitErr is non-nil the mock process reports a non-zero exit (proc.Wait() != nil).
func superviseTestRunErr(t *testing.T, driver string, waitErr error, events ...ProgressEvent) string {
	t.Helper()
	m, cleanup := newTestManager(t)
	defer cleanup()

	runID := "supervise-" + driver
	lineage := "supervise-lineage"

	row := &index.AgentRunRow{
		RunID:     runID,
		AgentName: "qa",
		Role:      "qa",
		StartedAt: time.Now(),
		Status:    "running",
	}
	if err := m.idx.InsertAgentRun(row); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}

	proc := newMockProcess(events...)
	proc.waitErr = waitErr
	m.mu.Lock()
	m.active[runID] = &activeRun{proc: proc, cancel: func() {}}
	m.mu.Unlock()

	if _, err := m.locks.Acquire(lineage, runID, "agent"); err != nil {
		t.Fatalf("Acquire lock: %v", err)
	}

	run := Run{RunID: runID, AgentName: "qa", Role: "qa", Driver: driver}

	ctx, cancel := context.WithCancel(context.Background())
	m.supervise(ctx, cancel, run, row, lineage)

	return row.Status
}

// TestSupervise_ClaudeRunWithResultEventMarkedDone is the regression test for
// the false truncated_stream failure (defect
// agent-run-false-truncated-stream-failure): a claude-code-cli run that emits a
// terminal result event AFTER the system/init event must be recorded as done.
//
// The precheck stops reading the progress channel at the init event, so the
// result event arrives only via supervise's post-precheck drain loop. Before
// that drain loop existed, resultEventSeen stayed false and the healthy run was
// downgraded done → failed/truncated_stream.
func TestSupervise_ClaudeRunWithResultEventMarkedDone(t *testing.T) {
	status := superviseTestRun(t, "claude-code-cli",
		initEvent("bypassPermissions"),
		resultEvent("success"),
	)
	if status != "done" {
		t.Errorf("run status = %q, want \"done\" (a clean run with a result event must not be marked failed)", status)
	}
}

// TestSupervise_NonZeroExitWithSuccessResultMarkedDone is the regression test
// for GitHub #14: a run that emits a terminal result event with is_error:false
// but whose process then exits non-zero must be recorded as done — a non-zero
// exit code alone must not override a clean success.
func TestSupervise_NonZeroExitWithSuccessResultMarkedDone(t *testing.T) {
	status := superviseTestRunErr(t, "claude-code-cli", errors.New("exit status 1"),
		initEvent("bypassPermissions"),
		resultEvent("success"),
	)
	if status != "done" {
		t.Errorf("run status = %q, want \"done\" (a non-zero exit must not override a successful result event)", status)
	}
}

// TestSupervise_NonZeroExitWithErrorResultStaysFailed verifies the reconciliation
// is scoped: a terminal result event with is_error:true plus a non-zero exit
// remains failed (only a clean success upgrades the status).
func TestSupervise_NonZeroExitWithErrorResultStaysFailed(t *testing.T) {
	status := superviseTestRunErr(t, "claude-code-cli", errors.New("exit status 1"),
		initEvent("bypassPermissions"),
		resultEvent("error"), // is_error:true
	)
	if status != "failed" {
		t.Errorf("run status = %q, want \"failed\" (an error result must not be upgraded)", status)
	}
}

// TestSupervise_ClaudeRunWithoutResultEventMarkedFailed verifies the
// truncated-stream detection still fires when a clean exit genuinely lacks a
// terminal result event.
func TestSupervise_ClaudeRunWithoutResultEventMarkedFailed(t *testing.T) {
	status := superviseTestRun(t, "claude-code-cli",
		initEvent("bypassPermissions"),
		// no result event — stream truncated after init
	)
	if status != "failed" {
		t.Errorf("run status = %q, want \"failed\" (truncated stream without a result event)", status)
	}
}

// ----- integration: Manager precheck with AppAgentConfig ---------------------

// TestPrecheck_PlanModeFails verifies that permissionMode=plan also fails the precheck.
func TestPrecheck_PlanModeFails(t *testing.T) {
	killCalled := false
	state, mode := runPrecheck(
		makeEventsCh(initEvent("plan")),
		5*time.Second,
		true,
		"run-test-u4",
		nil,
		func() { killCalled = true },
	)
	if state != precheckFailedMode {
		t.Errorf("state = %v, want precheckFailedMode", state)
	}
	if mode != "plan" {
		t.Errorf("observedMode = %q, want \"plan\"", mode)
	}
	if !killCalled {
		t.Error("kill was not called for plan permission mode")
	}
}

// TestPrecheck_NonInitEventBeforeInit verifies that non-init events arriving before
// the system/init event are forwarded (precheck stays pending) and the subsequent
// init event is processed correctly.
func TestPrecheck_NonInitEventBeforeInit(t *testing.T) {
	assistantEv := ProgressEvent{
		Raw:   `{"type":"assistant","message":{"role":"assistant","content":"hi"}}`,
		Event: map[string]any{"type": "assistant"},
	}

	ch := make(chan ProgressEvent, 3)
	ch <- assistantEv
	ch <- initEvent("bypassPermissions")
	close(ch)

	killCalled := false
	state, mode := runPrecheck(
		ch,
		5*time.Second,
		true,
		"run-test-u6",
		nil,
		func() { killCalled = true },
	)
	if state != precheckPassed {
		t.Errorf("state = %v, want precheckPassed", state)
	}
	if mode != "bypassPermissions" {
		t.Errorf("observedMode = %q, want \"bypassPermissions\"", mode)
	}
	if killCalled {
		t.Error("kill should not be called when bypassPermissions follows a non-init event")
	}
}

// TestPrecheck_SIGKILLEscalation verifies that defaultProcessKiller sends SIGTERM
// first and then SIGKILL after 2 s when the process ignores SIGTERM.
// The test requires python3 (available on macOS and most Linux CI systems);
// it is skipped when python3 is not found or when -short is passed.
func TestPrecheck_SIGKILLEscalation(t *testing.T) {
	if testing.Short() {
		t.Skip("SIGKILL escalation test takes ~2 s")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found; skipping SIGKILL escalation test")
	}

	// subprocess that masks SIGTERM so that only SIGKILL can terminate it.
	// We sleep 0.5 s inside the python script before entering the sleep loop so
	// that even on a very fast call to Kill, Python has had time to install the
	// SIGTERM ignore handler before we send the signal.
	cmd := exec.Command(python, "-c",
		"import signal, time; time.sleep(0.5); signal.signal(signal.SIGTERM, signal.SIG_IGN); time.sleep(30)")
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting subprocess: %v", err)
	}

	// Allow the python process to start and install its SIGTERM handler.
	time.Sleep(700 * time.Millisecond)

	// Wrap in a cliProcess so defaultProcessKiller uses the Signal+Kill path.
	progress := make(chan ProgressEvent)
	close(progress)
	proc := &cliProcess{cmd: cmd, progress: progress, stderr: newRingBuf(1024)}

	start := time.Now()
	defaultProcessKiller{}.Kill(proc)

	exitCh := make(chan error, 1)
	go func() { exitCh <- cmd.Wait() }()

	select {
	case <-exitCh:
		elapsed := time.Since(start)
		// SIGTERM was ignored; SIGKILL fires after 2 s.
		if elapsed < 1500*time.Millisecond {
			t.Errorf("process exited too quickly (%v): SIGTERM should have been ignored; SIGKILL fires at ~2 s", elapsed)
		}
		if elapsed > 6*time.Second {
			t.Errorf("process took too long to exit (%v); SIGKILL should have fired within 2 s", elapsed)
		}
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("process did not exit within 8 s after SIGKILL")
	}
}

// TestPrecheck_ConfigDefaultTrue verifies that constructing an agent Manager from
// an empty AppAgentConfig produces the documented defaults: RequireBypassPermissions=true
// and InitEventTimeoutSeconds=10.
func TestPrecheck_ConfigDefaultTrue(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	idx, err := index.Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	h := hub.New()
	locks := lock.New(idx, h)

	// Empty AppAgentConfig — all fields zero / nil.
	m := New(nil, 4, idx, nil, h, locks, nil, dir, dir, nil, config.AppAgentConfig{})

	if m.initEventTimeout != 10*time.Second {
		t.Errorf("initEventTimeout = %v, want 10s (default)", m.initEventTimeout)
	}
	if !m.requireBypassPerms {
		t.Error("requireBypassPerms = false, want true (default)")
	}
}

// TestPrecheck_ConfigRoundTrip verifies that init_event_timeout_seconds from
// AppAgentConfig is applied by the Manager. This test confirms:
//  1. The timeout field is correctly propagated from AppAgentConfig to the Manager.
//  2. runPrecheck uses the configured timeout (2 s here) rather than the default 10 s.
func TestPrecheck_ConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "index.db")
	idx, err := index.Open(dbPath, dir, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	h := hub.New()
	locks := lock.New(idx, h)

	// Use a 2-second timeout — short enough to fire well before the default 10 s
	// but long enough to avoid flakiness on loaded machines.
	timeoutSecs := 2
	requireBypass := true
	agentCfg := config.AppAgentConfig{
		InitEventTimeoutSeconds:  timeoutSecs,
		RequireBypassPermissions: &requireBypass,
	}

	m := New(nil, 4, idx, nil, h, locks, nil, dir, dir, nil, agentCfg)

	// 1. Confirm the timeout was propagated.
	wantTimeout := time.Duration(timeoutSecs) * time.Second
	if m.initEventTimeout != wantTimeout {
		t.Errorf("initEventTimeout = %v, want %v", m.initEventTimeout, wantTimeout)
	}
	if !m.requireBypassPerms {
		t.Error("requireBypassPerms should be true")
	}

	// 2. Run runPrecheck against a channel that never emits init; verify it fires
	//    at ~2 s (not the default 10 s).
	var killCount int32
	neverCh := make(chan ProgressEvent)
	start := time.Now()
	done := make(chan struct{})
	var result precheckState
	go func() {
		defer close(done)
		result, _ = runPrecheck(
			neverCh,
			m.initEventTimeout,
			m.requireBypassPerms,
			"config-roundtrip-run",
			nil,
			func() { atomic.AddInt32(&killCount, 1) },
		)
	}()

	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("runPrecheck did not return within 8 s")
	}
	elapsed := time.Since(start)

	if result != precheckFailedTimeout {
		t.Errorf("result = %v, want precheckFailedTimeout", result)
	}
	if atomic.LoadInt32(&killCount) == 0 {
		t.Error("kill was not called")
	}
	// Should fire at ~2 s, definitely not at 10 s.
	if elapsed >= 8*time.Second {
		t.Errorf("timeout fired too late: elapsed = %v (configured %d s)", elapsed, timeoutSecs)
	}
	t.Logf("elapsed: %v (configured %d s)", elapsed, timeoutSecs)
}

// ----- checkClaudeVersion lifecycle & precheck drain regression tests --------

// installFakeClaudeScript puts an executable `claude` shell script in a temp
// directory at the front of PATH for the duration of the test.
func installFakeClaudeScript(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("writing fake claude: %v", err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// TestCheckClaudeVersion_TimesOutHangingBinary verifies that a `claude --version`
// subprocess that never exits is killed when claudeVersionTimeout expires rather
// than leaking a goroutine and process indefinitely.
func TestCheckClaudeVersion_TimesOutHangingBinary(t *testing.T) {
	installFakeClaudeScript(t, "exec sleep 60")

	oldTimeout := claudeVersionTimeout
	claudeVersionTimeout = 150 * time.Millisecond
	t.Cleanup(func() { claudeVersionTimeout = oldTimeout })

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		checkClaudeVersion(context.Background())
	}()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("checkClaudeVersion took %v, expected ~%v", elapsed, claudeVersionTimeout)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("checkClaudeVersion did not time out on a hanging claude binary")
	}
}

// TestManager_Close_CancelsHangingVersionProbe verifies that Manager.Close()
// cancels an in-flight `claude --version` probe for a claude-mediated manager
// and waits for it to terminate cleanly, even when claudeVersionTimeout is long.
func TestManager_Close_CancelsHangingVersionProbe(t *testing.T) {
	startedFile := filepath.Join(t.TempDir(), "started")
	installFakeClaudeScript(t, "touch "+startedFile+"\nexec sleep 60")

	oldTimeout := claudeVersionTimeout
	claudeVersionTimeout = 30 * time.Second
	t.Cleanup(func() { claudeVersionTimeout = oldTimeout })

	dir := t.TempDir()
	idx, err := index.Open(filepath.Join(dir, "index.db"), dir, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	h := hub.New()
	locks := lock.New(idx, h)
	agents := []config.AgentConfig{{
		Name:   "mediated-test",
		Driver: "claude-mediated",
	}}

	m := New(agents, 2, idx, nil, h, locks, nil, dir, dir, nil, config.AppAgentConfig{})

	// Wait briefly until the fake claude --version has actually started.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	closeDone := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(closeDone)
		m.Close()
	}()

	select {
	case <-closeDone:
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("Manager.Close() took %v; expected prompt cancellation of version probe", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Manager.Close() hung waiting on version probe")
	}
}

// TestManager_NonMediatedSkipsVersionProbe verifies that a Manager with no
// claude-mediated agents does not spawn `claude --version` at startup.
func TestManager_NonMediatedSkipsVersionProbe(t *testing.T) {
	markerFile := filepath.Join(t.TempDir(), "invoked")
	installFakeClaudeScript(t, "touch "+markerFile+"\necho '2.0.0'")

	dir := t.TempDir()
	idx, err := index.Open(filepath.Join(dir, "index.db"), dir, nil)
	if err != nil {
		t.Fatalf("index.Open: %v", err)
	}
	defer idx.Close()

	h := hub.New()
	locks := lock.New(idx, h)
	agents := []config.AgentConfig{{
		Name:   "cli-test",
		Driver: "claude-code-cli",
	}}

	m := New(agents, 2, idx, nil, h, locks, nil, dir, dir, nil, config.AppAgentConfig{})
	time.Sleep(100 * time.Millisecond)
	m.Close()

	if _, err := os.Stat(markerFile); err == nil {
		t.Error("expected checkClaudeVersion to be skipped when no claude-mediated agent is configured")
	}
}

// TestPrecheck_KillAndFail_HighVolumeOutputDoesNotDeadlock verifies that when
// a subprocess fails the permission-mode precheck and emits more stdout lines
// than progressCh's buffer (64) before terminating, killAndFail drains the
// progress channel concurrently so proc.Wait() cannot deadlock.
func TestPrecheck_KillAndFail_HighVolumeOutputDoesNotDeadlock(t *testing.T) {
	m, cleanup := newTestManager(t)
	defer cleanup()
	m.killer = defaultProcessKiller{}

	runID := "high-vol-precheck-fail"
	lineage := "high-vol-lineage"
	logPath := filepath.Join(t.TempDir(), runID+".log")

	row := &index.AgentRunRow{
		RunID:     runID,
		AgentName: "precheck-agent",
		Role:      "backend-developer",
		StartedAt: time.Now(),
		Status:    "running",
	}
	if err := m.idx.InsertAgentRun(row); err != nil {
		t.Fatalf("InsertAgentRun: %v", err)
	}
	if _, err := m.locks.Acquire(lineage, runID, "agent"); err != nil {
		t.Fatalf("Acquire lock: %v", err)
	}

	// Emit a failing system/init event immediately followed by 200 extra JSON
	// lines (> progressCh buffer of 64) before exiting.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	script := `printf '{"type":"system","subtype":"init","permissionMode":"default"}\n'; i=0; while [ $i -lt 200 ]; do printf '{"type":"assistant","i":%d}\n' $i; i=$((i+1)); done`
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	run := Run{
		RunID:     runID,
		AgentName: "precheck-agent",
		Role:      "backend-developer",
		Driver:    "claude-code-cli",
		LogPath:   logPath,
	}
	proc, err := startCommandProcess(ctx, cmd, run, nil, "sh")
	if err != nil {
		t.Fatalf("startCommandProcess: %v", err)
	}

	m.mu.Lock()
	m.active[runID] = &activeRun{proc: proc, cancel: cancel}
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		m.supervise(ctx, cancel, run, row, lineage)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("supervise deadlocked on precheck failure with high-volume stdout")
	}

	if row.Status != "failed" {
		t.Errorf("row.Status = %q, want \"failed\"", row.Status)
	}
	if row.FailureReason == nil || *row.FailureReason != "permission_mode_default" {
		t.Errorf("row.FailureReason = %v, want \"permission_mode_default\"", row.FailureReason)
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading run log: %v", err)
	}
	if !strings.Contains(string(data), `"type":"precheck_failure"`) {
		t.Errorf("run log missing precheck_failure line:\n%s", string(data))
	}
}
