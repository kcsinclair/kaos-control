// SPDX-License-Identifier: AGPL-3.0-or-later

package cliclient

import (
	"errors"
	"flag"
	"strings"
)

// CommonFlags holds the standard flags shared across kaos-control CLI subcommands.
type CommonFlags struct {
	Project string
	Token   string
	AsEmail string
	JSON    bool
}

// RegisterCommonFlags registers --project, --token, --as, and --json on fs.
func RegisterCommonFlags(fs *flag.FlagSet, cf *CommonFlags) {
	fs.StringVar(&cf.Project, "project", "", "project name (default: inferred from cwd)")
	fs.StringVar(&cf.Token, "token", "", "bearer API token (overrides KAOS_CONTROL_TOKEN)")
	fs.StringVar(&cf.AsEmail, "as", "", "assert identity as this email (loopback only)")
	fs.BoolVar(&cf.JSON, "json", false, "emit machine-readable JSON on stdout")
}

// boolFlagger matches Go's flag package internal boolFlag interface.
type boolFlagger interface {
	IsBoolFlag() bool
}

// ReorderArgs moves flag arguments (and values of non-boolean flags) ahead of
// positional arguments so standard flag.FlagSet.Parse supports trailing flags
// such as `artifacts show <path> --json`. Parsing stops at `--`, preserving
// everything after `--` as positional arguments.
func ReorderArgs(fs *flag.FlagSet, args []string) []string {
	var (
		flagArgs      []string
		posArgs       []string
		afterDashDash []string
		sawDashDash   bool
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			sawDashDash = true
			afterDashDash = append(afterDashDash, args[i+1:]...)
			break
		}
		if len(arg) > 1 && strings.HasPrefix(arg, "-") {
			trimmed := strings.TrimPrefix(arg, "--")
			if trimmed == arg {
				trimmed = strings.TrimPrefix(arg, "-")
			}
			name, _, hasEq := strings.Cut(trimmed, "=")
			if hasEq || name == "h" || name == "help" {
				flagArgs = append(flagArgs, arg)
				continue
			}
			if f := fs.Lookup(name); f != nil {
				if bf, ok := f.Value.(boolFlagger); ok && bf.IsBoolFlag() {
					flagArgs = append(flagArgs, arg)
				} else {
					flagArgs = append(flagArgs, arg)
					if i+1 < len(args) {
						i++
						flagArgs = append(flagArgs, args[i])
					}
				}
				continue
			}
			// Unknown flag: keep in flagArgs so fs.Parse reports a usage error.
			flagArgs = append(flagArgs, arg)
			continue
		}
		posArgs = append(posArgs, arg)
	}

	out := make([]string, 0, len(args))
	out = append(out, flagArgs...)
	if sawDashDash {
		out = append(out, "--")
	}
	out = append(out, posArgs...)
	if sawDashDash {
		out = append(out, afterDashDash...)
	}
	return out
}

// ParseFlags reorders args and parses them with fs.
// It returns (ExitOK, true) on normal success, (ExitOK, false) when -h/--help
// was requested, and (ExitUsage, false) on any flag syntax error.
func ParseFlags(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(ReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK, false
		}
		return ExitUsage, false
	}
	return ExitOK, true
}
