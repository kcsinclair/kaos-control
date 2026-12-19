// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build integration

// Integration tests for the `kaos-control mcp` stdio subcommand
// (TEST-3 of lifecycle/test-plans/mcp-interface-5-test.md).
package cli_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/mcp"
)

// cleanMCPEnv constructs an isolated environment for spawning `kaos-control mcp`
// against an mcpTestEnv without leaking ambient KAOS_CONTROL_* variables from
// the developer's shell.
func (e *mcpTestEnv) mcpEnv(extra map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "KAOS_CONTROL_") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"XDG_CONFIG_HOME="+e.cfgHome,
		"KAOS_CONTROL_SERVER="+e.baseURL,
	)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// mcpStdioSession manages a live `kaos-control mcp` subprocess over stdin/stdout.
type mcpStdioSession struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *syncBuffer
	rawOut *syncBuffer
	nextID int
	closed bool
}

func startMCPStdioSession(t *testing.T, workDir string, env []string, args ...string) *mcpStdioSession {
	t.Helper()
	cmdArgs := append([]string{"mcp"}, args...)
	cmd := newBinCmd(t, cmdArgs...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	stderrBuf := &syncBuffer{}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start kaos-control %v: %v", cmdArgs, err)
	}

	rawOut := &syncBuffer{}
	tee := io.TeeReader(stdoutPipe, rawOut)

	sess := &mcpStdioSession{
		t:      t,
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(tee, 1024*1024),
		stderr: stderrBuf,
		rawOut: rawOut,
		nextID: 1,
	}
	t.Cleanup(func() {
		if !sess.closed {
			_ = sess.stdin.Close()
			_ = sess.cmd.Process.Kill()
			_ = sess.cmd.Wait()
		}
	})
	return sess
}

func (s *mcpStdioSession) sendNotification(method string, params any) {
	s.t.Helper()
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	b, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal notification %s: %v", method, err)
	}
	if _, err := s.stdin.Write(append(b, '\n')); err != nil {
		s.t.Fatalf("write notification %s: %v (stderr=%s)", method, err, s.stderr.String())
	}
}

func (s *mcpStdioSession) rpcCall(method string, params any) mcp.Response {
	s.t.Helper()
	id := s.nextID
	s.nextID++
	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	b, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal rpc %s: %v", method, err)
	}
	if _, err := s.stdin.Write(append(b, '\n')); err != nil {
		s.t.Fatalf("write rpc %s: %v (stderr=%s)", method, err, s.stderr.String())
	}

	type readLineRes struct {
		line string
		err  error
	}
	ch := make(chan readLineRes, 1)
	go func() {
		line, err := s.stdout.ReadString('\n')
		ch <- readLineRes{line: line, err: err}
	}()

	var line string
	select {
	case res := <-ch:
		if res.err != nil {
			s.t.Fatalf("read stdout for %s: %v (stderr=%s)", method, res.err, s.stderr.String())
		}
		line = strings.TrimRight(res.line, "\r\n")
	case <-time.After(15 * time.Second):
		s.t.Fatalf("timed out waiting for stdio response to %s (stderr=%s)", method, s.stderr.String())
	}

	if strings.Contains(line, "\x1b[") {
		s.t.Errorf("ANSI escape code found on stdio stdout: %q", line)
	}

	var resp mcp.Response
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		s.t.Fatalf("non-JSON-RPC line on stdout for %s: %v\nline=%q\nstderr=%s", method, err, line, s.stderr.String())
	}
	if resp.JSONRPC != "2.0" {
		s.t.Errorf("stdio response jsonrpc = %q, want 2.0", resp.JSONRPC)
	}
	if string(resp.ID) != fmt.Sprintf("%d", id) {
		s.t.Errorf("stdio response id = %s, want %d", string(resp.ID), id)
	}
	return resp
}

