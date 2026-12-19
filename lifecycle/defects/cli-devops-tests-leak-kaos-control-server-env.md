---
title: "DevOps CLI integration tests leak parent KAOS_CONTROL_SERVER env var"
type: defect
status: draft
lineage: cli-queue-and-agent-runs
parent: lifecycle/tests/cli-queue-and-agent-runs-6-test.md
labels: [defect]
created: "2026-12-20T08:33:00+10:00"
assignees:
  - role: test-developer
    who: agent
---

## Reproduction Steps

1. Export `KAOS_CONTROL_SERVER=http://127.0.0.1:8042` in the shell environment (as set automatically inside orchestrated kaos-control agent runs).
2. Run the Go integration test suite:
   ```sh
   make test-integration
   ```
   (or directly: `go test -count=1 -tags=integration ./tests -run TestDevops_`).

## Expected Behaviour

All 15 `TestDevops_*` integration tests in `tests/cli_devops_test.go` should connect to their isolated per-test `startDevopsServer` instance configured via `XDG_CONFIG_HOME` and pass cleanly. Like `tests/cli_queue_agents_test.go` (`cliEnv`) and `tests/cli_artifacts_project_tools_test.go`, `execDevopsCmd` and `execDevopsCmdInDir` in `tests/cli_devops_test.go` should strip inherited `KAOS_CONTROL_SERVER`, `KAOS_CONTROL_TOKEN`, and `XDG_CONFIG_HOME` variables from `os.Environ()` before launching the CLI subprocess so parent daemon environment variables and credentials never leak into isolated test runs (consistent with `lifecycle/architecture/standards/secrets-handling.md`).

## Actual Behaviour

`execDevopsCmd` (`tests/cli_devops_test.go:316`) and `execDevopsCmdInDir` (`tests/cli_devops_test.go:337`) pass raw `os.Environ()` to the `kaos-control devops` subprocess without filtering out `KAOS_CONTROL_SERVER`, `KAOS_CONTROL_TOKEN`, or `XDG_CONFIG_HOME`. Because `cmd/kaos-control/devopscmd/client.go:34-41` prefers `KAOS_CONTROL_SERVER` over the `XDG_CONFIG_HOME` app config, every CLI invocation talks to the live parent host daemon instead of its isolated test daemon. The parent daemon rejects the ephemeral test identities/tokens with HTTP 401, causing all 15 `TestDevops_*` tests to exit with code `3` (`unauthorized: identity not accepted by server (exit 3)`):

- `TestDevops_ProjectFlag_SelectsRegistered` (`tests/cli_devops_test.go:433`)
- `TestDevops_CwdInference_InProject` (`tests/cli_devops_test.go:480`)
- `TestDevops_List_JSON` (`tests/cli_devops_test.go:526`)
- `TestDevops_List_FilterByType` (`tests/cli_devops_test.go:543`)
- `TestDevops_List_JSON_StdoutSeparatedFromStderr` (`tests/cli_devops_test.go:568`)
- `TestDevops_Identity_BearerToken` (`tests/cli_devops_test.go:588`)
- `TestDevops_Identity_BearerTokenViaEnv` (`tests/cli_devops_test.go:602`)
- `TestDevops_Identity_MappedLinuxUser` (`tests/cli_devops_test.go:618`)
- `TestDevops_Run_StartsAndPrintsRunID` (`tests/cli_devops_test.go:696`)
- `TestDevops_Run_Follow_StreamsLog` (`tests/cli_devops_test.go:714`)
- `TestDevops_Run_UnknownTask_ExitsOpFailed` (`tests/cli_devops_test.go:748`)
- `TestDevops_Run_InsufficientRole_ExitsFour` (`tests/cli_devops_test.go:763`)
- `TestDevops_Run_MappedLinuxUser_InsufficientRole` (`tests/cli_devops_test.go:782`)
- `TestDevops_Attribution_ViaKCToken` (`tests/cli_devops_test.go:804`)
- `TestDevops_Parity_CLIAndHTTP` (`tests/cli_devops_test.go:885,889`)

## Logs / Output

```text
--- FAIL: TestDevops_ProjectFlag_SelectsRegistered (0.21s)
    cli_devops_test.go:433: devops list --project: want exit 0, got 3
        stdout: 
--- FAIL: TestDevops_CwdInference_InProject (0.21s)
    cli_devops_test.go:480: devops list from project root: want exit 0, got 3
        stdout: 
        stderr: ...
        unauthorized: identity not accepted by server (exit 3)
--- FAIL: TestDevops_List_JSON (0.22s)
    cli_devops_test.go:526: devops list --json: want exit 0, got 3
--- FAIL: TestDevops_List_FilterByType (0.22s)
    cli_devops_test.go:543: devops list --type=idea: want exit 0, got 3
--- FAIL: TestDevops_List_JSON_StdoutSeparatedFromStderr (0.21s)
    cli_devops_test.go:568: devops list --json: want exit 0, got 3
--- FAIL: TestDevops_Identity_BearerToken (0.22s)
    cli_devops_test.go:588: devops list with --token: want exit 0, got 3
--- FAIL: TestDevops_Identity_BearerTokenViaEnv (0.21s)
    cli_devops_test.go:602: devops list with KAOS_CONTROL_TOKEN env: want exit 0, got 3
--- FAIL: TestDevops_Identity_MappedLinuxUser (0.19s)
    cli_devops_test.go:618: devops list via linux_user: want exit 0, got 3
--- FAIL: TestDevops_Run_StartsAndPrintsRunID (0.22s)
    cli_devops_test.go:696: devops run quick-pass: want exit 0, got 3
        stdout: 
--- FAIL: TestDevops_Run_Follow_StreamsLog (0.22s)
    cli_devops_test.go:714: devops run --follow quick-pass: want exit 0, got 3
        stdout:
--- FAIL: TestDevops_Run_UnknownTask_ExitsOpFailed (0.21s)
    cli_devops_test.go:748: devops run unknown task: want exit 1, got 3
--- FAIL: TestDevops_Run_InsufficientRole_ExitsFour (0.22s)
    cli_devops_test.go:763: devops run with qa role: want exit 4, got 3
        stderr: ...
        unauthorized: identity not accepted by server (exit 3)
--- FAIL: TestDevops_Run_MappedLinuxUser_InsufficientRole (0.19s)
    cli_devops_test.go:782: mapped linux user with insufficient role: want exit 4, got 3
        stderr: ...
        unauthorized: identity not accepted by server (exit 3)
--- FAIL: TestDevops_Attribution_ViaKCToken (0.22s)
    cli_devops_test.go:804: devops run env-check: want exit 0, got 3
        stdout:
--- FAIL: TestDevops_Parity_CLIAndHTTP (0.25s)
    cli_devops_test.go:885: authz parity failure: HTTP denied=true (status 403), CLI denied=false (exit 3)
    cli_devops_test.go:889: both HTTP and CLI should deny qa role for devops run; HTTP=403 CLI exit=3
FAIL
FAIL	github.com/kaos-control/kaos-control/tests	97.883s
```
