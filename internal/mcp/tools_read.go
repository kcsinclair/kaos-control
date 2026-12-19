// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kaos-control/kaos-control/internal/index"
)

const (
	defaultListRunsLimit = 20
	maxListRunsLimit     = 200
)

func (s *Server) registerReadTools() {
	s.RegisterTool(ToolDefinition{
		Name:        "list_projects",
		Description: "List all registered kaos-control projects with their filesystem path and health status.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, false, s.toolListProjects)

	s.RegisterTool(ToolDefinition{
		Name:        "list_artifacts",
		Description: "List artifacts in a project, optionally filtered by type, status, release, or lineage.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"type":    map[string]any{"type": "string", "description": "Filter by artifact type (e.g. idea, requirement, plan-backend, defect)."},
				"status":  map[string]any{"type": "string", "description": "Filter by lifecycle status (e.g. draft, blocked, in-development, done)."},
				"release": map[string]any{"type": "string", "description": "Filter by release slug/name (e.g. KC-Release6)."},
				"lineage": map[string]any{"type": "string", "description": "Filter by lineage slug."},
			},
		},
	}, false, s.toolListArtifacts)

	s.RegisterTool(ToolDefinition{
		Name:        "get_artifact",
		Description: "Read a project artifact from disk, returning parsed YAML frontmatter, raw frontmatter, markdown body, and SHA.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"path":    map[string]any{"type": "string", "description": "Project-relative artifact path (e.g. lifecycle/requirements/auth-2.md)."},
			},
			"required": []string{"path"},
		},
	}, false, s.toolGetArtifact)

	s.RegisterTool(ToolDefinition{
		Name:        "get_lineage",
		Description: "Return all artifacts belonging to a lineage slug in monotonic index order.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"slug":    map[string]any{"type": "string", "description": "Lineage slug (e.g. mcp-interface)."},
			},
			"required": []string{"slug"},
		},
	}, false, s.toolGetLineage)

	s.RegisterTool(ToolDefinition{
		Name:        "list_questions",
		Description: "List currently blocked artifacts with open questions, assignees, 1-based question numbers, and any partial answers.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
			},
		},
	}, false, s.toolListQuestions)

	s.RegisterTool(ToolDefinition{
		Name:        "release_status",
		Description: "Return release metadata and aggregated artifact counts (total, done, in_progress, blocked, completion_percent).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"release": map[string]any{"type": "string", "description": "Release slug, name (e.g. KC-Release6), or numeric ID."},
			},
			"required": []string{"release"},
		},
	}, false, s.toolReleaseStatus)

	s.RegisterTool(ToolDefinition{
		Name:        "queue_status",
		Description: "Return global work queue state including pause status, running job, pending count, next job, and pending queue.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}, false, s.toolQueueStatus)

	s.RegisterTool(ToolDefinition{
		Name:        "list_runs",
		Description: "List recent agent runs for a project, optionally filtered by agent name and bounded by limit (default 20, max 200).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"limit":   map[string]any{"type": "integer", "description": "Maximum number of runs to return (default 20, max 200)."},
				"agent":   map[string]any{"type": "string", "description": "Optional agent name filter."},
			},
		},
	}, false, s.toolListRuns)

	s.RegisterTool(ToolDefinition{
		Name:        "get_run",
		Description: "Retrieve comprehensive details for a single agent run including result text, milestone progress, produced artifacts, git commits, and denied tool calls.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run_id":  map[string]any{"type": "string", "description": "Agent run ID."},
				"project": map[string]any{"type": "string", "description": "Registered project name (optional; searches bound project or all projects if omitted)."},
			},
			"required": []string{"run_id"},
		},
	}, false, s.toolGetRun)
}

func (s *Server) toolListProjects(ctx context.Context, _ CallerContext, _ map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	projects, err := s.backend.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	if projects == nil {
		projects = []ProjectInfo{}
	}
	return projects, nil
}

func (s *Server) toolListArtifacts(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	filter := ArtifactFilter{
		Type:    strArg(args, "type"),
		Status:  strArg(args, "status"),
		Release: strArg(args, "release"),
		Lineage: strArg(args, "lineage"),
	}
	items, err := s.backend.ListArtifacts(ctx, proj, filter)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []ArtifactSummary{}
	}
	return items, nil
}

