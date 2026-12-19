// SPDX-License-Identifier: AGPL-3.0-or-later

// Package project holds per-project runtime state.
package project

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/architecture"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/devops"
	kgit "github.com/kaos-control/kaos-control/internal/git"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/ideachat"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
	"github.com/kaos-control/kaos-control/internal/release"
	"github.com/kaos-control/kaos-control/internal/scheduler"
	"github.com/kaos-control/kaos-control/internal/triage"
	kwatcher "github.com/kaos-control/kaos-control/internal/watcher"
	"github.com/kaos-control/kaos-control/internal/workflow"
)

// Project is the runtime services container for one registered project.
type Project struct {
	Entry *config.ProjectEntry

	// Cfg is the cached lifecycle/config.yaml snapshot. It is swapped by
	// ReloadConfig after a live edit, so reads must go through Config()
	// (not this field directly) to observe reloads safely. cfgMu guards it.
	Cfg   *config.Project
	cfgMu sync.RWMutex

	// switchMu serialises provider switch/restore/template-apply operations
	// (each a read-decide-write cycle against operations.yaml) so concurrent
	// callers cannot race and clobber each other's operations state.
	switchMu sync.Mutex

	Idx            *index.Index
	Git            *kgit.Repo // nil if the project directory is not a git repo
	Hub            *hub.Hub
	Watcher        *kwatcher.Watcher
	Workflow       *workflow.Engine
	Locks          *lock.Manager
	Agents         *agent.Manager       // nil if no agents configured
	IdeaChatStore  *ideachat.Store      // per-project conversational idea-capture sessions
	DevopsRunner   *devops.Runner       // manages active pipeline runs
	DevopsLogs     *devops.LogStore     // persists run logs to ~/.kaos-control/devops/<project>/
	Scheduler      *scheduler.Scheduler // nil until StartScheduler is called
	SchedulerStore *scheduler.Store     // always set after Open()
	TriageMgr      *triage.Manager      // auto-triage of raw idea artifacts
	ReleaseSync    *release.DiskSync    // disk sync for release markdown files

	// Providers is the app-level LLM provider list (snapshotted from
	// OpenOptions.Providers at Open time), used by RecoveryProber to resolve
	// a primary_provider name to its base_url for health probing.
	Providers []config.Provider

	// RecoveryProber watches for agents in failover and announces when their
	// primary provider becomes reachable again. Not started until
	// StartRecoveryProber is called.
	RecoveryProber *RecoveryProber

	// operations is the git-ignored runtime-state store (operations.yaml) —
	// active-vs-primary provider state, reachability, disconnect counters,
	// and failover history. Access it via Operations().
	operations *Operations

	// watcherDone is closed when the watcher goroutine exits.
	// Close() waits on this before closing the index DB.
	watcherDone <-chan struct{}
	// recoveryProberDone is closed when the recovery prober goroutine exits.
	// Close() waits on this before closing the index DB.
	recoveryProberDone <-chan struct{}
}

// OpenOptions configures optional parameters for Open.
type OpenOptions struct {
	MaxConcurrentAgents        int
	MaxConcurrentSchedulerJobs int
	SchedulerRunRetentionDays  int
	Providers                  []config.Provider     // app-level LLM providers
	AgentCfg                   config.AppAgentConfig // precheck timeout + bypass-permissions flag

	// DevopsLogDir is the base directory for pipeline run logs.
	// Logs are stored at DevopsLogDir/<project-name>/<run_id>.log.
	// If empty, defaults to filepath.Dir(dbDir), placing logs at
	// <appHome>/devops/<project> (e.g. ~/.kaos-control/devops/<project> when
	// dbDir = ~/.kaos-control/data).
	DevopsLogDir string

	// HookServerAddr is the address the hook-helper binary should POST
	// permission requests to (e.g. "127.0.0.1:9600"). Required for
	// claude-mediated agents; ignored by other drivers.
	HookServerAddr string
	// HookBinaryPath is the absolute path to the kaos-control binary used as
	// the hook-helper command. If empty, os.Executable() is used at run time.
	HookBinaryPath string

	// SkipArchitectureScaffold disables the EnsureArchitectureScaffold call on
	// Open (which otherwise seeds the shipped catalog + decisions/standards
	// into the project). Off in production; used by tests that need a
	// controlled, un-augmented catalog.
	SkipArchitectureScaffold bool
}

