---
title: "DevOps test-lint pipeline fails in lint-go due to govulncheck findings"
type: defect
status: in-development
lineage: cli-artifacts-and-project-tools
parent: lifecycle/tests/cli-artifacts-and-project-tools-6-test.md
labels: [defect]
created: "2026-12-19T15:55:00+10:00"
assignees:
  - role: backend-developer
    who: agent
---

# DevOps test-lint pipeline fails in lint-go due to govulncheck findings

## Reproduction Steps

1. From the repository root (`/Users/keith/Code/kaos-control`), run the Go integration test suite:
   ```sh
   make test-integration
   ```
2. Observe `TestDevopsLintPipeline_ExecutesAgainstRealRepo` in `tests/devops_lint_pipeline_test.go`, which runs the real `lifecycle/devops/test-lint.yaml` pipeline (`make lint`) against the repository root.

## Expected Behaviour

`TestDevopsLintPipeline_ExecutesAgainstRealRepo` passes: the `Lint` step (`make lint`) completes with status `"passed"` (exit code `0`), emitting both Go lint diagnostics (`go vet`) and frontend lint diagnostics (`pnpm run lint`), with zero `govulncheck` vulnerabilities against the pinned Go toolchain and module dependencies in `go.mod`.

## Actual Behaviour

`TestDevopsLintPipeline_ExecutesAgainstRealRepo` fails at `tests/devops_lint_pipeline_test.go:178` because the `Lint` step exits with status `"failed"` (exit code `2`). Inside `make lint`, `lint-go` aborts with error `3` during `govulncheck ./...` before reaching `lint-frontend`, reporting 5 reachable vulnerabilities in the Go standard library (`net/http@go1.26.11`, `mime/multipart@go1.26.11`, fixed in `go1.26.12`) and `golang.org/x/net@v0.60.0` (fixed in `v0.64.0`):

- `GO-2026-7052` — Excessive CPU usage in ReverseProxy when forwarding many trailers in `net/http/httputil` (traces include `internal/ideachat/openai_completer.go:84:24` and `internal/cliclient/project.go:157:14`)
- `GO-2026-7051` — Excessive CPU consumption in IDNA processing in `net/http`
- `GO-2026-7049` — HTTPS proxy HTTP/2 connection pooled under target authority in `net/http`
- `GO-2026-7039` — Small field names can pin large Content-Disposition headers in memory in `mime/multipart`
- `GO-2026-7037` — Excessive allocations in media type parsing in `net/http`, `net/http/httputil`, and `mime/multipart`

`go.mod` currently pins `toolchain go1.26.11` and `golang.org/x/net v0.60.0`. Upgrading the Go toolchain to `go1.26.12` (or newer) and `golang.org/x/net` to `v0.64.0` (or newer) is required to restore a clean `lint-go` pass.

## Logs / Output

```text
2026/12/19 15:47:10 INFO devops: run started run_id=78c0fbcf5463aab4 pipeline=test-lint project=kaos-control-self-test
2026/12/19 15:47:16 INFO devops: step completed run_id=78c0fbcf5463aab4 pipeline=test-lint step=Lint status=failed exit_code=2
2026/12/19 15:47:16 INFO devops: run completed run_id=78c0fbcf5463aab4 pipeline=test-lint status=failed duration_s=5.330393084
--- FAIL: TestDevopsLintPipeline_ExecutesAgainstRealRepo (5.40s)
    devops_lint_pipeline_test.go:178: Lint step status = "failed" (exit code 2); make lint currently fails before reaching lint-frontend, so frontend diagnostics cannot appear in step output — this reflects a real gap in the repo's lint baseline (see Milestone 5's clean-baseline test), not a bug in this test.
        stdout:
        go vet ./...
        === Symbol Results ===
        
        Vulnerability #1: GO-2026-7052
            Excessive CPU usage in ReverseProxy when forwarding many trailers in
            net/http/httputil
          More info: https://pkg.go.dev/vuln/GO-2026-7052
          Module: golang.org/x/net
            Found in: golang.org/x/net@v0.60.0
            Fixed in: golang.org/x/net@v0.64.0
        
          Standard library
            Found in: net/http@go1.26.11
            Fixed in: net/http@go1.26.12
            Example traces found:
              #1: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.http2responseWriterState.declareTrailer
              #2: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.http2responseWriterState.declareTrailer
              #3: internal/cliclient/project.go:157:14: cliclient.SelectProject calls fmt.Fprintf, which eventually calls http.http2responseWriterState.writeChunk
              #4: internal/cliclient/project.go:157:14: cliclient.SelectProject calls fmt.Fprintf, which eventually calls http.http2responseWriterState.writeChunk
        
        Vulnerability #2: GO-2026-7051
            Excessive CPU consumption in IDNA processing in net/http
          More info: https://pkg.go.dev/vuln/GO-2026-7051
          Module: golang.org/x/net
            Found in: golang.org/x/net@v0.60.0
            Fixed in: golang.org/x/net@v0.64.0
        
          Standard library
            Found in: net/http@go1.26.11
            Fixed in: net/http@go1.26.12
            Example traces found:
              #1: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.Request.write
              #2: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.Request.write
              #3: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.http2authorityAddr
              #4: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.http2authorityAddr
              #5: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.idnaASCII
              #6: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls http.idnaASCII
              #7: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls httpcommon.EncodeHeaders
              #8: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do, which eventually calls httpcommon.EncodeHeaders
        
        Vulnerability #3: GO-2026-7049
            HTTPS proxy HTTP/2 connection pooled under target authority in net/http
          More info: https://pkg.go.dev/vuln/GO-2026-7049
          Standard library
            Found in: net/http@go1.26.11
            Fixed in: net/http@go1.26.12
            Example traces found:
              #1: internal/ideachat/openai_completer.go:84:24: ideachat.openAICompleter.Complete calls http.Client.Do
        
        Vulnerability #4: GO-2026-7039
            Small field names can pin large Content-Disposition headers in memory in
            mime/multipart
          More info: https://pkg.go.dev/vuln/GO-2026-7039
          Standard library
            Found in: mime/multipart@go1.26.11
            Fixed in: mime/multipart@go1.26.12
            Example traces found:
              #1: internal/http/server.go:457:28: http.ListenAndServe calls http.Server.Serve, which eventually calls multipart.Reader.ReadForm
        
        Vulnerability #5: GO-2026-7037
            Excessive allocations in media type parsing in net/http, net/http/httputil,
            and mime/multipart
          More info: https://pkg.go.dev/vuln/GO-2026-7037
          Standard library
            Found in: net/http@go1.26.11
            Fixed in: net/http@go1.26.12
            Example traces found:
              #1: internal/http/server.go:457:28: http.ListenAndServe calls http.Server.Serve, which eventually calls http.Request.FormValue
              #2: internal/http/server.go:457:28: http.ListenAndServe calls http.Server.Serve, which eventually calls multipart.Reader.ReadForm
        
        Your code is affected by 5 vulnerabilities from the Go standard library.
        This scan also found 1 vulnerability in packages you import and 3
        vulnerabilities in modules you require, but your code doesn't appear to call
        these vulnerabilities.
        Use '-show verbose' for more details.
```