func (s *Server) toolGetArtifact(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	relPath := strArg(args, "path")
	if relPath == "" {
		return nil, fmt.Errorf("%w: path is required", ErrValidation)
	}
	return s.backend.GetArtifact(ctx, proj, relPath)
}

func (s *Server) toolGetLineage(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	slug := strArg(args, "slug")
	if slug == "" {
		return nil, fmt.Errorf("%w: slug is required", ErrValidation)
	}
	res, err := s.backend.GetLineage(ctx, proj, slug)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return &LineageResult{Slug: slug, Artifacts: []LineageArtifact{}}, nil
	}
	if res.Artifacts == nil {
		res.Artifacts = []LineageArtifact{}
	}
	sort.Slice(res.Artifacts, func(i, j int) bool {
		if res.Artifacts[i].Index != res.Artifacts[j].Index {
			return res.Artifacts[i].Index < res.Artifacts[j].Index
		}
		return res.Artifacts[i].Path < res.Artifacts[j].Path
	})
	return res, nil
}

func (s *Server) toolListQuestions(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	items, err := s.backend.ListQuestions(ctx, proj)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []ArtifactQuestions{}
	}
	return items, nil
}

func (s *Server) toolReleaseStatus(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	relRef := strArg(args, "release")
	if relRef == "" {
		return nil, fmt.Errorf("%w: release is required", ErrValidation)
	}
	res, err := s.backend.ReleaseStatus(ctx, proj, relRef)
	if err != nil {
		return nil, err
	}
	if res != nil && res.Counts.ByStatus == nil {
		res.Counts.ByStatus = map[string]int{}
	}
	return res, nil
}

func (s *Server) toolQueueStatus(ctx context.Context, _ CallerContext, _ map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	res, err := s.backend.QueueStatus(ctx)
	if err != nil {
		return nil, err
	}
	if res == nil {
		res = &QueueStatusResult{Pending: []QueueJobSummary{}}
	}
	if res.Pending == nil {
		res.Pending = []QueueJobSummary{}
	}
	return res, nil
}

func (s *Server) toolListRuns(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	limit, hasLimit, err := intArg(args, "limit")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if !hasLimit || limit <= 0 {
		limit = defaultListRunsLimit
	}
	if limit > maxListRunsLimit {
		limit = maxListRunsLimit
	}
	agentName := strArg(args, "agent")
	runs, err := s.backend.ListRuns(ctx, proj, agentName, limit)
	if err != nil {
		return nil, err
	}
	if runs == nil {
		runs = []RunSummary{}
	}
	return runs, nil
}

func (s *Server) toolGetRun(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	runID := strArg(args, "run_id")
	if runID == "" {
		return nil, fmt.Errorf("%w: run_id is required", ErrValidation)
	}
	proj := strArg(args, "project")
	if proj == "" {
		proj = strings.TrimSpace(caller.BoundProject)
	}
	det, err := s.backend.GetRun(ctx, proj, runID)
	if err != nil {
		return nil, err
	}
	if det != nil {
		if det.MilestonesCompleted == nil {
			det.MilestonesCompleted = []string{}
		}
		if det.MilestonesRemaining == nil {
			det.MilestonesRemaining = []string{}
		}
		if det.MilestoneReports == nil {
			det.MilestoneReports = []index.MilestoneReport{}
		}
		if det.ArtifactsProduced == nil {
			det.ArtifactsProduced = []string{}
		}
		if det.Commits == nil {
			det.Commits = []CommitSummary{}
		}
		if det.DeniedToolCalls == nil {
			det.DeniedToolCalls = []map[string]any{}
		}
	}
	return det, nil
}

// ----- Shared argument helpers -----

func strArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	default:
		return strings.TrimSpace(fmt.Sprint(s))
	}
}

func intArg(args map[string]any, key string) (int, bool, error) {
	if args == nil {
		return 0, false, nil
	}
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	switch n := v.(type) {
	case float64:
		if float64(int(n)) != n {
			return 0, true, fmt.Errorf("%s must be an integer", key)
		}
		return int(n), true, nil
	case int:
		return n, true, nil
	case int64:
		return int(n), true, nil
	case json.Number:
		iv, err := n.Int64()
		if err != nil {
			return 0, true, fmt.Errorf("%s must be an integer: %w", key, err)
		}
		return int(iv), true, nil
	default:
		return 0, true, fmt.Errorf("%s must be an integer", key)
	}
}

func strSliceArg(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				if t := strings.TrimSpace(str); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}
