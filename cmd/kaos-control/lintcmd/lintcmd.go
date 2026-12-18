// SPDX-License-Identifier: AGPL-3.0-or-later

// Package lintcmd implements the `kaos-control doctor` and `kaos-control lint`
// subcommands (FR-7, FR-8).
package lintcmd

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"

	"github.com/kaos-control/kaos-control/internal/cliclient"
	"github.com/kaos-control/kaos-control/internal/lint"
)

const lintUsage = `Usage: kaos-control doctor [flags]
       kaos-control lint [flags]

Run server-mediated diagnostic checks against the project's lifecycle
artifacts, lineage rules, open questions, and agent directive write paths.

Flags:
  --fix                Automatically repair safely fixable issues (requires product-owner role)
  --project <name>     Project name (default: inferred from cwd)
  --token <token>      Bearer API token (overrides KAOS_CONTROL_TOKEN)
  --as <email>         Assert local identity email (loopback only)
  --json               Emit the structured lint report JSON on stdout

Exit codes:
  0  No ERROR findings (warnings alone do not fail)
  1  One or more unresolved ERROR findings, or operation failed
  2  CLI flag / usage error
  3  Identity unresolved
  4  Forbidden (e.g. --fix without product-owner role)
`

// Run is the entrypoint for `kaos-control doctor` and `kaos-control lint`.
func Run(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	var cf cliclient.CommonFlags
	cliclient.RegisterCommonFlags(fs, &cf)
	fix := fs.Bool("fix", false, "apply safe auto-fixes")
	fs.Usage = func() { fmt.Fprint(os.Stderr, lintUsage) }

	if code, ok := cliclient.ParseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n\n%s", fs.Args(), lintUsage)
		return cliclient.ExitUsage
	}

	appCfg, code := cliclient.LoadAppConfig()
	if code != cliclient.ExitOK {
		return code
	}
	entry, proj, code := cliclient.SelectProject(cf, appCfg)
	if code != cliclient.ExitOK {
		return code
	}
	auth, code := cliclient.ResolveIdentity(cf, proj)
	if code != cliclient.ExitOK {
		return code
	}

	c := cliclient.New(appCfg, auth)
	projEsc := url.PathEscape(entry.Name)

	var body []byte
	if *fix {
		body, code = c.Post(fmt.Sprintf("/api/p/%s/lint/fix", projEsc), nil)
	} else {
		body, code = c.Get(fmt.Sprintf("/api/p/%s/lint", projEsc))
	}
	if code != cliclient.ExitOK {
		return code
	}

	var report lint.Report
	if err := json.Unmarshal(body, &report); err != nil {
		fmt.Fprintf(os.Stderr, "error decoding lint report: %v\n", err)
		return cliclient.ExitOpFailed
	}

	if cf.JSON {
		if err := cliclient.WriteJSON(os.Stdout, report); err != nil {
			fmt.Fprintf(os.Stderr, "error writing JSON: %v\n", err)
			return cliclient.ExitOpFailed
		}
	} else {
		printHumanReport(&report)
	}

	if report.ErrorCount > 0 {
		return cliclient.ExitOpFailed
	}
	return cliclient.ExitOK
}

func printHumanReport(rep *lint.Report) {
	fmt.Printf("Project: %s (%d files scanned, %d error(s), %d warning(s))\n",
		rep.Project, rep.FilesScanned, rep.ErrorCount, rep.WarningCount)

	if len(rep.FixesApplied) > 0 {
		fmt.Println("\nFixes Applied:")
		for _, a := range rep.FixesApplied {
			status := "APPLIED"
			if !a.Applied {
				status = "SKIPPED"
			}
			line := fmt.Sprintf("  [%s] (%s) %s: %s", status, a.Rule, a.Path, a.Action)
			if a.Detail != "" {
				line += " — " + a.Detail
			}
			fmt.Println(line)
		}
	}

	if len(rep.Findings) == 0 {
		fmt.Println("\nAll checks passed.")
		return
	}

	fmt.Println("\nFindings:")
	for _, f := range rep.Findings {
		fixTag := ""
		if f.Fixable {
			fixTag = " [fixable]"
		}
		fmt.Printf("  [%s] %s (%s)%s\n", f.Severity, f.Path, f.Rule, fixTag)
		fmt.Printf("    %s\n", f.Message)
		if f.Remediation != "" {
			fmt.Printf("    Remediation: %s\n", f.Remediation)
		}
	}
}
