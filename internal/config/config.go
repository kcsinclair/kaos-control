// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kaos-control/kaos-control/internal/config/defaults"
	"github.com/kaos-control/kaos-control/internal/sandbox"
	"gopkg.in/yaml.v3"
)

// ProviderConfig is one registered LLM provider shared across all projects.
type ProviderConfig struct {
	Name         string            `yaml:"name" json:"name"`
	BaseURL      string            `yaml:"base_url" json:"base_url"`
	Driver       string            `yaml:"driver" json:"driver"` // defaults to "openai-compatible"
	APIKey       string            `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	ExtraHeaders map[string]string `yaml:"extra_headers,omitempty" json:"extra_headers,omitempty"`
}

// Provider is an alias for ProviderConfig for backwards compatibility.
type Provider = ProviderConfig

// OllamaInstance is one registered Ollama server shared across all projects.
// Deprecated: use ProviderConfig with driver="openai-compatible".
type OllamaInstance struct {
	Name    string `yaml:"name" json:"name"`
	BaseURL string `yaml:"base_url" json:"base_url"`
	APIKey  string `yaml:"api_key,omitempty" json:"api_key,omitempty"`
}

// App is the top-level application configuration (install-dir/config.yaml).
type App struct {
	Server          ServerConfig     `yaml:"server"`
	Auth            AuthConfig       `yaml:"auth"`
	ProjectsDir     string           `yaml:"projects_dir"`
	Limits          LimitsConfig     `yaml:"limits"`
	DataDir         string           `yaml:"data_dir"` // where app DBs live; defaults to projects_dir/../data
	Providers       []ProviderConfig `yaml:"providers,omitempty"`
	OllamaInstances []OllamaInstance `yaml:"ollama_instances,omitempty"`
	Agent           AppAgentConfig   `yaml:"agent"`
}

type ServerConfig struct {
	Listen     string    `yaml:"listen"`
	TLS        TLSConfig `yaml:"tls"`
	PublicHost string    `yaml:"public_host"`
}

type TLSConfig struct {
	Enabled  bool   `yaml:"enabled"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

type AuthConfig struct {
	Method     string        `yaml:"method"`      // "local" (v1 only)
	SessionTTL time.Duration `yaml:"session_ttl"` // e.g. "24h"
}

type LimitsConfig struct {
	MaxConcurrentAgents        int `yaml:"max_concurrent_agents"`
	MaxConcurrentSchedulerJobs int `yaml:"max_concurrent_scheduler_jobs"`
	SchedulerRunRetentionDays  int `yaml:"scheduler_run_retention_days"`
}

// AppAgentConfig holds app-level agent runtime settings that apply to every project.
type AppAgentConfig struct {
	// InitEventTimeoutSeconds is the maximum time (in seconds) to wait for the
	// Claude Code system/init event before declaring the run failed with reason
	// "precheck_timeout". Default: 10.
	InitEventTimeoutSeconds int `yaml:"init_event_timeout_seconds,omitempty"`

	// RequireBypassPermissions controls whether agent runs are rejected when the
	// Claude Code process reports a permission mode other than bypassPermissions.
	// Defaults to true. Set to false to allow runs in any permission mode (escape
	// hatch for environments where bypass mode cannot be enabled).
	RequireBypassPermissions *bool `yaml:"require_bypass_permissions,omitempty"`

	// ModelLoadingTimeoutSeconds bounds how long the openai-compatible driver
	// waits for the first streamed content token before aborting the turn as
	// a load timeout. Local inference servers can take 30-120s to lazy-load
	// multi-gigabyte weights on the first request; this timeout is dedicated
	// to that wait and is independent of the per-run timeout_minutes. Default: 60.
	ModelLoadingTimeoutSeconds int `yaml:"model_loading_timeout_seconds,omitempty"`

	// PostResultGraceSeconds bounds how long the agent supervisor waits for a
	// CLI subprocess to exit after emitting its terminal result event before
	// terminating it and recording failure_reason="post_result_hang". Default: 10.
	PostResultGraceSeconds int `yaml:"post_result_grace_seconds,omitempty"`

	// MaxRunDurationMinutes is the app-level hard ceiling (in minutes) applied
	// to every agent run — including agents configured with timeout_minutes: 0
	// — so a hung subprocess can never hold a max_concurrent_agents slot and
	// lineage lock forever. Default: 240 (4 hours).
	MaxRunDurationMinutes int `yaml:"max_run_duration_minutes,omitempty"`
}

func defaultApp() App {
	requireBypass := true
	return App{
		Server: ServerConfig{
			Listen: ":8042",
		},
		Auth: AuthConfig{
			Method:     "local",
			SessionTTL: 30 * 24 * time.Hour,
		},
		Limits: LimitsConfig{
			MaxConcurrentAgents:        4,
			MaxConcurrentSchedulerJobs: 2,
			SchedulerRunRetentionDays:  90,
		},
		Agent: AppAgentConfig{
			InitEventTimeoutSeconds:    10,
			RequireBypassPermissions:   &requireBypass,
			ModelLoadingTimeoutSeconds: 60,
			PostResultGraceSeconds:     10,
			MaxRunDurationMinutes:      240,
		},
	}
}

// migrateLegacyOllamaInstances converts legacy ollama_instances to providers
// with driver "openai-compatible" and persists the updated config to disk.
func migrateLegacyOllamaInstances(cfg *App, path string) error {
	if len(cfg.OllamaInstances) > 0 && len(cfg.Providers) == 0 {
		for _, inst := range cfg.OllamaInstances {
			cfg.Providers = append(cfg.Providers, ProviderConfig{
				Name:    inst.Name,
				BaseURL: inst.BaseURL,
				Driver:  "openai-compatible",
				APIKey:  inst.APIKey,
			})
		}
		cfg.OllamaInstances = nil
		if path != "" {
			if err := SaveApp(path, *cfg); err != nil {
				return fmt.Errorf("saving migrated app config to %s: %w", path, err)
			}
		}
		slog.Info("app config: migrated legacy ollama instances to providers", "count", len(cfg.Providers))
	}
	return nil
}

// LoadApp reads the app-level config file, applying defaults for missing fields.
// If the file does not exist it is created with the defaults before returning.
func LoadApp(path string) (*App, error) {
	cfg := defaultApp()

	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading app config: %w", err)
	}
	if err == nil {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parsing app config: %w", err)
		}
		if err := migrateLegacyOllamaInstances(&cfg, path); err != nil {
			return nil, fmt.Errorf("migrating app config: %w", err)
		}
	} else {
		// File does not exist: apply path-relative defaults and persist so the
		// user has a concrete file to edit on the next run.
		if cfg.ProjectsDir == "" {
			cfg.ProjectsDir = filepath.Join(filepath.Dir(path), "projects")
		}
		if cfg.DataDir == "" {
			cfg.DataDir = filepath.Join(filepath.Dir(path), "data")
		}
		if err2 := SaveApp(path, cfg); err2 != nil {
			return nil, fmt.Errorf("creating default app config at %s: %w", path, err2)
		}
	}

	if err := validateApp(&cfg); err != nil {
		return nil, err
	}

	if cfg.ProjectsDir == "" {
		cfg.ProjectsDir = filepath.Join(filepath.Dir(path), "projects")
	}
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(filepath.Dir(path), "data")
	}

	if err := os.MkdirAll(cfg.ProjectsDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating projects dir %s: %w", cfg.ProjectsDir, err)
	}

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating data dir %s: %w", cfg.DataDir, err)
	}

	return &cfg, nil
}

type appRaw struct {
	Server          ServerConfig     `yaml:"server"`
	Auth            AuthConfig       `yaml:"auth"`
	ProjectsDir     string           `yaml:"projects_dir"`
	Limits          LimitsConfig     `yaml:"limits"`
	DataDir         string           `yaml:"data_dir"`
	Providers       []ProviderConfig `yaml:"providers,omitempty"`
	OllamaInstances []OllamaInstance `yaml:"ollama_instances,omitempty"`
	Agent           AppAgentConfig   `yaml:"agent"`
}