// Open loads the project config, opens the SQLite index, scans the lifecycle tree,
// and initialises the git repo wrapper and event hub.
// dbDir is the app-level data directory; per-project DBs live at dbDir/<name>/index.db.
func Open(entry *config.ProjectEntry, dbDir string, opts OpenOptions) (*Project, error) {
	cfg, err := config.LoadProject(entry.Path)
	if err != nil {
		return nil, fmt.Errorf("project %q: loading config: %w", entry.Name, err)
	}
	if err := config.ValidateAgentProviders(cfg, opts.Providers); err != nil {
		return nil, fmt.Errorf("project %q: %w", entry.Name, err)
	}

	ops, err := LoadOperations(entry.Path)
	if err != nil {
		return nil, fmt.Errorf("project %q: loading operations state: %w", entry.Name, err)
	}

	// Retrofit lifecycle/architecture/ for existing projects that predate it
	// (or whose tree is missing/incomplete): idempotent, skip-if-exists.
	if !opts.SkipArchitectureScaffold {
		if _, err := architecture.EnsureArchitectureScaffold(entry.Path); err != nil {
			slog.Warn("project: failed to reconcile architecture scaffold", "name", entry.Name, "err", err)
		}
	}

	// Open git first so the index can use it for created-date backfill during scan.
	var gitRepo *kgit.Repo
	if kgit.IsRepo(entry.Path) {
		gitRepo, err = kgit.Open(entry.Path)
		if err != nil {
			slog.Warn("project: failed to open git repo", "name", entry.Name, "err", err)
		}
	} else {
		slog.Info("project: not a git repo, write operations will not commit", "name", entry.Name)
	}

	// Create hub and workflow engine before opening the index so the startup
	// Scan can auto-transition any artifacts with stale status.
	h := hub.New()
	wf := workflow.New(cfg.Transitions)

	dbPath := filepath.Join(dbDir, entry.Name, "index.db")
	idxOpts := []index.Option{
		index.WithIgnore(cfg.Ignore),
		index.WithHub(h),
		index.WithWorkflow(wf),
	}
	if gitRepo != nil {
		idxOpts = append(idxOpts, index.WithGit(gitRepo))
	}
	idx, err := index.Open(dbPath, entry.Path, cfg.Stages, idxOpts...)
	if err != nil {
		return nil, fmt.Errorf("project %q: opening index: %w", entry.Name, err)
	}

	// Prune stale events on startup according to retention config.
	_ = idx.PruneEvents(cfg.Feed.RetentionDays, cfg.Feed.MaxEvents)

	w, err := kwatcher.New(entry.Path, idx, h, cfg.Ignore...)
	if err != nil {
		slog.Warn("project: failed to create watcher", "name", entry.Name, "err", err)
		w = nil
	}

	// Wire the git-status broadcast callback so the watcher can signal
	// external git state changes (branch checkout, git add) via WebSocket.
	if w != nil && gitRepo != nil {
		w.SetGitStatusCallback(func() {
			if summary, err := gitRepo.Status(); err == nil {
				h.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		})
	}

	// Wire the release handler so watcher-driven changes to lifecycle/releases/
	// upsert/delete via the store and broadcast release.changed WS events.
	// The ExpectedEvents set is populated later (after the releaseSync is built).
	releaseExpected := release.NewExpectedEvents()
	if w != nil {
		releaseStore := release.NewStore(idx.DB())
		rh := kwatcher.NewReleaseHandler(releaseStore, entry.Name, releaseExpected, h)
		w.SetReleaseCallback(rh.Handle)
	}

	locks := lock.New(idx, h)

	// Build the triage manager.
	triageDeps := triage.Deps{
		Idx:         idx,
		Locks:       locks,
		Workflow:    wf,
		Hub:         h,
		Agents:      cfg.Agents,
		ProjectRoot: entry.Path,
		Git:         gitRepo,
	}
	triageMgr := triage.New(triageDeps, triage.Options{})

	// Wire the triage callback to the watcher so raw ideas are triaged on create/modify.
	if w != nil {
		w.SetTriageCallback(func(relPath string) {
			if _, err := triageMgr.Trigger(context.Background(), relPath, triage.TriggerWatcher); err != nil {
				slog.Warn("triage: watcher trigger failed", "path", relPath, "err", err)
			}
		})
	}

	// Startup re-scan: enqueue any raw ideas that were present when the server
	// started (the watcher only covers live changes). Runs in a goroutine so
	// Open returns before potentially-slow LLM calls begin.
	go triage.RescanRaw(context.Background(), triageMgr, idx)

	maxConcurrent := opts.MaxConcurrentAgents
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}

	var agentMgr *agent.Manager
	if len(cfg.Agents) > 0 {
		runsLogDir := filepath.Join(dbDir, entry.Name, "runs")
		providers := opts.Providers
		agentMgr = agent.New(cfg.Agents, maxConcurrent, idx, gitRepo, h, locks, wf, entry.Path, runsLogDir, providers, opts.AgentCfg)
		agentMgr.SetProjectName(entry.Name)
		agentMgr.SetProjectConfig(cfg)
		if opts.HookServerAddr != "" {
			agentMgr.ConfigureHookDriver(opts.HookServerAddr, opts.HookBinaryPath)
		}
		agentMgr.EffectiveProvider = func(agentName string) (provider, model string, ok bool) {
			state, ok := ops.AgentState(agentName)
			if !ok {
				return "", "", false
			}
			return state.Active.Provider, state.Active.Model, true
		}
		agentMgr.OnProviderDisconnect = func(providerName string, at time.Time) {
			recorded, err := ops.RecordDisconnect(providerName, at, agent.ProviderDisconnectCollapseWindow)
			if err != nil {
				slog.Warn("project: recording provider disconnect", "name", entry.Name, "provider", providerName, "err", err)
				return
			}
			if recorded {
				// FR-10.1: a new (non-collapsed) occurrence — logged distinctly
				// from a disconnect that collapsed into the active backoff
				// window (Resolved Question 1), which doesn't move the
				// rolling-hour counter.
				slog.Info("project: provider disconnect recorded", "name", entry.Name, "provider", providerName)
			}
		}
	}

	// Determine the base directory for devops run logs.
	// Default to the parent of dbDir so that, with the standard layout where
	// dbDir = ~/.kaos-control/data, logs land at ~/.kaos-control/devops/<project>
	// as specified in the backend plan.
	devopsLogDir := opts.DevopsLogDir
	if devopsLogDir == "" {
		devopsLogDir = filepath.Dir(dbDir)
	}
	logStore := devops.NewLogStore(devopsLogDir)
	devopsRunner := devops.NewRunner()

	// Reconcile orphaned pipeline runs left "Running" by a prior process
	// (crash, restart, or a run goroutine that ended without persisting a
	// terminal status). devopsRunner was just created, so no run is live yet
	// — anything still showing as in-progress from disk cannot actually be
	// running. Runs in a goroutine so a large backlog of logs doesn't delay
	// Open().
	go func() {
		if n, err := logStore.ReconcileOrphanedRuns(entry.Name, devopsRunner.IsRunningID); err != nil {
			slog.Warn("project: reconcile orphaned devops runs", "name", entry.Name, "err", err)
		} else if n > 0 {
			slog.Info("project: reconciled orphaned devops runs at startup", "name", entry.Name, "count", n)
		}
	}()

	// runInfoMu guards runInfos, which tracks start time + slug for each
	// in-flight run so the completion event can assemble the RunRecord.
	type runStartInfo struct {
		startedAt time.Time
		slug      string
	}
	var runInfoMu sync.Mutex
	runInfos := make(map[string]runStartInfo)

	devopsRunner.SetEventHook(func(runID, eventType string, payload any) {
		logStore.WriteEvent(entry.Name, runID, eventType, payload)

		switch eventType {
		case devops.EventRunStarted:
			if p, ok := payload.(devops.RunStartedPayload); ok {
				runInfoMu.Lock()
				runInfos[runID] = runStartInfo{startedAt: time.Now().UTC(), slug: p.Pipeline}
				runInfoMu.Unlock()
			}
		case devops.EventRunCompleted:
			if p, ok := payload.(devops.RunCompletedPayload); ok {
				runInfoMu.Lock()
				info, found := runInfos[runID]
				if found {
					delete(runInfos, runID)
				}
				runInfoMu.Unlock()

				if found {
					endedAt := time.Now().UTC()
					rec := devops.RunRecord{
						RunID:      runID,
						Slug:       info.slug,
						StartedAt:  info.startedAt.Format(time.RFC3339),
						EndedAt:    endedAt.Format(time.RFC3339),
						DurationMs: int64(p.DurationSeconds * 1000),
						Status:     p.Status,
						LogRef:     runID + ".log",
					}
					if err := logStore.WriteRecord(entry.Name, rec); err != nil {
						slog.Error("devops: write run record", "run_id", runID, "err", err)
					}
					if _, err := logStore.PruneOldRuns(entry.Name, info.slug, 50, devopsRunner.IsRunningID); err != nil {
						slog.Warn("devops: prune old runs", "project", entry.Name, "slug", info.slug, "err", err)
					}
				}
			}
		}
	})

	// Scheduler store is always created so the HTTP API can serve job CRUD
	// even when no scheduler goroutine is running.
	schedulerStore := scheduler.NewStore(idx.DB())

	// Prune old scheduler runs according to retention config.
	retentionDays := opts.SchedulerRunRetentionDays
	if retentionDays <= 0 {
		retentionDays = 90
	}
	if err := schedulerStore.PruneOldRuns(retentionDays); err != nil {
		slog.Warn("project: pruning old scheduler runs", "name", entry.Name, "err", err)
	}

	// Build the scheduler engine.
	maxSchedulerWorkers := opts.MaxConcurrentSchedulerJobs
	if maxSchedulerWorkers <= 0 {
		maxSchedulerWorkers = 2
	}
	schedulerLogDir := filepath.Join(dbDir, entry.Name, "scheduler-runs")
	sched := scheduler.New(schedulerStore, agentMgr, h, entry.Path, schedulerLogDir, maxSchedulerWorkers)

	releaseSync := release.NewDiskSync(releaseExpected)

	// Startup release sync: rehydrate DB from disk or backfill disk from DB.
	go startupReleaseSyncTyped(entry.Name, entry.Path, release.NewStore(idx.DB()))

	p := &Project{
		Entry:          entry,
		Cfg:            cfg,
		Idx:            idx,
		Git:            gitRepo,
		Hub:            h,
		Watcher:        w,
		Workflow:       wf,
		Locks:          locks,
		Agents:         agentMgr,
		IdeaChatStore:  ideachat.NewStore(),
		DevopsRunner:   devopsRunner,
		DevopsLogs:     logStore,
		Scheduler:      sched,
		SchedulerStore: schedulerStore,
		TriageMgr:      triageMgr,
		ReleaseSync:    releaseSync,
		Providers:      opts.Providers,
		operations:     ops,
	}
	p.RecoveryProber = newRecoveryProber(p)

	// Wire the config-reload callback so watcher-driven changes to
	// lifecycle/config.yaml (including external edits, e.g. Obsidian sync)
	// take effect without a server restart. Safe to close over p here: the
	// watcher goroutine is only started later via StartWatcher, by which
	// point p is fully constructed.
	if w != nil {
		w.SetConfigCallback(func() {
			if err := p.ReloadConfig(); err != nil {
				slog.Warn("project: config reload failed", "name", entry.Name, "err", err)
			} else {
				slog.Info("project: config reloaded", "name", entry.Name, "agents", len(p.Config().Agents))
			}
		})
	}

	return p, nil
}

