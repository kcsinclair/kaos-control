---
title: "CLI devops integration tests inherit ambient KAOS_CONTROL_SERVER env var"
type: defect
status: draft
lineage: cli-artifacts-and-project-tools
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
labels: [defect]
created: "2026-12-20T10:24:00+10:00"
assignees:
  - role: test-developer
    who: agent
---

## Reproduction Steps

1. Ensure `KAOS_CONTROL_SERVER` is set in the shell environment (for example `KAOS_CONTROL_SERVER=http://127.0.0.1:8042`, as is set inside a `kaos-control` orchestrated agent session).
2. From the repository root, run:
   ```sh
   make test-integration
   ```
3. Observe all 15 server-backed `TestDevops_*` tests in `tests/cli_devops_test.go` fail with exit code `3` (`unauthorized: identity not accepted by server (exit 3)`).

## Expected Behaviour

Every `TestDevops_*` test in `tests/cli_devops_test.go` should strip inherited `KAOS_CONTROL_SERVER`, `KAOS_CONTROL_TOKEN`, and `XDG_CONFIG_HOME` variables from `os.Environ()` before setting the test-scoped `XDG_CONFIG_HOME` (matching `runCLI` in `tests/cli_artifacts_project_tools_test.go:773-790` and `tests/cli_queue_agents_test.go:545-552`). All CLI subprocesses should talk to the isolated `startDevopsServer` instance and pass.

## Actual Behaviour

`tests/cli_devops_test.go` appends `XDG_CONFIG_HOME=` to unfiltered `os.Environ()` in four places (`execDevopsCmd` at line 316, `execDevopsCmdInDir` at line 335, `TestDevops_CwdInference_InProject` at line 465, and `TestDevops_CwdInference_NotInProject` at line 497). Because `cmd/kaos-control/devopscmd/client.go:34-41` prioritises `KAOS_CONTROL_SERVER` over `appCfg.Server.Listen`, every CLI subprocess sends its test-generated bearer token or `X-Kaos-Local-User` header to the ambient host daemon instead of the test server. The ambient daemon responds with HTTP 401 and the CLI exits with code `3` across all 15 tests:

- `TestDevops_ProjectFlag_SelectsRegistered`
- `TestDevops_CwdInference_InProject`
- `TestDevops_List_JSON`
- `TestDevops_List_FilterByType`
- `TestDevops_List_JSON_StdoutSeparatedFromStderr`
- `TestDevops_Identity_BearerToken`
- `TestDevops_Identity_BearerTokenViaEnv`
- `TestDevops_Identity_MappedLinuxUser`
- `TestDevops_Run_StartsAndPrintsRunID`
- `TestDevops_Run_Follow_StreamsLog`
- `TestDevops_Run_UnknownTask_ExitsOpFailed`
- `TestDevops_Run_InsufficientRole_ExitsFour`
- `TestDevops_Run_MappedLinuxUser_InsufficientRole`
- `TestDevops_Attribution_ViaKCToken`
- `TestDevops_Parity_CLIAndHTTP`

Note: All `TestCLI_*` tests in `tests/cli_artifacts_project_tools_test.go` passed; this failure is in the Milestone 4 regression suite (`tests/cli_devops_test.go`) and also overlaps with existing draft defects `cli-devops-tests-leak-kaos-control-server-env.md` and `agent-definition-of-done-cli-devops-env-leak.md`.

## Logs / Output

