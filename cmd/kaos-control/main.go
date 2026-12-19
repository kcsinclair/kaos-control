// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kaos-control/kaos-control/cmd/kaos-control/agentscmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/artifactscmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/authcmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/defectscmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/devopscmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/hookcmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/lintcmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/mcpcmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/projectcmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/questionscmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/queuecmd"
	"github.com/kaos-control/kaos-control/cmd/kaos-control/reportscmd"
	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/architecture"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/backfillcmd"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/directives"
	khttp "github.com/kaos-control/kaos-control/internal/http"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/initcmd"
	"github.com/kaos-control/kaos-control/internal/migratecmd"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/queue"
	"github.com/kaos-control/kaos-control/internal/releasescmd"
	"github.com/kaos-control/kaos-control/web"
)

var version = "dev"

const usage = `kaos-control — lifecycle management for turning ideas into releases.

Usage:
  kaos-control -d [-config <path>]      Start the HTTP server (daemon mode)
  kaos-control serve [-config <path>]   Start the HTTP server (equivalent to -d)
  kaos-control <command> [flags]

Commands:
  serve              Start the HTTP server (same as -d/--daemon)
  init               Initialise a new project directory
  auth               Manage users, passwords, and API tokens
  artifacts          Query, inspect, view lineages, and transition artifacts
  questions          List and answer open questions on blocked artifacts
  doctor             Validate project artifacts, lineage rules, and directives
  lint               Alias for doctor (supports --fix for safe auto-repairs)
  project            List, register, and dynamically reload projects
  releases           Inspect release health (show) or rehydrate releases
  defects            List defects or raise a defect from an agent run
  reports            View aggregated agent usage, cost, and token reports
  queue              Inspect, enqueue, cancel, pause, and resume the work queue
  agents             List agents, run/inspect/stream logs, and kill agent runs
  mcp                Run the stdio Model Context Protocol (MCP) server bridge
  devops             DevOps operations against a registered project
  hook-helper        PreToolUse hook helper (called by Claude Code)
  backfill-created   Add created: frontmatter to legacy artefacts using
                     filesystem birth time
  backfill           One-off data backfill utilities
                       backfill agent-run-metrics --project <id>
  migrate-directives Upgrade a project from a single CLAUDE.md to the
                     AGENTS.md-primary directive set

Flags:
  -d, --daemon       Start the foreground HTTP server (required to run the server)
  -config <path>     Path to app config.yaml (daemon mode only)
  --version, -V      Print version, copyright, and licence
  --help, -h         Print this usage guide

Run 'kaos-control <command> --help' for command-specific usage.
`

// printVersion writes the three-line release header to stdout: project + URL,
// copyright, licence. Called from the --version / -V CLI flag.
func printVersion() {
	fmt.Printf("kaos-control %s      https://github.com/kcsinclair/kaos-control\n", version)
	fmt.Println("Copyright (c) 2026 Keith Sinclair <keith@sinclair.org.au>")
	fmt.Println("Licensed under the GNU AGPL v3.0 or later.")
}