// StartWatcher launches the fsnotify watcher goroutine.
// It returns immediately; the watcher runs until ctx is cancelled.
// Close() will wait for the goroutine to fully exit before closing the index,
// preventing "sql: database is closed" errors from in-flight debounce callbacks.
func (p *Project) StartWatcher(ctx context.Context) {
	if p.Watcher == nil {
		return
	}
	done := make(chan struct{})
	p.watcherDone = done
	go func() {
		defer close(done)
		// Backstop: a panic in the watcher's event loop must not take the whole
		// server down (per-request panics are already caught by the HTTP
		// Recoverer, but background goroutines have no such net). Debounced
		// handlers have their own recover in watcher.fire; this covers the loop.
		defer func() {
			if r := recover(); r != nil {
				slog.Error("watcher goroutine panicked; recovered to keep the server alive",
					"project", p.Entry.Name, "panic", r, "stack", string(debug.Stack()))
			}
		}()
		if err := p.Watcher.Start(ctx); err != nil {
			slog.Error("watcher stopped with error", "project", p.Entry.Name, "err", err)
		}
	}()
}

// StartLockReaper launches the lock reaper goroutine.
func (p *Project) StartLockReaper(ctx context.Context) {
	p.Locks.StartReaper(ctx)
}

// StartSessionReaper launches the idea-chat session reaper goroutine.
// The reaper exits when ctx is cancelled.
func (p *Project) StartSessionReaper(ctx context.Context) {
	p.IdeaChatStore.StartReaper(ctx)
}

