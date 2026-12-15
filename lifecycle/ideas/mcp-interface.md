---
title: MCP interface for kaos-control
type: idea
status: clarifying
lineage: mcp-interface
created: "2026-12-16T09:00:00+10:00"
priority: high
labels:
    - agent
    - tooling
    - security
    - go
release: KC-Release6
---

# MCP interface for kaos-control

relates-to: [[ideas/cli-queue-and-agent-runs]], [[ideas/cli-artifacts-and-project-tools]], [[ideas/agent-definition-of-done]]

## Raw Idea

Give kaos-control an MCP (Model Context Protocol) server, so coding agents and Claude clients can read and work with projects through typed, permission-checked tools instead of editing files and databases directly.

## Why

Most of the time, the client using kaos-control from a terminal is a coding agent, not a person. On 16 Dec 2026 Claude Code, working in kaos-pipe:
- read `queue.db` with sqlite3 to find out whether a run had finished;
- searched through `runs/*.log` to see why a plan was marked done;
- inserted a job straight into `queue.db` to queue work while Keith was out.

Each of these bypassed kaos-control's checks. MCP tools would give agents one sanctioned route, and the same tools would let Keith ask "how's the backend run going?" or "queue QA when it finishes" from Claude on his phone while away from the UI.

## Idea

An MCP server built into the daemon, available two ways:
- **Streamable HTTP**, on the existing server, for remote clients (claude.ai connectors, Claude on mobile);
- **stdio**, through `kaos-control mcp`, for local coding agents. It identifies the caller with the existing `linux_user` mapping.

**Read tools**
- `list_projects`, `list_artifacts(project, type?, status?, release?)`, `get_artifact(path)`, `get_lineage(slug)`
- `list_questions(project)`, `release_status(release)`
- `queue_status()`, `list_runs(project, limit?)`, `get_run(run_id)`: status, result text, artifacts produced, commits, and done or partial (see agent-definition-of-done)

**Write tools** (same role checks and workflow gates as the UI)
- `create_idea(project, title, body)`, `answer_question(path, n, answer)`, `set_status(path, status, note?)`
- `queue_work(project, path, agent?)`, `start_run(project, agent, path)`, `kill_run(run_id)`, `raise_defect(project, …)`

**For agents during a run**
- `report_progress(milestone, next?, note?)`: an agent records progress as it goes. This is a structured replacement for parsing a `KAOS-STATUS:` line from the result text, and the definition-of-done check can use it.

**Resources**
- `kaos-control://<project>/artifact/<path>`, so a client can open the requirement or plan behind its work by link.

## Thoughts

- **Build it on the API.** MCP tools should be a thin layer over the HTTP API calls the CLI uses (see the two CLI ideas). Build those calls first; most of the work is shared.
- **Permissions.**
  - **Authentication:** per-user tokens for HTTP; `linux_user` for stdio.
  - **Roles:** agents running inside kaos-control get a narrower set than people. They can report progress and read, but not `set_status(done)`, `kill_run` or queue work for other agents unless their configuration allows it.
- **Audit.** Record every write tool call with caller, project, tool and arguments, in the same place as other changes.
- **Instructions in the server.** The server's MCP instructions can explain the lifecycle rules (lineage names, required frontmatter, the question format), so agents get them right without reading AGENTS.md.
- **Consistency.** kaos-pipe already plans REST, CLI and MCP on one core (its ADR-0003). Using the same pattern here keeps the kaos tools alike.
