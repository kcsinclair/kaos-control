---
title: kaos-control CLI for artifacts, questions, releases and project health
type: idea
status: clarifying
lineage: cli-artifacts-and-project-tools
created: "2026-12-16T09:00:00+10:00"
priority: normal
labels:
    - tooling
    - artefacts
    - go
release: KC-Release6
---

# kaos-control CLI for artifacts, questions, releases and project health

relates-to: [[ideas/cli-queue-and-agent-runs]], [[ideas/kaos-control-devops-cli]], [[ideas/artifact-reindex-command]], [[ideas/mcp-interface]]

## Raw Idea

Beyond the queue and agent runs, add CLI commands for the other things people and coding agents keep doing by hand in a kaos-control project.

## Why

Setting up kaos-pipe (15 and 16 Dec 2026), Claude Code had no commands for any of these, so it worked on the files directly:
- listed artifact types and statuses with a shell loop over frontmatter;
- reopened a plan by editing its `status:` by hand;
- rewrote blockquote "open questions" into the list format the answer parser reads;
- found an "Open questions" heading in a doc auto-blocking it;
- found write paths it had added by hand to `config.yaml` removed by `--refresh-directives`;
- found that a project registered while the daemon was running couldn't queue work until the daemon was restarted.

The index already knows most of this. The CLI should expose it.

## Idea

Most useful first:

1. **`artifacts`**: `list [--project P] [--type T] [--status S] [--release R]`, `show <path>` (frontmatter, parent and children, recent runs) and `lineage <slug>` (the chain from idea to release, with statuses).
2. **`artifacts status <path> <status> [--note "…"]`**: change status through the server, with the same transition rules, role checks and auto-block handling as the UI. No hand-edited frontmatter.
3. **`questions`**: `list [--project P]` shows blocked artifacts and their unanswered questions. `answer <path> <n> "text"` writes the answer in the blockquote format the parser expects.
4. **`doctor` / `lint [--project P] [--fix]`**: report problems in a project:
   - missing required frontmatter (`title`, `type`, `status`, `lineage`);
   - a broken `parent:` or a lineage index that doesn't fit the naming rules;
   - an `## Open Questions` heading in a doc, which will auto-block it;
   - questions written in a format the parser can't read;
   - hand-added `allowed_write_paths` that `--refresh-directives` would remove;
   - files in the wrong folder for their type.
5. **`project`**: `list`, `register <path>` and `reload <id>`, which makes a running daemon pick up a new or changed project without a restart.
6. **`releases show <release>`**: the release's artifacts grouped by status, what is still open, and the days left. It's "where are we?" from a terminal.
7. **`defects`**: `list [--project P] [--status S]` and `raise --from-run <run-id>`, which creates a defect artifact from a QA run's failures.
8. **`reports usage [--project P] [--since 7d]`**: runs, cost and partial or failed runs by agent and model, from the existing agent-usage report.

## Thoughts

- **One set of rules.** Every command calls the daemon's HTTP API, not the files or databases directly, so role checks and workflow gates live in one place. Identity comes from the existing `linux_user` mapping, with a bearer token for scripts.
- **Output for people and scripts.** A table by default and `--json` for scripts, as in the devops CLI.
- **Shares its calls with the MCP interface.** The calls these commands make are the same calls an MCP interface needs (see mcp-interface).
- **Can be delivered in parts.** Items 1 to 4 cover most of the hand work; 5 to 8 can follow.
