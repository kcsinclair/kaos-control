// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kaos-control/kaos-control/internal/config"
)

// DefaultConfigPath returns the path to the application config.yaml.
func DefaultConfigPath() string {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "kaos-control", "config.yaml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".kaos-control", "config.yaml")
}

// LoadAppConfig loads the application configuration from DefaultConfigPath.
func LoadAppConfig() (*config.App, int) {
	cfgPath := DefaultConfigPath()
	appCfg, err := config.LoadApp(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading config from %s: %v\n", cfgPath, err)
		return nil, ExitOpFailed
	}
	return appCfg, ExitOK
}

// evalPath resolves symlinks when possible so macOS /var vs /private/var paths
// compare consistently, falling back to filepath.Clean when the path does not
// exist locally.
func evalPath(p string) string {
	if p == "" {
		return ""
	}
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

// dotKaosConfig is the minimal schema of a workspace .kaos-control.yaml marker.
type dotKaosConfig struct {
	Project string `yaml:"project"`
	Name    string `yaml:"name"`
}

// findDotKaosControl walks upward from startDir looking for .kaos-control.yaml.
// Returns (dirContainingFile, declaredProjectName, found).
func findDotKaosControl(startDir string) (string, string, bool) {
	dir := startDir
	for {
		candidate := filepath.Join(dir, ".kaos-control.yaml")
		data, err := os.ReadFile(candidate)
		if err == nil {
			var cfg dotKaosConfig
			_ = yaml.Unmarshal(data, &cfg)
			name := strings.TrimSpace(cfg.Project)
			if name == "" {
				name = strings.TrimSpace(cfg.Name)
			}
			return dir, name, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
		dir = parent
	}
}

// fetchRemoteProjects queries GET /api/projects as a fallback when the local
// project registry is empty or unavailable (e.g. remote KAOS_CONTROL_SERVER).
func fetchRemoteProjects(flags CommonFlags, appCfg *config.App) ([]*config.ProjectEntry, error) {
	var auth AuthMode
	if flags.Token != "" {
		auth.Bearer = flags.Token
	} else if tok := os.Getenv("KAOS_CONTROL_TOKEN"); tok != "" {
		auth.Bearer = tok
	} else if flags.AsEmail != "" {
		auth.LocalEmail = flags.AsEmail
	}

	c := New(appCfg, auth)
	c.SetStderr(io.Discard)
	resp, code := c.Do(http.MethodGet, "/api/projects", nil)
	if code != ExitOK {
		return nil, fmt.Errorf("GET /api/projects returned status %d", resp.StatusCode)
	}

	var payload struct {
		Projects []struct {
			Name        string `json:"name"`
			Path        string `json:"path"`
			Description string `json:"description"`
			Owner       string `json:"owner"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		return nil, fmt.Errorf("decoding /api/projects: %w", err)
	}

	entries := make([]*config.ProjectEntry, 0, len(payload.Projects))
	for _, p := range payload.Projects {
		entries = append(entries, &config.ProjectEntry{
			Name:        p.Name,
			Path:        p.Path,
			Description: p.Description,
			Owner:       p.Owner,
		})
	}
	return entries, nil
}

// loadProjectEntries loads entries from the local registry, falling back to
// GET /api/projects when the local registry is empty or unreadable.
func loadProjectEntries(flags CommonFlags, appCfg *config.App) ([]*config.ProjectEntry, bool, error) {
	var entries []*config.ProjectEntry
	var regErr error
	if appCfg != nil && appCfg.ProjectsDir != "" {
		entries, regErr = config.LoadProjectRegistry(appCfg.ProjectsDir)
	}
	if regErr == nil && len(entries) > 0 {
		return entries, false, nil
	}
	// Local registry empty or unavailable — try GET /api/projects fallback.
	remote, rerr := fetchRemoteProjects(flags, appCfg)
	if rerr == nil && len(remote) > 0 {
		return remote, true, nil
	}
	if regErr != nil {
		return nil, false, regErr
	}
	return entries, false, nil
}

// SelectProject resolves the target project from --project or cwd inference
// (FR-16). Returns the matched ProjectEntry, the loaded Project config (may be
// nil if resolved via remote GET /api/projects and the project path does not
// exist locally), and an exit code.
func SelectProject(flags CommonFlags, appCfg *config.App) (*config.ProjectEntry, *config.Project, int) {
	entries, fromRemote, err := loadProjectEntries(flags, appCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading project registry: %v\n", err)
		return nil, nil, ExitOpFailed
	}

	findByName := func(name string) *config.ProjectEntry {
		for _, e := range entries {
			if e.Name == name {
				return e
			}
		}
		return nil
	}

	var entry *config.ProjectEntry
	if flags.Project != "" {
		entry = findByName(flags.Project)
		// If not in local registry, try remote /api/projects once (e.g. KAOS_CONTROL_SERVER).
		if entry == nil && !fromRemote && strings.TrimSpace(os.Getenv("KAOS_CONTROL_SERVER")) != "" {
			if remote, rerr := fetchRemoteProjects(flags, appCfg); rerr == nil {
				for _, e := range remote {
					if e.Name == flags.Project {
						entry = e
						fromRemote = true
						break
					}
				}
			}
		}
		if entry == nil {
			fmt.Fprintf(os.Stderr, "project %q not found in registry\n", flags.Project)
			return nil, nil, ExitOpFailed
		}
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(os.Stderr, "could not determine working directory: %v\n", err)
			return nil, nil, ExitOpFailed
		}
		cwd = evalPath(cwd)

		// Step 1: Walk upward looking for .kaos-control.yaml.
		if markerDir, markerName, found := findDotKaosControl(cwd); found {
			if markerName != "" {
				entry = findByName(markerName)
				if entry == nil && !fromRemote && strings.TrimSpace(os.Getenv("KAOS_CONTROL_SERVER")) != "" {
					if remote, rerr := fetchRemoteProjects(flags, appCfg); rerr == nil {
						for _, e := range remote {
							if e.Name == markerName {
								entry = e
								fromRemote = true
								break
							}
						}
					}
				}
				if entry == nil {
					fmt.Fprintf(os.Stderr, ".kaos-control.yaml specifies project %q which is not registered; use --project <name> to specify one\n", markerName)
					return nil, nil, ExitOpFailed
				}
			} else {
				// Match marker directory against registered project roots.
				normMarker := evalPath(markerDir)
				var matches []*config.ProjectEntry
				for _, e := range entries {
					if evalPath(e.Path) == normMarker {
						matches = append(matches, e)
					}
				}
				if len(matches) == 1 {
					entry = matches[0]
				}
			}
		}

		// Step 2: Match cwd against registered project roots.
		if entry == nil {
			var matches []*config.ProjectEntry
			sep := string(filepath.Separator)
			for _, e := range entries {
				root := evalPath(e.Path)
				if root == "" {
					continue
				}
				if cwd == root || strings.HasPrefix(cwd+sep, root+sep) {
					matches = append(matches, e)
				}
			}
			switch len(matches) {
			case 0:
				fmt.Fprintln(os.Stderr, "no registered project contains the current directory; use --project <name> to specify one")
				return nil, nil, ExitOpFailed
			case 1:
				entry = matches[0]
			default:
				names := make([]string, len(matches))
				for i, m := range matches {
					names[i] = m.Name
				}
				sort.Strings(names)
				fmt.Fprintf(os.Stderr, "ambiguous project: cwd matches %v; use --project <name> to specify one\n", names)
				return nil, nil, ExitOpFailed
			}
		}
	}

	proj, err := config.LoadProject(entry.Path)
	if err != nil {
		// When talking to a remote server, the project's path may not exist on
		// the local filesystem. Allow callers that have explicit auth (--token /
		// KAOS_CONTROL_TOKEN / --as) to proceed without loading local config.yaml.
		if fromRemote && errors.Is(err, os.ErrNotExist) {
			return entry, nil, ExitOK
		}
		fmt.Fprintf(os.Stderr, "error loading project config for %q: %v\n", entry.Name, err)
		return nil, nil, ExitOpFailed
	}
	return entry, proj, ExitOK
}

// SelectProjectOptional resolves the project when available without failing
// outside a registered project directory. Used by app-level commands (such as
// queue status/list/cancel/pause/resume):
//   - If flags.Project != "", delegates strictly to SelectProject (exits 1 if unknown).
//   - If flags.Project == "", attempts silent cwd / .kaos-control.yaml inference
//     and returns (nil, nil, ExitOK) if cwd is outside any registered project or ambiguous.
func SelectProjectOptional(flags CommonFlags, appCfg *config.App) (*config.ProjectEntry, *config.Project, int) {
	if flags.Project != "" {
		return SelectProject(flags, appCfg)
	}

	entries, fromRemote, err := loadProjectEntries(flags, appCfg)
	if err != nil || len(entries) == 0 {
		return nil, nil, ExitOK
	}

	findByName := func(name string) *config.ProjectEntry {
		for _, e := range entries {
			if e.Name == name {
				return e
			}
		}
		return nil
	}

	cwd, err := os.Getwd()
	if err != nil {
		return nil, nil, ExitOK
	}
	cwd = evalPath(cwd)

	var entry *config.ProjectEntry
	if markerDir, markerName, found := findDotKaosControl(cwd); found {
		if markerName != "" {
			entry = findByName(markerName)
			if entry == nil && !fromRemote && strings.TrimSpace(os.Getenv("KAOS_CONTROL_SERVER")) != "" {
				if remote, rerr := fetchRemoteProjects(flags, appCfg); rerr == nil {
					for _, e := range remote {
						if e.Name == markerName {
							entry = e
							fromRemote = true
							break
						}
					}
				}
			}
		} else {
			normMarker := evalPath(markerDir)
			var matches []*config.ProjectEntry
			for _, e := range entries {
				if evalPath(e.Path) == normMarker {
					matches = append(matches, e)
				}
			}
			if len(matches) == 1 {
				entry = matches[0]
			}
		}
	}

	if entry == nil {
		var matches []*config.ProjectEntry
		sep := string(filepath.Separator)
		for _, e := range entries {
			root := evalPath(e.Path)
			if root == "" {
				continue
			}
			if cwd == root || strings.HasPrefix(cwd+sep, root+sep) {
				matches = append(matches, e)
			}
		}
		if len(matches) == 1 {
			entry = matches[0]
		}
	}

	if entry == nil {
		return nil, nil, ExitOK
	}

	proj, err := config.LoadProject(entry.Path)
	if err != nil {
		if fromRemote && errors.Is(err, os.ErrNotExist) {
			return entry, nil, ExitOK
		}
		return entry, nil, ExitOK
	}
	return entry, proj, ExitOK
}
