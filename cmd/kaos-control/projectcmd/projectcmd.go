// SPDX-License-Identifier: AGPL-3.0-or-later

// Package projectcmd implements the `kaos-control project` subcommand group
// (FR-9, FR-10, FR-11).
package projectcmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/config"
)

const projectUsage = `Usage: kaos-control project <subcommand> [flags]

Subcommands:
  list                       List registered projects and runtime health status
  register <path>            Register an initialised project directory on the running daemon
  reload <name>              Reload lifecycle/config.yaml and re-scan the project index

Common flags:
  --token <token>     Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>        Assert local identity email (loopback only)
  --json              Emit machine-readable JSON on stdout

Run 'kaos-control project <subcommand> --help' for subcommand-specific flags.
`

// Run is the entrypoint for `kaos-control project`.
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, projectUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(projectUsage)
		return cliclient.ExitOK
	case "list":
		return runList(args[1:])
	case "register":
		return runRegister(args[1:])
	case "reload":
		return runReload(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown project subcommand %q\n\n%s", args[0], projectUsage)
		return cliclient.ExitUsage
	}
}

const listUsage = `Usage: kaos-control project list [flags]

List all projects registered with the running kaos-control daemon.

Flags:
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit JSON array of registered projects on stdout
`

type projectSummary struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
	Owner       string `json:"owner,omitempty"`
	Status      string `json:"status"`
	Initialised bool   `json:"initialised"`
}

func runList(args []string) int {
	fs := flag.NewFlagSet("project list", flag.ContinueOnError)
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

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}
	auth, code := cliclient.ResolveAppIdentity(cf, appCfg, "")
	if code != cliclient.ExitOK {
		return code
	}

	c := cliclient.New(appCfg, auth)
	body, code := c.Get("/api/projects")
	if code != cliclient.ExitOK {
		return code
	}

	var resp struct {
		Projects []projectSummary `json:"projects"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding projects response: %v\n", err)
		return cliclient.ExitOpFailed
	}
	if resp.Projects == nil {
		resp.Projects = []projectSummary{}
	}
	sort.Slice(resp.Projects, func(i, j int) bool {
		return resp.Projects[i].Name < resp.Projects[j].Name
	})

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, resp.Projects); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
		return cliclient.ExitOK
	}

	if len(resp.Projects) == 0 {
		fmt.Println("No registered projects.")
		return cliclient.ExitOK
	}

	rows := make([][]string, 0, len(resp.Projects))
	for _, p := range resp.Projects {
		status := p.Status
		if status == "" {
			if p.Initialised {
				status = "ready"
			} else {
				status = "uninitialised"
			}
		}
		rows = append(rows, []string{
			p.Name,
			p.Path,
			status,
			strconv.FormatBool(p.Initialised),
		})
	}
	if err := cliclient.WriteTable(os.Stdout, []string{"NAME", "PATH", "STATUS", "INITIALISED"}, rows); err != nil {
		fmt.Fprintf(os.Stderr, "error writing output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}

const registerUsage = `Usage: kaos-control project register [flags] <path>

Register an existing initialised kaos-control project directory on the running
daemon without restarting the server.

Flags:
  --name <id>          Project identifier (default: basename of <path>)
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit JSON registration result on stdout
`

func runRegister(args []string) int {
	fs := flag.NewFlagSet("project register", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	nameFlag := fs.String("name", "", "project name (default: directory basename)")
	fs.Usage = func() { fmt.Fprint(os.Stderr, registerUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "project register requires exactly 1 <path> argument\n\n%s", registerUsage)
		return cliclient.ExitUsage
	}

	absPath, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid path %q: %v\n", fs.Arg(0), err)
		return cliclient.ExitOpFailed
	}
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		absPath = resolved
	}

	projName := strings.TrimSpace(*nameFlag)
	if projName == "" {
		projName = filepath.Base(absPath)
	}

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}
	auth, code := cliclient.ResolveAppIdentity(cf, appCfg, absPath)
	if code != cliclient.ExitOK {
		return code
	}

	c := cliclient.New(appCfg, auth)
	reqBody := map[string]any{
		"name":                projName,
		"path":                absPath,
		"mode":                "existing",
		"require_initialised": true,
	}
	body, code := c.Post("/api/projects", reqBody)
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(body, &raw); err == nil {
			_ = cliclient.WriteJSON(os.Stdout, raw)
		} else {
			fmt.Println(string(body))
		}
		return cliclient.ExitOK
	}

	fmt.Printf("Registered project %q (%s)\n", projName, absPath)
	return cliclient.ExitOK
}

const reloadUsage = `Usage: kaos-control project reload [flags] <name>

Trigger the running daemon to reload lifecycle/config.yaml, refresh agent
definitions, re-scan the SQLite artifact index, and rehydrate releases for
<name> without restarting the server or terminating active runs.

Flags:
  --token <token>      Bearer API token
  --as <email>         Assert local identity email
  --json               Emit JSON reload result on stdout
`

func runReload(args []string) int {
	fs := flag.NewFlagSet("project reload", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fs.Usage = func() { fmt.Fprint(os.Stderr, reloadUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "project reload requires exactly 1 <name> argument\n\n%s", reloadUsage)
		return cliclient.ExitUsage
	}

	name := strings.TrimSpace(fs.Arg(0))
	if name == "" {
		fmt.Fprintf(os.Stderr, "project name must not be empty\n\n%s", reloadUsage)
		return cliclient.ExitUsage
	}

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}

	// Resolve identity using the target project's config if available locally,
	// falling back to app-level identity (for explicit --token/--as or remote).
	var proj *config.Project
	if entries, err := config.LoadProjectRegistry(appCfg.ProjectsDir); err == nil {
		for _, e := range entries {
			if e.Name == name {
				proj, _ = config.LoadProject(e.Path)
				break
			}
		}
	}

	var auth cliclient.AuthMode
	if proj != nil {
		auth, code = cliclient.ResolveIdentity(cf, proj)
	} else {
		auth, code = cliclient.ResolveAppIdentity(cf, appCfg, "")
	}
	if code != cliclient.ExitOK {
		return code
	}

	c := cliclient.New(appCfg, auth)
	body, code := c.Post(fmt.Sprintf("/api/p/%s/reload", url.PathEscape(name)), nil)
	if code != cliclient.ExitOK {
		return code
	}

	if cf.JSON {
		var raw any
		if err := json.Unmarshal(body, &raw); err == nil {
			_ = cliclient.WriteJSON(os.Stdout, raw)
		} else {
			fmt.Println(string(body))
		}
		return cliclient.ExitOK
	}

	var resp struct {
		Project   string `json:"project"`
		Agents    int    `json:"agents"`
		Reindexed bool   `json:"reindexed"`
	}
	if err := json.Unmarshal(body, &resp); err == nil && resp.Project != "" {
		fmt.Printf("Reloaded project %q (%d agents, reindexed: %t)\n", resp.Project, resp.Agents, resp.Reindexed)
	} else {
		fmt.Printf("Reloaded project %q\n", name)
	}
	return cliclient.ExitOK
}