// UnmarshalYAML implements yaml.Unmarshaler for App.
//
// raw is seeded from the receiver rather than left zero-valued. LoadApp starts
// from defaultApp() and unmarshals the file over the top, so decoding into a
// zero appRaw would discard every default the file does not happen to mention —
// a config without an "auth:" key would end up with auth.method "" and be
// rejected by validateApp, even though the default is "local". Decoding into a
// pre-populated struct leaves absent keys untouched.
func (a *App) UnmarshalYAML(value *yaml.Node) error {
	raw := appRaw{
		Server:          a.Server,
		Auth:            a.Auth,
		ProjectsDir:     a.ProjectsDir,
		Limits:          a.Limits,
		DataDir:         a.DataDir,
		Providers:       a.Providers,
		OllamaInstances: a.OllamaInstances,
		Agent:           a.Agent,
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	a.Server = raw.Server
	a.Auth = raw.Auth
	a.ProjectsDir = raw.ProjectsDir
	a.Limits = raw.Limits
	a.DataDir = raw.DataDir
	a.Providers = raw.Providers
	a.OllamaInstances = raw.OllamaInstances
	a.Agent = raw.Agent
	return nil
}

// ValidateProviderSlug checks that name matches slug format (^[a-z0-9-]+$, 2–64 characters).
func ValidateProviderSlug(name string) error {
	if len(name) < 2 {
		return fmt.Errorf("name must be at least 2 characters")
	}
	if len(name) > 64 {
		return fmt.Errorf("name must be at most 64 characters")
	}
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return fmt.Errorf("name must contain only lowercase letters, digits, and hyphens")
		}
	}
	return nil
}

func validateApp(cfg *App) error {
	if cfg.Server.Listen == "" {
		return fmt.Errorf("server.listen must not be empty")
	}
	if cfg.Auth.Method != "local" {
		return fmt.Errorf("auth.method %q is not supported in v1 (only \"local\")", cfg.Auth.Method)
	}
	if cfg.Auth.SessionTTL <= 0 {
		return fmt.Errorf("auth.session_ttl must be positive")
	}
	if cfg.Limits.MaxConcurrentAgents <= 0 {
		cfg.Limits.MaxConcurrentAgents = 4
	}
	if cfg.Limits.MaxConcurrentSchedulerJobs <= 0 {
		cfg.Limits.MaxConcurrentSchedulerJobs = 2
	}
	if cfg.Limits.SchedulerRunRetentionDays <= 0 {
		cfg.Limits.SchedulerRunRetentionDays = 90
	}
	if cfg.Server.TLS.Enabled {
		if cfg.Server.TLS.CertFile == "" || cfg.Server.TLS.KeyFile == "" {
			return fmt.Errorf("server.tls.cert_file and server.tls.key_file are required when TLS is enabled")
		}
	}
	// Agent precheck defaults.
	if cfg.Agent.InitEventTimeoutSeconds <= 0 {
		cfg.Agent.InitEventTimeoutSeconds = 10
	}
	if cfg.Agent.RequireBypassPermissions == nil {
		v := true
		cfg.Agent.RequireBypassPermissions = &v
	}
	if cfg.Agent.ModelLoadingTimeoutSeconds <= 0 {
		cfg.Agent.ModelLoadingTimeoutSeconds = 60
	}
	if cfg.Agent.PostResultGraceSeconds <= 0 {
		cfg.Agent.PostResultGraceSeconds = 10
	}
	if cfg.Agent.MaxRunDurationMinutes <= 0 {
		cfg.Agent.MaxRunDurationMinutes = 240
	}

	seenOllama := make(map[string]bool, len(cfg.OllamaInstances))
	for i, inst := range cfg.OllamaInstances {
		if inst.Name == "" {
			return fmt.Errorf("ollama_instances[%d]: name must not be empty", i)
		}
		if seenOllama[inst.Name] {
			return fmt.Errorf("ollama_instances: duplicate name %q", inst.Name)
		}
		seenOllama[inst.Name] = true
		if inst.BaseURL == "" {
			return fmt.Errorf("ollama_instances[%d] %q: base_url must not be empty", i, inst.Name)
		}
		u, err := url.ParseRequestURI(inst.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("ollama_instances[%d] %q: base_url %q is not a valid http/https URL", i, inst.Name, inst.BaseURL)
		}
	}

	// Migrate any OllamaInstances not already in Providers (for when App is created directly)
	seenProviders := make(map[string]bool, len(cfg.Providers)+len(cfg.OllamaInstances))
	for _, p := range cfg.Providers {
		seenProviders[p.Name] = true
	}
	for _, inst := range cfg.OllamaInstances {
		if !seenProviders[inst.Name] {
			cfg.Providers = append(cfg.Providers, ProviderConfig{
				Name:    inst.Name,
				BaseURL: inst.BaseURL,
				Driver:  "openai-compatible",
				APIKey:  inst.APIKey,
			})
			seenProviders[inst.Name] = true
		}
	}

	seen := make(map[string]bool, len(cfg.Providers))
	for i, p := range cfg.Providers {
		if p.Name == "" {
			return fmt.Errorf("providers[%d]: name must not be empty", i)
		}
		if err := ValidateProviderSlug(p.Name); err != nil {
			return fmt.Errorf("providers[%d] %q: %w", i, p.Name, err)
		}
		if seen[p.Name] {
			return fmt.Errorf("providers: duplicate name %q", p.Name)
		}
		seen[p.Name] = true
		if p.BaseURL == "" {
			return fmt.Errorf("providers[%d] %q: base_url must not be empty", i, p.Name)
		}
		u, err := url.ParseRequestURI(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("providers[%d] %q: base_url %q is not a valid http/https URL", i, p.Name, p.BaseURL)
		}
		if p.Driver == "" {
			return fmt.Errorf("providers[%d] %q: driver must not be empty", i, p.Name)
		}
		if p.Driver != "openai-compatible" {
			return fmt.Errorf("providers[%d] %q: unrecognized driver %q", i, p.Name, p.Driver)
		}
	}
	return nil
}

// SaveApp writes the app config atomically (temp file + rename) to path.
func SaveApp(path string, cfg App) error {
	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("marshalling app config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("writing tmp config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("renaming tmp config: %w", err)
	}
	return nil
}

// ProjectEntry is one registration record from projects_dir/*.yaml.
type ProjectEntry struct {
	Name        string `yaml:"name"`
	Path        string `yaml:"path"`
	Description string `yaml:"description"`
	Owner       string `yaml:"owner"`
}

// LoadProjectRegistry enumerates *.yaml files under dir and returns parsed entries.
func LoadProjectRegistry(dir string) ([]*ProjectEntry, error) {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("globbing projects dir: %w", err)
	}

	var entries []*ProjectEntry
	for _, path := range matches {
		e, err := loadProjectEntry(path)
		if err != nil {
			return nil, fmt.Errorf("loading project entry %s: %w", path, err)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func loadProjectEntry(path string) (*ProjectEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var e ProjectEntry
	if err := yaml.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	if e.Name == "" {
		return nil, fmt.Errorf("project entry missing required field: name")
	}
	if e.Path == "" {
		return nil, fmt.Errorf("project entry %q missing required field: path", e.Name)
	}
	return &e, nil
}

// SaveProjectEntry atomically writes a project entry to projects_dir/<name>.yaml.
// It uses os.CreateTemp + os.Rename so that a crash mid-write never leaves a
// corrupt destination file and concurrent writes to different projects do not
// interfere with each other.
func SaveProjectEntry(dir string, e *ProjectEntry) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating projects dir: %w", err)
	}
	data, err := yaml.Marshal(e)
	if err != nil {
		return err
	}
	dest := filepath.Join(dir, e.Name+".yaml")
	tmp, err := os.CreateTemp(dir, e.Name+"-*.yaml.tmp")
	if err != nil {
		return fmt.Errorf("creating temp project entry: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("writing tmp project entry: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod tmp project entry: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("closing tmp project entry: %w", err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("renaming tmp project entry: %w", err)
	}
	return nil
}

// ValidateProjectName returns an error if name is not a valid project slug:
// lowercase alphanumeric and hyphens only, 3–80 characters.
func ValidateProjectName(name string) error {
	if len(name) < 3 {
		return fmt.Errorf("name must be at least 3 characters")
	}
	if len(name) > 80 {
		return fmt.Errorf("name must be at most 80 characters")
	}
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return fmt.Errorf("name must contain only lowercase letters, digits, and hyphens")
		}
	}
	return nil
}

// kaosControlConfigDir returns the kaos-control app configuration directory,
// honouring XDG_CONFIG_HOME.
func kaosControlConfigDir() (string, error) {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "kaos-control"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".kaos-control"), nil
}

// ValidatePathFormat checks that path is absolute and does not resolve into
// the kaos-control config directory. It does NOT check whether the path exists.
func ValidatePathFormat(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("path must be absolute")
	}
	clean := filepath.Clean(path)
	cfgDir, err := kaosControlConfigDir()
	if err == nil {
		sep := string(filepath.Separator)
		if clean == cfgDir || strings.HasPrefix(clean+sep, cfgDir+sep) {
			return fmt.Errorf("path must not be inside the kaos-control config directory")
		}
	}
	return nil
}

// ValidatePath validates path format, resolves symlinks, and returns the
// canonicalised path. Returns an error if the path does not exist, is relative,
// or falls inside the kaos-control config directory.
func ValidatePath(path string) (string, error) {
	if err := ValidatePathFormat(path); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("path does not exist: %w", err)
	}
	// Re-check the resolved path against the config dir (symlinks can redirect).
	cfgDir, err2 := kaosControlConfigDir()
	if err2 == nil {
		sep := string(filepath.Separator)
		if resolved == cfgDir || strings.HasPrefix(resolved+sep, cfgDir+sep) {
			return "", fmt.Errorf("path must not be inside the kaos-control config directory")
		}
	}
	return resolved, nil
}

