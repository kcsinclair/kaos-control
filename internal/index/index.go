// SPDX-License-Identifier: AGPL-3.0-or-later

// Package index manages the SQLite artifact index (a cache; disk is authoritative).
package index

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
)

// Transitioner checks whether a workflow transition is permitted.
// It is satisfied by *workflow.Engine; the interface breaks the otherwise-circular
// index → workflow → index import chain.
// artifactType is the type field of the artifact being transitioned; pass an
// empty string when the type is unknown.
type Transitioner interface {
	CanTransition(from, to string, userRoles []string, artifactType string) bool
}

// schemaVersion gates a full rebuild-from-disk of the artifact cache on startup
// (dropAndRecreate; agent_runs / events / scheduler are excluded and survive).
// Bumped to 6 to force re-evaluation of every artifact after the open-questions
// heading detector became case-insensitive (fix f0d5d17e) — already-indexed,
// unchanged files are otherwise skipped by the mtime/SHA guards, so the fix
// would never reach them (e.g. a draft with "## Open questions" stays unblocked).
// Bumped to 7 to back-fill the new rice_score column for every existing
// artifact — the mtime/SHA guards would otherwise skip unchanged files.
// Bumped to 8 to add the goal/description columns to releases, rebuilt
// from disk rather than an in-place ALTER TABLE (index is a cache).
const schemaVersion = 8

// Index wraps the SQLite database for one project.
type Index struct {
	db          *sql.DB
	projectRoot string
	git         *git.Repo    // optional; used for created-date backfill during scan
	ignore      []string     // glob patterns for files to skip during scan and indexing
	hub         *hub.Hub     // optional; used to broadcast auto-transition events
	wf          Transitioner // optional; used to validate auto-transitions
}

// Option configures an Index at construction time.
type Option func(*Index)

// WithGit supplies an optional git repository used to backfill the created
// date for artifacts that lack a created: frontmatter field.
func WithGit(repo *git.Repo) Option {
	return func(idx *Index) { idx.git = repo }
}

// WithIgnore supplies glob patterns (matched against the base name) for files
// that should be silently skipped during Scan and IndexFile.
func WithIgnore(patterns []string) Option {
	return func(idx *Index) { idx.ignore = patterns }
}

// WithHub supplies the WebSocket hub used to broadcast auto-transition events.
func WithHub(h *hub.Hub) Option {
	return func(idx *Index) { idx.hub = h }
}

// WithWorkflow supplies the workflow engine used to validate auto-transitions.
func WithWorkflow(wf Transitioner) Option {
	return func(idx *Index) { idx.wf = wf }
}

// Open opens (or creates) the SQLite index at dbPath for the given project root.
// The schema is created if missing; if the stored schema version differs, the
// index is dropped and rebuilt from disk. Additional options (e.g. WithGit)
// may be supplied and are applied before the startup scan runs.
func Open(dbPath, projectRoot string, stages []config.Stage, opts ...Option) (*Index, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("creating index dir: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath+"?_journal=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite is single-writer

	idx := &Index{db: db, projectRoot: projectRoot}
	for _, o := range opts {
		o(idx)
	}

	needRebuild, err := idx.checkSchema()
	if err != nil {
		return nil, err
	}
	if needRebuild {
		slog.Info("index schema mismatch or missing — rebuilding from disk", "db", dbPath)
		if err := idx.dropAndRecreate(); err != nil {
			return nil, err
		}
	}
	// agent_runs is not part of the versioned schema so it must be ensured separately.
	if err := idx.ensureAgentRunsTable(); err != nil {
		return nil, fmt.Errorf("ensuring agent_runs table: %w", err)
	}
	// events is not part of the versioned schema so it survives schema rebuilds.
	if err := idx.ensureEventsTable(); err != nil {
		return nil, fmt.Errorf("ensuring events table: %w", err)
	}
	// scheduler_jobs and scheduler_runs are not part of the versioned schema so they
	// survive schema rebuilds.
	if err := idx.ensureSchedulerTables(); err != nil {
		return nil, fmt.Errorf("ensuring scheduler tables: %w", err)
	}
	// Add slug column to releases if missing (migration from pre-B2 schema).
	if err := idx.ensureReleasesSlugColumn(); err != nil {
		slog.Warn("index: releases slug migration failed", "err", err)
	}
	// Purge any release-type rows the artifacts table accumulated before releases
	// became single-cached in the dedicated `releases` table. IndexFile no longer
	// admits them (release-artefacts-9.md DR-4); this clears the historical rows.
	// Idempotent: a no-op once none remain.
	if _, err := idx.db.Exec(`DELETE FROM artifacts WHERE type = 'release'`); err != nil {
		slog.Warn("index: purging stale release artifacts failed", "err", err)
	}
	// Add rel_path column to artifacts if missing (migration from pre-rel_path
	// schema). Existing rows keep '' until their next re-index back-fills it.
	if err := idx.ensureRelPathColumn(); err != nil {
		slog.Warn("index: rel_path migration failed", "err", err)
	}
	// Always scan on startup: the index is a cache and files may have changed
	// while the server was not running (watcher only covers live changes).
	if err := idx.Scan(stages); err != nil {
		return nil, fmt.Errorf("initial scan: %w", err)
	}
	// One-time backfill: rewrite any on-disk artifacts that carry a plain-date
	// created field (YYYY-MM-DD) to full RFC3339 format.
	if err := idx.NormaliseDates(); err != nil {
		slog.Warn("normalise dates failed", "err", err)
	}
	// Prune stale rows whose path escapes the project root (e.g. left over
	// from past firmlink-related Rel computations or a project-path change).
	if err := idx.pruneEscapingPaths(); err != nil {
		slog.Warn("pruning escaping paths failed", "err", err)
	}
	return idx, nil
}

// pruneEscapingPaths removes rows whose path is not a valid artifact path:
// either it escapes the project root ("..", "/", "/../") or it isn't a
// markdown file inside lifecycle/. Such rows can come from past firmlink/Rel
// mismatches or from agent commits before non-artifact filtering was added.
func (idx *Index) pruneEscapingPaths() error {
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	conds := []struct {
		table, column string
	}{
		{"artifacts", "path"},
		{"parse_errors", "path"},
		{"links", "src"},
		{"links", "dst"},
		{"labels_index", "artifact"},
	}
	total := int64(0)
	for _, c := range conds {
		// Drop:
		//   * paths that escape the project root
		//   * any path that isn't lifecycle/**.md
		// SQLite LIKE is case-sensitive by default for these patterns.
		query := fmt.Sprintf(
			`DELETE FROM %s WHERE
				%s LIKE '..%%' OR %s LIKE '/%%' OR %s LIKE '%%/../%%'
				OR %s NOT LIKE 'lifecycle/%%'
				OR %s NOT LIKE '%%.md'`,
			c.table,
			c.column, c.column, c.column,
			c.column,
			c.column,
		)
		res, err := tx.Exec(query)
		if err != nil {
			return fmt.Errorf("prune %s.%s: %w", c.table, c.column, err)
		}
		if n, err := res.RowsAffected(); err == nil {
			total += n
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if total > 0 {
		slog.Info("pruned non-artifact paths from index", "rows", total)
	}
	return nil
}

// Close closes the underlying database connection.
func (idx *Index) Close() error {
	return idx.db.Close()
}

// plainDateInFMRe matches a `created:` YAML line whose value is a bare date
// (YYYY-MM-DD), with or without surrounding quotes. Used by NormaliseDates.
var plainDateInFMRe = regexp.MustCompile(`(?m)^(created:[ \t]*)["']?([0-9]{4}-[0-9]{2}-[0-9]{2})["']?[ \t]*$`)

// NormaliseDates scans all indexed artifacts and rewrites any that have a
// plain-date (YYYY-MM-DD) created field to RFC3339 format (midnight in the
// server's local timezone). Only the `created:` line is changed; all other
// file content is preserved. Called once after the startup Scan.
func (idx *Index) NormaliseDates() error {
	rows, err := idx.db.Query(`SELECT path, frontmatter_json FROM artifacts`)
	if err != nil {
		return err
	}
	defer rows.Close()

	type pending struct {
		path    string
		rfc3339 string
	}
	var toFix []pending

	for rows.Next() {
		var relPath, fmJSON string
		if err := rows.Scan(&relPath, &fmJSON); err != nil {
			return err
		}
		var fm struct {
			Created string `json:"created"`
		}
		if err := json.Unmarshal([]byte(fmJSON), &fm); err != nil || fm.Created == "" {
			continue
		}
		// Skip entries that are already RFC3339.
		if _, err := time.Parse(time.RFC3339, fm.Created); err == nil {
			continue
		}
		t, err := time.Parse("2006-01-02", fm.Created)
		if err != nil {
			continue // unrecognised format — leave as-is
		}
		localMidnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Now().Location())
		toFix = append(toFix, pending{path: relPath, rfc3339: localMidnight.Format(time.RFC3339)})
	}
	if err := rows.Err(); err != nil {
		return err
	}

	fixed := 0
	for _, e := range toFix {
		absPath := filepath.Join(idx.projectRoot, filepath.FromSlash(e.path))
		if err := rewriteCreatedField(absPath, e.rfc3339); err != nil {
			slog.Warn("normalise dates: failed to rewrite file", "path", e.path, "err", err)
			continue
		}
		fixed++
	}
	if fixed > 0 {
		slog.Info("normalised plain-date created fields to RFC3339 on disk", "count", fixed)
	}
	return nil
}

// rewriteCreatedField rewrites the `created:` line in the YAML frontmatter of
// absPath, replacing a plain-date value with the provided RFC3339 string.
// All other file content (including frontmatter field order and the body) is
// preserved unchanged.
func rewriteCreatedField(absPath, rfc3339 string) error {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return err
	}

	// Require an opening frontmatter delimiter.
	if !bytes.HasPrefix(raw, []byte("---\n")) {
		return nil // no frontmatter — skip silently
	}

	// Locate the closing "---" line. It starts with "\n---" after the opening delimiter.
	closingIdx := bytes.Index(raw[4:], []byte("\n---"))
	if closingIdx < 0 {
		return fmt.Errorf("no closing frontmatter delimiter found in %s", absPath)
	}
	closingIdx += 4 // adjust relative-to-raw[4:] offset back to raw

	// Replace the created: line only within the frontmatter block.
	fmBytes := raw[4:closingIdx]
	newFMBytes := plainDateInFMRe.ReplaceAll(fmBytes, []byte(`${1}"`+rfc3339+`"`))
	if bytes.Equal(fmBytes, newFMBytes) {
		return nil // already correct or pattern not found
	}

	var out bytes.Buffer
	out.WriteString("---\n")
	out.Write(newFMBytes)
	out.Write(raw[closingIdx:])
	return atomicWrite(absPath, out.Bytes())
}

// loadStoredMtimes returns a map of project-relative path → stored mtime (Unix seconds)
// for all rows currently in the artifacts table. Used by Scan to skip unchanged files.
func (idx *Index) loadStoredMtimes() (map[string]int64, error) {
	rows, err := idx.db.Query(`SELECT path, mtime FROM artifacts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[string]int64)
	for rows.Next() {
		var path string
		var mtime int64
		if err := rows.Scan(&path, &mtime); err != nil {
			return nil, err
		}
		m[path] = mtime
	}
	return m, rows.Err()
}

// Scan walks the lifecycle/ directories and upserts every .md file it finds.
// Files whose mtime (truncated to seconds) matches the value stored in the index
// are skipped, avoiding redundant disk reads and markdown parses on startup.
func (idx *Index) Scan(stages []config.Stage) error {
	indexed := 0
	skipped := 0
	start := time.Now()

	// Resolve the project root through symlinks once (handles macOS firmlinks),
	// then walk from the resolved path. Every path WalkDir hands us shares the
	// resolved-root prefix, so per-file EvalSymlinks is unnecessary — Rel
	// produces the project-relative path directly. (Removing the per-file
	// EvalSymlinks took startup scan time on a 400-file project from
	// ~29 s to under a second.)
	resolvedRoot, err := filepath.EvalSymlinks(idx.projectRoot)
	if err != nil {
		resolvedRoot = filepath.Clean(idx.projectRoot)
	}
	resolvedLifecycle := filepath.Join(resolvedRoot, "lifecycle")

	// Bulk-load stored mtimes so we can skip unchanged files without per-file DB queries.
	storedMtimes, err := idx.loadStoredMtimes()
	if err != nil {
		slog.Warn("could not load stored mtimes; will re-index all files", "err", err)
		storedMtimes = map[string]int64{}
	}

	walkStageDir := func(dir string) error {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return nil
		}
		return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || !strings.HasSuffix(path, ".md") {
				return nil
			}
			if config.ShouldIgnore(path, idx.ignore) {
				return nil
			}
			// d.Info() reuses the DirEntry's cached stat — no extra syscall.
			info, statErr := d.Info()
			if statErr != nil {
				slog.Warn("stat error during scan", "path", path, "err", statErr)
				return nil
			}
			// `path` is already under resolvedRoot because we walked from
			// resolvedLifecycle; no per-file symlink resolution required.
			relPath, rerr := filepath.Rel(resolvedRoot, path)
			if rerr == nil {
				relPath = filepath.ToSlash(relPath)
				if stored, ok := storedMtimes[relPath]; ok && stored == info.ModTime().Unix() {
					skipped++
					return nil
				}
			}
			if err := idx.IndexFile(path); err != nil {
				slog.Warn("index file error", "path", path, "err", err)
			}
			indexed++
			return nil
		})
	}

	for _, stage := range stages {
		if err := walkStageDir(filepath.Join(resolvedLifecycle, stage.Dir)); err != nil {
			return fmt.Errorf("walking stage %s: %w", stage.Name, err)
		}
	}

	// lifecycle/architecture/ is the standing catalog + project-own reference
	// zone (see artifact.IsArchitecturePath) — it is not a lineage stage, so it
	// is never listed in config.Project.Stages, but its artefacts must still be
	// discovered on startup the same way the watcher already picks them up live
	// (the watcher recurses the whole lifecycle/ tree, unscoped by stage).
	if err := walkStageDir(filepath.Join(resolvedLifecycle, "architecture")); err != nil {
		return fmt.Errorf("walking architecture zone: %w", err)
	}

	// lifecycle/features/ is likewise a standing-reference zone (shipped-capability
	// records, see artifact.IsFeaturePath) — not a lineage stage, so scan it
	// explicitly the same way. Unlike the architecture zone, features are meant
	// to be browsed in the list/board, not hidden.
	if err := walkStageDir(filepath.Join(resolvedLifecycle, "features")); err != nil {
		return fmt.Errorf("walking features zone: %w", err)
	}

	slog.Info("scan complete",
		"indexed", indexed,
		"skipped", skipped,
		"files", indexed+skipped,
		"duration", time.Since(start).Round(time.Millisecond).String(),
	)
	return nil
}

// IndexFile reads, parses, and upserts one file into the index.
// Computes relPath against the symlink-resolved project root so firmlinks
// (e.g. macOS /Users → /System/Volumes/Data/Users) don't produce `..` paths.
func (idx *Index) IndexFile(absPath string) error {
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return err
	}

	// Resolve both sides through EvalSymlinks so the prefix matches.
	resolvedRoot, err := filepath.EvalSymlinks(idx.projectRoot)
	if err != nil {
		resolvedRoot = filepath.Clean(idx.projectRoot)
	}
	resolvedFile, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		resolvedFile = filepath.Clean(absPath)
	}

	relPath, err := filepath.Rel(resolvedRoot, resolvedFile)
	if err != nil {
		return err
	}
	relPath = filepath.ToSlash(relPath)

	if relPath == ".." || strings.HasPrefix(relPath, "../") || filepath.IsAbs(relPath) {
		return fmt.Errorf("refusing to index file outside project root: %s", absPath)
	}
	// Only `.md` files inside lifecycle/ are artifacts. Code files committed
	// by developer agents must not end up in the artifact index.
	if !strings.HasPrefix(relPath, "lifecycle/") || !strings.HasSuffix(relPath, ".md") {
		return fmt.Errorf("refusing to index non-artifact path: %s", relPath)
	}
	// Defence-in-depth: reject ignored files even when called directly from an
	// HTTP handler, bypassing the Scan and watcher pre-filters.
	if config.ShouldIgnore(absPath, idx.ignore) {
		return fmt.Errorf("refusing to index ignored file: %s", relPath)
	}

	a := artifact.Parse(raw, relPath, info.ModTime())

	if a.NoFrontmatter {
		slog.Info("skipping file — no frontmatter detected", "path", relPath)
		return nil
	}

	// Release files are cached exclusively in the dedicated `releases` table
	// (release.Store), which is disk-authoritative and rebuilt via the release
	// watcher/rehydrate path. They must NOT also live in the generic artifacts
	// table — that was a second, uncoordinated cache of the same files. Skipping
	// here covers every entry point (startup scan, watcher, API writes) because
	// they all funnel through IndexFile. See requirements/release-artefacts-9.md
	// (DR-4). Stale rows from before this change are purged in ensureSchema.
	if a.FM.Type == "release" {
		return nil
	}

	// SHA-256 guard (Milestone 4): if the stored hash matches the incoming
	// content, the file has not meaningfully changed — skip Upsert and
	// applyOpenQuestionTransition to prevent circular re-index loops caused
	// by atomicWrite inside applyOpenQuestionTransition triggering the watcher.
	// The same query also fetches stored `created` so we can avoid a slow
	// git-history walk in FirstCommitDate when the value has already been
	// computed on a prior index — git-log iteration on a 1500-commit repo
	// was the dominant cost (~4 s per file) of the M2 startup scan.
	var storedHash []byte
	var storedCreated int64
	var storedStatus string
	if err := idx.db.QueryRow(
		`SELECT body_sha256, created, status FROM artifacts WHERE path = ?`, relPath,
	).Scan(&storedHash, &storedCreated, &storedStatus); err == nil {
		// Skip re-index only when the content is unchanged AND the indexed
		// status already matches the file. The hash alone is NOT a safe proxy
		// for "the row is current": if the indexed status ever drifts from the
		// file (observed from a concurrent-write / external-sync race), a
		// content-hash-only guard would lock the stale status in forever, since
		// the file's hash keeps matching. Comparing status lets the next index
		// (a transition, watcher event, or startup scan) self-heal the row.
		if bytes.Equal(storedHash, a.SHA256[:]) && storedStatus == a.FM.Status {
			return nil
		}
	}

	// Backfill CreatedAt for artifacts that lack a created: frontmatter field.
	// Order of preference:
	//   1. Reuse the value stored in the index from a prior scan (free).
	//   2. Filesystem mtime (last-resort fallback).
	// We deliberately do NOT walk git history here: on a fresh index that
	// path is O(files × commits) and made startup hang for tens of minutes
	// on repos of a few hundred artefacts with a few thousand commits. The
	// `kaos-control backfill-created` subcommand offers an explicit,
	// instant alternative using filesystem birth time for the legacy case
	// where on-disk artefacts lack a `created:` frontmatter field.
	if a.FM.Created == "" {
		if storedCreated != 0 {
			a.CreatedAt = time.Unix(storedCreated, 0)
		}
		if a.CreatedAt.IsZero() {
			a.CreatedAt = info.ModTime()
		}
	}

	if err := idx.Upsert(a); err != nil {
		return err
	}

	// Auto-transition on open questions (Milestone 3): fires on every
	// successful Upsert, covering watcher events, API writes, and startup scan.
	if idx.hub != nil && idx.wf != nil {
		if err := idx.applyOpenQuestionTransition(a, absPath); err != nil {
			slog.Warn("auto-transition failed", "path", absPath, "err", err)
		}
	}
	return nil
}

// DeletePath removes an artifact and its links by project-relative path.
func (idx *Index) DeletePath(relPath string) error {
	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`DELETE FROM artifacts WHERE path = ?`, relPath); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM links WHERE src = ?`, relPath); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM labels_index WHERE artifact = ?`, relPath); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM parse_errors WHERE path = ?`, relPath); err != nil {
		return err
	}
	return tx.Commit()
}

