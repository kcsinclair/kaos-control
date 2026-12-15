---
title: kaos-control CLI for the queue and agent runs
type: idea
status: clarifying
lineage: cli-queue-and-agent-runs
created: "2026-12-16T08:30:00+10:00"
priority: normal
labels:
    - queue
    - agent
    - tooling
    - go
release: KC-Release6
---

# kaos-control CLI for the queue and agent runs

relates-to: [[ideas/kaos-control-devops-cli]], [[ideas/project-queue-view]], [[ideas/cli-auth-user-management]]

## Raw Idea

Add CLI commands to look at the queue, queue jobs, start agent runs and so on, so this can be done from a terminal (or by Claude Code working in a project) without the web UI.

## Why

On 16 Dec 2026 Keith was working remotely and wanted the kaos-pipe backend developer re-run. The only ways to start it were:
- the web UI's Queue Work button;
- the HTTP API with a bearer token.

Claude Code, working in the project, had no simple, sanctioned command for it. In the end it wrote a row straight into `~/.kaos-control/data/queue.db`. That worked, but it bypassed the API's authorization and checks. A CLI command would have been the obvious, safe route.

Answering "is the agent finished?" also meant reading `queue.db` with sqlite3, converting Unix timestamps by hand and searching through `runs/*.log`. A status command would answer that in one line.

## Idea

Add `queue` and `agents` subcommand groups to the `kaos-control` CLI, alongside `devops`.

**Queue**
- `kaos-control queue list [--project P] [--state pending|running|failed|...]`: jobs with their position, agent, artifact, state, reason, and enqueued, started and finished times.
- `kaos-control queue add --project P <artifact-path> [--agent NAME]`: enqueue a job. The agent defaults from the artifact type, as in the UI.
- `kaos-control queue cancel <job-id>`, `queue pause [--reason]`, `queue resume`.
- `kaos-control queue status`: paused or not, and what is running now.

**Agent runs**
- `kaos-control agents list --project P`: agents and their ready counts.
- `kaos-control agents run --project P <agent> <artifact-path>`: start a run now, skipping the queue.
- `kaos-control agents runs --project P [--limit N]`: recent runs with status, duration and cost.
- `kaos-control agents show <run-id>`: status, the result text, the artifacts produced and the commits made.
- `kaos-control agents log <run-id> [--follow]`: a readable log, not raw stream-json.
- `kaos-control agents kill <run-id>`.

## Thoughts

- **Same rules as the UI and API.** Use the existing `linux_user` mapping (the Linux user to kaos-control user mapping that the devops CLI already uses) and the same role checks. The CLI must not be a back door. Ideally it calls the daemon's HTTP API, so that all checks live in one place, and falls back to a token for scripted use.
- **Output for people and scripts.** A readable table by default and `--json` for scripts, matching the devops CLI.
- **Agent-friendly.** A project's AGENTS.md could then tell coding agents: "to queue work, use `kaos-control queue add`", rather than leaving them to find their own way in.
- **Shows the queue display bug.** In the same session, `queue.db` still listed the kaos-pipe frontend job as `failed` (rate limit) after a later run of the same plan had finished successfully. A `queue list` next to `agents runs` would make mismatches like that easy to spot. They may need a separate defect.