// NormalizePath trims leading/trailing whitespace from raw and expands a
// leading "~" or "~/" to the server user's home directory (FR9). A path with
// no "~" prefix is only trimmed; if the home directory cannot be determined
// the "~" prefix is left as-is.
func NormalizePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	home, err := os.UserHomeDir()
	if err != nil {
		return trimmed
	}
	if trimmed == "~" {
		return home
	}
	if strings.HasPrefix(trimmed, "~/") {
		return filepath.Join(home, trimmed[2:])
	}
	return trimmed
}

// ValidateDirName rejects an empty directory name or one containing a path
// separator ("/", "\") or a ".." traversal segment (FR4). Each failure
// category returns a distinctly worded error.
func ValidateDirName(name string) error {
	if name == "" {
		return fmt.Errorf("directory name must not be empty")
	}
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf(`directory name must not contain a path traversal segment ("..")`)
		}
	}
	if strings.Contains(name, "/") {
		return fmt.Errorf("directory name must not contain a forward slash")
	}
	if strings.Contains(name, "\\") {
		return fmt.Errorf("directory name must not contain a backslash")
	}
	return nil
}

// ResolveNewTarget normalises parent (FR9), validates name (FR4), and joins
// them via sandbox.Resolve so a crafted name cannot escape parent (NFR1). It
// returns the resolved absolute target path.
func ResolveNewTarget(parent, name string) (string, error) {
	if err := ValidateDirName(name); err != nil {
		return "", err
	}
	normalizedParent := NormalizePath(parent)
	target, err := sandbox.Resolve(normalizedParent, name)
	if err != nil {
		return "", err
	}
	return target, nil
}

// DeleteProjectEntry removes a project registration file.
func DeleteProjectEntry(dir, name string) error {
	return os.Remove(filepath.Join(dir, name+".yaml"))
}

// Stage is one entry in a project's stage list.
type Stage struct {
	Name string `yaml:"name"`
	Dir  string `yaml:"dir"`
}

// GitConfig is the per-project git configuration section.
type GitConfig struct {
	DefaultBranch  string `yaml:"default_branch"`
	BranchTemplate string `yaml:"branch_template"`
}

// AgentConfig is one configured agent binding.
type AgentConfig struct {
	Name              string            `yaml:"name"`
	Roles             []string          `yaml:"-"` // populated by UnmarshalYAML from "role" or "roles"
	Driver            string            `yaml:"driver"`
	Provider          string            `yaml:"provider,omitempty"`
	Model             string            `yaml:"model,omitempty"`
	MaxToolIterations int               `yaml:"max_tool_iterations,omitempty"`
	Endpoint          string            `yaml:"endpoint,omitempty"`
	AllowedPaths      []string          `yaml:"allowed_write_paths,omitempty"`
	TimeoutMinutes    int               `yaml:"timeout_minutes,omitempty"` // 0 = use app-level agent.max_run_duration_minutes ceiling
	GitIdentity       GitIdentity       `yaml:"git_identity"`
	PromptTemplates   map[string]string `yaml:"prompt_templates,omitempty"` // role -> template
	// Status lifecycle: set target artifact status at run start/end.
	ActiveStatus  string `yaml:"active_status,omitempty"`   // status to set when run starts (empty = no change)
	DoneOnSuccess bool   `yaml:"done_on_success,omitempty"` // if true, set status=done when run completes successfully
	// SourceTypes lists the artifact types this agent consumes. When set, the
	// ready-counts endpoint filters by both status and type. When empty, the
	// existing behaviour (count by status only) is preserved.
	SourceTypes []string `yaml:"source_types,omitempty"`
	// Ollama-specific fields (only used when Driver == "ollama").
	OllamaInstanceName string `yaml:"ollama_instance,omitempty"` // name of OllamaInstance in app config
	OllamaEndpoint     string `yaml:"ollama_endpoint,omitempty"` // "chat" (default) or "generate"
	// claude-mediated driver fields.
	// BashAllowlist is a list of glob patterns; when non-empty only matching
	// commands are permitted. Checked after BashDenylist.
	BashAllowlist []string `yaml:"bash_allowlist,omitempty"`
	// BashDenylist is a list of glob patterns; matching commands are denied
	// regardless of BashAllowlist. Merged with the built-in default denylist.
	BashDenylist []string `yaml:"bash_denylist,omitempty"`
	// OnDenial controls what happens when a tool call is denied: "continue"
	// (default) lets the agent keep running; "abort" kills it immediately.
	OnDenial string `yaml:"on_denial,omitempty"`
	// ObserveOnly puts the permission endpoint in log-only mode: every tool
	// call is logged but always allowed. Useful for auditing without blocking.
	ObserveOnly bool `yaml:"observe_only,omitempty"`
	// ShellCommand is only used by the shell-stub driver (driver: shell-stub).
	// It is the shell command to run as the agent process.
	// If empty, the stub emits one synthetic result event and exits 0.
	ShellCommand string `yaml:"shell_command,omitempty"`
	// claude-env driver fields (only used when Driver == "claude-env").
	BaseURL   string `yaml:"base_url,omitempty"`
	AuthToken string `yaml:"auth_token,omitempty"` // secret — must never be logged or echoed

	// Provider failover fields (switch-provider-3-be). FallbackProvider/Model
	// name the provider+model to switch to on a transient upstream failure.
	// PrimaryProvider/Model are legacy: switches and failovers no longer write
	// lifecycle/config.yaml — live active-vs-primary state is kept in the
	// git-ignored operations.yaml (project.Operations). The fields are still
	// parsed so older configs that carry them keep loading.
	FallbackProvider string `yaml:"fallback_provider,omitempty" json:"fallback_provider,omitempty"`
	FallbackModel    string `yaml:"fallback_model,omitempty" json:"fallback_model,omitempty"`
	PrimaryProvider  string `yaml:"primary_provider,omitempty" json:"primary_provider,omitempty"`
	PrimaryModel     string `yaml:"primary_model,omitempty" json:"primary_model,omitempty"`

	// MCPAllowedTools explicitly authorizes this agent to invoke restricted
	// MCP tools beyond the FR-23 default set (e.g. "set_status:approved",
	// "queue_work", "create_idea").
	MCPAllowedTools []string `yaml:"mcp_allowed_tools,omitempty" json:"mcp_allowed_tools,omitempty"`

	// DefinitionOfDone overrides the project-level Definition of Done policy
	// for this agent (milestone commit verification, completion marker, auto-continue).
	DefinitionOfDone *DefinitionOfDoneConfig `yaml:"definition_of_done,omitempty" json:"definition_of_done,omitempty"`
}

// DefinitionOfDoneConfig holds optional project- or agent-scoped Definition of Done
// settings. Nil fields inherit from the enclosing scope (or defaults).
type DefinitionOfDoneConfig struct {
	Milestones       *bool `yaml:"milestones,omitempty" json:"milestones,omitempty"`
	CompletionMarker *bool `yaml:"completion_marker,omitempty" json:"completion_marker,omitempty"`
	MaxAutoContinues *int  `yaml:"max_auto_continues,omitempty" json:"max_auto_continues,omitempty"`
}

// ResolvedDefinitionOfDone is the fully resolved Definition of Done policy for
// a specific agent run after applying per-agent overrides over project defaults.
type ResolvedDefinitionOfDone struct {
	Configured       bool `json:"configured"`
	Milestones       bool `json:"milestones"`
	CompletionMarker bool `json:"completion_marker"`
	MaxAutoContinues int  `json:"max_auto_continues"`
}

// EffectiveDefinitionOfDone resolves per-agent overrides over project defaults.
// Defaults when unspecified: Milestones=true, CompletionMarker=true, MaxAutoContinues=0.
// Configured is true whenever either the project or agent explicitly declares a
// definition_of_done block.
func EffectiveDefinitionOfDone(proj *Project, ag AgentConfig) ResolvedDefinitionOfDone {
	res := ResolvedDefinitionOfDone{
		Milestones:       true,
		CompletionMarker: true,
		MaxAutoContinues: 0,
	}
	if proj != nil && proj.DefinitionOfDone != nil {
		res.Configured = true
		if proj.DefinitionOfDone.Milestones != nil {
			res.Milestones = *proj.DefinitionOfDone.Milestones
		}
		if proj.DefinitionOfDone.CompletionMarker != nil {
			res.CompletionMarker = *proj.DefinitionOfDone.CompletionMarker
		}
		if proj.DefinitionOfDone.MaxAutoContinues != nil {
			res.MaxAutoContinues = *proj.DefinitionOfDone.MaxAutoContinues
		}
	}
	if ag.DefinitionOfDone != nil {
		res.Configured = true
		if ag.DefinitionOfDone.Milestones != nil {
			res.Milestones = *ag.DefinitionOfDone.Milestones
		}
		if ag.DefinitionOfDone.CompletionMarker != nil {
			res.CompletionMarker = *ag.DefinitionOfDone.CompletionMarker
		}
		if ag.DefinitionOfDone.MaxAutoContinues != nil {
			res.MaxAutoContinues = *ag.DefinitionOfDone.MaxAutoContinues
		}
	}
	if res.MaxAutoContinues < 0 {
		res.MaxAutoContinues = 0
	}
	return res
}

