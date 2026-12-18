// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kaos-control/kaos-control/internal/config"
)

// AuthMode describes how the HTTP client authenticates requests to the server.
type AuthMode struct {
	// Bearer is set when the caller supplied --token or KAOS_CONTROL_TOKEN.
	Bearer string
	// LocalEmail is set when the caller supplied --as or resolved via linux_user.
	// Sent as X-Kaos-Local-User on loopback connections.
	LocalEmail string
}

// String implements fmt.Stringer without ever revealing the bearer token.
func (a AuthMode) String() string {
	if a.Bearer != "" {
		return "bearer:[REDACTED]"
	}
	if a.LocalEmail != "" {
		return "local:" + a.LocalEmail
	}
	return "none"
}

// currentUsername is a test seam for os/user.Current().
var currentUsername = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

// ResolveIdentity determines authentication in FR-17 precedence order:
//  1. --token
//  2. KAOS_CONTROL_TOKEN
//  3. --as <email>
//  4. os/user.Current().Username mapped via proj.EmailForLinuxUser
//
// Returns ExitIdentityUnresolved (3) if no identity can be resolved.
func ResolveIdentity(flags CommonFlags, proj *config.Project) (AuthMode, int) {
	if flags.Token != "" {
		return AuthMode{Bearer: flags.Token}, ExitOK
	}
	if token := os.Getenv("KAOS_CONTROL_TOKEN"); token != "" {
		return AuthMode{Bearer: token}, ExitOK
	}
	if flags.AsEmail != "" {
		return AuthMode{LocalEmail: flags.AsEmail}, ExitOK
	}

	if proj != nil {
		username, err := currentUsername()
		if err == nil && username != "" {
			if email, ok := proj.EmailForLinuxUser(username); ok {
				return AuthMode{LocalEmail: email}, ExitOK
			}
			fmt.Fprintf(os.Stderr, "identity not resolved: linux user %q has no mapping in project config and no --token/KAOS_CONTROL_TOKEN supplied\n", username)
			return AuthMode{}, ExitIdentityUnresolved
		}
	}

	fmt.Fprintln(os.Stderr, "identity not resolved: supply --token, KAOS_CONTROL_TOKEN, --as <email>, or configure a linux_user mapping")
	return AuthMode{}, ExitIdentityUnresolved
}

// ResolveAppIdentity resolves authentication for app-level commands (such as
// `project list` or `project register`) that may execute outside any registered
// project directory. Precedence:
//  1. --token
//  2. KAOS_CONTROL_TOKEN
//  3. --as <email>
//  4. linux_user mapping from hintProjectPath (if provided), else an
//     unambiguous mapping across projects registered in appCfg.ProjectsDir.
func ResolveAppIdentity(flags CommonFlags, appCfg *config.App, hintProjectPath string) (AuthMode, int) {
	if flags.Token != "" {
		return AuthMode{Bearer: flags.Token}, ExitOK
	}
	if token := os.Getenv("KAOS_CONTROL_TOKEN"); token != "" {
		return AuthMode{Bearer: token}, ExitOK
	}
	if flags.AsEmail != "" {
		return AuthMode{LocalEmail: flags.AsEmail}, ExitOK
	}

	username, err := currentUsername()
	if err != nil || username == "" {
		fmt.Fprintln(os.Stderr, "identity not resolved: no --token/KAOS_CONTROL_TOKEN and could not determine Linux username")
		return AuthMode{}, ExitIdentityUnresolved
	}

	if hintProjectPath != "" {
		if proj, err := config.LoadProject(hintProjectPath); err == nil {
			if email, ok := proj.EmailForLinuxUser(username); ok {
				return AuthMode{LocalEmail: email}, ExitOK
			}
		}
	}

	if appCfg != nil && appCfg.ProjectsDir != "" {
		entries, err := config.LoadProjectRegistry(appCfg.ProjectsDir)
		if err == nil {
			emails := make(map[string]struct{})
			byPath := make(map[string]string)
			for _, e := range entries {
				proj, perr := config.LoadProject(e.Path)
				if perr != nil {
					continue
				}
				if email, ok := proj.EmailForLinuxUser(username); ok {
					emails[email] = struct{}{}
					byPath[evalPath(e.Path)] = email
				}
			}
			if len(emails) == 1 {
				for email := range emails {
					return AuthMode{LocalEmail: email}, ExitOK
				}
			}
			if len(emails) > 1 {
				// Disambiguate using cwd if cwd is inside one of the mapped projects.
				if cwd, cerr := os.Getwd(); cerr == nil {
					cwd = evalPath(cwd)
					sep := string(filepath.Separator)
					var matched []string
					for root, email := range byPath {
						if cwd == root || strings.HasPrefix(cwd+sep, root+sep) {
							matched = append(matched, email)
						}
					}
					if len(matched) == 1 {
						return AuthMode{LocalEmail: matched[0]}, ExitOK
					}
				}
				list := make([]string, 0, len(emails))
				for email := range emails {
					list = append(list, email)
				}
				sort.Strings(list)
				fmt.Fprintf(os.Stderr, "identity ambiguous: linux user %q maps to multiple emails %v across projects; specify --as <email> or --token\n", username, list)
				return AuthMode{}, ExitIdentityUnresolved
			}
		}
	}

	fmt.Fprintf(os.Stderr, "identity not resolved: linux user %q has no mapping in any registered project and no --token/KAOS_CONTROL_TOKEN supplied\n", username)
	return AuthMode{}, ExitIdentityUnresolved
}