func (s *mcpStdioSession) callToolRaw(name string, args map[string]any) (mcp.Response, mcp.ToolCallResult) {
	s.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	resp := s.rpcCall("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	var tc mcp.ToolCallResult
	if resp.Error == nil && resp.Result != nil {
		decodeRPCResult(s.t, resp.Result, &tc)
	}
	return resp, tc
}

func (s *mcpStdioSession) callTool(name string, args map[string]any, dst any) {
	s.t.Helper()
	resp, tc := s.callToolRaw(name, args)
	if resp.Error != nil {
		s.t.Fatalf("stdio tool %s returned RPC error %d: %s", name, resp.Error.Code, resp.Error.Message)
	}
	if tc.IsError {
		s.t.Fatalf("stdio tool %s returned isError=true: %s", name, toolResultText(tc))
	}
	if dst != nil {
		txt := toolResultText(tc)
		if err := json.Unmarshal([]byte(txt), dst); err != nil {
			s.t.Fatalf("unmarshal stdio tool %s payload: %v\nraw=%s", name, err, txt)
		}
	}
}

func (s *mcpStdioSession) closeAndWait() (int, string, string) {
	s.t.Helper()
	s.closed = true
	_ = s.stdin.Close()

	done := make(chan error, 1)
	go func() {
		done <- s.cmd.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(10 * time.Second):
		_ = s.cmd.Process.Kill()
		s.t.Fatalf("kaos-control mcp did not exit after closing stdin (stderr=%s)", s.stderr.String())
	}

	code := 0
	if waitErr != nil {
		if ex, ok := waitErr.(*exec.ExitError); ok {
			code = ex.ExitCode()
		} else {
			s.t.Fatalf("cmd.Wait unexpected error: %v", waitErr)
		}
	}
	return code, s.rawOut.String(), s.stderr.String()
}

// ─── TEST-3: stdio Subcommand `kaos-control mcp` ─────────────────────────────

func TestMCPStdio_HelpAndDaemonOffline(t *testing.T) {
	t.Run("HelpFlagExitsZeroAndPrintsUsage", func(t *testing.T) {
		stdout, stderr, code := runBin(t, "mcp", "--help")
		if code != 0 {
			t.Fatalf("kaos-control mcp --help exit code = %d, want 0; stderr=%s", code, stderr)
		}
		if !strings.Contains(stdout, "Usage:") || !strings.Contains(stdout, "kaos-control mcp") {
			t.Errorf("mcp --help stdout missing usage text:\n%s", stdout)
		}
	})

	t.Run("DaemonOfflinePrintsDiagnosticAndExitsNonZero", func(t *testing.T) {
		env := startMCPEnv(t)
		deadPort := freePort(t)
		deadURL := fmt.Sprintf("http://127.0.0.1:%d", deadPort)

		cmd := newBinCmd(t, "mcp", "--project", env.projectName)
		cmd.Env = env.mcpEnv(map[string]string{
			"KAOS_CONTROL_SERVER": deadURL,
		})
		cmd.Stdin = strings.NewReader("")
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf

		err := cmd.Run()
		code := 0
		if err != nil {
			if ex, ok := err.(*exec.ExitError); ok {
				code = ex.ExitCode()
			} else {
				t.Fatalf("exec mcp offline: %v", err)
			}
		}
		if code == 0 {
			t.Fatalf("expected non-zero exit code when daemon is offline, got 0; stdout=%q stderr=%q", outBuf.String(), errBuf.String())
		}
		if outBuf.Len() != 0 {
			t.Errorf("expected empty stdout when daemon is offline, got: %q", outBuf.String())
		}
		stderrStr := errBuf.String()
		if !strings.Contains(stderrStr, "kaos-control daemon") {
			t.Errorf("expected stderr to advise starting 'kaos-control daemon', got:\n%s", stderrStr)
		}
	})
}

func TestMCPStdio_LiveSessionCWDAndIdentity(t *testing.T) {
	env := startMCPEnv(t)
	poToken := env.tokenFor(t, env.poEmail)

	t.Run("LiveSessionFramingToolsResourcesAndCleanEOFExit", func(t *testing.T) {
		sess := startMCPStdioSession(t, "", env.mcpEnv(nil), "--project", env.projectName)

		// 1. initialize
		initResp := sess.rpcCall("initialize", map[string]any{
			"protocolVersion": mcp.ProtocolVersion,
			"clientInfo":      map[string]any{"name": "stdio-test", "version": "1.0"},
		})
		if initResp.Error != nil {
			t.Fatalf("stdio initialize error: %+v", initResp.Error)
		}
		var initOut mcp.InitializeResult
		decodeRPCResult(t, initResp.Result, &initOut)
		if initOut.ServerInfo.Name != "kaos-control" {
			t.Errorf("serverInfo.name = %q, want kaos-control", initOut.ServerInfo.Name)
		}
		if strings.TrimSpace(initOut.Instructions) == "" {
			t.Error("expected non-empty initialize instructions")
		}

		// 2. notifications/initialized (must not emit a response line)
		sess.sendNotification("notifications/initialized", nil)

		// 3. tools/list -> all 17 tools
		toolsResp := sess.rpcCall("tools/list", nil)
		if toolsResp.Error != nil {
			t.Fatalf("stdio tools/list error: %+v", toolsResp.Error)
		}
		var listOut struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		}
		decodeRPCResult(t, toolsResp.Result, &listOut)
		assertAll17Tools(t, listOut.Tools)

		// 4. resources/read -> exact disk bytes
		diskBytes, err := os.ReadFile(filepath.Join(env.projectRoot, "lifecycle", "ideas", "mcp-demo.md"))
		if err != nil {
			t.Fatalf("ReadFile mcp-demo.md: %v", err)
		}
		readResp := sess.rpcCall("resources/read", map[string]any{
			"uri": fmt.Sprintf("kaos-control://%s/artifact/lifecycle/ideas/mcp-demo.md", env.projectName),
		})
		if readResp.Error != nil {
			t.Fatalf("stdio resources/read error: %+v", readResp.Error)
		}
		var readOut struct {
			Contents []mcp.ResourceContents `json:"contents"`
		}
		decodeRPCResult(t, readResp.Result, &readOut)
		if len(readOut.Contents) != 1 || readOut.Contents[0].Text != string(diskBytes) {
			t.Errorf("stdio resources/read content mismatch: %+v", readOut.Contents)
		}

		// 5. Closing stdin causes clean exit 0, and every stdout line is strict JSON-RPC 2.0.
		code, stdoutAll, stderrAll := sess.closeAndWait()
		if code != 0 {
			t.Fatalf("kaos-control mcp exit code after EOF = %d, want 0; stderr=%s", code, stderrAll)
		}
		if strings.Contains(stdoutAll, "\x1b[") {
			t.Errorf("ANSI escape sequences found in stdio stdout:\n%s", stdoutAll)
		}
		lines := strings.Split(strings.TrimSpace(stdoutAll), "\n")
		if len(lines) != 3 {
			t.Errorf("expected exactly 3 JSON-RPC response lines (initialize, tools/list, resources/read), got %d:\n%s", len(lines), stdoutAll)
		}
		for i, ln := range lines {
			var frame mcp.Response
			if err := json.Unmarshal([]byte(ln), &frame); err != nil || frame.JSONRPC != "2.0" {
				t.Errorf("stdout line %d is not valid JSON-RPC 2.0: %q (err=%v)", i+1, ln, err)
			}
		}
	})

	t.Run("AutoDetectsProjectFromNestedCWD", func(t *testing.T) {
		nestedDir := filepath.Join(env.projectRoot, "nested", "deep", "pkg")
		// Omit --project; cwd is inside registered projectRoot.
		sess := startMCPStdioSession(t, nestedDir, env.mcpEnv(nil))

		var items []mcp.ArtifactSummary
		sess.callTool("list_artifacts", map[string]any{}, &items)
		if len(items) == 0 {
			t.Fatal("expected artifacts from auto-detected project without project arg")
		}
		foundDemo := false
		for _, it := range items {
			if it.Path == "lifecycle/ideas/mcp-demo.md" {
				foundDemo = true
				break
			}
		}
		if !foundDemo {
			t.Errorf("expected lifecycle/ideas/mcp-demo.md from cwd-detected project, got %+v", items)
		}

		code, _, stderr := sess.closeAndWait()
		if code != 0 {
			t.Fatalf("cwd session exit code = %d, want 0; stderr=%s", code, stderr)
		}
	})

	t.Run("IdentityPrecedenceLinuxUserTokenAndUnresolved", func(t *testing.T) {
		// (a) Mapped linux_user with no KAOS_CONTROL_TOKEN succeeds over loopback.
		sessMapped := startMCPStdioSession(t, "", env.mcpEnv(nil), "--project", env.projectName)
		var projects []mcp.ProjectInfo
		sessMapped.callTool("list_projects", map[string]any{}, &projects)
		if len(projects) == 0 {
			t.Fatal("expected projects via mapped linux_user loopback auth")
		}
		if code, _, stderr := sessMapped.closeAndWait(); code != 0 {
			t.Fatalf("mapped linux_user exit code = %d, want 0; stderr=%s", code, stderr)
		}

		// (b) Unmapped linux_user (--project mcp-unmapped) + valid KAOS_CONTROL_TOKEN succeeds,
		//     and the secret token never appears in stdout or stderr (secrets-handling).
		sessTok := startMCPStdioSession(t, "", env.mcpEnv(map[string]string{
			"KAOS_CONTROL_TOKEN": poToken,
		}), "--project", env.unmappedName)
		var unmappedItems []mcp.ArtifactSummary
		sessTok.callTool("list_artifacts", map[string]any{"type": "idea"}, &unmappedItems)
		if len(unmappedItems) != 1 || unmappedItems[0].Path != "lifecycle/ideas/unmapped-idea.md" {
			t.Errorf("unexpected unmapped project idea artifacts: %+v", unmappedItems)
		}
		code, stdout, stderr := sessTok.closeAndWait()
		if code != 0 {
			t.Fatalf("KAOS_CONTROL_TOKEN fallback exit code = %d, want 0; stderr=%s", code, stderr)
		}
		if strings.Contains(stdout, poToken) || strings.Contains(stderr, poToken) {
			t.Fatal("KAOS_CONTROL_TOKEN secret leaked into stdout or stderr")
		}

		// (c) Unmapped linux_user (--project mcp-unmapped) and no KAOS_CONTROL_TOKEN exits with code 3.
		cmd := newBinCmd(t, "mcp", "--project", env.unmappedName)
		cmd.Env = env.mcpEnv(nil)
		cmd.Stdin = strings.NewReader("")
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		exitCode := 0
		if err != nil {
			if ex, ok := err.(*exec.ExitError); ok {
				exitCode = ex.ExitCode()
			} else {
				t.Fatalf("exec unresolved identity: %v", err)
			}
		}
		if exitCode != 3 {
			t.Fatalf("unmapped linux_user without token exit code = %d, want 3; stdout=%q stderr=%q", exitCode, outBuf.String(), errBuf.String())
		}
		if outBuf.Len() != 0 {
			t.Errorf("expected empty stdout on auth error, got: %q", outBuf.String())
		}
		if !strings.Contains(strings.ToLower(errBuf.String()), "authentication") {
			t.Errorf("expected authentication diagnostic on stderr, got:\n%s", errBuf.String())
		}
	})
}