// agentConfigRaw is used internally to unmarshal AgentConfig and accept both
// "role" (canonical) and "roles" (alias) YAML keys for the roles list.
type agentConfigRaw struct {
	Name               string            `yaml:"name"`
	Role               []string          `yaml:"role"`
	Roles              []string          `yaml:"roles"`
	Driver             string            `yaml:"driver"`
	Provider           string            `yaml:"provider,omitempty"`
	Model              string            `yaml:"model,omitempty"`
	MaxToolIterations  int               `yaml:"max_tool_iterations,omitempty"`
	Endpoint           string            `yaml:"endpoint,omitempty"`
	AllowedPaths       []string          `yaml:"allowed_write_paths,omitempty"`
	TimeoutMinutes     int               `yaml:"timeout_minutes,omitempty"`
	GitIdentity        GitIdentity       `yaml:"git_identity"`
	PromptTemplates    map[string]string `yaml:"prompt_templates,omitempty"`
	ActiveStatus       string            `yaml:"active_status,omitempty"`
	DoneOnSuccess      bool              `yaml:"done_on_success,omitempty"`
	SourceTypes        []string          `yaml:"source_types,omitempty"`
	OllamaInstanceName string            `yaml:"ollama_instance,omitempty"`
	OllamaEndpoint     string            `yaml:"ollama_endpoint,omitempty"`
	BashAllowlist      []string          `yaml:"bash_allowlist,omitempty"`
	BashDenylist       []string          `yaml:"bash_denylist,omitempty"`
	OnDenial           string            `yaml:"on_denial,omitempty"`
	ObserveOnly        bool              `yaml:"observe_only,omitempty"`
	ShellCommand       string            `yaml:"shell_command,omitempty"`
	BaseURL            string            `yaml:"base_url,omitempty"`
	AuthToken          string            `yaml:"auth_token,omitempty"`
	FallbackProvider   string            `yaml:"fallback_provider,omitempty" json:"fallback_provider,omitempty"`
	FallbackModel      string            `yaml:"fallback_model,omitempty" json:"fallback_model,omitempty"`
	PrimaryProvider    string            `yaml:"primary_provider,omitempty" json:"primary_provider,omitempty"`
	PrimaryModel       string            `yaml:"primary_model,omitempty" json:"primary_model,omitempty"`
	MCPAllowedTools    []string                `yaml:"mcp_allowed_tools,omitempty" json:"mcp_allowed_tools,omitempty"`
	DefinitionOfDone   *DefinitionOfDoneConfig `yaml:"definition_of_done,omitempty" json:"definition_of_done,omitempty"`
}

// UnmarshalYAML implements yaml.Unmarshaler so that AgentConfig accepts both
// "role:" (canonical singular key) and "roles:" (plural alias) for the agent
// roles list. Values from both keys are merged with duplicates removed.
func (a *AgentConfig) UnmarshalYAML(value *yaml.Node) error {
	var raw agentConfigRaw
	if err := value.Decode(&raw); err != nil {
		return err
	}
	a.Name = raw.Name
	a.Driver = raw.Driver
	a.Provider = raw.Provider
	a.Model = raw.Model
	a.MaxToolIterations = raw.MaxToolIterations
	a.Endpoint = raw.Endpoint
	a.AllowedPaths = raw.AllowedPaths
	a.TimeoutMinutes = raw.TimeoutMinutes
	a.GitIdentity = raw.GitIdentity
	a.PromptTemplates = raw.PromptTemplates
	a.ActiveStatus = raw.ActiveStatus
	a.DoneOnSuccess = raw.DoneOnSuccess
	a.SourceTypes = raw.SourceTypes
	a.OllamaInstanceName = raw.OllamaInstanceName
	a.OllamaEndpoint = raw.OllamaEndpoint
	a.BashAllowlist = raw.BashAllowlist
	a.BashDenylist = raw.BashDenylist
	a.OnDenial = raw.OnDenial
	a.ObserveOnly = raw.ObserveOnly
	a.ShellCommand = raw.ShellCommand
	a.BaseURL = raw.BaseURL
	a.AuthToken = raw.AuthToken
	a.FallbackProvider = raw.FallbackProvider
	a.FallbackModel = raw.FallbackModel
	a.PrimaryProvider = raw.PrimaryProvider
	a.PrimaryModel = raw.PrimaryModel
	a.MCPAllowedTools = raw.MCPAllowedTools
	a.DefinitionOfDone = raw.DefinitionOfDone

	// Merge "role" and "roles" entries, preserving order and deduplicating.
	seen := make(map[string]bool)
	for _, r := range raw.Role {
		if !seen[r] {
			a.Roles = append(a.Roles, r)
			seen[r] = true
		}
	}
	for _, r := range raw.Roles {
		if !seen[r] {
			a.Roles = append(a.Roles, r)
			seen[r] = true
		}
	}
	return nil
}

// EffectiveProvider resolves an agent's effective active provider/model:
// the operations-store override when set, else the agent's declared-intent
// Provider/Model from lifecycle/config.yaml. FindAgentConfig (via AgentConfig
// itself) remains the source of declared intent; this helper only decides
// which of the two values a run should actually use. overrideProvider/
// overrideModel come from the project's operations.yaml active state (see
// internal/project.Operations.AgentState) — this package does not depend on
// internal/project to avoid an import cycle, so callers pass the override in.
func EffectiveProvider(ag AgentConfig, overrideProvider, overrideModel string) (provider, model string) {
	if overrideProvider != "" {
		return overrideProvider, overrideModel
	}
	return ag.Provider, ag.Model
}

// GitIdentity is the git author identity for an agent or user commit.
type GitIdentity struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
}

// UserBinding binds a user email to one or more roles in a project.
type UserBinding struct {
	Email     string   `yaml:"email"`
	Roles     []string `yaml:"roles"`
	LinuxUser string   `yaml:"linux_user,omitempty"`
}

// RequiredPlans maps artifact type to a list of required plan types before advancing.
type RequiredPlans map[string][]string

// KanbanColumn is one column definition in the kanban board.
type KanbanColumn struct {
	Name     string   `yaml:"name"     json:"name"`
	Statuses []string `yaml:"statuses" json:"statuses"`
}

// KanbanConfig is the optional kanban board configuration.
type KanbanConfig struct {
	Columns       []KanbanColumn `yaml:"columns"                  json:"columns"`
	Uncategorised *bool          `yaml:"uncategorised,omitempty"  json:"uncategorised,omitempty"` // default true
	CardFields    []string       `yaml:"card_fields,omitempty"    json:"card_fields,omitempty"`
}

// FeedConfig controls event feed retention.
type FeedConfig struct {
	RetentionDays int `yaml:"retention_days"`
	MaxEvents     int `yaml:"max_events"`
}

// SchedulerConfig holds per-project scheduler defaults.
type SchedulerConfig struct {
	DefaultTimeout time.Duration `yaml:"default_timeout"` // default job timeout, e.g. "30m"
}

// DashboardConfig controls how the dashboard's stat cards, status-distribution,
// and velocity chart count "work items". The default tracks "ticket" — the
// spec's canonical work-item type. Projects whose lifecycle uses a different
// type for tracked work (e.g. "requirement", "defect") should override.
type DashboardConfig struct {
	// TrackedTypes is the artifact types counted by dashboard widgets.
	// Empty falls back to the default (["ticket"]).
	TrackedTypes []string `yaml:"tracked_types,omitempty"`
}

// RoadmapConfig holds roadmap display settings for a project.
type RoadmapConfig struct {
	// DefaultPeriodMode controls the initial time-axis mode shown in the Gantt view.
	// Accepted values: "autoscale" (default), "month", "quarter", "half-year", "year".
	DefaultPeriodMode string `yaml:"default_period_mode" json:"default_period_mode"`
}

// OpenQuestionsConfig holds per-project settings for the open-questions
// resolution flow.
type OpenQuestionsConfig struct {
	// AnswerFormat names the strategy used to write answers back into the
	// "## Open Questions" section. Accepted values: "blockquote" (default).
	AnswerFormat string `yaml:"answer_format" json:"answer_format"`
}