// StartScheduler launches the scheduler goroutines. It is a no-op if the
// scheduler was not created during Open.
func (p *Project) StartScheduler(ctx context.Context) {
	if p.Scheduler == nil {
		return
	}
	p.Scheduler.Start(ctx)
}

// StartRecoveryProber launches the background primary-provider recovery
// prober goroutine. It returns immediately; the goroutine runs until ctx is
// cancelled. Close() waits for it to fully exit before closing the index.
func (p *Project) StartRecoveryProber(ctx context.Context) {
	p.recoveryProberDone = p.RecoveryProber.Start(ctx)
}

// Close releases resources held by the project.
// It waits for the watcher goroutine to fully stop before closing the index
// so that in-flight debounce callbacks cannot touch the DB after it is closed.
func (p *Project) Close() error {
	// Stop the scheduler first so its goroutines can no longer touch the DB.
	if p.Scheduler != nil {
		p.Scheduler.Stop()
	}
	// Cancel background agent-manager work (e.g. Claude Code version probe) so
	// no helper subprocess outlives the project.
	if p.Agents != nil {
		p.Agents.Close()
	}
	// Stop the triage manager so in-flight runs complete before the DB closes.
	if p.TriageMgr != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		p.TriageMgr.Stop(stopCtx)
	}
	if p.watcherDone != nil {
		select {
		case <-p.watcherDone:
		case <-time.After(5 * time.Second):
			slog.Warn("project: timed out waiting for watcher to stop", "name", p.Entry.Name)
		}
	}
	if p.recoveryProberDone != nil {
		select {
		case <-p.recoveryProberDone:
		case <-time.After(5 * time.Second):
			slog.Warn("project: timed out waiting for recovery prober to stop", "name", p.Entry.Name)
		}
	}
	return p.Idx.Close()
}