func main() {
	if len(os.Args) == 1 {
		// No command given — treat as a usage error (Resolved Q3): write the
		// usage guide to stderr and exit non-zero. No side effects on this path.
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	// Strip -d/--daemon/-daemon from os.Args before flag.Parse runs in run().
	// Accept any position so -d -config x and -config x -d both work (Resolved Q1).
	daemon := false
	{
		filtered := os.Args[:1]
		for _, a := range os.Args[1:] {
			switch a {
			case "-d", "--daemon", "-daemon":
				daemon = true
			default:
				filtered = append(filtered, a)
			}
		}
		os.Args = filtered
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "init":
			if err := initcmd.Run(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		case "auth":
			os.Exit(authcmd.Run(os.Args[2:]))
		case "artifacts":
			os.Exit(artifactscmd.Run(os.Args[2:]))
		case "questions":
			os.Exit(questionscmd.Run(os.Args[2:]))
		case "doctor", "lint":
			os.Exit(lintcmd.Run(os.Args[2:]))
		case "project":
			os.Exit(projectcmd.Run(os.Args[2:]))
		case "defects":
			os.Exit(defectscmd.Run(os.Args[2:]))
		case "reports":
			os.Exit(reportscmd.Run(os.Args[2:]))
		case "queue":
			os.Exit(queuecmd.Run(os.Args[2:]))
		case "agents":
			os.Exit(agentscmd.Run(os.Args[2:]))
		case "mcp":
			os.Exit(mcpcmd.Run(os.Args[2:]))
		case "devops":
			os.Exit(devopscmd.Run(os.Args[2:]))
		case "hook-helper":
			hookcmd.Run(os.Args[2:])
			return
		case "backfill-created":
			if err := backfillcmd.Run(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		case "migrate-directives":
			if err := migratecmd.Run(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		case "backfill":
			if err := runBackfill(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		case "releases":
			os.Exit(releasescmd.Run(os.Args[2:]))
		case "serve":
			// Strip "serve" so flag.Parse in run() sees only server flags.
			os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
			daemon = true
		case "--help", "-help", "-h":
			fmt.Print(usage)
			os.Exit(0)
		case "--version", "-version", "-V":
			printVersion()
			os.Exit(0)
		default:
			arg := os.Args[1]
			if strings.HasPrefix(arg, "-") {
				// -config is valid with -d; let the daemon check below decide
				// whether to proceed or reject (F3: server requires explicit opt-in).
				if arg == "-config" || arg == "--config" ||
					strings.HasPrefix(arg, "-config=") ||
					strings.HasPrefix(arg, "--config=") {
					break
				}
				fmt.Fprintf(os.Stderr, "unknown flag %q\n\n%s", arg, usage)
				os.Exit(1)
			}
			fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n%s", arg, usage)
			os.Exit(1)
		}
	}

	if !daemon {
		fmt.Fprintf(os.Stderr, "error: no command given; use -d/--daemon or 'serve' to start the server\n\n%s", usage)
		os.Exit(2)
	}

	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	setupLogging()

	var cfgPath string
	flag.StringVar(&cfgPath, "config", defaultConfigPath(), "path to app config.yaml")
	flag.Parse()

	khttp.Version = version

	appCfg, err := config.LoadApp(cfgPath)
	if err != nil {
		return fmt.Errorf("loading config from %s: %w", cfgPath, err)
	}

	// Load the project registry.
	entries, err := config.LoadProjectRegistry(appCfg.ProjectsDir)
	if err != nil {
		return fmt.Errorf("loading project registry from %s: %w", appCfg.ProjectsDir, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Bind the TCP listener before opening projects so the port is reachable
	// from the moment startup begins. Index scans on large repos can take
	// time; previously the UI looked hung because nothing was listening yet.
	// httpSrv.Serve isn't called until after projects are opened, so requests
	// land in the OS accept queue and complete once Serve runs.
	ln, err := net.Listen("tcp", appCfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", appCfg.Server.Listen, err)
	}
	slog.Info("listener bound; opening projects", "addr", ln.Addr().String())

	// Resolve the binary path once so hook-helper invocations are stable.
	selfBinary, err := os.Executable()
	if err != nil {
		slog.Warn("could not resolve binary path; claude-mediated agents will use os.Executable() at run time", "err", err)
		selfBinary = ""
	}

	// Build OpenOptions once; reused for runtime project registration.
	opts := project.OpenOptions{
		MaxConcurrentAgents:        appCfg.Limits.MaxConcurrentAgents,
		MaxConcurrentSchedulerJobs: appCfg.Limits.MaxConcurrentSchedulerJobs,
		SchedulerRunRetentionDays:  appCfg.Limits.SchedulerRunRetentionDays,
		Providers:                  appCfg.Providers,
		AgentCfg:                   appCfg.Agent,
		// DevopsLogDir: store pipeline run logs at <appHome>/devops/<project>,
		// e.g. ~/.kaos-control/devops/<project>. This is the directory that
		// contains config.yaml, which is the app home directory.
		DevopsLogDir:   filepath.Dir(cfgPath),
		HookServerAddr: appCfg.Server.Listen,
		HookBinaryPath: selfBinary,
	}

	// Wire the directive generator in as the Architecture Wizard's optional
	// scaffolding step (FR-17/FR-18). Registered once at startup; until this
	// runs the wizard reports scaffolding as unavailable.
	architecture.RegisterScaffolder(directives.Scaffolder{})

	// Open each project (loads config + opens/scans SQLite index).
	// Each project gets its own derived context so that UnregisterProject can
	// cancel only that project's goroutines without affecting others.
	projects := make(map[string]*project.Project, len(entries))
	startupCancels := make(map[string]context.CancelFunc, len(entries))
	for _, e := range entries {
		slog.Info("opening project", "name", e.Name, "path", e.Path)
		p, err := project.Open(e, appCfg.DataDir, opts)
		if err != nil {
			// Log and skip — don't prevent other projects from loading.
			slog.Error("failed to open project", "name", e.Name, "err", err)
			continue
		}
		projects[e.Name] = p
		// #nosec G118 -- cancel is stored in startupCancels and handed to srv.TrackCancel below
		pCtx, cancel := context.WithCancel(ctx)
		startupCancels[e.Name] = cancel
		p.StartWatcher(pCtx)
		p.StartLockReaper(pCtx)
		p.StartSessionReaper(pCtx)
		p.StartScheduler(pCtx)
		p.StartRecoveryProber(pCtx)
	}

	// Open the queue database (app-level, shared across all projects).
	queueStore, err := queue.Open(filepath.Join(appCfg.DataDir, "queue.db"))
	if err != nil {
		slog.Warn("failed to open queue database; agent work queue will be unavailable", "err", err)
		queueStore = nil
	}
	if queueStore != nil {
		if err := queueStore.RecoverOrphans(); err != nil {
			slog.Warn("queue: orphan recovery failed", "err", err)
		}
	}

	// Open the auth database (accounts + sessions, shared across projects).
	authStore, err := auth.Open(
		filepath.Join(appCfg.DataDir, "auth.db"),
		appCfg.Auth.SessionTTL,
	)
	if err != nil {
		slog.Warn("failed to open auth database; authentication will be unavailable", "err", err)
		authStore = nil
	}
	if authStore != nil {
		if count, cerr := authStore.UserCount(); cerr == nil && count == 0 {
			slog.Warn("No users found. Create the first admin user with: kaos-control auth create-user --email <email> --name <name> --admin")
		}
	}

	publicHost := appCfg.Server.PublicHost
	if publicHost == "" {
		publicHost = os.Getenv("KAOS_PUBLIC_HOST")
	}

	// Build the app-level hub for queue broadcast events.
	appHub := hub.New()

	// Build the server first so that the queue's project lookup can use
	// srv.GetProject — a mutex-protected accessor — rather than reading
	// the raw projects map directly. This eliminates data races between
	// concurrent project CRUD requests and queue dispatch.
	srv := khttp.New(khttp.ServerConfig{
		Listen:     appCfg.Server.Listen,
		Listener:   ln, // pre-bound; see net.Listen above
		TLSOn:      appCfg.Server.TLS.Enabled,
		TLSCert:    appCfg.Server.TLS.CertFile,
		TLSKey:     appCfg.Server.TLS.KeyFile,
		Frontend:   web.FS,
		Auth:       authStore,
		AppCfg:     appCfg,
		AppCfgPath: cfgPath,
		PublicHost: publicHost,
		AppHub:     appHub,
		// Queue wired below after creation.
		ProjectsDir:        appCfg.ProjectsDir,
		DataDir:            appCfg.DataDir,
		ProjectOpenOptions: opts,
	}, projects)

	// Register cancel functions for startup projects so that UnregisterProject
	// can cleanly stop their goroutines at runtime.
	for name, cancel := range startupCancels {
		srv.TrackCancel(name, cancel)
	}

	// Build the queue dispatcher after the server so the lookup closure can go
	// through the server's mutex-protected GetProject.
	var queueDispatcher *queue.Dispatcher
	if queueStore != nil {
		projectLookup := func(name string) (queue.ProjectAccess, bool) {
			p, ok := srv.GetProject(name)
			if !ok || p.Agents == nil {
				return queue.ProjectAccess{}, false
			}
			return queue.ProjectAccess{
				StartRun: func(runCtx context.Context, agentName, targetPath string) (string, error) {
					return p.Agents.StartRun(runCtx, agentName, targetPath, "", nil)
				},
				ArtifactStatus: func(relPath string) string {
					row, err := p.Idx.Get(relPath)
					if err != nil || row == nil {
						return ""
					}
					return row.Status
				},
				Hub: p.Hub,
				FailoverPolicy: func() queue.FailoverPolicy {
					eff := p.Config().EffectiveFailoverConfig()
					switchover := p.Config().EffectiveSwitchoverPolicy()
					return queue.FailoverPolicy{
						Enabled:            eff.Enabled != nil && *eff.Enabled,
						AutoSwitch:         switchover.AutomatedSwitchover,
						SwitchOnKinds:      eff.SwitchOnKinds,
						MaxFailoversPerRun: eff.MaxFailoversPerRun,
						Actions:            switchover.Actions,
					}
				},
				AgentFailoverInfo: func(agentName string) (queue.AgentFailoverInfo, bool) {
					ag, ok := p.Agents.GetAgent(agentName)
					if !ok || ag.FallbackProvider == "" {
						return queue.AgentFailoverInfo{}, false
					}
					return queue.AgentFailoverInfo{FallbackProvider: ag.FallbackProvider, FallbackModel: ag.FallbackModel}, true
				},
				ProbeProviderHealth: func(probeCtx context.Context, providerName string) bool {
					for i := range appCfg.Providers {
						if appCfg.Providers[i].Name == providerName {
							return agent.ProbeProviderHealth(probeCtx, nil, appCfg.Providers[i], 2*time.Second)
						}
					}
					return false
				},
				SwitchAgentProvider: func(agentName, provider, model, reason string, isFailover bool) error {
					return p.SwitchAgentProvider(agentName, provider, model, reason, isFailover)
				},
				AgentActiveProvider: func(agentName string) (string, bool) {
					provider, _, ok := p.EffectiveAgentProvider(agentName)
					return provider, ok
				},
				IsAgentFailedOver: func(agentName string) bool {
					return p.IsAgentFailedOver(agentName)
				},
				FailoverProviderWide: func(provider, reason string, resetsAtUnix int64, bucket string) ([]string, []string, error) {
					return p.FailoverProviderWide(provider, reason, resetsAtUnix, bucket)
				},
				ProviderDisconnectCountLastHour: func(providerName string) int {
					return p.Operations().DisconnectCountSince(providerName, time.Now().Add(-1*time.Hour))
				},
				DetectPartialCommit: func(sinceUnix int64) (bool, error) {
					if p.Git == nil {
						return false, nil
					}
					commits, err := p.Git.CommitsSince(time.Unix(sinceUnix, 0))
					if err != nil {
						return false, err
					}
					return len(commits) > 0, nil
				},
				MarkAwaitingOperatorDecision: func(agentName, jobID string) error {
					return p.Operations().SetAwaitingOperatorDecision(agentName, jobID)
				},
				StartRunWithOptions: func(runCtx context.Context, agentName, targetPath, resumePrompt string, autoContinueCount int) (string, error) {
					return p.Agents.StartRunWithOptions(runCtx, agentName, targetPath, agent.StartRunOptions{
						ResumePrompt:      resumePrompt,
						AutoContinueCount: autoContinueCount,
					}, nil)
				},
				MaxAutoContinues: func(agentName string) int {
					ag, ok := p.Agents.GetAgent(agentName)
					if !ok || ag == nil {
						return 0
					}
					return config.EffectiveDefinitionOfDone(p.Config(), *ag).MaxAutoContinues
				},
				RecordFeedEvent: func(eventType, actor, artifactPath, runID, summary string) {
					ev := &index.EventRow{
						EventType: eventType,
						Timestamp: time.Now().Unix(),
						Actor:     actor,
						Summary:   summary,
					}
					if artifactPath != "" {
						ap := artifactPath
						ev.ArtifactPath = &ap
					}
					if runID != "" {
						rid := runID
						ev.RunID = &rid
					}
					if err := p.Idx.InsertEvent(ev); err == nil && p.Hub != nil {
						p.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: ev})
					}
				},
			}, true
		}
		queueDispatcher = queue.New(queueStore, projectLookup, appHub, queue.Config{})
		queueDispatcher.SetBlockedAgentsFunc(func() []queue.AgentKey {
			var blocked []queue.AgentKey
			for _, name := range srv.ProjectNames() {
				p, ok := srv.GetProject(name)
				if !ok {
					continue
				}
				for _, agentName := range p.PartiallyPausedAgents() {
					blocked = append(blocked, queue.AgentKey{Project: name, Agent: agentName})
				}
			}
			return blocked
		})
		queueDispatcher.Start(ctx)
		// Wire PauseQueue into startup projects and into the server so that
		// future RegisterProject calls also wire new projects automatically.
		for _, p := range projects {
			if p.Agents != nil {
				d := queueDispatcher
				p.Agents.PauseQueue = func(reason string) { d.Pause(reason) }
			}
		}
		srv.SetQueue(queueDispatcher)
	}

	return srv.ListenAndServe(ctx)
}

func setupLogging() {
	level := slog.LevelInfo
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		var l slog.Level
		if err := l.UnmarshalText([]byte(v)); err == nil {
			level = l
		}
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
}

func defaultConfigPath() string {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "kaos-control", "config.yaml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".kaos-control", "config.yaml")
}
