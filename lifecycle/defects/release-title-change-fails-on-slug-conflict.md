---
title: Changing a release's title (or renaming its file) fails with a slug UNIQUE conflict, and the old release stays listed
type: defect
status: draft
lineage: release-title-change-fails-on-slug-conflict
created: "2026-12-20T10:30:00+10:00"
priority: medium
labels:
    - defect
    - releases
    - watcher
release: KC-Release6
assignees:
    - role: backend-developer
      who: agent
---

# Changing a release's title (or renaming its file) fails with a slug UNIQUE conflict, and the old release stays listed

## Reproduction Steps

Simplest case:

1. Have a release file `lifecycle/releases/v010-base.md` with `title: v0.1.0 - Base`, synced by the daemon.
2. Edit only its `title:` to `v0.1.0-alpha.1 - Base`, and save.
3. Look at the project's releases (`GET /api/p/<project>/releases` or the Releases view).

Seen on kaos-pipe on 20 Dec 2026, through a rename. `git mv v010-base-on-sif.md v010-alpha1-core-and-service.md` was followed by a rewrite of the file with a new title. Same for `v020-desktop-app.md` → `v010-alpha2-desktop-app.md`.

## Expected Behaviour

The release row for that file takes the new title. The old title disappears from the list. Artifacts whose `release:` field names the new title link to it.

## Actual Behaviour

- The daemon logs `release handler: UpsertBySlug failed ... UNIQUE constraint failed: releases.project_id, releases.slug (2067)` on every write of the file.
- The release keeps its **old title** in the list, with the new file's slug, old dates and old status.
- Nothing tells the person. The file on disk and the Releases view disagree until the row is removed by hand. The workaround was to move the file out of `lifecycle/releases/`, wait for the delete, and move it back.

## Diagnosis

`release.Store.UpsertBySlug` (`internal/release/store.go` around line 251) is named for the slug but conflicts on the **name**:

```sql
INSERT INTO releases (project_id, name, slug, ...) VALUES (...)
ON CONFLICT(project_id, name) DO UPDATE SET slug = excluded.slug, ...
```

The table also has a UNIQUE `(project_id, slug)`. The slug comes from the file name and is the file's identity; the watcher deletes by slug (`internal/watcher/release_handler.go` line 64). So:

- **Title changed, same file:** the new name doesn't conflict, so SQLite tries an INSERT. The slug already exists, so the INSERT fails on the slug constraint. The row keeps the old name.
- **File renamed with the old title still in it** (a `git mv`, then an edit): the new slug arrives with the old name. `ON CONFLICT(name)` moves the old row onto the new slug, so it now holds the new file's slug. The next write, with the new title, then fails as above.

`Rehydrate` (`internal/release/rehydrate.go` line 79) calls the same upsert, so a daemon restart does not fix it.

## Fix Notes

- Conflict on the file's identity: `ON CONFLICT(project_id, slug) DO UPDATE SET name = excluded.name, status = ..., ...`.
- If two files carry the same title, the name constraint now fails instead. Log it, and show a warning that names both files, rather than letting one silently take over the other's row.
- Tests:
  - change the title of an existing release file;
  - `git mv` a release file and then change its title;
  - two files with the same title;
  - rehydrate after each of those.

## Also Seen (may be separate)

- **Invalid release files are skipped silently.** A `goal:` value containing `: ` unquoted (`goal: Desktop app: kaos-pipe as ...`) gives `release handler: skipping invalid release file ... mapping values are not allowed in this context`, at WARN in the daemon log only. The release just doesn't appear. Five of seven kaos-pipe release files were missing for this reason on 20 Dec 2026. Surfacing the parse error in the Releases view, as for invalid artifacts, would have shown it at once.