// EffectiveFormat returns the configured answer format, falling back to
// "blockquote" when empty or unrecognised.
func (c OpenQuestionsConfig) EffectiveFormat() string {
	switch c.AnswerFormat {
	case "", "blockquote":
		return "blockquote"
	default:
		slog.Warn("open_questions.answer_format: unknown value, falling back to blockquote",
			"value", c.AnswerFormat)
		return "blockquote"
	}
}

// Project is the per-project configuration (lifecycle/config.yaml).
type Project struct {
	Stages        []Stage             `yaml:"stages"`
	Git           GitConfig           `yaml:"git"`
	Roles         []string            `yaml:"roles"`
	Transitions   []Transition        `yaml:"transitions,omitempty"`
	Users         []UserBinding       `yaml:"users"`
	Agents        []AgentConfig       `yaml:"agents"`
	RequiredPlans RequiredPlans       `yaml:"required_plans"`
	Ignore        []string            `yaml:"ignore"`
	Kanban        *KanbanConfig       `yaml:"kanban,omitempty"`
	Feed          FeedConfig          `yaml:"feed"`
	Scheduler     SchedulerConfig     `yaml:"scheduler"`
	Dashboard     DashboardConfig     `yaml:"dashboard"`
	Roadmap       RoadmapConfig       `yaml:"roadmap,omitempty" json:"roadmap,omitempty"`
	OpenQuestions OpenQuestionsConfig `yaml:"open_questions,omitempty" json:"open_questions,omitempty"`

	ArchitectureWizard ArchitectureWizardConfig `yaml:"architecture_wizard,omitempty" json:"architecture_wizard,omitempty"`

	// ProviderFailover is the project-level automated-failover policy.
	// Deprecated: superseded by Switchover (agent-switchover-and-failover
	// Milestone 3) — auto_switch maps onto switchover.automated_switchover
	// and switch_on_kinds onto switchover.events when the new block is
	// unset, so existing configs keep behaving the same way. Still read for
	// that back-compat mapping; new configs should use Switchover.
	ProviderFailover ProviderFailoverConfig `yaml:"provider_failover,omitempty" json:"provider_failover,omitempty"`
	// Switchover is the project-level event -> action policy (FR-2).
	Switchover SwitchoverConfig `yaml:"switchover,omitempty" json:"switchover,omitempty"`
	// ProviderTemplates is a catalog of named multi-agent provider presets.
	ProviderTemplates []ProviderTemplate `yaml:"provider_templates,omitempty" json:"provider_templates,omitempty"`

	// DefinitionOfDone is the project-level Definition of Done verification policy.
	DefinitionOfDone *DefinitionOfDoneConfig `yaml:"definition_of_done,omitempty" json:"definition_of_done,omitempty"`

	// RepairNotes records the generation-template self-repairs applied by
	// ValidateAndRepair when this config was loaded. Not persisted to disk.
	RepairNotes []RepairNote `yaml:"-" json:"-"`
}

// ProviderFailoverConfig defines project-level automated provider failover
// behaviour: whether failover is enabled at all, whether it engages
// automatically on a transient upstream failure, which failure kinds trigger
// it, and how many times it may fire within a single run.
type ProviderFailoverConfig struct {
	// Enabled gates the whole failover subsystem (manual switch/restore API
	// still works when false; only automated engagement is gated). Defaults
	// to true.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled"`
	// AutoSwitch, when true, lets the dispatcher automatically switch an
	// agent to its configured fallback provider on a matching failure.
	// Defaults to false — automated failover is opt-in per project.
	AutoSwitch *bool `yaml:"auto_switch,omitempty" json:"auto_switch"`
	// SwitchOnKinds lists the failure kinds that trigger auto-switch:
	// "overloaded", "rate_limit", "unreachable". Defaults to all three.
	SwitchOnKinds []string `yaml:"switch_on_kinds,omitempty" json:"switch_on_kinds"`
	// MaxFailoversPerRun bounds cascading switches for a single queued job.
	// Defaults to 1.
	MaxFailoversPerRun int `yaml:"max_failovers_per_run,omitempty" json:"max_failovers_per_run"`
	// ProbeIntervalSeconds is how often the recovery prober re-checks a
	// primary provider that is currently bypassed by failover. Defaults to 60.
	ProbeIntervalSeconds int `yaml:"probe_interval_seconds,omitempty" json:"probe_interval_seconds"`
}

// validSwitchOnKinds enumerates the accepted ProviderFailoverConfig.SwitchOnKinds values.
var validSwitchOnKinds = map[string]bool{
	"overloaded":  true,
	"rate_limit":  true,
	"unreachable": true,
}

// defaultSwitchOnKinds is the default value of ProviderFailoverConfig.SwitchOnKinds.
var defaultSwitchOnKinds = []string{"overloaded", "rate_limit", "unreachable"}

// EffectiveFailoverConfig returns the project's provider-failover policy with
// all defaults applied: Enabled=true, AutoSwitch=false,
// SwitchOnKinds=["overloaded","rate_limit","unreachable"],
// MaxFailoversPerRun=1, ProbeIntervalSeconds=60.
func (p *Project) EffectiveFailoverConfig() ProviderFailoverConfig {
	c := p.ProviderFailover
	enabled := true
	if c.Enabled != nil {
		enabled = *c.Enabled
	}
	autoSwitch := false
	if c.AutoSwitch != nil {
		autoSwitch = *c.AutoSwitch
	}
	switchOnKinds := c.SwitchOnKinds
	if len(switchOnKinds) == 0 {
		switchOnKinds = defaultSwitchOnKinds
	}
	maxFailovers := c.MaxFailoversPerRun
	if maxFailovers <= 0 {
		maxFailovers = 1
	}
	probeInterval := c.ProbeIntervalSeconds
	if probeInterval <= 0 {
		probeInterval = 60
	}
	return ProviderFailoverConfig{
		Enabled:              &enabled,
		AutoSwitch:           &autoSwitch,
		SwitchOnKinds:        switchOnKinds,
		MaxFailoversPerRun:   maxFailovers,
		ProbeIntervalSeconds: probeInterval,
	}
}

// Switchover policy action verbs (FR-2.2). Mirrored as plain strings in
// internal/agent (SwitchoverAction*) and internal/queue (FailoverPolicy) —
// this package intentionally does not import internal/agent (internal/agent
// already imports this package, so the reverse would cycle) — so the verb
// text must stay in sync across all three.
const (
	SwitchoverActionFailover     = "failover"
	SwitchoverActionPauseQueue   = "pause_queue"
	SwitchoverActionRetryInPlace = "retry_in_place"
	SwitchoverActionFailRun      = "fail_run"
)

var validSwitchoverActions = map[string]bool{
	SwitchoverActionFailover:     true,
	SwitchoverActionPauseQueue:   true,
	SwitchoverActionRetryInPlace: true,
	SwitchoverActionFailRun:      true,
}

// Switchover policy failure reasons (FR-2.3). Mirrored as
// agent.SwitchoverReasons for the same import-cycle reason described above.
const (
	SwitchoverReasonRateLimit             = "rate_limit"
	SwitchoverReasonOverloaded            = "overloaded"
	SwitchoverReasonUnreachable           = "unreachable"
	SwitchoverReasonAuthError             = "auth_error"
	SwitchoverReasonProviderDisconnected  = "provider_disconnected"
	SwitchoverReasonModelNotFound         = "model_not_found"
	SwitchoverReasonModelUnloaded         = "model_unloaded"
	SwitchoverReasonToolsUnsupported      = "tools_unsupported"
	SwitchoverReasonContextWindowExceeded = "context_window_exceeded"
	SwitchoverReasonTurnTokenCeiling      = "turn_token_ceiling" // #nosec G101 -- failure-reason label, not a credential
	SwitchoverReasonMaxIterationsReached  = "max_iterations_reached"
	SwitchoverReasonTimeout               = "timeout"
	SwitchoverReasonInsufficientCredits   = "insufficient_credits"
)

// SwitchoverReasons is the canonical, complete list of failure reasons the
// event -> action policy must cover (FR-2.1, FR-2.3) — every reason the
// system already classifies. EffectiveSwitchoverPolicy fills one entry per
// reason so the resolved policy is complete by construction.
var SwitchoverReasons = []string{
	SwitchoverReasonRateLimit,
	SwitchoverReasonOverloaded,
	SwitchoverReasonUnreachable,
	SwitchoverReasonAuthError,
	SwitchoverReasonInsufficientCredits,
	SwitchoverReasonProviderDisconnected,
	SwitchoverReasonModelNotFound,
	SwitchoverReasonModelUnloaded,
	SwitchoverReasonToolsUnsupported,
	SwitchoverReasonContextWindowExceeded,
	SwitchoverReasonTurnTokenCeiling,
	SwitchoverReasonMaxIterationsReached,
	SwitchoverReasonTimeout,
}

