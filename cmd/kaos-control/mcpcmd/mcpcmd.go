// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mcpcmd implements the `kaos-control mcp` stdio Model Context Protocol
// subcommand (FR-2, FR-3). It runs as a thin newline-delimited JSON-RPC 2.0
// bridge forwarding requests over loopback HTTP to the running kaos-control
// daemon, never opening index.db or queue.db directly.
package mcpcmd

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/config"
)

const mcpUsage = `kaos-control mcp — stdio Model Context Protocol (MCP) server bridge.

Usage:
  kaos-control mcp [--project <name>] [--token <token>] [--as <email>]
  kaos-control mcp --help

Flags:
  --project, -p <name>   Bind the MCP session to a registered project.
                         When omitted, auto-detects the project from the current
                         working directory (or runs unbound if outside a project).
  --token <token>        Authenticate with a kaos-control API Bearer token.
  --as <email>           Authenticate as <email> over loopback (X-Kaos-Local-User).
  --help, -h             Print this usage guide and exit.

Identity resolution order:
  1. In-run agent environment (KAOS_CONTROL_RUN_ID + KAOS_CONTROL_RUN_SECRET)
  2. Explicit CLI flag (--token or --as)
  3. Local OS username mapped via linux_user in lifecycle/config.yaml
  4. KAOS_CONTROL_TOKEN environment variable

Example Claude Code / IDE MCP configuration (.mcp.json):
  {
    "mcpServers": {
      "kaos-control": {
        "command": "kaos-control",
        "args": ["mcp", "--project", "my-project"]
      }
    }
  }
`

// mcpAuth describes the resolved authentication credentials for the stdio bridge.
// Never log or print Bearer/RunSecret values.
type mcpAuth struct {
	Bearer     string
	RunID      string
	LocalEmail string
}

func (a mcpAuth) applyHeaders(req *http.Request) {
	if a.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.Bearer)
	}
	if a.RunID != "" {
		req.Header.Set("X-Kaos-Run-Id", a.RunID)
	}
	if a.LocalEmail != "" && a.Bearer == "" {
		req.Header.Set("X-Kaos-Local-User", a.LocalEmail)
	}
}

// currentUsername is a test seam for os/user.Current().
var currentUsername = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

// healthCheckTimeout bounds the startup daemon connectivity probe.
var healthCheckTimeout = 3 * time.Second

// Run executes the `kaos-control mcp` CLI subcommand and returns the process exit code.
func Run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWithIO(ctx, args, os.Stdin, os.Stdout, os.Stderr, nil)
}

func runWithIO(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, hc *http.Client) int {
	for _, a := range args {
		if a == "--help" || a == "-h" || a == "-help" {
			fmt.Fprint(stdout, mcpUsage)
			return cliclient.ExitOK
		}
		if a == "--" {
			break
		}
	}

	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var projectFlag, tokenFlag, asFlag string
	fs.StringVar(&projectFlag, "project", "", "registered project name")
	fs.StringVar(&projectFlag, "p", "", "registered project name (shorthand)")
	fs.StringVar(&tokenFlag, "token", "", "API bearer token")
	fs.StringVar(&asFlag, "as", "", "local user email")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(stderr, "error: %v\n\n%s", err, mcpUsage)
		return cliclient.ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected positional argument(s): %v\n\n%s", fs.Args(), mcpUsage)
		return cliclient.ExitUsage
	}

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}

	// Determine in-run agent environment (FR-21 / FR-23).
	envRunID := strings.TrimSpace(os.Getenv("KAOS_CONTROL_RUN_ID"))
	envRunSecret := strings.TrimSpace(os.Getenv("KAOS_CONTROL_RUN_SECRET"))
	envProject := strings.TrimSpace(os.Getenv("KAOS_CONTROL_PROJECT"))
	isAgentEnv := envRunID != "" && envRunSecret != ""

	// Resolve target project (FR-2).
	var boundProjectName string
	var boundProjectCfg *config.Project
	commonFlags := cliclient.CommonFlags{
		Project: projectFlag,
		Token:   tokenFlag,
		AsEmail: asFlag,
	}

	if projectFlag != "" {
		entry, projCfg, selCode := cliclient.SelectProject(commonFlags, appCfg)
		if selCode != cliclient.ExitOK {
			return selCode
		}
		boundProjectName = entry.Name
		boundProjectCfg = projCfg
	} else if isAgentEnv && envProject != "" {
		boundProjectName = envProject
	} else {
		entry, projCfg, selCode := cliclient.SelectProjectOptional(commonFlags, appCfg)
		if selCode != cliclient.ExitOK {
			return selCode
		}
		if entry != nil {
			boundProjectName = entry.Name
			boundProjectCfg = projCfg
		}
	}

	// Resolve identity in FR-3 priority order.
	authCreds, authCode := resolveMCPIdentity(tokenFlag, asFlag, envRunID, envRunSecret, boundProjectCfg, appCfg, stderr)
	if authCode != cliclient.ExitOK {
		return authCode
	}

	// Resolve daemon base URL (respects KAOS_CONTROL_SERVER or appCfg.Server.Listen).
	baseURL := cliclient.New(appCfg, cliclient.AuthMode{}).BaseURL()

	// Probe daemon connectivity before entering the stdio loop (FR-2).
	if hc == nil {
		hc = &http.Client{}
	}
	if err := probeDaemonHealth(ctx, hc, baseURL); err != nil {
		fmt.Fprintf(stderr, "kaos-control daemon is not running at %s; start it with 'kaos-control daemon' (or 'kaos-control -d' / 'kaos-control serve')\n", baseURL)
		return cliclient.ExitOpFailed
	}

	mcpPath := "/mcp"
	if boundProjectName != "" {
		mcpPath = "/api/p/" + url.PathEscape(boundProjectName) + "/mcp"
	}

	return RunStdioBridge(ctx, BridgeConfig{
		BaseURL:    baseURL,
		MCPPath:    mcpPath,
		Auth:       authCreds,
		HTTPClient: hc,
		Stdin:      stdin,
		Stdout:     stdout,
		Stderr:     stderr,
	})
}

