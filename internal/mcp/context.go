// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/index"
)

// Domain sentinel errors returned by Backend implementations or policy checks.
// The dispatcher uses these to classify FR-24 audit outcomes as "rejected"
// vs "error" while surfacing clean MCP tool errors (isError: true).
var (
	ErrForbidden    = errors.New("forbidden")
	ErrValidation   = errors.New("validation error")
	ErrPathSecurity = errors.New("path security violation")
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
)

// CallerContext captures the authenticated identity, role scoping, and
// transport metadata for a single MCP request or session.
type CallerContext struct {
	UserID          string
	Email           string
	LinuxUser       string
	Roles           []string
	IsAdmin         bool
	IsAgent         bool
	AgentName       string
	RunID           string
	BoundProject    string
	Transport       string // "http" | "stdio"
	MCPAllowedTools []string
}

// CallerLabel returns the canonical caller identifier for FR-24 audit records:
// "agent:<agent_name>" for in-run agents, else email, linux_user, or user_id.
func (c CallerContext) CallerLabel() string {
	if c.IsAgent {
		if c.AgentName != "" {
			return "agent:" + c.AgentName
		}
		if c.RunID != "" {
			return "agent:" + c.RunID
		}
		return "agent:unknown"
	}
	if c.Email != "" {
		return c.Email
	}
	if c.LinuxUser != "" {
		return c.LinuxUser
	}
	if c.UserID != "" {
		return c.UserID
	}
	return "unknown"
}

// EffectiveTransport returns the caller's transport ("http" or "stdio"),
// defaulting to "http" when unset.
func (c CallerContext) EffectiveTransport() string {
	if c.Transport == "stdio" {
		return "stdio"
	}
	return "http"
}

// ResolveProject returns argProject if non-empty, otherwise caller.BoundProject.
// Returns a JSON-RPC -32602 InvalidParams error when neither is set.
func ResolveProject(caller CallerContext, argProject string) (string, error) {
	if p := strings.TrimSpace(argProject); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(caller.BoundProject); p != "" {
		return p, nil
	}
	return "", &RPCError{
		Code:    ErrCodeInvalidParams,
		Message: "project parameter is required when the MCP session is not bound to a project",
	}
}

// ----- Backend DTOs -----

// ProjectInfo is one entry returned by list_projects (FR-5).
type ProjectInfo struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	HealthStatus string `json:"health_status"` // "ready" | "uninitialised" | "degraded"
}

// ArtifactFilter holds optional filter criteria for list_artifacts (FR-6).
type ArtifactFilter struct {
	Type    string
	Status  string
	Release string
	Lineage string
}

// ArtifactSummary is one entry returned by list_artifacts (FR-6).
type ArtifactSummary struct {
	Path      string              `json:"path"`
	Title     string              `json:"title"`
	Type      string              `json:"type"`
	Status    string              `json:"status"`
	Lineage   string              `json:"lineage"`
	Priority  string              `json:"priority,omitempty"`
	Release   string              `json:"release,omitempty"`
	Assignees []artifact.Assignee `json:"assignees,omitempty"`
}

// ArtifactDetail is returned by get_artifact (FR-7).
type ArtifactDetail struct {
	Path           string               `json:"path"`
	Frontmatter    artifact.Frontmatter `json:"frontmatter"`
	RawFrontmatter string               `json:"raw_frontmatter"`
	Body           string               `json:"body"`
	FileSHA        string               `json:"file_sha"`
}

// LineageArtifact is one step returned by get_lineage (FR-8).
type LineageArtifact struct {
	Path   string `json:"path"`
	Title  string `json:"title"`
	Type   string `json:"type"`
	Stage  string `json:"stage"`
	Index  int    `json:"index"`
	Status string `json:"status"`
	Parent string `json:"parent,omitempty"`
}

// LineageResult is returned by get_lineage (FR-8).
type LineageResult struct {
	Slug      string            `json:"slug"`
	Artifacts []LineageArtifact `json:"artifacts"`
}

// OpenQuestionItem represents one numbered question (1-based) returned by list_questions (FR-9).
type OpenQuestionItem struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
	Answer string `json:"answer,omitempty"`
}

// ArtifactQuestions groups open questions for one blocked artifact (FR-9).
type ArtifactQuestions struct {
	Path      string              `json:"path"`
	Title     string              `json:"title"`
	Assignees []artifact.Assignee `json:"assignees,omitempty"`
	Questions []OpenQuestionItem  `json:"questions"`
}