```text
--- FAIL: TestDevops_ProjectFlag_SelectsRegistered (0.22s)
    cli_devops_test.go:433: devops list --project: want exit 0, got 3
        stdout: 
--- FAIL: TestDevops_CwdInference_InProject (0.22s)
    cli_devops_test.go:480: devops list from project root: want exit 0, got 3
        stdout: 
        stderr: 2026/12/20 09:58:17 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_CwdInference_InProject1275231588/003 agent=idea-capture template_key=idea-capture reason="agent not configured"
        2026/12/20 09:58:17 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_CwdInference_InProject1275231588/003 agent=idea-capture template_key=idea-generate reason="agent not configured"
        2026/12/20 09:58:17 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_CwdInference_InProject1275231588/003 agent=idea-capture template_key=defect-generate reason="agent not configured"
        2026/12/20 09:58:17 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_CwdInference_InProject1275231588/003 agent=docs-capture template_key=doc-generate reason="agent not configured"
        2026/12/20 09:58:17 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_CwdInference_InProject1275231588/003 agent=architecture_wizard template_key=questions reason="architecture_wizard section missing or empty, filled from built-in defaults"
        unauthorized: identity not accepted by server (exit 3)
--- FAIL: TestDevops_List_JSON (0.21s)
    cli_devops_test.go:526: devops list --json: want exit 0, got 3
--- FAIL: TestDevops_List_FilterByType (0.21s)
    cli_devops_test.go:543: devops list --type=idea: want exit 0, got 3
--- FAIL: TestDevops_List_JSON_StdoutSeparatedFromStderr (0.21s)
    cli_devops_test.go:568: devops list --json: want exit 0, got 3
--- FAIL: TestDevops_Identity_BearerToken (0.24s)
    cli_devops_test.go:588: devops list with --token: want exit 0, got 3
--- FAIL: TestDevops_Identity_BearerTokenViaEnv (0.21s)
    cli_devops_test.go:602: devops list with KAOS_CONTROL_TOKEN env: want exit 0, got 3
--- FAIL: TestDevops_Identity_MappedLinuxUser (0.18s)
    cli_devops_test.go:618: devops list via linux_user: want exit 0, got 3
--- FAIL: TestDevops_Run_StartsAndPrintsRunID (0.21s)
    cli_devops_test.go:696: devops run quick-pass: want exit 0, got 3
        stdout: 
--- FAIL: TestDevops_Run_Follow_StreamsLog (0.23s)
    cli_devops_test.go:714: devops run --follow quick-pass: want exit 0, got 3
        stdout:
--- FAIL: TestDevops_Run_UnknownTask_ExitsOpFailed (0.21s)
    cli_devops_test.go:748: devops run unknown task: want exit 1, got 3
--- FAIL: TestDevops_Run_InsufficientRole_ExitsFour (0.22s)
    cli_devops_test.go:763: devops run with qa role: want exit 4, got 3
        stderr: 2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_InsufficientRole_ExitsFour2048963389/003 agent=idea-capture template_key=idea-capture reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_InsufficientRole_ExitsFour2048963389/003 agent=idea-capture template_key=idea-generate reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_InsufficientRole_ExitsFour2048963389/003 agent=idea-capture template_key=defect-generate reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_InsufficientRole_ExitsFour2048963389/003 agent=docs-capture template_key=doc-generate reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_InsufficientRole_ExitsFour2048963389/003 agent=architecture_wizard template_key=questions reason="architecture_wizard section missing or empty, filled from built-in defaults"
        unauthorized: identity not accepted by server (exit 3)
--- FAIL: TestDevops_Run_MappedLinuxUser_InsufficientRole (0.19s)
    cli_devops_test.go:782: mapped linux user with insufficient role: want exit 4, got 3
        stderr: 2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_MappedLinuxUser_InsufficientRole867107770/004 agent=idea-capture template_key=idea-capture reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_MappedLinuxUser_InsufficientRole867107770/004 agent=idea-capture template_key=idea-generate reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_MappedLinuxUser_InsufficientRole867107770/004 agent=idea-capture template_key=defect-generate reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_MappedLinuxUser_InsufficientRole867107770/004 agent=docs-capture template_key=doc-generate reason="agent not configured"
        2026/12/20 09:58:20 WARN project config: self-repaired missing generation template project=/private/var/folders/_9/m30sx2q55bx9rf43z8r6mk540000gn/T/TestDevops_Run_MappedLinuxUser_InsufficientRole867107770/004 agent=architecture_wizard template_key=questions reason="architecture_wizard section missing or empty, filled from built-in defaults"
        unauthorized: identity not accepted by server (exit 3)
--- FAIL: TestDevops_Attribution_ViaKCToken (0.22s)
    cli_devops_test.go:804: devops run env-check: want exit 0, got 3
        stdout:
--- FAIL: TestDevops_Parity_CLIAndHTTP (0.26s)
    cli_devops_test.go:885: authz parity failure: HTTP denied=true (status 403), CLI denied=false (exit 3)
    cli_devops_test.go:889: both HTTP and CLI should deny qa role for devops run; HTTP=403 CLI exit=3
FAIL
FAIL	github.com/kaos-control/kaos-control/tests	97.398s
```
