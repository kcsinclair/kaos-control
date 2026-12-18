// SPDX-License-Identifier: AGPL-3.0-or-later

// Package releasescmd implements the `kaos-control releases` subcommand family.
package releasescmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/release"
)

const releasesUsage = `Usage: kaos-control releases <subcommand> [flags]

Subcommands:
  show <release-id>          Show release metadata, progress, status breakdown, and blockers
  rehydrate --project <id>   Offline: upsert lifecycle/releases/*.md into the project SQLite index

Run 'kaos-control releases <subcommand> --help' for subcommand-specific flags.
`

const rehydrateUsage = `Usage: kaos-control releases rehydrate --project <id> [flags]

Reads lifecycle/releases/*.md files and upserts them into the project's
SQLite index. Invalid files are skipped with a warning. The result is
printed as JSON on stdout.

Flags:
  --project <id>    Project name (required)
  --config <path>   Path to app config.yaml (default: ~/.kaos-control/config.yaml)
`

// Run is the entry point for `kaos-control releases <subcommand>`.
// Returns conventional FR-18 exit codes (0, 1, 2, 3, 4).
func Run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, releasesUsage)
		return cliclient.ExitUsage
	}
	switch args[0] {
	case "--help", "-help", "-h":
		fmt.Print(releasesUsage)
		return cliclient.ExitOK
	case "rehydrate":
		return runRehydrate(args[1:])
	case "show":
		return runShow(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown releases subcommand %q\n\n%s", args[0], releasesUsage)
		return cliclient.ExitUsage
	}
}

func runRehydrate(args []string) int {
	fs := flag.NewFlagSet("releases rehydrate", flag.ContinueOnError)
	projectName := fs.String("project", "", "project name (required)")
	cfgPath := fs.String("config", defaultConfigPath(), "path to app config.yaml")
	fs.Usage = func() { fmt.Fprint(os.Stderr, rehydrateUsage) }

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cliclient.ExitOK
		}
		return cliclient.ExitUsage
	}
	if *projectName == "" {
		fs.Usage()
		fmt.Fprintln(os.Stderr, "error: --project is required")
		return cliclient.ExitUsage
	}

	// Load app config to find the data directory.
	appCfg, err := config.LoadApp(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: loading app config: %v\n", err)
		return cliclient.ExitOpFailed
	}

	// Find the project entry.
	registryDir := filepath.Dir(*cfgPath)
	entries, err := config.LoadProjectRegistry(filepath.Join(registryDir, "projects"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: loading project registry: %v\n", err)
		return cliclient.ExitOpFailed
	}
	var entry *config.ProjectEntry
	for _, e := range entries {
		if e.Name == *projectName {
			entry = e
			break
		}
	}
	if entry == nil {
		fmt.Fprintf(os.Stderr, "error: project %q not found in registry\n", *projectName)
		return cliclient.ExitOpFailed
	}

	// Open the project's index through index.Open, as the server does, so an
	// index.db written by an older version is schema-checked and rebuilt
	// first. Opening the SQLite file directly broke after upgrades: the
	// release store queries columns (goal, description) that an older schema
	// lacks. No hub/workflow/git is attached, so the rebuild only re-indexes;
	// it never auto-transitions or rewrites artifacts.
	projCfg, err := config.LoadProject(entry.Path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: loading project config: %v\n", err)
		return cliclient.ExitOpFailed
	}
	dbPath := filepath.Join(appCfg.DataDir, entry.Name, "index.db")
	idx, err := index.Open(dbPath, entry.Path, projCfg.Stages, index.WithIgnore(projCfg.Ignore))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: opening index at %s: %v\n", dbPath, err)
		return cliclient.ExitOpFailed
	}
	defer idx.Close()

	store := release.NewStore(idx.DB())
	result, err := release.Rehydrate(context.Background(), store, entry.Name, entry.Path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: rehydrate: %v\n", err)
		return cliclient.ExitOpFailed
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		fmt.Fprintf(os.Stderr, "error: encoding output: %v\n", err)
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}

func defaultConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".kaos-control", "config.yaml")
}