// ReleaseMeta describes release metadata for release_status (FR-10).
type ReleaseMeta struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	Title         string `json:"title"`
	Status        string `json:"status"`
	StartDate     string `json:"start_date,omitempty"`
	EndDate       string `json:"end_date,omitempty"`
	DaysRemaining *int   `json:"days_remaining,omitempty"`
	Goal          string `json:"goal,omitempty"`
	Description   string `json:"description,omitempty"`
}

// ReleaseCounts summarises artifact statuses within a release (FR-10).
type ReleaseCounts struct {
	Total             int            `json:"total"`
	Done              int            `json:"done"`
	InProgress        int            `json:"in_progress"`
	Blocked           int            `json:"blocked"`
	ByStatus          map[string]int `json:"by_status"`
	CompletionPercent float64        `json:"completion_percent"`
}

// ReleaseStatusResult is returned by release_status (FR-10).
type ReleaseStatusResult struct {
	Release ReleaseMeta   `json:"release"`
	Counts  ReleaseCounts `json:"counts"`
}

// QueueJobSummary mirrors a queue job for queue_status (FR-11).
type QueueJobSummary struct {
	ID         string `json:"id"`
	Project    string `json:"project"`
	Agent      string `json:"agent"`
	TargetPath string `json:"target_path"`
	State      string `json:"state"`
	Position   int    `json:"position,omitempty"`
	RunID      string `json:"run_id,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
}

// QueueStatusResult is returned by queue_status (FR-11).
type QueueStatusResult struct {
	Paused       bool              `json:"paused"`
	PauseReason  string            `json:"pause_reason,omitempty"`
	PausedUntil  *string           `json:"paused_until,omitempty"`
	Running      *QueueJobSummary  `json:"running"`
	PendingCount int               `json:"pending_count"`
	NextJob      *QueueJobSummary  `json:"next_job"`
	Pending      []QueueJobSummary `json:"pending"`
}

// RunSummary is one entry returned by list_runs (FR-12).
type RunSummary struct {
	RunID            string   `json:"run_id"`
	Agent            string   `json:"agent"`
	TargetArtifact   string   `json:"target_artifact"`
	Status           string   `json:"status"`
	RunStatus        string   `json:"run_status"`
	CompletionStatus *string  `json:"completion_status,omitempty"`
	StartedAt        string   `json:"started_at"`
	FinishedAt       *string  `json:"finished_at,omitempty"`
	DurationSeconds  float64  `json:"duration_seconds"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

// CommitSummary represents a git commit associated with a run (FR-13).
type CommitSummary struct {
	Hash    string `json:"hash"`
	Message string `json:"message"`
	Author  string `json:"author"`
	Date    string `json:"date"`
}

// RunDetail is returned by get_run (FR-13).
type RunDetail struct {
	RunID               string                  `json:"run_id"`
	Project             string                  `json:"project"`
	Agent               string                  `json:"agent"`
	Role                string                  `json:"role"`
	TargetArtifact      string                  `json:"target_artifact"`
	Status              string                  `json:"status"`
	RunStatus           string                  `json:"run_status"`
	CompletionStatus    *string                 `json:"completion_status,omitempty"`
	ResultText          string                  `json:"result_text,omitempty"`
	MilestonesTotal     *int                    `json:"milestones_total,omitempty"`
	MilestonesCompleted []string                `json:"milestones_completed"`
	MilestonesRemaining []string                `json:"milestones_remaining"`
	MilestoneReports    []index.MilestoneReport `json:"milestone_reports"`
	ArtifactsProduced   []string                `json:"artifacts_produced"`
	Commits             []CommitSummary         `json:"commits"`
	DeniedToolCalls     []map[string]any        `json:"denied_tool_calls"`
	StartedAt           string                  `json:"started_at"`
	FinishedAt          *string                 `json:"finished_at,omitempty"`
	DurationSeconds     float64                 `json:"duration_seconds"`
	CostUSD             *float64                `json:"cost_usd,omitempty"`
	FailureReason       *string                 `json:"failure_reason,omitempty"`
}

// Write tool request/response DTOs (FR-14 through FR-21).

type CreateIdeaRequest struct {
	Title    string
	Body     string
	Labels   []string
	Priority string
	Status   string // "raw" or "draft"
}

type CreateIdeaResult struct {
	Path     string           `json:"path"`
	Slug     string           `json:"slug"`
	Status   string           `json:"status"`
	Artifact *ArtifactSummary `json:"artifact,omitempty"`
}

type AnswerQuestionRequest struct {
	Path           string
	QuestionNumber int // 1-based
	Answer         string
}

type AnswerQuestionResult struct {
	Path           string `json:"path"`
	QuestionNumber int    `json:"question_number"`
	Resolved       bool   `json:"resolved"`
	Status         string `json:"status"`
}

type SetStatusRequest struct {
	Path   string
	Status string
	Note   string
}

type SetStatusResult struct {
	Path     string           `json:"path"`
	From     string           `json:"from"`
	To       string           `json:"to"`
	Artifact *ArtifactSummary `json:"artifact,omitempty"`
}

type QueueWorkRequest struct {
	Path  string
	Agent string // optional; inferred from artifact type when omitted
}

type QueueWorkResult struct {
	ID       string `json:"id"`
	Position int    `json:"position"`
	Project  string `json:"project"`
	Path     string `json:"path"`
	Agent    string `json:"agent"`
}

type StartRunRequest struct {
	Agent string
	Path  string
}

type StartRunResult struct {
	RunID   string `json:"run_id"`
	Project string `json:"project"`
	Agent   string `json:"agent"`
	Path    string `json:"path"`
}

type KillRunRequest struct {
	RunID  string
	Reason string
}

type KillRunResult struct {
	OK     bool   `json:"ok"`
	RunID  string `json:"run_id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type RaiseDefectRequest struct {
	Title           string
	Description     string
	FromRunID       string
	RelatedArtifact string
	Severity        string
}

type RaiseDefectResult struct {
	Path     string           `json:"path"`
	Artifact *ArtifactSummary `json:"artifact,omitempty"`
}

type ReportProgressRequest struct {
	Milestone string
	Next      string
	Note      string
}

type ReportProgressResult struct {
	RunID               string   `json:"run_id"`
	Milestone           string   `json:"milestone"`
	Next                string   `json:"next,omitempty"`
	MilestonesCompleted []string `json:"milestones_completed"`
	MilestonesRemaining []string `json:"milestones_remaining"`
}

// Backend decouples internal/mcp from internal/http and internal/project so
// protocol handling and tools remain pure, unit-testable, and free of circular
// imports across the modular monolith boundary.
type Backend interface {
	// Resources & audit (BE-2)
	ReadArtifactRaw(ctx context.Context, project, relPath string) ([]byte, error)
	ListArtifactResources(ctx context.Context, project string, limit int) ([]Resource, error)
	RecordAuditEvent(ctx context.Context, project string, entry AuditEntry) error

	// Read tools (BE-3)
	ListProjects(ctx context.Context) ([]ProjectInfo, error)
	ListArtifacts(ctx context.Context, project string, filter ArtifactFilter) ([]ArtifactSummary, error)
	GetArtifact(ctx context.Context, project, relPath string) (*ArtifactDetail, error)
	GetLineage(ctx context.Context, project, slug string) (*LineageResult, error)
	ListQuestions(ctx context.Context, project string) ([]ArtifactQuestions, error)
	ReleaseStatus(ctx context.Context, project, releaseRef string) (*ReleaseStatusResult, error)
	QueueStatus(ctx context.Context) (*QueueStatusResult, error)
	ListRuns(ctx context.Context, project, agentName string, limit int) ([]RunSummary, error)
	GetRun(ctx context.Context, project, runID string) (*RunDetail, error)

	// Write & progress tools (BE-4)
	CreateIdea(ctx context.Context, caller CallerContext, project string, req CreateIdeaRequest) (*CreateIdeaResult, error)
	AnswerQuestion(ctx context.Context, caller CallerContext, project string, req AnswerQuestionRequest) (*AnswerQuestionResult, error)
	SetStatus(ctx context.Context, caller CallerContext, project string, req SetStatusRequest) (*SetStatusResult, error)
	QueueWork(ctx context.Context, caller CallerContext, project string, req QueueWorkRequest) (*QueueWorkResult, error)
	StartRun(ctx context.Context, caller CallerContext, project string, req StartRunRequest) (*StartRunResult, error)
	KillRun(ctx context.Context, caller CallerContext, project string, req KillRunRequest) (*KillRunResult, error)
	RaiseDefect(ctx context.Context, caller CallerContext, project string, req RaiseDefectRequest) (*RaiseDefectResult, error)
	ReportProgress(ctx context.Context, caller CallerContext, req ReportProgressRequest) (*ReportProgressResult, error)
}
