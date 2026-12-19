---
title: Artifact view displays incorrect target types for outbound links
type: defect
status: done
lineage: artifact-links-show-current-artifact-type-in-gui
created: "2026-12-19T15:23:18+10:00"
priority: normal
labels:
    - defect
    - artifacts
    - ui
    - frontend
    - lifecycle
assignees:
    - role: frontend-developer
      who: agent
parent: lifecycle/tests/cli-queue-and-agent-runs-6-test.md
---

# Artifact view displays incorrect target types for outbound links

## Reproduction Steps

1. Open the GUI and navigate to an artifact such as `http://localhost:8042/p/kaos-control/artifacts/lifecycle/test-plans/mcp-interface-5-test.md`.
2. Inspect the `OUTBOUND` links section (specifically `LINKS TO` entries referencing artifacts of other types such as ADRs, requirements, or principles).

## Expected Behaviour

Each outbound link should resolve and display its target artifact's actual type and path (for example, `lifecycle/adrs/adr-0003-pure-go-sqlite-index.md` or `lifecycle/requirements/mcp-interface-2.md`).

## Actual Behaviour

All `LINKS TO` targets are displayed using the current artifact's type/folder (`lifecycle/test-plans/`), e.g. `lifecycle/test-plans/adr-0003-pure-go-sqlite-index.md` and `lifecycle/test-plans/mcp-interface-2.md`.