// LifecycleDir returns the absolute path to the lifecycle/ directory.
func (p *Project) LifecycleDir() string {
	return filepath.Join(p.Entry.Path, "lifecycle")
}

// Operations returns the project's runtime-state store (operations.yaml) —
// active-vs-primary provider state, reachability, disconnect counters, and
// failover history. Always non-nil after Open.
func (p *Project) Operations() *Operations {
	return p.operations
}

// Config returns the current lifecycle/config.yaml snapshot. Callers must use
// this instead of reading the Cfg field directly, since ReloadConfig may swap
// it concurrently.
func (p *Project) Config() *config.Project {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()
	return p.Cfg
}

// SetConfig replaces the cached config snapshot.
func (p *Project) SetConfig(cfg *config.Project) {
	p.cfgMu.Lock()
	p.Cfg = cfg
	p.cfgMu.Unlock()
}

// ReloadConfig re-reads lifecycle/config.yaml from disk and, if it parses and
// validates successfully, swaps the cached config and refreshes the live
// agent roster so newly added/edited agents are usable without a restart.
// On failure the previous config remains active and the error is returned.
func (p *Project) ReloadConfig() error {
	cfg, err := config.LoadProject(p.Entry.Path)
	if err != nil {
		return fmt.Errorf("project %q: reloading config: %w", p.Entry.Name, err)
	}
	p.SetConfig(cfg)
	if p.Agents != nil {
		p.Agents.SetAgents(cfg.Agents)
		p.Agents.SetProjectConfig(cfg)
	}
	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{Type: "config.reloaded", Payload: map[string]any{
			"agents": len(cfg.Agents),
		}})
	}
	return nil
}

// BranchForLineage returns the branch name for a lineage using the project's template.
func (p *Project) BranchForLineage(lineage, slug string) string {
	return kgit.BranchNameFor(p.Config().Git.BranchTemplate, slug, lineage)
}

// startupReleaseSyncTyped rebuilds the releases cache from disk on project open.
//
// Markdown is authoritative (release-artefacts-9.md DR-2/DR-3): disk always wins
// on load. Rehydrate upserts every release file into the cache and prunes cache
// rows whose file no longer exists — so a populated cache with an empty
// lifecycle/releases/ directory yields zero releases (no DB→disk backfill).
//
// Runs in a goroutine so Open returns immediately; failures are logged but do
// not prevent the project from loading.
func startupReleaseSyncTyped(projectID, projectRoot string, store *release.Store) {
	result, err := release.Rehydrate(context.Background(), store, projectID, projectRoot)
	if err != nil {
		slog.Warn("release startup sync: rehydrate failed", "project", projectID, "err", err)
		return
	}
	slog.Info("release startup sync: rehydrated", "project", projectID,
		"inserted", result.Inserted, "skipped", result.Skipped, "pruned", result.Pruned)
}