// legacySwitchOnKindReasons is the subset of SwitchoverReasons the old
// provider_failover.switch_on_kinds list could restrict (validSwitchOnKinds
// above) — used only for the back-compat mapping in EffectiveSwitchoverPolicy.
var legacySwitchOnKindReasons = map[string]bool{
	SwitchoverReasonRateLimit:   true,
	SwitchoverReasonOverloaded:  true,
	SwitchoverReasonUnreachable: true,
}

func isKnownSwitchoverReason(reason string) bool {
	for _, r := range SwitchoverReasons {
		if r == reason {
			return true
		}
	}
	return false
}

// defaultSwitchoverAction returns the FR-2.3 default action for reason,
// given whether automated switchover is enabled project-wide.
func defaultSwitchoverAction(reason string, automatedSwitchoverEnabled bool) string {
	switch reason {
	case SwitchoverReasonRateLimit, SwitchoverReasonOverloaded, SwitchoverReasonUnreachable, SwitchoverReasonAuthError, SwitchoverReasonInsufficientCredits:
		if automatedSwitchoverEnabled {
			return SwitchoverActionFailover
		}
		return SwitchoverActionPauseQueue
	case SwitchoverReasonProviderDisconnected:
		return SwitchoverActionRetryInPlace
	default:
		return SwitchoverActionFailRun
	}
}

// SwitchoverConfig is the project-level event -> action policy (FR-2).
type SwitchoverConfig struct {
	// AutomatedSwitchover toggles automated failover project-wide. Disabled
	// by default (FR-2.1) — an operator must opt in.
	AutomatedSwitchover *bool `yaml:"automated_switchover,omitempty" json:"automated_switchover"`
	// Events maps a classified failure reason to an action, overriding the
	// FR-2.3 default for that reason. Reasons not listed here use the
	// default; see EffectiveSwitchoverPolicy.
	Events map[string]string `yaml:"events,omitempty" json:"events,omitempty"`
}

// EffectiveSwitchoverPolicy is the fully-resolved event -> action policy:
// one explicit action per SwitchoverReasons entry (FR-2.4).
type EffectiveSwitchoverPolicy struct {
	AutomatedSwitchover bool              `json:"automated_switchover"`
	Actions             map[string]string `json:"actions"` // reason -> action, one entry per SwitchoverReasons
}

// EffectiveSwitchoverPolicy resolves the project's event -> action policy
// (FR-2): AutomatedSwitchover defaults to disabled, and every reason in
// SwitchoverReasons is assigned an explicit action — the project's
// configured override when set, else the FR-2.3 default — so the returned
// map is complete by construction (FR-2.4).
//
// Back-compat: when switchover.automated_switchover is unset, the legacy
// provider_failover.auto_switch flag applies instead, so an existing
// project keeps its prior enabled/disabled state until migrated. Likewise,
// when a reason has no switchover.events override and would default to
// "failover", a legacy provider_failover.switch_on_kinds that excludes that
// reason downgrades it to "pause_queue" — the same restriction switch_on_kinds
// enforced before switchover.events existed.
func (p *Project) EffectiveSwitchoverPolicy() EffectiveSwitchoverPolicy {
	enabled := false
	if p.Switchover.AutomatedSwitchover != nil {
		enabled = *p.Switchover.AutomatedSwitchover
	} else if p.ProviderFailover.AutoSwitch != nil {
		enabled = *p.ProviderFailover.AutoSwitch
	}

	legacyKinds := make(map[string]bool)
	for _, k := range p.EffectiveFailoverConfig().SwitchOnKinds {
		legacyKinds[k] = true
	}

	actions := make(map[string]string, len(SwitchoverReasons))
	for _, reason := range SwitchoverReasons {
		action := defaultSwitchoverAction(reason, enabled)
		if action == SwitchoverActionFailover && legacySwitchOnKindReasons[reason] && !legacyKinds[reason] {
			action = SwitchoverActionPauseQueue
		}
		actions[reason] = action
	}
	for reason, action := range p.Switchover.Events {
		if isKnownSwitchoverReason(reason) {
			actions[reason] = action
		}
	}

	return EffectiveSwitchoverPolicy{AutomatedSwitchover: enabled, Actions: actions}
}

// ProviderTemplateAgentBinding pins one agent to a provider+model within a ProviderTemplate.
type ProviderTemplateAgentBinding struct {
	Provider string `yaml:"provider" json:"provider"`
	Model    string `yaml:"model" json:"model"`
}

// ProviderTemplate is a named, multi-agent provider preset (e.g. "local-ai")
// that can be applied in one operation via ApplyProviderTemplate.
type ProviderTemplate struct {
	Name        string                                  `yaml:"name" json:"name"`
	Description string                                  `yaml:"description,omitempty" json:"description,omitempty"`
	Agents      map[string]ProviderTemplateAgentBinding `yaml:"agents" json:"agents"`
}

// architectureWizardMaxQuestions caps the guided questionnaire (FR-7).
const architectureWizardMaxQuestions = 10