// resolveMCPIdentity implements FR-3 identity resolution priority:
//  1. In-run agent env (KAOS_CONTROL_RUN_ID + KAOS_CONTROL_RUN_SECRET)
//  2. Explicit CLI flags (--token or --as)
//  3. Local OS username mapped via linux_user in bound project or unambiguously across registered projects
//  4. Fallback KAOS_CONTROL_TOKEN env var
//  5. ExitIdentityUnresolved (3)
func resolveMCPIdentity(
	tokenFlag, asFlag string,
	envRunID, envRunSecret string,
	boundProject *config.Project,
	appCfg *config.App,
	stderr io.Writer,
) (mcpAuth, int) {
	// 1. In-run agent env.
	if envRunID != "" && envRunSecret != "" {
		return mcpAuth{Bearer: envRunSecret, RunID: envRunID}, cliclient.ExitOK
	}

	// 2. Explicit CLI flags.
	if tokenFlag != "" {
		return mcpAuth{Bearer: tokenFlag}, cliclient.ExitOK
	}
	if asFlag != "" {
		return mcpAuth{LocalEmail: asFlag}, cliclient.ExitOK
	}

	// 3. Local OS username (linux_user).
	username, userErr := currentUsername()
	if userErr == nil && username != "" {
		if boundProject != nil {
			if email, ok := boundProject.EmailForLinuxUser(username); ok {
				return mcpAuth{LocalEmail: email}, cliclient.ExitOK
			}
		} else if appCfg != nil && appCfg.ProjectsDir != "" {
			if email, ok := resolveLinuxUserAcrossRegistry(username, appCfg.ProjectsDir); ok {
				return mcpAuth{LocalEmail: email}, cliclient.ExitOK
			}
		}
	}

	// 4. Fallback KAOS_CONTROL_TOKEN environment variable.
	if envTok := strings.TrimSpace(os.Getenv("KAOS_CONTROL_TOKEN")); envTok != "" {
		return mcpAuth{Bearer: envTok}, cliclient.ExitOK
	}

	// 5. Unresolved (never echo secret values).
	if username != "" {
		fmt.Fprintf(stderr, "authentication error: local OS user %q has no linux_user mapping and KAOS_CONTROL_TOKEN is not set; configure linux_user in lifecycle/config.yaml, set KAOS_CONTROL_TOKEN, or pass --token / --as\n", username)
	} else {
		fmt.Fprintln(stderr, "authentication error: could not resolve local identity; set KAOS_CONTROL_TOKEN or pass --token / --as")
	}
	return mcpAuth{}, cliclient.ExitIdentityUnresolved
}

func resolveLinuxUserAcrossRegistry(username, projectsDir string) (string, bool) {
	entries, err := config.LoadProjectRegistry(projectsDir)
	if err != nil {
		return "", false
	}
	emails := make(map[string]struct{})
	byPath := make(map[string]string)
	for _, e := range entries {
		proj, perr := config.LoadProject(e.Path)
		if perr != nil {
			continue
		}
		if email, ok := proj.EmailForLinuxUser(username); ok {
			emails[email] = struct{}{}
			resolved := e.Path
			if ev, err := filepath.EvalSymlinks(e.Path); err == nil {
				resolved = ev
			}
			byPath[filepath.Clean(resolved)] = email
		}
	}
	if len(emails) == 1 {
		for email := range emails {
			return email, true
		}
	}
	if len(emails) > 1 {
		if cwd, err := os.Getwd(); err == nil {
			if ev, err := filepath.EvalSymlinks(cwd); err == nil {
				cwd = ev
			}
			cwd = filepath.Clean(cwd)
			sep := string(filepath.Separator)
			var matched []string
			for root, email := range byPath {
				if cwd == root || strings.HasPrefix(cwd+sep, root+sep) {
					matched = append(matched, email)
				}
			}
			sort.Strings(matched)
			if len(matched) == 1 {
				return matched[0], true
			}
		}
	}
	return "", false
}

func probeDaemonHealth(ctx context.Context, hc *http.Client, baseURL string) error {
	probeCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/health", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("daemon health returned HTTP %d", resp.StatusCode)
	}
	return nil
}