// Upsert inserts or replaces one artifact and its links in the index.
func (idx *Index) Upsert(a *artifact.Artifact) error {
	fmJSON, err := json.Marshal(a.FM)
	if err != nil {
		return fmt.Errorf("marshalling frontmatter: %w", err)
	}

	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	// Parse the created timestamp from frontmatter if present.
	var createdUnix int64
	if a.FM.Created != "" {
		if t, err := time.Parse(time.RFC3339, a.FM.Created); err == nil {
			createdUnix = t.Unix()
		} else if t, err := time.Parse("2006-01-02", a.FM.Created); err == nil {
			// Plain date (no timezone): treat as midnight in the server's local timezone.
			localMidnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Now().Location())
			createdUnix = localMidnight.Unix()
			slog.Warn("artifact has plain-date created field; normalising to RFC3339 for index",
				"path", a.Path, "created", a.FM.Created)
		}
	}
	if createdUnix == 0 && !a.CreatedAt.IsZero() {
		createdUnix = a.CreatedAt.Unix()
	}

	var riceScore any
	if score, ok := artifact.RiceScore(a.FM); ok {
		riceScore = score
	}

	_, err = tx.Exec(`
		INSERT OR REPLACE INTO artifacts
			(path, slug, lineage, idx, stage, type, status, title, priority, frontmatter_json, body_sha256, mtime, created, has_open_questions, rel_path, rice_score)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.Path, a.Slug, a.FM.Lineage, a.Index, a.Stage,
		a.FM.Type, a.FM.Status, a.FM.Title, a.FM.Priority,
		string(fmJSON), a.SHA256[:], a.Mtime.Unix(), createdUnix,
		artifact.HasOpenQuestions(a.Body), a.RelPath, riceScore,
	)
	if err != nil {
		return fmt.Errorf("upserting artifact: %w", err)
	}

	// Replace links for this source.
	if _, err := tx.Exec(`DELETE FROM links WHERE src = ?`, a.Path); err != nil {
		return err
	}
	for _, l := range a.Links {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO links (src, dst, kind, source) VALUES (?,?,?,?)`,
			l.From, l.To, l.Kind, l.Source,
		); err != nil {
			return err
		}
	}

	// Replace labels for this artifact.
	if _, err := tx.Exec(`DELETE FROM labels_index WHERE artifact = ?`, a.Path); err != nil {
		return err
	}
	for _, lbl := range a.FM.Labels {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO labels_index (label, artifact) VALUES (?,?)`,
			lbl, a.Path,
		); err != nil {
			return err
		}
	}

	// Clear and re-add parse errors.
	if _, err := tx.Exec(`DELETE FROM parse_errors WHERE path = ?`, a.Path); err != nil {
		return err
	}
	for _, msg := range a.ParseErrs {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO parse_errors (path, message, created_at) VALUES (?,?,?)`,
			a.Path, msg, time.Now().Unix(),
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// ----- query types -----

// Filter holds list/graph query parameters.
type Filter struct {
	Stage    string
	Status   string
	Label    string
	Lineage  string
	Type     string
	Priority string
	Q        string // free-text substring match across title, slug, lineage, type, status
	// Release filters to artifacts whose frontmatter release field equals this value.
	// The special value "__unassigned__" matches artifacts with a null or empty release field.
	Release string
	// Sort specifies the desired sort order as "<column>:<direction>".
	// Supported columns: created, mtime, title, status, type, lineage, rice.
	// Direction must be "asc" or "desc". Invalid values fall back to the default order.
	Sort      string
	Limit     int
	Offset    int
	Unlimited bool // when true, no LIMIT is applied (returns all matching rows)
	// AwaitingAnswers, when true, restricts the result to artifacts that are
	// blocked with a non-empty "## Open Questions" section, regardless of
	// the Status field above.
	AwaitingAnswers bool
}

func (f *Filter) withDefaults() Filter {
	out := *f
	if out.Unlimited {
		return out
	}
	if out.Limit <= 0 {
		out.Limit = 50
	}
	if out.Limit > 500 {
		out.Limit = 500
	}
	return out
}

// MilestoneProgressSummary is a lightweight projection of the latest terminal
// agent run's milestone progress for an artifact, overlaid onto ArtifactRow
// responses for Kanban cards and artifact views.
type MilestoneProgressSummary struct {
	LastRunID           string   `json:"last_run_id"`
	AgentName           string   `json:"agent_name"`
	CompletionStatus    string   `json:"completion_status"`
	MilestonesTotal     int      `json:"milestones_total"`
	MilestonesCompleted []string `json:"milestones_completed"`
	MilestonesRemaining []string `json:"milestones_remaining"`
	MilestonesManual    []string `json:"milestones_manual,omitempty"`
	AutoContinueCount   int      `json:"auto_continue_count"`
}

// ArtifactRow is a lightweight summary row returned from list/graph queries.
type ArtifactRow struct {
	Path              string                    `json:"path"`
	RelPath           string                    `json:"rel_path"`
	Slug              string                    `json:"slug"`
	Lineage           string                    `json:"lineage"`
	Index             int                       `json:"index"`
	Stage             string                    `json:"stage"`
	Type              string                    `json:"type"`
	Status            string                    `json:"status"`
	Title             string                    `json:"title"`
	Assignees         []artifact.Assignee       `json:"assignees,omitempty"`
	FM                artifact.Frontmatter      `json:"frontmatter"`
	Mtime             time.Time                 `json:"mtime"`
	Created           time.Time                 `json:"created"`
	AgentRunCount     int                       `json:"agent_run_count"`
	ActiveAgentStatus string                    `json:"active_agent_status,omitempty"`
	RiceScore         *float64                  `json:"rice_score,omitempty"`
	MilestoneProgress *MilestoneProgressSummary `json:"milestone_progress,omitempty"`
}

// List returns a filtered, paginated list of artifacts and the total matching count.
// When f.Unlimited is true all matching rows are returned regardless of Limit/Offset.
func (idx *Index) List(f Filter) ([]*ArtifactRow, int, error) {
	f = f.withDefaults()
	where, args := buildWhere(f)

	var total int
	row := idx.db.QueryRow("SELECT COUNT(*) FROM artifacts"+where, args...)
	if err := row.Scan(&total); err != nil {
		return nil, 0, err
	}

	const sel = `SELECT path, slug, lineage, idx, stage, type, status, title, frontmatter_json, mtime, created, rel_path, rice_score
		 FROM artifacts`
	orderBy := buildOrderBy(f)
	var rows *sql.Rows
	var err error
	if f.Unlimited {
		rows, err = idx.db.Query(sel+where+orderBy, args...)
	} else {
		rows, err = idx.db.Query(sel+where+orderBy+` LIMIT ? OFFSET ?`,
			append(args, f.Limit, f.Offset)...)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	// scanRows returns len(out) as the count, but for paginated queries that
	// is the *page* size, not the total matching the filter. Discard scanRows's
	// count and return the COUNT(*) total computed above so callers receive
	// the unfiltered match count for pagination UIs.
	items, _, scanErr := scanRows(rows)
	return items, total, scanErr
}

// Count returns the number of artifacts matching the given filter.
// It runs the same WHERE logic as List but skips pagination and row scanning,
// making it suitable for lightweight badge-count queries.
func (idx *Index) Count(f Filter) (int, error) {
	where, args := buildWhere(f)
	var count int
	if err := idx.db.QueryRow("SELECT COUNT(*) FROM artifacts"+where, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// Get returns a single artifact by project-relative path, or nil if not found.
func (idx *Index) Get(relPath string) (*ArtifactRow, error) {
	rows, err := idx.db.Query(
		`SELECT path, slug, lineage, idx, stage, type, status, title, frontmatter_json, mtime, created, rel_path, rice_score
		 FROM artifacts WHERE path = ?`, relPath,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, _, err := scanRows(rows)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return items[0], nil
}

// ----- graph -----

// GraphNode is a single node in the visualisation graph.
type GraphNode struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Type      string     `json:"type"`
	Status    string     `json:"status"`
	Stage     string     `json:"stage"`
	Lineage   string     `json:"lineage"`
	Slug      string     `json:"slug"`
	Index     int        `json:"index"`
	Priority  string     `json:"priority,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Labels    []string   `json:"labels"`
	StartDate *time.Time `json:"start_date,omitempty"`
	EndDate   *time.Time `json:"end_date,omitempty"`
	Synthetic bool       `json:"synthetic,omitempty"`
}

// GraphEdge is a directed relationship between two nodes.
type GraphEdge struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
	Label  string `json:"label,omitempty"`
}

// GraphData is the full graph payload ready for 3d-force-graph / Cytoscape.
type GraphData struct {
	Nodes []*GraphNode `json:"nodes"`
	Edges []*GraphEdge `json:"edges"`
}

// Graph returns all nodes and edges, optionally filtered.
func (idx *Index) Graph(f Filter) (*GraphData, error) {
	where, args := buildWhere(f)
	rows, err := idx.db.Query(
		`SELECT path, slug, lineage, idx, stage, type, status, title, priority, frontmatter_json FROM artifacts`+where+
			` ORDER BY lineage, idx`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	nodeSet := map[string]bool{}
	var nodes []*GraphNode
	for rows.Next() {
		n := &GraphNode{}
		var fmJSON string
		if err := rows.Scan(&n.ID, &n.Slug, &n.Lineage, &n.Index, &n.Stage, &n.Type, &n.Status, &n.Title, &n.Priority, &fmJSON); err != nil {
			return nil, err
		}
		// Pull summary out of the frontmatter blob (no dedicated column) so the
		// graph tooltip can show it.
		if fmJSON != "" {
			var fm struct {
				Summary string `json:"summary"`
			}
			if json.Unmarshal([]byte(fmJSON), &fm) == nil {
				n.Summary = fm.Summary
			}
		}
		nodes = append(nodes, n)
		nodeSet[n.ID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := idx.populateLabels(nodes); err != nil {
		return nil, err
	}

	// Edges: only include edges where both endpoints are in the node set.
	// If a filter is applied, some targets may be outside the visible set.
	linkRows, err := idx.db.Query(`SELECT src, dst, kind FROM links`)
	if err != nil {
		return nil, err
	}
	defer linkRows.Close()

	var edges []*GraphEdge
	for linkRows.Next() {
		e := &GraphEdge{}
		if err := linkRows.Scan(&e.Source, &e.Target, &e.Kind); err != nil {
			return nil, err
		}
		if !nodeSet[e.Source] && !nodeSet[e.Target] {
			continue
		}
		edges = append(edges, e)
	}
	if err := linkRows.Err(); err != nil {
		return nil, err
	}

	return &GraphData{Nodes: nodes, Edges: edges}, nil
}

// populateLabels fills each node's Labels from labels_index, in place.
// Nodes with no matching rows get an empty (non-nil) slice.
func (idx *Index) populateLabels(nodes []*GraphNode) error {
	if len(nodes) == 0 {
		return nil
	}
	labelMap := map[string][]string{}
	placeholders := make([]string, len(nodes))
	labelArgs := make([]any, len(nodes))
	for i, n := range nodes {
		placeholders[i] = "?"
		labelArgs[i] = n.ID
	}
	lq := `SELECT artifact, label FROM labels_index WHERE artifact IN (` +
		strings.Join(placeholders, ",") + `) ORDER BY artifact, label`
	lrows, err := idx.db.Query(lq, labelArgs...)
	if err != nil {
		return err
	}
	defer lrows.Close()
	for lrows.Next() {
		var art, lbl string
		if err := lrows.Scan(&art, &lbl); err != nil {
			return err
		}
		labelMap[art] = append(labelMap[art], lbl)
	}
	if err := lrows.Err(); err != nil {
		return err
	}
	for _, n := range nodes {
		if lbls, ok := labelMap[n.ID]; ok {
			n.Labels = lbls
		} else {
			n.Labels = []string{}
		}
	}
	return nil
}

// ArchMapData is the derived read model for the architecture relationship
// map: nodes are the type: architecture catalog artifacts, edges are the
// architecture↔architecture links among them (typed when the source artifact
// carries evolves_into/alternative_to/composed_with, otherwise generic
// "related"). See lifecycle/backend-plans/architecture-relationship-map-3-be.md.
type ArchMapData struct {
	Nodes []*GraphNode `json:"nodes"`
	Edges []*GraphEdge `json:"edges"`
}

// archRelationshipLabels maps the typed architecture-relationship edge kinds
// to the human-readable label surfaced on the edge.
var archRelationshipLabels = map[string]string{
	artifact.EdgeKindEvolvesInto:   "evolves into",
	artifact.EdgeKindAlternativeTo: "alternative to",
	artifact.EdgeKindComposedWith:  "composed with",
}

// archPairKey returns an order-independent key for the unordered {a, b} pair,
// used to de-duplicate multiple links between the same two architectures.
func archPairKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return a + "\x00" + b
}

// ArchitectureMap returns the derived relationship-map payload: one node per
// type: architecture artifact, and one edge per pair of architectures linked
// by a wiki body-link, related_to, or a typed relationship field. A pair
// linked by more than one of these collapses to a single edge; a typed kind
// wins over the generic "related" classification. Links that do not resolve
// to two architecture nodes are dropped, never rendered as dangling nodes
// (NFR-5). When stackFor names a known architecture node, its related_to
// tech-stack targets are added as nodes plus the connecting related_to edges
// (FR-8); an empty or unrecognised stackFor yields the base map, no error.
func (idx *Index) ArchitectureMap(stackFor string) (*ArchMapData, error) {
	rows, err := idx.db.Query(
		`SELECT path, slug, lineage, idx, stage, type, status, title, priority
		 FROM artifacts WHERE type = 'architecture' ORDER BY lineage, idx`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	archIDs := map[string]bool{}
	var nodes []*GraphNode
	for rows.Next() {
		n := &GraphNode{}
		if err := rows.Scan(&n.ID, &n.Slug, &n.Lineage, &n.Index, &n.Stage, &n.Type, &n.Status, &n.Title, &n.Priority); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
		archIDs[n.ID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := idx.populateLabels(nodes); err != nil {
		return nil, err
	}

	linkRows, err := idx.db.Query(`SELECT src, dst, kind FROM links`)
	if err != nil {
		return nil, err
	}
	defer linkRows.Close()

	type pairEdge struct {
		edge  *GraphEdge
		typed bool
	}
	pairs := map[string]pairEdge{}
	var pairOrder []string
	for linkRows.Next() {
		var src, dst, kind string
		if err := linkRows.Scan(&src, &dst, &kind); err != nil {
			return nil, err
		}
		if !archIDs[src] || !archIDs[dst] {
			continue
		}

		var candidate *GraphEdge
		typed := false
		if label, ok := archRelationshipLabels[kind]; ok {
			candidate = &GraphEdge{Source: src, Target: dst, Kind: kind, Label: label}
			typed = true
		} else if kind == artifact.EdgeKindWiki || kind == artifact.EdgeKindRelatedTo {
			candidate = &GraphEdge{Source: src, Target: dst, Kind: "related"}
		} else {
			continue // not an architecture-relationship kind (e.g. parent, depends_on)
		}

		key := archPairKey(src, dst)
		existing, seen := pairs[key]
		switch {
		case !seen:
			pairs[key] = pairEdge{edge: candidate, typed: typed}
			pairOrder = append(pairOrder, key)
		case typed && !existing.typed:
			pairs[key] = pairEdge{edge: candidate, typed: true} // typed wins over generic
		}
	}
	if err := linkRows.Err(); err != nil {
		return nil, err
	}

	edges := make([]*GraphEdge, 0, len(pairOrder))
	for _, key := range pairOrder {
		edges = append(edges, pairs[key].edge)
	}

	if stackFor != "" && archIDs[stackFor] {
		stackRows, err := idx.db.Query(
			`SELECT a.path, a.slug, a.lineage, a.idx, a.stage, a.type, a.status, a.title, a.priority
			 FROM links l JOIN artifacts a ON a.path = l.dst
			 WHERE l.src = ? AND l.kind = ? AND a.type = 'tech-stack'`,
			stackFor, artifact.EdgeKindRelatedTo,
		)
		if err != nil {
			return nil, err
		}
		defer stackRows.Close()

		var stackNodes []*GraphNode
		for stackRows.Next() {
			n := &GraphNode{}
			if err := stackRows.Scan(&n.ID, &n.Slug, &n.Lineage, &n.Index, &n.Stage, &n.Type, &n.Status, &n.Title, &n.Priority); err != nil {
				return nil, err
			}
			stackNodes = append(stackNodes, n)
		}
		if err := stackRows.Err(); err != nil {
			return nil, err
		}
		if err := idx.populateLabels(stackNodes); err != nil {
			return nil, err
		}
		nodes = append(nodes, stackNodes...)
		for _, n := range stackNodes {
			edges = append(edges, &GraphEdge{Source: stackFor, Target: n.ID, Kind: artifact.EdgeKindRelatedTo})
		}
	}

	return &ArchMapData{Nodes: nodes, Edges: edges}, nil
}

// Labels returns all distinct label values across the project.
func (idx *Index) Labels() ([]string, error) {
	rows, err := idx.db.Query(`SELECT DISTINCT label FROM labels_index ORDER BY label`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var labels []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		labels = append(labels, l)
	}
	return labels, rows.Err()
}

// Priorities returns all distinct non-empty priority values across the project.
func (idx *Index) Priorities() ([]string, error) {
	rows, err := idx.db.Query(
		`SELECT DISTINCT priority FROM artifacts WHERE priority != '' ORDER BY priority`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LineageSummary is a summary of one lineage group.
type LineageSummary struct {
	Lineage  string         `json:"lineage"`
	Members  []string       `json:"members"`  // artifact paths
	Statuses map[string]int `json:"statuses"` // status → count
}

// Lineages returns a summary of each lineage group.
func (idx *Index) Lineages() ([]*LineageSummary, error) {
	rows, err := idx.db.Query(
		`SELECT lineage, path, status FROM artifacts ORDER BY lineage, idx`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byLineage := map[string]*LineageSummary{}
	var order []string
	for rows.Next() {
		var lineage, path, status string
		if err := rows.Scan(&lineage, &path, &status); err != nil {
			return nil, err
		}
		s, ok := byLineage[lineage]
		if !ok {
			s = &LineageSummary{Lineage: lineage, Statuses: map[string]int{}}
			byLineage[lineage] = s
			order = append(order, lineage)
		}
		s.Members = append(s.Members, path)
		s.Statuses[status]++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	result := make([]*LineageSummary, 0, len(order))
	for _, l := range order {
		result = append(result, byLineage[l])
	}
	return result, nil
}

// NextIndexForLineage returns the next monotonic index to use when creating a new
// artifact for lineage. Returns 0 if the lineage has no artifacts yet (originating
// file), 2 if only the originating file exists, or max+1 otherwise.
func (idx *Index) NextIndexForLineage(lineage string) (int, error) {
	var maxIdx sql.NullInt64
	err := idx.db.QueryRow(`SELECT MAX(idx) FROM artifacts WHERE lineage = ?`, lineage).Scan(&maxIdx)
	if err != nil {
		return 0, err
	}
	if !maxIdx.Valid {
		return 0, nil // no artifacts for this lineage yet → originating file
	}
	if maxIdx.Int64 == 0 {
		return 2, nil // only the originating file exists → next is -2
	}
	return int(maxIdx.Int64) + 1, nil
}

// InboundLinks returns the distinct source paths of all links pointing at dstPath.
func (idx *Index) InboundLinks(dstPath string) ([]string, error) {
	rows, err := idx.db.Query(`SELECT DISTINCT src FROM links WHERE dst = ?`, dstPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var srcs []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		srcs = append(srcs, s)
	}
	return srcs, rows.Err()
}

// ListByLineage returns all artifacts for the given lineage slug.
// When slug is empty, all artifacts across every lineage are returned.
// Results are ordered by lineage, index, then path — matching the List ordering.
func (idx *Index) ListByLineage(slug string) ([]*ArtifactRow, error) {
	rows, _, err := idx.List(Filter{Lineage: slug, Unlimited: true})
	return rows, err
}

// ListAllGroupedByLineage returns all artifacts grouped by their lineage slug.
// It is equivalent to calling ListByLineage("") and partitioning the result.
func (idx *Index) ListAllGroupedByLineage() (map[string][]*ArtifactRow, error) {
	all, err := idx.ListByLineage("")
	if err != nil {
		return nil, err
	}
	grouped := make(map[string][]*ArtifactRow, len(all))
	for _, r := range all {
		grouped[r.Lineage] = append(grouped[r.Lineage], r)
	}
	return grouped, nil
}

// AgentRunCountsByTargetPath returns a map of target_path → total run count
// across all statuses. A single GROUP BY query is used; callers treat a
// missing key as 0.
func (idx *Index) AgentRunCountsByTargetPath() (map[string]int, error) {
	rows, err := idx.db.Query(
		`SELECT target_path, COUNT(*) FROM agent_runs
		 WHERE target_path IS NOT NULL AND target_path != ''
		 GROUP BY target_path`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var path string
		var count int
		if err := rows.Scan(&path, &count); err != nil {
			return nil, err
		}
		out[path] = count
	}
	return out, rows.Err()
}

// ActiveAgentStatusByTargetPath returns a map of target_path → active status.
// The value is "running" if any run for that path has status=running,
// "queued" if any run is queued and none are running, or absent otherwise.
func (idx *Index) ActiveAgentStatusByTargetPath() (map[string]string, error) {
	rows, err := idx.db.Query(
		`SELECT target_path,
		        MAX(CASE WHEN status = 'running' THEN 2
		                 WHEN status = 'queued'  THEN 1
		                 ELSE 0 END) AS priority
		 FROM agent_runs
		 WHERE target_path IS NOT NULL AND target_path != ''
		   AND status IN ('running', 'queued')
		 GROUP BY target_path`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var path string
		var priority int
		if err := rows.Scan(&path, &priority); err != nil {
			return nil, err
		}
		switch priority {
		case 2:
			out[path] = "running"
		case 1:
			out[path] = "queued"
		}
	}
	return out, rows.Err()
}

// ----- agent runs -----

// ErrLocked is returned when a lineage lock is already held.
var ErrLocked = fmt.Errorf("lineage already locked")

// MilestoneReport records a single in-run progress report submitted via
// report_progress (mcp-interface FR-21).
type MilestoneReport struct {
	Milestone string `json:"milestone"`
	Next      string `json:"next,omitempty"`
	Note      string `json:"note,omitempty"`
	Timestamp string `json:"timestamp"`
}

// AgentRunRow is a record in the agent_runs table.
type AgentRunRow struct {
	RunID             string     `json:"run_id"`
	AgentName         string     `json:"agent_name"`
	Role              string     `json:"role"`
	TargetPath        string     `json:"target_path"`
	StartedAt         time.Time  `json:"started_at"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	Status            string     `json:"status"` // running|done|failed|killed
	ExitCode          *int       `json:"exit_code,omitempty"`
	StderrTail        string     `json:"stderr_tail"`
	ArtifactsProduced []string   `json:"artifacts_produced"`
	// DeniedToolCalls holds any tool calls that were denied by the permission
	// policy during a claude-mediated run (FR21). Empty for other drivers.
	DeniedToolCalls []map[string]any `json:"denied_tool_calls,omitempty"`

	// Driver is the agent driver id (e.g. "claude-code-cli", "gemini-cli",
	// "openai-compatible") used for this run. Written once at run-start and
	// immutable thereafter. Empty for legacy rows that predate this column.
	Driver string `json:"driver"`
	// Provider is the non-secret provider name (e.g. "gemini-cloud") when the
	// driver resolves one; empty for CLI drivers with no provider concept.
	// Written once at run-start and immutable thereafter.
	Provider string `json:"provider"`

	// Analytics metrics — populated on run finish when the driver emits a
	// type:result line. All nullable so legacy rows remain valid.
	Model               *string  `json:"model,omitempty"`
	TotalCostUSD        *float64 `json:"total_cost_usd,omitempty"`
	DurationApiMs       *int64   `json:"duration_api_ms,omitempty"`
	NumTurns            *int64   `json:"num_turns,omitempty"`
	InputTokens         *int64   `json:"input_tokens,omitempty"`
	CacheCreationTokens *int64   `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens     *int64   `json:"cache_read_tokens,omitempty"`
	OutputTokens        *int64   `json:"output_tokens,omitempty"`
	TtftMs              *int64   `json:"ttft_ms,omitempty"`
	// MetricsAvailable is 1 when a parsed type:result line populated the
	// cost/token columns; 0 otherwise (Ollama, missing log, etc.).
	MetricsAvailable int `json:"metrics_available"`

	// FailureReason is a structured error-taxonomy code (e.g.
	// "model_not_found", "endpoint_unreachable") set when a run fails for a
	// classifiable reason. Nil when the run succeeded or the failure wasn't
	// classified (local-model-operability FR-2/FR-3).
	FailureReason *string `json:"failure_reason,omitempty"`
	// Remediation is an ordered list of human-readable steps to resolve
	// FailureReason. Empty when FailureReason is unset.
	Remediation []string `json:"remediation,omitempty"`
	// ErrorDetails holds structured, secret-masked context about the
	// failure (e.g. the classified error message, a stderr excerpt).
	// Empty when FailureReason is unset (local-model-operability FR-3).
	ErrorDetails map[string]any `json:"error_details,omitempty"`

	// Milestone & definition-of-done tracking (mcp-interface BE-1 /
	// agent-definition-of-done). All nullable so legacy rows remain valid.
	CompletionStatus    *string           `json:"completion_status,omitempty"`
	MilestonesTotal     *int              `json:"milestones_total,omitempty"`
	MilestonesCompleted []string          `json:"milestones_completed,omitempty"`
	MilestonesRemaining []string          `json:"milestones_remaining,omitempty"`
	MilestonesManual    []string          `json:"milestones_manual,omitempty"`
	AutoContinueCount   int               `json:"auto_continue_count"`
	MilestoneReports    []MilestoneReport `json:"milestone_reports,omitempty"`
}

// LockRow is a record in the lineage_locks table.
type LockRow struct {
	Lineage       string    `json:"lineage"`
	Holder        string    `json:"holder"`
	Kind          string    `json:"kind"` // editor|agent
	AcquiredAt    time.Time `json:"acquired_at"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
}

// InsertAgentRun inserts a new agent run record with status=running.
func (idx *Index) InsertAgentRun(r *AgentRunRow) error {
	produced, _ := json.Marshal(r.ArtifactsProduced)
	denied, _ := json.Marshal(r.DeniedToolCalls)
	_, err := idx.db.Exec(
		`INSERT INTO agent_runs (run_id, agent_name, role, target_path, started_at, status, stderr_tail, artifacts_produced_json, denied_tool_calls_json, driver, provider, auto_continue_count)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RunID, r.AgentName, r.Role, r.TargetPath,
		r.StartedAt.Unix(), r.Status, r.StderrTail, string(produced), string(denied), r.Driver, r.Provider, r.AutoContinueCount,
	)
	return err
}

// UpdateAgentRun updates the mutable fields of an existing run record.
// Milestone/completion fields are preserved when nil on r so live
// RecordRunMilestone writes are not overwritten when a run completes.
func (idx *Index) UpdateAgentRun(r *AgentRunRow) error {
	produced, _ := json.Marshal(r.ArtifactsProduced)
	denied, _ := json.Marshal(r.DeniedToolCalls)
	var finishedAt *int64
	if r.FinishedAt != nil {
		v := r.FinishedAt.Unix()
		finishedAt = &v
	}
	var remediation, errorDetails string
	if len(r.Remediation) > 0 {
		b, _ := json.Marshal(r.Remediation)
		remediation = string(b)
	}
	if len(r.ErrorDetails) > 0 {
		b, _ := json.Marshal(r.ErrorDetails)
		errorDetails = string(b)
	}
	var milestonesCompleted, milestonesRemaining, milestonesManual, milestoneReports string
	if r.MilestonesCompleted != nil {
		b, _ := json.Marshal(r.MilestonesCompleted)
		milestonesCompleted = string(b)
	}
	if r.MilestonesRemaining != nil {
		b, _ := json.Marshal(r.MilestonesRemaining)
		milestonesRemaining = string(b)
	}
	if r.MilestonesManual != nil {
		b, _ := json.Marshal(r.MilestonesManual)
		milestonesManual = string(b)
	}
	if r.MilestoneReports != nil {
		b, _ := json.Marshal(r.MilestoneReports)
		milestoneReports = string(b)
	}
	_, err := idx.db.Exec(
		`UPDATE agent_runs SET status=?, finished_at=?, exit_code=?, stderr_tail=?, artifacts_produced_json=?, denied_tool_calls_json=?, failure_reason=?, remediation_json=NULLIF(?, ''), error_details_json=NULLIF(?, ''),
		        completion_status=COALESCE(?, completion_status),
		        milestones_total=COALESCE(?, milestones_total),
		        milestones_completed=COALESCE(NULLIF(?, ''), milestones_completed),
		        milestones_remaining=COALESCE(NULLIF(?, ''), milestones_remaining),
		        milestones_manual=COALESCE(NULLIF(?, ''), milestones_manual),
		        auto_continue_count=CASE WHEN ? > 0 THEN ? ELSE COALESCE(auto_continue_count, 0) END,
		        milestone_reports_json=COALESCE(NULLIF(?, ''), milestone_reports_json)
		 WHERE run_id=?`,
		r.Status, finishedAt, r.ExitCode, r.StderrTail, string(produced), string(denied), r.FailureReason, remediation, errorDetails,
		r.CompletionStatus, r.MilestonesTotal, milestonesCompleted, milestonesRemaining, milestonesManual, r.AutoContinueCount, r.AutoContinueCount, milestoneReports, r.RunID,
	)
	return err
}

// RecordRunMilestone atomically appends milestone to milestones_completed
// (deduplicated, preserving order), updates milestones_total and
// milestones_remaining, appends a MilestoneReport entry with an RFC3339 UTC
// timestamp, and returns the updated AgentRunRow.
func (idx *Index) RecordRunMilestone(runID, milestone, next, note string, total int, remaining []string) (*AgentRunRow, error) {
	tx, err := idx.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var curTotal sql.NullInt64
	var curCompletedJSON, curRemainingJSON, curReportsJSON sql.NullString
	err = tx.QueryRow(
		`SELECT milestones_total, milestones_completed, milestones_remaining, milestone_reports_json
		 FROM agent_runs WHERE run_id = ?`, runID,
	).Scan(&curTotal, &curCompletedJSON, &curRemainingJSON, &curReportsJSON)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("agent run %q not found", runID)
	}
	if err != nil {
		return nil, err
	}

	var completed []string
	if curCompletedJSON.Valid && curCompletedJSON.String != "" {
		_ = json.Unmarshal([]byte(curCompletedJSON.String), &completed)
	}
	alreadyCompleted := false
	for _, m := range completed {
		if m == milestone {
			alreadyCompleted = true
			break
		}
	}
	if !alreadyCompleted && milestone != "" {
		completed = append(completed, milestone)
	}
	if completed == nil {
		completed = []string{}
	}

	var finalTotal *int
	if total > 0 {
		t := total
		finalTotal = &t
	} else if curTotal.Valid {
		t := int(curTotal.Int64)
		finalTotal = &t
	}

	var finalRemaining []string
	if remaining != nil {
		finalRemaining = make([]string, 0, len(remaining))
		doneSet := make(map[string]bool, len(completed))
		for _, c := range completed {
			doneSet[c] = true
		}
		for _, rem := range remaining {
			if !doneSet[rem] {
				finalRemaining = append(finalRemaining, rem)
			}
		}
	} else if curRemainingJSON.Valid && curRemainingJSON.String != "" {
		var prevRem []string
		_ = json.Unmarshal([]byte(curRemainingJSON.String), &prevRem)
		finalRemaining = make([]string, 0, len(prevRem))
		for _, rem := range prevRem {
			if rem != milestone {
				finalRemaining = append(finalRemaining, rem)
			}
		}
	} else {
		finalRemaining = []string{}
	}

	var reports []MilestoneReport
	if curReportsJSON.Valid && curReportsJSON.String != "" {
		_ = json.Unmarshal([]byte(curReportsJSON.String), &reports)
	}
	reports = append(reports, MilestoneReport{
		Milestone: milestone,
		Next:      next,
		Note:      note,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})

	completedBytes, _ := json.Marshal(completed)
	remainingBytes, _ := json.Marshal(finalRemaining)
	reportsBytes, _ := json.Marshal(reports)

	if _, err := tx.Exec(
		`UPDATE agent_runs
		 SET milestones_total = ?, milestones_completed = ?, milestones_remaining = ?, milestone_reports_json = ?
		 WHERE run_id = ?`,
		finalTotal, string(completedBytes), string(remainingBytes), string(reportsBytes), runID,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return idx.GetAgentRun(runID)
}

const agentRunSelectCols = `run_id, agent_name, role, target_path, started_at, finished_at, status, exit_code, stderr_tail, artifacts_produced_json, COALESCE(denied_tool_calls_json, '[]'),
		        model, total_cost_usd, duration_api_ms, num_turns, input_tokens, cache_creation_tokens, cache_read_tokens, output_tokens, ttft_ms, COALESCE(metrics_available, 0), failure_reason, remediation_json, error_details_json, driver, provider,
		        completion_status, milestones_total, milestones_completed, milestones_remaining, milestones_manual, COALESCE(auto_continue_count, 0), milestone_reports_json`

// GetAgentRun retrieves a single run by ID, or nil if not found.
func (idx *Index) GetAgentRun(runID string) (*AgentRunRow, error) {
	row := idx.db.QueryRow(
		`SELECT `+agentRunSelectCols+` FROM agent_runs WHERE run_id = ?`, runID,
	)
	return scanAgentRun(row)
}

// ListAgentRuns returns runs optionally filtered by status, newest first.
// When limit <= 0 all matching runs are returned (no server-side truncation).
func (idx *Index) ListAgentRuns(status string, limit int) ([]*AgentRunRow, error) {
	const sel = `SELECT ` + agentRunSelectCols + ` FROM agent_runs`
	var rows *sql.Rows
	var err error
	if limit > 0 {
		if status != "" {
			rows, err = idx.db.Query(sel+` WHERE status = ? ORDER BY started_at DESC LIMIT ?`, status, limit)
		} else {
			rows, err = idx.db.Query(sel+` ORDER BY started_at DESC LIMIT ?`, limit)
		}
	} else {
		if status != "" {
			rows, err = idx.db.Query(sel+` WHERE status = ? ORDER BY started_at DESC`, status)
		} else {
			rows, err = idx.db.Query(sel + ` ORDER BY started_at DESC`)
		}
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AgentRunRow
	for rows.Next() {
		r, err := scanAgentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAgentRunsByTargetPath returns all runs whose target_path matches the given path, newest first.
func (idx *Index) ListAgentRunsByTargetPath(targetPath string) ([]*AgentRunRow, error) {
	return idx.ListAgentRunsFiltered("", "", targetPath, 0)
}

// ListAgentRunsFiltered returns runs matching the optional agentName, status,
// targetPath, and limit filters, newest first. When limit <= 0 all matching
// runs are returned. The returned slice is always non-nil.
func (idx *Index) ListAgentRunsFiltered(agentName, status, targetPath string, limit int) ([]*AgentRunRow, error) {
	var where []string
	var args []any
	if agentName != "" {
		where = append(where, "agent_name = ?")
		args = append(args, agentName)
	}
	if status != "" {
		where = append(where, "status = ?")
		args = append(args, status)
	}
	if targetPath != "" {
		where = append(where, "target_path = ?")
		args = append(args, targetPath)
	}

	var q strings.Builder
	q.WriteString(`SELECT ` + agentRunSelectCols + ` FROM agent_runs`)
	if len(where) > 0 {
		q.WriteString(" WHERE ")
		q.WriteString(strings.Join(where, " AND "))
	}
	q.WriteString(" ORDER BY started_at DESC")
	if limit > 0 {
		q.WriteString(" LIMIT ?")
		args = append(args, limit)
	}

	rows, err := idx.db.Query(q.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*AgentRunRow, 0)
	for rows.Next() {
		r, err := scanAgentRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecoverRunningRuns marks any runs still in status=running as failed (called on
// startup). Such a run was in flight when the process died or was restarted, so
// its exit code, stderr and terminal result were never captured — leaving a row
// that is indistinguishable from a genuine failure. Record an explicit reason
// and remediation so the operator can tell the difference: the agent may in fact
// have completed and committed its work (observed: run 2073eaa29f90f088 finished
// successfully one second before a restart, yet showed only "failed" with a NULL
// exit code and empty stderr).
//
// reason/remediation are supplied by the caller to avoid an index -> agent
// package dependency.
func (idx *Index) RecoverRunningRuns(reason string, remediation []string) error {
	remediationJSON := ""
	if len(remediation) > 0 {
		if b, err := json.Marshal(remediation); err == nil {
			remediationJSON = string(b)
		}
	}
	_, err := idx.db.Exec(
		`UPDATE agent_runs
		 SET status='failed', finished_at=?, failure_reason=?,
		     remediation_json=NULLIF(?, '')
		 WHERE status='running'`,
		time.Now().Unix(), reason, remediationJSON,
	)
	return err
}

// AgentRunMetrics holds the parsed cost/token fields from a type:result line.
// Model is included so UpdateAgentRunMetrics can prefer the result's model value
// over the requested model when they differ (e.g. after fallbacks).
type AgentRunMetrics struct {
	Model               string
	TotalCostUSD        float64
	DurationApiMs       int64
	NumTurns            int
	InputTokens         int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	OutputTokens        int64
}

// UpdateAgentRunMetrics persists the parsed result metrics and sets
// metrics_available=1. If m.Model is non-empty it also updates the model
// column (type:result reflects the actual model used after any fallbacks).
func (idx *Index) UpdateAgentRunMetrics(runID string, m AgentRunMetrics) error {
	if m.Model != "" {
		_, err := idx.db.Exec(
			`UPDATE agent_runs
			 SET model=?, total_cost_usd=?, duration_api_ms=?, num_turns=?,
			     input_tokens=?, cache_creation_tokens=?, cache_read_tokens=?,
			     output_tokens=?, metrics_available=1
			 WHERE run_id=?`,
			m.Model, m.TotalCostUSD, m.DurationApiMs, m.NumTurns,
			m.InputTokens, m.CacheCreationTokens, m.CacheReadTokens,
			m.OutputTokens, runID,
		)
		return err
	}
	_, err := idx.db.Exec(
		`UPDATE agent_runs
		 SET total_cost_usd=?, duration_api_ms=?, num_turns=?,
		     input_tokens=?, cache_creation_tokens=?, cache_read_tokens=?,
		     output_tokens=?, metrics_available=1
		 WHERE run_id=?`,
		m.TotalCostUSD, m.DurationApiMs, m.NumTurns,
		m.InputTokens, m.CacheCreationTokens, m.CacheReadTokens,
		m.OutputTokens, runID,
	)
	return err
}

// SetAgentRunModel stamps the model name on the run record. Called immediately
// after InsertAgentRun so the model is visible before the run finishes.
func (idx *Index) SetAgentRunModel(runID string, model string) error {
	_, err := idx.db.Exec(`UPDATE agent_runs SET model=? WHERE run_id=?`, model, runID)
	return err
}

// SetAgentRunTTFT records the time-to-first-token in milliseconds. Called by
// the driver when the first streamed content token arrives.
func (idx *Index) SetAgentRunTTFT(runID string, ttftMs int64) error {
	_, err := idx.db.Exec(`UPDATE agent_runs SET ttft_ms=? WHERE run_id=?`, ttftMs, runID)
	return err
}

func scanAgentRun(row *sql.Row) (*AgentRunRow, error) {
	var r AgentRunRow
	var startedAt int64
	var finishedAt sql.NullInt64
	var exitCode sql.NullInt64
	var producedJSON string
	var deniedJSON string
	var model sql.NullString
	var totalCostUSD sql.NullFloat64
	var durationApiMs sql.NullInt64
	var numTurns sql.NullInt64
	var inputTokens sql.NullInt64
	var cacheCreationTokens sql.NullInt64
	var cacheReadTokens sql.NullInt64
	var outputTokens sql.NullInt64
	var ttftMs sql.NullInt64
	var failureReason sql.NullString
	var remediationJSON sql.NullString
	var errorDetailsJSON sql.NullString
	var driver sql.NullString
	var provider sql.NullString
	var completionStatus sql.NullString
	var milestonesTotal sql.NullInt64
	var milestonesCompletedJSON sql.NullString
	var milestonesRemainingJSON sql.NullString
	var milestonesManualJSON sql.NullString
	var milestoneReportsJSON sql.NullString
	err := row.Scan(
		&r.RunID, &r.AgentName, &r.Role, &r.TargetPath,
		&startedAt, &finishedAt, &r.Status, &exitCode,
		&r.StderrTail, &producedJSON, &deniedJSON,
		&model, &totalCostUSD, &durationApiMs, &numTurns,
		&inputTokens, &cacheCreationTokens, &cacheReadTokens, &outputTokens,
		&ttftMs, &r.MetricsAvailable, &failureReason, &remediationJSON, &errorDetailsJSON,
		&driver, &provider,
		&completionStatus, &milestonesTotal, &milestonesCompletedJSON, &milestonesRemainingJSON, &milestonesManualJSON, &r.AutoContinueCount, &milestoneReportsJSON,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.StartedAt = time.Unix(startedAt, 0)
	if finishedAt.Valid {
		t := time.Unix(finishedAt.Int64, 0)
		r.FinishedAt = &t
	}
	if exitCode.Valid {
		v := int(exitCode.Int64)
		r.ExitCode = &v
	}
	_ = json.Unmarshal([]byte(producedJSON), &r.ArtifactsProduced)
	_ = json.Unmarshal([]byte(deniedJSON), &r.DeniedToolCalls)
	if model.Valid {
		r.Model = &model.String
	}
	if totalCostUSD.Valid {
		r.TotalCostUSD = &totalCostUSD.Float64
	}
	if durationApiMs.Valid {
		r.DurationApiMs = &durationApiMs.Int64
	}
	if numTurns.Valid {
		r.NumTurns = &numTurns.Int64
	}
	if inputTokens.Valid {
		r.InputTokens = &inputTokens.Int64
	}
	if cacheCreationTokens.Valid {
		r.CacheCreationTokens = &cacheCreationTokens.Int64
	}
	if cacheReadTokens.Valid {
		r.CacheReadTokens = &cacheReadTokens.Int64
	}
	if outputTokens.Valid {
		r.OutputTokens = &outputTokens.Int64
	}
	if ttftMs.Valid {
		r.TtftMs = &ttftMs.Int64
	}
	if failureReason.Valid {
		r.FailureReason = &failureReason.String
	}
	if remediationJSON.Valid {
		_ = json.Unmarshal([]byte(remediationJSON.String), &r.Remediation)
	}
	if errorDetailsJSON.Valid {
		_ = json.Unmarshal([]byte(errorDetailsJSON.String), &r.ErrorDetails)
	}
	if driver.Valid {
		r.Driver = driver.String
	}
	if provider.Valid {
		r.Provider = provider.String
	}
	if completionStatus.Valid {
		r.CompletionStatus = &completionStatus.String
	}
	if milestonesTotal.Valid {
		v := int(milestonesTotal.Int64)
		r.MilestonesTotal = &v
	}
	if milestonesCompletedJSON.Valid && milestonesCompletedJSON.String != "" {
		_ = json.Unmarshal([]byte(milestonesCompletedJSON.String), &r.MilestonesCompleted)
	}
	if milestonesRemainingJSON.Valid && milestonesRemainingJSON.String != "" {
		_ = json.Unmarshal([]byte(milestonesRemainingJSON.String), &r.MilestonesRemaining)
	}
	if milestonesManualJSON.Valid && milestonesManualJSON.String != "" {
		_ = json.Unmarshal([]byte(milestonesManualJSON.String), &r.MilestonesManual)
	}
	if milestoneReportsJSON.Valid && milestoneReportsJSON.String != "" {
		_ = json.Unmarshal([]byte(milestoneReportsJSON.String), &r.MilestoneReports)
	}
	return &r, nil
}

func scanAgentRunRow(rows *sql.Rows) (*AgentRunRow, error) {
	var r AgentRunRow
	var startedAt int64
	var finishedAt sql.NullInt64
	var exitCode sql.NullInt64
	var producedJSON string
	var deniedJSON string
	var model sql.NullString
	var totalCostUSD sql.NullFloat64
	var durationApiMs sql.NullInt64
	var numTurns sql.NullInt64
	var inputTokens sql.NullInt64
	var cacheCreationTokens sql.NullInt64
	var cacheReadTokens sql.NullInt64
	var outputTokens sql.NullInt64
	var ttftMs sql.NullInt64
	var failureReason sql.NullString
	var remediationJSON sql.NullString
	var errorDetailsJSON sql.NullString
	var driver sql.NullString
	var provider sql.NullString
	var completionStatus sql.NullString
	var milestonesTotal sql.NullInt64
	var milestonesCompletedJSON sql.NullString
	var milestonesRemainingJSON sql.NullString
	var milestonesManualJSON sql.NullString
	var milestoneReportsJSON sql.NullString
	err := rows.Scan(
		&r.RunID, &r.AgentName, &r.Role, &r.TargetPath,
		&startedAt, &finishedAt, &r.Status, &exitCode,
		&r.StderrTail, &producedJSON, &deniedJSON,
		&model, &totalCostUSD, &durationApiMs, &numTurns,
		&inputTokens, &cacheCreationTokens, &cacheReadTokens, &outputTokens,
		&ttftMs, &r.MetricsAvailable, &failureReason, &remediationJSON, &errorDetailsJSON,
		&driver, &provider,
		&completionStatus, &milestonesTotal, &milestonesCompletedJSON, &milestonesRemainingJSON, &milestonesManualJSON, &r.AutoContinueCount, &milestoneReportsJSON,
	)
	if err != nil {
		return nil, err
	}
	r.StartedAt = time.Unix(startedAt, 0)
	if finishedAt.Valid {
		t := time.Unix(finishedAt.Int64, 0)
		r.FinishedAt = &t
	}
	if exitCode.Valid {
		v := int(exitCode.Int64)
		r.ExitCode = &v
	}
	_ = json.Unmarshal([]byte(producedJSON), &r.ArtifactsProduced)
	_ = json.Unmarshal([]byte(deniedJSON), &r.DeniedToolCalls)
	if model.Valid {
		r.Model = &model.String
	}
	if totalCostUSD.Valid {
		r.TotalCostUSD = &totalCostUSD.Float64
	}
	if durationApiMs.Valid {
		r.DurationApiMs = &durationApiMs.Int64
	}
	if numTurns.Valid {
		r.NumTurns = &numTurns.Int64
	}
	if inputTokens.Valid {
		r.InputTokens = &inputTokens.Int64
	}
	if cacheCreationTokens.Valid {
		r.CacheCreationTokens = &cacheCreationTokens.Int64
	}
	if cacheReadTokens.Valid {
		r.CacheReadTokens = &cacheReadTokens.Int64
	}
	if outputTokens.Valid {
		r.OutputTokens = &outputTokens.Int64
	}
	if ttftMs.Valid {
		r.TtftMs = &ttftMs.Int64
	}
	if failureReason.Valid {
		r.FailureReason = &failureReason.String
	}
	if remediationJSON.Valid {
		_ = json.Unmarshal([]byte(remediationJSON.String), &r.Remediation)
	}
	if errorDetailsJSON.Valid {
		_ = json.Unmarshal([]byte(errorDetailsJSON.String), &r.ErrorDetails)
	}
	if driver.Valid {
		r.Driver = driver.String
	}
	if provider.Valid {
		r.Provider = provider.String
	}
	if completionStatus.Valid {
		r.CompletionStatus = &completionStatus.String
	}
	if milestonesTotal.Valid {
		v := int(milestonesTotal.Int64)
		r.MilestonesTotal = &v
	}
	if milestonesCompletedJSON.Valid && milestonesCompletedJSON.String != "" {
		_ = json.Unmarshal([]byte(milestonesCompletedJSON.String), &r.MilestonesCompleted)
	}
	if milestonesRemainingJSON.Valid && milestonesRemainingJSON.String != "" {
		_ = json.Unmarshal([]byte(milestonesRemainingJSON.String), &r.MilestonesRemaining)
	}
	if milestonesManualJSON.Valid && milestonesManualJSON.String != "" {
		_ = json.Unmarshal([]byte(milestonesManualJSON.String), &r.MilestonesManual)
	}
	if milestoneReportsJSON.Valid && milestoneReportsJSON.String != "" {
		_ = json.Unmarshal([]byte(milestoneReportsJSON.String), &r.MilestoneReports)
	}
	return &r, nil
}

// LatestMilestoneProgressByTargetPath returns the latest terminal agent run's
// milestone progress keyed by target_path for every artifact that has either
// milestones_total > 0 or completion_status IS NOT NULL.
func (idx *Index) LatestMilestoneProgressByTargetPath() (map[string]*MilestoneProgressSummary, error) {
	rows, err := idx.db.Query(
		`SELECT target_path, run_id, agent_name, COALESCE(completion_status, ''), COALESCE(milestones_total, 0),
		        milestones_completed, milestones_remaining, milestones_manual, COALESCE(auto_continue_count, 0)
		 FROM agent_runs
		 WHERE status != 'running'
		   AND target_path IS NOT NULL AND target_path != ''
		   AND (COALESCE(milestones_total, 0) > 0 OR completion_status IS NOT NULL)
		 ORDER BY started_at DESC, rowid DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]*MilestoneProgressSummary)
	for rows.Next() {
		var targetPath string
		var s MilestoneProgressSummary
		var completedJSON, remainingJSON, manualJSON sql.NullString
		if err := rows.Scan(
			&targetPath, &s.LastRunID, &s.AgentName, &s.CompletionStatus, &s.MilestonesTotal,
			&completedJSON, &remainingJSON, &manualJSON, &s.AutoContinueCount,
		); err != nil {
			return nil, err
		}
		if _, exists := out[targetPath]; exists {
			continue
		}
		s.MilestonesCompleted = []string{}
		if completedJSON.Valid && completedJSON.String != "" {
			_ = json.Unmarshal([]byte(completedJSON.String), &s.MilestonesCompleted)
		}
		s.MilestonesRemaining = []string{}
		if remainingJSON.Valid && remainingJSON.String != "" {
			_ = json.Unmarshal([]byte(remainingJSON.String), &s.MilestonesRemaining)
		}
		if manualJSON.Valid && manualJSON.String != "" {
			_ = json.Unmarshal([]byte(manualJSON.String), &s.MilestonesManual)
		}
		out[targetPath] = &s
	}
	return out, rows.Err()
}

// LatestMilestoneProgressForTargetPath returns the latest terminal agent run's
// milestone progress for a single target_path, or nil if none exists.
func (idx *Index) LatestMilestoneProgressForTargetPath(targetPath string) (*MilestoneProgressSummary, error) {
	row := idx.db.QueryRow(
		`SELECT run_id, agent_name, COALESCE(completion_status, ''), COALESCE(milestones_total, 0),
		        milestones_completed, milestones_remaining, milestones_manual, COALESCE(auto_continue_count, 0)
		 FROM agent_runs
		 WHERE status != 'running'
		   AND target_path = ?
		   AND (COALESCE(milestones_total, 0) > 0 OR completion_status IS NOT NULL)
		 ORDER BY started_at DESC, rowid DESC
		 LIMIT 1`,
		targetPath,
	)
	var s MilestoneProgressSummary
	var completedJSON, remainingJSON, manualJSON sql.NullString
	err := row.Scan(
		&s.LastRunID, &s.AgentName, &s.CompletionStatus, &s.MilestonesTotal,
		&completedJSON, &remainingJSON, &manualJSON, &s.AutoContinueCount,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.MilestonesCompleted = []string{}
	if completedJSON.Valid && completedJSON.String != "" {
		_ = json.Unmarshal([]byte(completedJSON.String), &s.MilestonesCompleted)
	}
	s.MilestonesRemaining = []string{}
	if remainingJSON.Valid && remainingJSON.String != "" {
		_ = json.Unmarshal([]byte(remainingJSON.String), &s.MilestonesRemaining)
	}
	if manualJSON.Valid && manualJSON.String != "" {
		_ = json.Unmarshal([]byte(manualJSON.String), &s.MilestonesManual)
	}
	return &s, nil
}

// EarliestRunStartForTargetPath returns the earliest started_at timestamp for
// any run targeting targetPath, or zero time if no runs exist.
func (idx *Index) EarliestRunStartForTargetPath(targetPath string) (time.Time, error) {
	var ts sql.NullInt64
	err := idx.db.QueryRow(
		`SELECT MIN(started_at) FROM agent_runs WHERE target_path = ?`, targetPath,
	).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, err
	}
	return time.Unix(ts.Int64, 0), nil
}

// ----- lineage locks -----

// AcquireLock attempts to insert a lineage lock. Returns ErrLocked if already held.
func (idx *Index) AcquireLock(lineage, holder, kind string) error {
	now := time.Now().Unix()
	_, err := idx.db.Exec(
		`INSERT INTO lineage_locks (lineage, holder, kind, acquired_at, last_heartbeat) VALUES (?, ?, ?, ?, ?)`,
		lineage, holder, kind, now, now,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return ErrLocked
		}
		return err
	}
	return nil
}

// HeartbeatLock updates the last_heartbeat for the given lineage.
func (idx *Index) HeartbeatLock(lineage string) error {
	_, err := idx.db.Exec(
		`UPDATE lineage_locks SET last_heartbeat=? WHERE lineage=?`,
		time.Now().Unix(), lineage,
	)
	return err
}

// ReleaseLock removes the lock for the given lineage.
func (idx *Index) ReleaseLock(lineage string) error {
	_, err := idx.db.Exec(`DELETE FROM lineage_locks WHERE lineage=?`, lineage)
	return err
}

// GetLock returns the current lock for the lineage, or nil if unlocked.
func (idx *Index) GetLock(lineage string) (*LockRow, error) {
	var r LockRow
	var acquiredAt, lastHeartbeat int64
	err := idx.db.QueryRow(
		`SELECT lineage, holder, kind, acquired_at, last_heartbeat FROM lineage_locks WHERE lineage=?`, lineage,
	).Scan(&r.Lineage, &r.Holder, &r.Kind, &acquiredAt, &lastHeartbeat)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.AcquiredAt = time.Unix(acquiredAt, 0)
	r.LastHeartbeat = time.Unix(lastHeartbeat, 0)
	return &r, nil
}

// ListActiveLocks returns all current locks.
func (idx *Index) ListActiveLocks() ([]*LockRow, error) {
	rows, err := idx.db.Query(
		`SELECT lineage, holder, kind, acquired_at, last_heartbeat FROM lineage_locks`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*LockRow
	for rows.Next() {
		var r LockRow
		var acquiredAt, lastHeartbeat int64
		if err := rows.Scan(&r.Lineage, &r.Holder, &r.Kind, &acquiredAt, &lastHeartbeat); err != nil {
			return nil, err
		}
		r.AcquiredAt = time.Unix(acquiredAt, 0)
		r.LastHeartbeat = time.Unix(lastHeartbeat, 0)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ReapLocks deletes locks whose last_heartbeat is older than maxAge and returns their lineages.
func (idx *Index) ReapLocks(maxAge time.Duration) ([]string, error) {
	cutoff := time.Now().Add(-maxAge).Unix()
	rows, err := idx.db.Query(`SELECT lineage FROM lineage_locks WHERE last_heartbeat <= ?`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lineages []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		lineages = append(lineages, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, l := range lineages {
		if _, err := idx.db.Exec(`DELETE FROM lineage_locks WHERE lineage=?`, l); err != nil {
			return lineages, err
		}
	}
	return lineages, nil
}

// ParseErrors returns all recorded parse errors.
type ParseErrorRow struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (idx *Index) ParseErrors() ([]*ParseErrorRow, error) {
	rows, err := idx.db.Query(`SELECT path, message FROM parse_errors ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ParseErrorRow
	for rows.Next() {
		r := &ParseErrorRow{}
		if err := rows.Scan(&r.Path, &r.Message); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ----- schema management -----

func (idx *Index) checkSchema() (needRebuild bool, err error) {
	var v int
	err = idx.db.QueryRow(`SELECT version FROM schema_version`).Scan(&v)
	if err != nil {
		// Table doesn't exist — needs creation.
		return true, nil
	}
	return v != schemaVersion, nil
}

func (idx *Index) dropAndRecreate() error {
	// agent_runs is not a cache — it cannot be rebuilt from disk. Exclude it here
	// so run history survives schema rebuilds. ensureAgentRunsTable creates it
	// when it doesn't exist yet.
	stmts := []string{
		`DROP TABLE IF EXISTS schema_version`,
		`DROP TABLE IF EXISTS artifacts`,
		`DROP TABLE IF EXISTS links`,
		`DROP TABLE IF EXISTS labels_index`,
		`DROP TABLE IF EXISTS lineage_locks`,
		`DROP TABLE IF EXISTS parse_errors`,
		`DROP TABLE IF EXISTS releases`,
	}
	for _, s := range stmts {
		if _, err := idx.db.Exec(s); err != nil {
			return fmt.Errorf("drop: %w", err)
		}
	}
	return idx.createSchema()
}

// ensureAgentRunsTable creates the agent_runs table if it doesn't already exist,
// and adds any columns that were added after the initial schema (migrations).
// It is called unconditionally on Open so the table survives schema rebuilds.
func (idx *Index) ensureAgentRunsTable() error {
	_, err := idx.db.Exec(`CREATE TABLE IF NOT EXISTS agent_runs (
		run_id                   TEXT PRIMARY KEY,
		agent_name               TEXT NOT NULL,
		role                     TEXT NOT NULL,
		target_path              TEXT,
		started_at               INTEGER NOT NULL,
		finished_at              INTEGER,
		status                   TEXT NOT NULL,
		exit_code                INTEGER,
		stderr_tail              TEXT,
		artifacts_produced_json  TEXT
	)`)
	if err != nil {
		return err
	}
	if _, err = idx.db.Exec(`CREATE INDEX IF NOT EXISTS idx_agent_runs_target_path ON agent_runs(target_path)`); err != nil {
		return err
	}
	// Migrations: idempotent ALTER TABLE additions. The SQLite driver returns
	// "duplicate column name" when the column already exists; discard silently.
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN denied_tool_calls_json TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN model TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN total_cost_usd REAL`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN duration_api_ms INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN num_turns INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN input_tokens INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN cache_creation_tokens INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN cache_read_tokens INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN output_tokens INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN ttft_ms INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN metrics_available INTEGER NOT NULL DEFAULT 0`)
	// local-model-operability Milestone 2/4: structured failure classification.
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN failure_reason TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN remediation_json TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN error_details_json TEXT`)
	// agent-logging-provider-driver Milestone 1: record driver/provider per run.
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN driver TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN provider TEXT`)
	// mcp-interface BE-1 / agent-definition-of-done: milestone & completion tracking.
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN completion_status TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN milestones_total INTEGER`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN milestones_completed TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN milestones_remaining TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN milestones_manual TEXT`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN auto_continue_count INTEGER DEFAULT 0`)
	_, _ = idx.db.Exec(`ALTER TABLE agent_runs ADD COLUMN milestone_reports_json TEXT`)
	// Covering indexes for the report's primary filter dimensions.
	_, _ = idx.db.Exec(`CREATE INDEX IF NOT EXISTS idx_agent_runs_started_at ON agent_runs(started_at)`)
	_, _ = idx.db.Exec(`CREATE INDEX IF NOT EXISTS idx_agent_runs_agent_name ON agent_runs(agent_name)`)
	return nil
}

// ensureEventsTable creates the events table and its indices if they don't already exist.
// It is called unconditionally on Open so the table survives schema rebuilds.
func (idx *Index) ensureEventsTable() error {
	_, err := idx.db.Exec(`CREATE TABLE IF NOT EXISTS events (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		event_type      TEXT NOT NULL,
		timestamp       INTEGER NOT NULL,
		actor           TEXT NOT NULL,
		artifact_path   TEXT,
		run_id          TEXT,
		summary         TEXT NOT NULL,
		payload_json    TEXT
	)`)
	if err != nil {
		return err
	}
	if _, err := idx.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events(timestamp DESC)`); err != nil {
		return err
	}
	_, err = idx.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_event_type ON events(event_type)`)
	return err
}

// DB returns the underlying *sql.DB so packages such as scheduler can share the
// same database connection without opening a second WAL connection.
func (idx *Index) DB() *sql.DB { return idx.db }

// ensureSchedulerTables creates the scheduler_jobs and scheduler_runs tables if
// they don't already exist. Called unconditionally on Open so they survive
// schema-version cache rebuilds.
func (idx *Index) ensureSchedulerTables() error {
	_, err := idx.db.Exec(`CREATE TABLE IF NOT EXISTS scheduler_jobs (
		name                TEXT PRIMARY KEY,
		target_type         TEXT NOT NULL,
		target              TEXT NOT NULL,
		args_json           TEXT,
		schedule            TEXT NOT NULL,
		preconditions_json  TEXT,
		enabled             INTEGER NOT NULL DEFAULT 1,
		priority            INTEGER NOT NULL DEFAULT 5,
		timeout_sec         INTEGER NOT NULL,
		created_at          TEXT NOT NULL,
		updated_at          TEXT NOT NULL
	)`)
	if err != nil {
		return err
	}
	_, err = idx.db.Exec(`CREATE TABLE IF NOT EXISTS scheduler_runs (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		job_name    TEXT NOT NULL REFERENCES scheduler_jobs(name) ON DELETE CASCADE,
		start_time  TEXT NOT NULL,
		end_time    TEXT,
		status      TEXT NOT NULL,
		log_path    TEXT,
		created_at  TEXT NOT NULL
	)`)
	if err != nil {
		return err
	}
	_, err = idx.db.Exec(`CREATE INDEX IF NOT EXISTS idx_runs_job_start ON scheduler_runs(job_name, start_time DESC)`)
	return err
}

// ensureReleasesSlugColumn adds the slug column to releases if it is missing
// (migration from pre-B2 schema), populates slugs for existing rows, and
// creates the partial unique index. Uses inline slug logic to avoid an import
// cycle with the release package.
func (idx *Index) ensureReleasesSlugColumn() error {
	// ADD COLUMN is a no-op if the column already exists.
	_, _ = idx.db.Exec(`ALTER TABLE releases ADD COLUMN slug TEXT NOT NULL DEFAULT ''`)

	// Populate slugs for rows that still have the default empty string.
	rows, err := idx.db.Query(`SELECT id, name FROM releases WHERE slug = ''`)
	if err != nil {
		return nil // table may not exist yet in new installs
	}
	defer rows.Close()
	type pending struct {
		id   int64
		name string
	}
	var toUpdate []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.name); err == nil {
			toUpdate = append(toUpdate, p)
		}
	}
	_ = rows.Close()

	for _, p := range toUpdate {
		slug := indexReleaseSlugify(p.name)
		if slug == "" {
			slug = fmt.Sprintf("release-%d", p.id)
		}
		_, _ = idx.db.Exec(`UPDATE releases SET slug=? WHERE id=? AND slug=''`, slug, p.id)
	}

	// Partial unique index — no-op if already present.
	_, _ = idx.db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_releases_project_slug ON releases(project_id, slug) WHERE slug != ''`,
	)
	return nil
}

// ensureRelPathColumn adds the rel_path column to artifacts if it is missing
// (migration from a pre-rel_path schema). Deliberately does not bump
// schemaVersion or trigger dropAndRecreate: existing rows keep rel_path=”
// until their next re-index (the startup Scan or an API write) back-fills it.
func (idx *Index) ensureRelPathColumn() error {
	// ADD COLUMN returns "duplicate column name" once the column already
	// exists; that error is expected and discarded, matching the pattern used
	// for agent_runs and releases migrations above.
	_, _ = idx.db.Exec(`ALTER TABLE artifacts ADD COLUMN rel_path TEXT NOT NULL DEFAULT ''`)
	return nil
}

// indexReleaseSlugify is a copy of release.Slugify used during migrations to
// avoid an import cycle (index ← release ← index).
var indexReleaseStripRe = regexp.MustCompile(`[^a-z0-9-]`)
var indexReleaseCollapseRe = regexp.MustCompile(`-{2,}`)

func indexReleaseSlugify(name string) string {
	s := strings.ToLower(name)
	s = strings.ReplaceAll(s, " ", "-")
	s = indexReleaseStripRe.ReplaceAllString(s, "")
	s = indexReleaseCollapseRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func (idx *Index) createSchema() error {
	ddl := `
PRAGMA journal_mode=WAL;
PRAGMA foreign_keys=ON;

CREATE TABLE schema_version (version INTEGER NOT NULL);
INSERT INTO schema_version VALUES (` + fmt.Sprint(schemaVersion) + `);

CREATE TABLE artifacts (
    path                TEXT PRIMARY KEY,
    slug                TEXT NOT NULL,
    lineage             TEXT NOT NULL,
    idx                 INTEGER NOT NULL,
    stage               TEXT NOT NULL,
    type                TEXT NOT NULL,
    status              TEXT NOT NULL,
    title               TEXT NOT NULL,
    priority            TEXT NOT NULL DEFAULT '',
    frontmatter_json    TEXT NOT NULL,
    body_sha256         BLOB NOT NULL,
    mtime               INTEGER NOT NULL,
    created             INTEGER NOT NULL DEFAULT 0,
    has_open_questions  INTEGER NOT NULL DEFAULT 0,
    rel_path            TEXT NOT NULL DEFAULT '',
    rice_score          REAL
);
CREATE INDEX idx_artifacts_lineage  ON artifacts(lineage);
CREATE INDEX idx_artifacts_stage    ON artifacts(stage);
CREATE INDEX idx_artifacts_status   ON artifacts(status);
CREATE INDEX idx_artifacts_slug     ON artifacts(slug);
CREATE INDEX idx_artifacts_type     ON artifacts(type);
CREATE INDEX idx_artifacts_priority ON artifacts(priority);
CREATE INDEX idx_artifacts_has_open_questions ON artifacts(has_open_questions);
CREATE INDEX idx_artifacts_rice_score ON artifacts(rice_score);

CREATE TABLE links (
    src    TEXT NOT NULL,
    dst    TEXT NOT NULL,
    kind   TEXT NOT NULL,
    source TEXT NOT NULL,
    PRIMARY KEY (src, dst, kind, source)
);
CREATE INDEX idx_links_src ON links(src);
CREATE INDEX idx_links_dst ON links(dst);

CREATE TABLE labels_index (
    label    TEXT NOT NULL,
    artifact TEXT NOT NULL,
    PRIMARY KEY (label, artifact)
);

CREATE TABLE parse_errors (
    path       TEXT NOT NULL,
    message    TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (path, message)
);


CREATE TABLE lineage_locks (
    lineage         TEXT PRIMARY KEY,
    holder          TEXT NOT NULL,
    kind            TEXT NOT NULL,
    acquired_at     INTEGER NOT NULL,
    last_heartbeat  INTEGER NOT NULL
);

CREATE TABLE releases (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id  TEXT NOT NULL,
    name        TEXT NOT NULL,
    slug        TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'planned',
    goal        TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    start_date  TEXT,
    end_date    TEXT,
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    UNIQUE(project_id, name)
);
CREATE UNIQUE INDEX idx_releases_project_slug ON releases(project_id, slug) WHERE slug != '';

CREATE INDEX idx_artifacts_release ON artifacts(json_extract(frontmatter_json, '$.release'));
`
	_, err := idx.db.Exec(ddl)
	return err
}

// buildOrderBy returns an ORDER BY clause derived from f.Sort.
// The column is validated against an allowlist and mapped to the actual SQL
// column name; the direction must be "asc" or "desc". Any invalid input falls
// back to the default ordering (lineage, idx, path). Column names are never
// interpolated from user input — only mapped values from the allowlist are used.
func buildOrderBy(f Filter) string {
	allowlist := map[string]string{
		"created": "created",
		"mtime":   "mtime",
		"title":   "title",
		"status":  "status",
		"type":    "type",
		"lineage": "lineage",
		"rice":    "rice_score",
	}
	const defaultOrder = " ORDER BY lineage, idx, path"
	if f.Sort == "" {
		return defaultOrder
	}
	parts := strings.SplitN(f.Sort, ":", 2)
	if len(parts) != 2 {
		return defaultOrder
	}
	col, dir := parts[0], strings.ToLower(parts[1])
	mapped, ok := allowlist[col]
	if !ok {
		return defaultOrder
	}
	if dir != "asc" && dir != "desc" {
		return defaultOrder
	}
	if col == "rice" {
		// Pin NULL (unscored) rows last regardless of direction: order first by
		// whether rice_score is NULL (false/0 sorts before true/1), then by the
		// score itself in the requested direction.
		return " ORDER BY (rice_score IS NULL), rice_score " + strings.ToUpper(dir)
	}
	return " ORDER BY " + mapped + " " + strings.ToUpper(dir)
}

// ----- helpers -----

// escapeLike escapes SQLite LIKE special characters (%, _) in s so they
// match literally. The caller must use ESCAPE '\' in the SQL expression.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	s = strings.ReplaceAll(s, "_", `\_`)
	return s
}

func buildWhere(f Filter) (clause string, args []any) {
	var conds []string
	if f.Stage != "" {
		conds = append(conds, "stage = ?")
		args = append(args, f.Stage)
	}
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}
	if f.Lineage != "" {
		conds = append(conds, "lineage = ?")
		args = append(args, f.Lineage)
	}
	if f.Type != "" {
		if strings.Contains(f.Type, ",") {
			parts := strings.Split(f.Type, ",")
			placeholders := make([]string, len(parts))
			for i, p := range parts {
				placeholders[i] = "?"
				args = append(args, strings.TrimSpace(p))
			}
			conds = append(conds, "type IN ("+strings.Join(placeholders, ",")+")")
		} else {
			conds = append(conds, "type = ?")
			args = append(args, f.Type)
		}
	}
	if f.Label != "" {
		conds = append(conds, "path IN (SELECT artifact FROM labels_index WHERE label = ?)")
		args = append(args, f.Label)
	}
	if f.Priority != "" {
		conds = append(conds, "priority = ?")
		args = append(args, f.Priority)
	}
	if f.Q != "" {
		pattern := "%" + escapeLike(f.Q) + "%"
		conds = append(conds,
			`(title LIKE ? ESCAPE '\' OR slug LIKE ? ESCAPE '\' OR lineage LIKE ? ESCAPE '\' OR type LIKE ? ESCAPE '\' OR status LIKE ? ESCAPE '\')`,
		)
		args = append(args, pattern, pattern, pattern, pattern, pattern)
	}
	if f.AwaitingAnswers {
		conds = append(conds, "status = 'blocked' AND has_open_questions = 1")
	}
	if f.Release == "__unassigned__" {
		conds = append(conds,
			`(json_extract(frontmatter_json, '$.release') IS NULL OR json_extract(frontmatter_json, '$.release') = '')`,
		)
	} else if f.Release != "" {
		conds = append(conds, "json_extract(frontmatter_json, '$.release') = ?")
		args = append(args, f.Release)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// ----- event feed -----

// EventRow is one row from the events table.
type EventRow struct {
	ID           int64   `json:"id"`
	EventType    string  `json:"event_type"`
	Timestamp    int64   `json:"timestamp"`
	Actor        string  `json:"actor"`
	ArtifactPath *string `json:"artifact_path,omitempty"`
	RunID        *string `json:"run_id,omitempty"`
	Summary      string  `json:"summary"`
	PayloadJSON  *string `json:"payload_json,omitempty"`
}

// InsertEvent inserts e into the events table and sets e.ID from LastInsertId.
func (idx *Index) InsertEvent(e *EventRow) error {
	res, err := idx.db.Exec(
		`INSERT INTO events (event_type, timestamp, actor, artifact_path, run_id, summary, payload_json)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.EventType, e.Timestamp, e.Actor, e.ArtifactPath, e.RunID, e.Summary, e.PayloadJSON,
	)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	e.ID = id
	return nil
}

// ListEvents returns events in reverse-chronological order.
// beforeID > 0 applies cursor pagination (WHERE id < beforeID).
// types non-empty filters to the given event types.
// limit is capped at 200.
func (idx *Index) ListEvents(limit int, beforeID int64, types []string) ([]*EventRow, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var conds []string
	var args []any

	if beforeID > 0 {
		conds = append(conds, "id < ?")
		args = append(args, beforeID)
	}
	if len(types) > 0 {
		placeholders := make([]string, len(types))
		for i, t := range types {
			placeholders[i] = "?"
			args = append(args, t)
		}
		conds = append(conds, "event_type IN ("+strings.Join(placeholders, ",")+")")
	}

	q := `SELECT id, event_type, timestamp, actor, artifact_path, run_id, summary, payload_json FROM events`
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := idx.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*EventRow
	for rows.Next() {
		var e EventRow
		if err := rows.Scan(&e.ID, &e.EventType, &e.Timestamp, &e.Actor, &e.ArtifactPath, &e.RunID, &e.Summary, &e.PayloadJSON); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// PruneEvents deletes events older than maxAgeDays days OR exceeding maxCount total
// (keeping the newest), whichever removes more rows. Both deletions run in a transaction.
func (idx *Index) PruneEvents(maxAgeDays int, maxCount int) error {
	cutoff := time.Now().AddDate(0, 0, -maxAgeDays).Unix()

	tx, err := idx.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	// Delete rows older than cutoff.
	if _, err := tx.Exec(`DELETE FROM events WHERE timestamp < ?`, cutoff); err != nil {
		return err
	}

	// Trim to maxCount most recent rows.
	if _, err := tx.Exec(
		`DELETE FROM events WHERE id NOT IN (SELECT id FROM events ORDER BY id DESC LIMIT ?)`,
		maxCount,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// ----- dashboard -----

// DashboardStatsRow holds summary counts returned by the dashboard stats endpoint.
type DashboardStatsRow struct {
	TotalTickets      int `json:"total_tickets"`
	InProgress        int `json:"in_progress"`
	Blocked           int `json:"blocked"`
	CompletedThisWeek int `json:"completed_this_week"`
}

// trackedTypesClause builds an `IN (?, ?, …)` fragment plus the matching
// argument slice for a list of artifact types. When the list is empty it
// falls back to ticket — the spec's canonical work-item type.
func trackedTypesClause(types []string) (string, []any) {
	if len(types) == 0 {
		types = []string{"ticket"}
	}
	placeholders := make([]string, len(types))
	args := make([]any, len(types))
	for i, t := range types {
		placeholders[i] = "?"
		args[i] = t
	}
	return "(" + strings.Join(placeholders, ",") + ")", args
}

// DashboardStats returns summary work-item counts for the dashboard.
// sinceTime is the start of the current ISO week, used to compute
// completed_this_week. trackedTypes selects which artifact types are
// counted as "tickets" (defaults to ["ticket"] when empty).
func (idx *Index) DashboardStats(sinceTime time.Time, trackedTypes []string) (*DashboardStatsRow, error) {
	row := &DashboardStatsRow{}
	typesIn, typeArgs := trackedTypesClause(trackedTypes)

	if err := idx.db.QueryRow(
		`SELECT COUNT(*) FROM artifacts WHERE type IN `+typesIn+` AND status != 'abandoned'`,
		typeArgs...,
	).Scan(&row.TotalTickets); err != nil {
		return nil, fmt.Errorf("counting total tickets: %w", err)
	}

	if err := idx.db.QueryRow(
		`SELECT COUNT(*) FROM artifacts WHERE type IN `+typesIn+` AND status = 'in-development'`,
		typeArgs...,
	).Scan(&row.InProgress); err != nil {
		return nil, fmt.Errorf("counting in-progress tickets: %w", err)
	}

	if err := idx.db.QueryRow(
		`SELECT COUNT(*) FROM artifacts WHERE type IN `+typesIn+` AND status IN ('blocked', 'clarifying')`,
		typeArgs...,
	).Scan(&row.Blocked); err != nil {
		return nil, fmt.Errorf("counting blocked tickets: %w", err)
	}

	completedArgs := append([]any{sinceTime.Unix()}, typeArgs...)
	if err := idx.db.QueryRow(
		`SELECT COUNT(DISTINCT artifact_path) FROM events
		 WHERE event_type = 'status_transition'
		 AND summary LIKE '%→ done%'
		 AND timestamp >= ?
		 AND artifact_path IN (SELECT path FROM artifacts WHERE type IN `+typesIn+`)`,
		completedArgs...,
	).Scan(&row.CompletedThisWeek); err != nil {
		return nil, fmt.Errorf("counting completed this week: %w", err)
	}

	return row, nil
}

// StatusCount holds one status and its ticket count for the distribution endpoint.
type StatusCount struct {
	Status string `json:"status"`
	Count  int    `json:"count"`
}

// StatusDistribution returns work-item counts grouped by status, excluding
// items with status "done" or "abandoned". trackedTypes selects which
// artifact types are counted (defaults to ["ticket"] when empty).
// Returns an empty (non-nil) slice when no matching items exist.
func (idx *Index) StatusDistribution(trackedTypes []string) ([]StatusCount, error) {
	typesIn, typeArgs := trackedTypesClause(trackedTypes)
	rows, err := idx.db.Query(
		`SELECT status, COUNT(*) FROM artifacts
		 WHERE type IN `+typesIn+` AND status NOT IN ('done','abandoned')
		 GROUP BY status
		 ORDER BY status`,
		typeArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("querying status distribution: %w", err)
	}
	defer rows.Close()

	out := []StatusCount{}
	for rows.Next() {
		var sc StatusCount
		if err := rows.Scan(&sc.Status, &sc.Count); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// StageCount holds one stage and its artifact count for the distribution endpoint.
type StageCount struct {
	Stage string `json:"stage"`
	Count int    `json:"count"`
}

// StageDistribution returns artifact counts grouped by lifecycle stage, excluding
// items with status "done" or "abandoned". trackedTypes selects which artifact
// types are counted (defaults to ["ticket"] when empty).
// Returns an empty (non-nil) slice when no matching items exist.
func (idx *Index) StageDistribution(trackedTypes []string) ([]StageCount, error) {
	typesIn, typeArgs := trackedTypesClause(trackedTypes)
	rows, err := idx.db.Query(
		`SELECT stage, COUNT(*) FROM artifacts
		 WHERE type IN `+typesIn+` AND status NOT IN ('done','abandoned')
		 GROUP BY stage
		 ORDER BY stage`,
		typeArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("querying stage distribution: %w", err)
	}
	defer rows.Close()

	out := []StageCount{}
	for rows.Next() {
		var sc StageCount
		if err := rows.Scan(&sc.Stage, &sc.Count); err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// VelocityBucket holds a time period label and the count of completions in it.
type VelocityBucket struct {
	Period string `json:"period"`
	Count  int    `json:"count"`
}

// CompletionVelocity returns time-bucketed counts of artifacts that
// transitioned to "done" within the lookback window.
//
// granularity must be "daily", "weekly", or "monthly"; any other value
// is coerced to "weekly".
// days controls the lookback window (default 90, capped at 365).
// trackedTypes selects which artifact types are counted (defaults to
// ["ticket"] when empty).
// All periods within the window are included even when count is zero.
func (idx *Index) CompletionVelocity(granularity string, days int, trackedTypes []string) ([]VelocityBucket, error) {
	switch granularity {
	case "daily", "weekly", "monthly":
	default:
		granularity = "weekly"
	}
	if days <= 0 {
		days = 90
	}
	if days > 365 {
		days = 365
	}

	typesIn, typeArgs := trackedTypesClause(trackedTypes)
	// All date bucketing is done in the server's local timezone so that period
	// labels (e.g. "2026-05-09") match the wall-clock date on which each
	// transition occurred locally. Using time.Local explicitly here — rather
	// than relying on the zero-value location of time.Unix — makes the intent
	// clear and keeps period generation and timestamp conversion consistent.
	loc := time.Local
	now := time.Now().In(loc)
	since := now.AddDate(0, 0, -days)
	args := append([]any{since.Unix()}, typeArgs...)
	rows, err := idx.db.Query(
		`SELECT timestamp FROM events
		 WHERE event_type = 'status_transition'
		 AND summary LIKE '%→ done%'
		 AND timestamp >= ?
		 AND artifact_path IN (SELECT path FROM artifacts WHERE type IN `+typesIn+`)
		 ORDER BY timestamp ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("querying velocity events: %w", err)
	}
	defer rows.Close()

	var timestamps []time.Time
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		// Convert the stored UTC epoch to local time so that the period key
		// (e.g. "2026-05-09") reflects the local wall-clock date of the
		// transition, not the UTC date. Without .In(loc), a server running in
		// UTC would bucket a transition at 00:30 AEST (= 14:30 UTC the day
		// before) into the preceding UTC date, producing a zero count for the
		// correct local date.
		timestamps = append(timestamps, time.Unix(ts, 0).In(loc))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Build all period keys in range, then count events per period.
	periods := velocityPeriods(granularity, since, now)
	counts := make(map[string]int, len(periods))
	for _, p := range periods {
		counts[p] = 0
	}
	for _, ts := range timestamps {
		key := velocityPeriodKey(granularity, ts)
		if _, ok := counts[key]; ok {
			counts[key]++
		}
	}

	result := make([]VelocityBucket, len(periods))
	for i, p := range periods {
		result[i] = VelocityBucket{Period: p, Count: counts[p]}
	}
	return result, nil
}

// velocityPeriods returns the ordered list of period keys from since to now
// (inclusive) for the given granularity.
func velocityPeriods(granularity string, since, now time.Time) []string {
	var periods []string
	switch granularity {
	case "daily":
		cur := time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, since.Location())
		end := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		for !cur.After(end) {
			periods = append(periods, cur.Format("2006-01-02"))
			cur = cur.AddDate(0, 0, 1)
		}
	case "weekly":
		cur := isoWeekMonday(since)
		end := isoWeekMonday(now)
		for !cur.After(end) {
			year, week := cur.ISOWeek()
			periods = append(periods, fmt.Sprintf("%04d-W%02d", year, week))
			cur = cur.AddDate(0, 0, 7)
		}
	case "monthly":
		cur := time.Date(since.Year(), since.Month(), 1, 0, 0, 0, 0, since.Location())
		end := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		for !cur.After(end) {
			periods = append(periods, cur.Format("2006-01"))
			cur = cur.AddDate(0, 1, 0)
		}
	}
	return periods
}

// velocityPeriodKey returns the bucket label for a given timestamp under the
// requested granularity.
func velocityPeriodKey(granularity string, t time.Time) string {
	switch granularity {
	case "daily":
		return t.Format("2006-01-02")
	case "monthly":
		return t.Format("2006-01")
	default: // weekly
		year, week := t.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", year, week)
	}
}

// isoWeekMonday returns the Monday of the ISO week that contains t,
// truncated to midnight in t's location.
func isoWeekMonday(t time.Time) time.Time {
	weekday := int(t.Weekday())
	if weekday == 0 {
		weekday = 7 // Sunday = 7 in ISO 8601
	}
	monday := t.AddDate(0, 0, -(weekday - 1))
	return time.Date(monday.Year(), monday.Month(), monday.Day(), 0, 0, 0, 0, t.Location())
}

// ScanArtifactRows scans a *sql.Rows result set of the standard artifact
// projection (path, slug, lineage, idx, stage, type, status, title,
// frontmatter_json, mtime, created, rel_path) into []*ArtifactRow. It is
// exported so other packages (e.g. internal/release) can reuse the scan logic.
func ScanArtifactRows(rows *sql.Rows) ([]*ArtifactRow, error) {
	out, _, err := scanRows(rows)
	return out, err
}

func scanRows(rows *sql.Rows) ([]*ArtifactRow, int, error) {
	var out []*ArtifactRow
	for rows.Next() {
		var r ArtifactRow
		var fmJSON string
		var mtimeUnix int64
		var createdUnix int64
		var riceScore sql.NullFloat64
		if err := rows.Scan(
			&r.Path, &r.Slug, &r.Lineage, &r.Index, &r.Stage,
			&r.Type, &r.Status, &r.Title, &fmJSON, &mtimeUnix, &createdUnix, &r.RelPath, &riceScore,
		); err != nil {
			return nil, 0, err
		}
		r.Mtime = time.Unix(mtimeUnix, 0)
		if createdUnix != 0 {
			r.Created = time.Unix(createdUnix, 0)
		}
		_ = json.Unmarshal([]byte(fmJSON), &r.FM)
		r.Assignees = r.FM.Assignees
		if riceScore.Valid {
			r.RiceScore = &riceScore.Float64
		}
		out = append(out, &r)
	}
	return out, len(out), rows.Err()
}