// ArchitectureWizardConfig models the Architecture Wizard's guided
// questionnaire (OQ-4): its question set, the fallback architecture used
// when signals are weak or ambiguous (FR-11), and whether the wizard is
// enabled for this project at all.
type ArchitectureWizardConfig struct {
	Questions           []WizardQuestion `yaml:"questions,omitempty" json:"questions,omitempty"`
	DefaultArchitecture string           `yaml:"default_architecture,omitempty" json:"default_architecture,omitempty"`
	// Enabled defaults to true (wizard available) when unset.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// WizardQuestion is one guided-questionnaire question. Kind classifies how
// its contributed labels are used by the recommendation engine: "hard"
// constraints filter the candidate set, "soft" signals score it, and
// "language" answers are used only to rank compatible tech stacks.
type WizardQuestion struct {
	ID      string         `yaml:"id" json:"id"`
	Prompt  string         `yaml:"prompt" json:"prompt"`
	Kind    string         `yaml:"kind" json:"kind"` // hard | soft | language
	Options []WizardOption `yaml:"options,omitempty" json:"options,omitempty"`
}

// WizardOption is one selectable answer to a WizardQuestion. Labels are the
// catalog decision-signal labels this answer contributes (FR-7, FR-8); Hard
// overrides the question's Kind for this specific answer, letting a mostly
// soft-signal question still carry one hard-constraint answer.
type WizardOption struct {
	Value  string   `yaml:"value" json:"value"`
	Label  string   `yaml:"label" json:"label"`
	Labels []string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Hard   bool     `yaml:"hard,omitempty" json:"hard,omitempty"`
}

// defaultArchitectureWizard is the built-in question set shipped by
// kaos-control and used to self-repair a missing/empty architecture_wizard
// section (mirrors requiredGenerationCapabilities' repair path). It maps
// directly onto the decision-signal labels carried by the shipped catalog
// (lifecycle/architecture/architectures/*.md, tech-stacks/*.md).
func defaultArchitectureWizard() ArchitectureWizardConfig {
	yesNo := func(id, prompt, kind, yesLabel string, hard bool) WizardQuestion {
		return WizardQuestion{
			ID:     id,
			Prompt: prompt,
			Kind:   kind,
			Options: []WizardOption{
				{Value: "yes", Label: "Yes", Labels: []string{yesLabel}, Hard: hard},
				{Value: "no", Label: "No"},
			},
		}
	}
	return ArchitectureWizardConfig{
		DefaultArchitecture: "modular-monolith",
		Questions: []WizardQuestion{
			yesNo("offline", "Does this need to work fully offline, with no network connection required?", "hard", "offline-capable", true),
			yesNo("collaborative", "Will multiple people view or edit shared data at the same time?", "soft", "collaborative", false),
			yesNo("realtime", "Does it need realtime updates or streaming data?", "soft", "realtime", false),
			yesNo("scale", "Do you expect high scale (many users or requests) from the start?", "soft", "high-scale", false),
			yesNo("mobile", "Is this primarily a phone or tablet app?", "hard", "mobile", true),
			yesNo("ai-ml", "Is AI/ML central to what the product does?", "soft", "ai-ml", false),
			{
				ID:     "ops-tolerance",
				Prompt: "How much operational complexity can your team take on?",
				Kind:   "soft",
				Options: []WizardOption{
					{Value: "low", Label: "Low — keep it simple", Labels: []string{"low-complexity"}},
					{Value: "medium", Label: "Medium", Labels: []string{"medium-complexity"}},
					{Value: "high", Label: "High — we have a platform team", Labels: []string{"high-complexity"}},
				},
			},
			yesNo("cost", "Is minimising cost at launch a priority?", "soft", "low-cost-start", false),
			{
				ID:     "language",
				Prompt: "What's your team's strongest language?",
				Kind:   "language",
				Options: []WizardOption{
					{Value: "go", Label: "Go", Labels: []string{"go"}},
					{Value: "ts", Label: "TypeScript", Labels: []string{"typescript"}},
					{Value: "python", Label: "Python", Labels: []string{"python"}},
					{Value: "java", Label: "Java", Labels: []string{"java"}},
					{Value: "php", Label: "PHP", Labels: []string{"php"}},
				},
			},
		},
	}
}

// RepairNote describes one in-memory self-repair applied by
// ValidateAndRepair: a generation agent or template key that was missing
// from the on-disk config and was filled from the built-in defaults.
type RepairNote struct {
	Agent       string `json:"agent"`
	TemplateKey string `json:"template_key"`
	Reason      string `json:"reason"`
}

// requiredGenerationCapabilities lists, per agent, the prompt_templates keys
// that agent must expose for the idea/defect/doc generation endpoints to
// work without falling back to a built-in default.
var requiredGenerationCapabilities = []struct {
	Agent        string
	Keys         []string
	AllowedPaths []string
}{
	{Agent: "idea-capture", Keys: []string{"idea-capture", "idea-generate", "defect-generate"}, AllowedPaths: []string{"lifecycle/ideas"}},
	{Agent: "docs-capture", Keys: []string{"doc-generate"}, AllowedPaths: []string{"lifecycle/docs"}},
}

// ValidateAndRepair ensures the idea-capture and docs-capture agents exist
// and expose their required generation template keys (see
// requiredGenerationCapabilities), filling any gaps in-memory from the
// built-in defaults in internal/config/defaults. Existing user-defined
// agents and templates are never modified or overwritten, and the on-disk
// lifecycle/config.yaml is never rewritten by this method — repairs apply
// only to this in-memory Project. It returns one RepairNote per repair
// applied and also stores them on RepairNotes.
func (c *Project) ValidateAndRepair() []RepairNote {
	templates := defaults.DefaultGenerationTemplates()
	var notes []RepairNote

	for _, req := range requiredGenerationCapabilities {
		idx := -1
		for i := range c.Agents {
			if c.Agents[i].Name == req.Agent {
				idx = i
				break
			}
		}
		if idx == -1 {
			newAgent := AgentConfig{
				Name:            req.Agent,
				Roles:           []string{"product-owner"},
				Driver:          "inline",
				Model:           defaults.DefaultModel,
				AllowedPaths:    append([]string(nil), req.AllowedPaths...),
				PromptTemplates: make(map[string]string, len(req.Keys)),
			}
			for _, key := range req.Keys {
				newAgent.PromptTemplates[key] = templates[key]
				notes = append(notes, RepairNote{Agent: req.Agent, TemplateKey: key, Reason: "agent not configured"})
			}
			c.Agents = append(c.Agents, newAgent)
			continue
		}
		a := &c.Agents[idx]
		for _, key := range req.Keys {
			if _, ok := a.PromptTemplates[key]; ok {
				continue
			}
			if a.PromptTemplates == nil {
				a.PromptTemplates = make(map[string]string, len(req.Keys))
			}
			a.PromptTemplates[key] = templates[key]
			notes = append(notes, RepairNote{Agent: req.Agent, TemplateKey: key, Reason: "template missing"})
		}
	}

	notes = append(notes, c.repairArchitectureWizard()...)

	c.RepairNotes = notes
	return notes
}

// repairArchitectureWizard fills a missing/empty architecture_wizard section
// from defaultArchitectureWizard() and validates the on-disk one: questions
// beyond the FR-7 cap are trimmed, and questions with an unrecognised kind
// are dropped. Each repair records a RepairNote.
func (c *Project) repairArchitectureWizard() []RepairNote {
	var notes []RepairNote

	if len(c.ArchitectureWizard.Questions) == 0 {
		c.ArchitectureWizard = defaultArchitectureWizard()
		notes = append(notes, RepairNote{Agent: "architecture_wizard", TemplateKey: "questions", Reason: "architecture_wizard section missing or empty, filled from built-in defaults"})
		return notes
	}

	if c.ArchitectureWizard.DefaultArchitecture == "" {
		c.ArchitectureWizard.DefaultArchitecture = defaultArchitectureWizard().DefaultArchitecture
		notes = append(notes, RepairNote{Agent: "architecture_wizard", TemplateKey: "default_architecture", Reason: "default_architecture missing, filled from built-in default"})
	}

	valid := make([]WizardQuestion, 0, len(c.ArchitectureWizard.Questions))
	for _, q := range c.ArchitectureWizard.Questions {
		switch q.Kind {
		case "hard", "soft", "language":
			valid = append(valid, q)
		default:
			notes = append(notes, RepairNote{Agent: "architecture_wizard", TemplateKey: q.ID, Reason: fmt.Sprintf("question has invalid kind %q, skipped", q.Kind)})
		}
	}
	if len(valid) > architectureWizardMaxQuestions {
		notes = append(notes, RepairNote{Agent: "architecture_wizard", TemplateKey: "questions", Reason: fmt.Sprintf("question set trimmed from %d to the %d-question cap", len(valid), architectureWizardMaxQuestions)})
		valid = valid[:architectureWizardMaxQuestions]
	}
	c.ArchitectureWizard.Questions = valid

	return notes
}

// Transition overrides one edge in the state machine.
type Transition struct {
	From  string   `yaml:"from"`
	To    string   `yaml:"to"`
	Roles []string `yaml:"roles"`
	// Types restricts this transition to artifacts of the listed types.
	// Empty means the rule applies to all artifact types.
	Types []string `yaml:"types,omitempty"`
}

var defaultStages = []Stage{
	{Name: "ideas", Dir: "ideas"},
	{Name: "requirements", Dir: "requirements"},
	{Name: "backend-plans", Dir: "backend-plans"},
	{Name: "frontend-plans", Dir: "frontend-plans"},
	{Name: "dev-plans", Dir: "dev-plans"},
	{Name: "test-plans", Dir: "test-plans"},
	{Name: "tests", Dir: "tests"},
	{Name: "prototypes", Dir: "prototypes"},
	{Name: "releases", Dir: "releases"},
	{Name: "sprints", Dir: "sprints"},
	{Name: "defects", Dir: "defects"},
}

var defaultRoles = []string{
	"product-owner", "analyst",
	"backend-developer", "frontend-developer", "test-developer",
	"qa", "reviewer", "approver", "devops", "system",
}

func defaultProject() Project {
	return Project{
		Stages: defaultStages,
		Git: GitConfig{
			DefaultBranch:  "main",
			BranchTemplate: "requirement/{slug}",
		},
		Roles:         defaultRoles,
		RequiredPlans: RequiredPlans{"requirement": {"plan-backend", "plan-frontend", "plan-test"}},
		Ignore:        []string{"README.md"},
		Scheduler:     SchedulerConfig{DefaultTimeout: 30 * time.Minute},
		Dashboard:     DashboardConfig{TrackedTypes: []string{"ticket"}},
		Roadmap:       RoadmapConfig{DefaultPeriodMode: "autoscale"},
	}
}

// LoadProject reads lifecycle/config.yaml from the project root.
func LoadProject(projectRoot string) (*Project, error) {
	cfg := defaultProject()
	path := filepath.Join(projectRoot, "lifecycle", "config.yaml")

	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading project config: %w", err)
	}
	if err == nil {
		// Snapshot defaults before unmarshal — yaml may replace the map
		// when the YAML has a required_plans block that omits some types.
		defaultRequiredPlans := make(RequiredPlans, len(cfg.RequiredPlans))
		for k, v := range cfg.RequiredPlans {
			defaultRequiredPlans[k] = v
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parsing project config: %w", err)
		}
		// Restore default entries for types the YAML did not explicitly configure.
		// This ensures canonical types (e.g. "requirement") retain their default
		// plan gate even when the project config only names other types (e.g. "ticket").
		if cfg.RequiredPlans == nil {
			cfg.RequiredPlans = defaultRequiredPlans
		} else {
			for k, v := range defaultRequiredPlans {
				if _, ok := cfg.RequiredPlans[k]; !ok {
					cfg.RequiredPlans[k] = v
				}
			}
		}
	}

	if err := validateProject(&cfg); err != nil {
		return nil, err
	}

	for _, note := range cfg.ValidateAndRepair() {
		slog.Warn("project config: self-repaired missing generation template",
			"project", projectRoot, "agent", note.Agent, "template_key", note.TemplateKey, "reason", note.Reason)
	}

	return &cfg, nil
}

func validateProject(cfg *Project) error {
	if len(cfg.Stages) == 0 {
		return fmt.Errorf("project config: stages must not be empty")
	}
	for _, s := range cfg.Stages {
		if s.Name == "" || s.Dir == "" {
			return fmt.Errorf("project config: each stage must have name and dir")
		}
	}
	if cfg.Git.DefaultBranch == "" {
		cfg.Git.DefaultBranch = "main"
	}
	if cfg.Git.BranchTemplate == "" {
		cfg.Git.BranchTemplate = "requirement/{slug}"
	}
	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		if a.Name == "" {
			return fmt.Errorf("project config: agent entry missing name")
		}
		if len(a.Roles) == 0 {
			return fmt.Errorf("project config: agent %q has no roles", a.Name)
		}
		if a.Driver == "" {
			if a.Provider != "" {
				a.Driver = "openai-compatible"
			} else {
				return fmt.Errorf("project config: agent %q missing driver", a.Name)
			}
		}
		if a.Driver == "ollama" {
			return fmt.Errorf("project config: agent %q uses deprecated driver \"ollama\"; please configure a provider with driver \"openai-compatible\" and reference it via provider: <name>", a.Name)
		}
		if a.Driver == "claude-mediated" {
			if a.OnDenial == "" {
				a.OnDenial = "continue"
			} else if a.OnDenial != "continue" && a.OnDenial != "abort" {
				return fmt.Errorf("project config: agent %q on_denial must be \"continue\" or \"abort\", got %q", a.Name, a.OnDenial)
			}
		}
		if a.Driver == "gemini" {
			if a.Model == "" {
				return fmt.Errorf("project config: agent %q has driver=gemini but missing model", a.Name)
			}
		}
		if a.Driver == "claude-env" {
			if a.BaseURL == "" {
				return fmt.Errorf("project config: agent %q has driver=claude-env but missing base_url", a.Name)
			}
			u, err := url.ParseRequestURI(a.BaseURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
				return fmt.Errorf("project config: agent %q has driver=claude-env but base_url %q is not a valid http/https URL", a.Name, a.BaseURL)
			}
			if a.AuthToken == "" {
				return fmt.Errorf("project config: agent %q has driver=claude-env but missing auth_token", a.Name)
			}
			if a.Model == "" {
				return fmt.Errorf("project config: agent %q has driver=claude-env but missing model", a.Name)
			}
		}
		if a.Driver == "openai-compatible" {
			if a.Provider == "" {
				return fmt.Errorf("project config: agent %q has driver=openai-compatible but missing provider", a.Name)
			}
			if a.Model == "" {
				return fmt.Errorf("project config: agent %q has driver=openai-compatible but missing model", a.Name)
			}
		} else if a.Provider != "" {
			if a.Model == "" {
				return fmt.Errorf("project config: agent %q has provider %q but missing model", a.Name, a.Provider)
			}
		}
		if a.FallbackProvider != "" {
			if a.FallbackProvider == a.Provider {
				return fmt.Errorf("project config: agent %q fallback_provider must differ from provider %q", a.Name, a.Provider)
			}
			if a.FallbackModel == "" {
				return fmt.Errorf("project config: agent %q has fallback_provider but missing fallback_model", a.Name)
			}
		}
		if a.DefinitionOfDone != nil && a.DefinitionOfDone.MaxAutoContinues != nil && *a.DefinitionOfDone.MaxAutoContinues < 0 {
			return fmt.Errorf("project config: agent %q definition_of_done.max_auto_continues must be >= 0, got %d", a.Name, *a.DefinitionOfDone.MaxAutoContinues)
		}
	}
	if cfg.DefinitionOfDone != nil && cfg.DefinitionOfDone.MaxAutoContinues != nil && *cfg.DefinitionOfDone.MaxAutoContinues < 0 {
		return fmt.Errorf("project config: definition_of_done.max_auto_continues must be >= 0, got %d", *cfg.DefinitionOfDone.MaxAutoContinues)
	}
	for _, kind := range cfg.ProviderFailover.SwitchOnKinds {
		if !validSwitchOnKinds[kind] {
			return fmt.Errorf("project config: provider_failover.switch_on_kinds: unrecognized kind %q (accepted: overloaded, rate_limit, unreachable)", kind)
		}
	}
	for reason, action := range cfg.Switchover.Events {
		if !isKnownSwitchoverReason(reason) {
			return fmt.Errorf("project config: switchover.events: unrecognized reason %q (accepted: %s)", reason, strings.Join(SwitchoverReasons, ", "))
		}
		if !validSwitchoverActions[action] {
			return fmt.Errorf("project config: switchover.events[%s]: unrecognized action %q (accepted: failover, pause_queue, retry_in_place, fail_run)", reason, action)
		}
	}
	seenTemplateNames := make(map[string]bool, len(cfg.ProviderTemplates))
	for i, t := range cfg.ProviderTemplates {
		if t.Name == "" {
			return fmt.Errorf("project config: provider_templates[%d]: name must not be empty", i)
		}
		if seenTemplateNames[t.Name] {
			return fmt.Errorf("project config: provider_templates: duplicate name %q", t.Name)
		}
		seenTemplateNames[t.Name] = true
		if len(t.Agents) == 0 {
			return fmt.Errorf("project config: provider_templates %q: agents must not be empty", t.Name)
		}
	}
	seenLinuxUser := make(map[string]bool)
	for _, u := range cfg.Users {
		if u.LinuxUser == "" {
			continue
		}
		if seenLinuxUser[u.LinuxUser] {
			return fmt.Errorf("project config: linux_user %q is bound to more than one user (ambiguous mapping)", u.LinuxUser)
		}
		seenLinuxUser[u.LinuxUser] = true
	}
	for _, pat := range cfg.Ignore {
		if _, err := filepath.Match(pat, ""); err != nil {
			return fmt.Errorf("project config: invalid ignore pattern %q: %w", pat, err)
		}
	}
	if cfg.Feed.RetentionDays <= 0 {
		cfg.Feed.RetentionDays = 30
	}
	if cfg.Feed.MaxEvents <= 0 {
		cfg.Feed.MaxEvents = 5000
	}
	if cfg.Scheduler.DefaultTimeout <= 0 {
		cfg.Scheduler.DefaultTimeout = 30 * time.Minute
	}
	if cfg.Roadmap.DefaultPeriodMode == "" {
		cfg.Roadmap.DefaultPeriodMode = "autoscale"
	}
	validPeriodModes := map[string]bool{
		"autoscale": true,
		"month":     true,
		"quarter":   true,
		"half-year": true,
		"year":      true,
	}
	if !validPeriodModes[cfg.Roadmap.DefaultPeriodMode] {
		return fmt.Errorf("project config: roadmap.default_period_mode %q is not valid; accepted values: autoscale, month, quarter, half-year, year", cfg.Roadmap.DefaultPeriodMode)
	}
	return nil
}

// ValidateAgentProviders rejects an inline agent (driver "inline") whose
// provider names a provider not present in the app-level provider list,
// consistent with the async-path rule in [[provider-model-for-agents]].
// It is a distinct check from validateProject's intra-project rules because
// it needs the app-level provider list, which validateProject (called from
// LoadProject) does not have access to — callers run it at the seam where
// both project and app config are available (project.Open).
func ValidateAgentProviders(cfg *Project, providers []ProviderConfig) error {
	names := make(map[string]bool, len(providers))
	for _, p := range providers {
		names[p.Name] = true
	}
	for _, a := range cfg.Agents {
		if a.Driver == "inline" && a.Provider != "" && !names[a.Provider] {
			return fmt.Errorf("project config: agent %q references unknown provider %q", a.Name, a.Provider)
		}
	}
	return nil
}

// IsInitialised reports whether a project at projectPath has been initialised
// (i.e. lifecycle/config.yaml exists on disk).
func IsInitialised(projectPath string) bool {
	_, err := os.Stat(filepath.Join(projectPath, "lifecycle", "config.yaml"))
	return err == nil
}

// Note: `kaos-control init` (CLI and GUI) renders lifecycle/config.yaml from
// the embedded template at internal/initcmd/templates/config.yaml.tmpl —
// not from defaultProject() above. defaultProject() remains as the in-memory
// fallback used by LoadProject when a project has no config.yaml on disk.

// ShouldIgnore reports whether the file at path should be excluded from indexing.
// It matches the base name of path against each glob pattern using filepath.Match.
func ShouldIgnore(path string, patterns []string) bool {
	base := filepath.Base(path)
	for _, pat := range patterns {
		matched, err := filepath.Match(pat, base)
		if err == nil && matched {
			return true
		}
	}
	return false
}

// StageDir returns the filesystem directory for a named stage, or "" if not found.
func (p *Project) StageDir(stageName string) string {
	for _, s := range p.Stages {
		if s.Name == stageName {
			return s.Dir
		}
	}
	return ""
}

// RolesFor returns the roles bound to the given user email, or nil.
func (p *Project) RolesFor(email string) []string {
	for _, u := range p.Users {
		if u.Email == email {
			return u.Roles
		}
	}
	return nil
}

// EmailForLinuxUser returns the email bound to the given Linux username, or
// ("", false) if unmapped or if linuxUser is empty.
func (p *Project) EmailForLinuxUser(linuxUser string) (string, bool) {
	if linuxUser == "" {
		return "", false
	}
	for _, u := range p.Users {
		if u.LinuxUser == linuxUser {
			return u.Email, true
		}
	}
	return "", false
}
