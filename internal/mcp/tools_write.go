// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"fmt"
	"strings"
)

func (s *Server) registerWriteTools() {
	s.RegisterTool(ToolDefinition{
		Name:        "create_idea",
		Description: "Create a new idea artifact under lifecycle/ideas/<slug>.md with automatic slug collision avoidance and valid frontmatter.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project":  map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"title":    map[string]any{"type": "string", "description": "Human-readable title for the idea."},
				"body":     map[string]any{"type": "string", "description": "Markdown body describing the idea."},
				"labels":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of labels."},
				"priority": map[string]any{"type": "string", "description": "Optional priority (e.g. low, medium, high, critical)."},
				"status":   map[string]any{"type": "string", "enum": []string{"raw", "draft"}, "description": "Initial status: \"raw\" or \"draft\" (default \"draft\")."},
			},
			"required": []string{"title", "body"},
		},
	}, true, s.toolCreateIdea)

	s.RegisterTool(ToolDefinition{
		Name:        "answer_question",
		Description: "Record a blockquote answer beneath a numbered open question (1-based). Automatically renames ## Open Questions to ## Resolved Questions and unblocks the artifact from blocked to draft when all questions are answered.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project":         map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"path":            map[string]any{"type": "string", "description": "Project-relative path to the blocked artifact."},
				"question_number": map[string]any{"type": "integer", "minimum": 1, "description": "1-based index of the open question to answer."},
				"answer":          map[string]any{"type": "string", "description": "Answer text to record as a blockquote beneath the question."},
			},
			"required": []string{"path", "question_number", "answer"},
		},
	}, true, s.toolAnswerQuestion)

	s.RegisterTool(ToolDefinition{
		Name:        "set_status",
		Description: "Transition an artifact's lifecycle status through the authoritative workflow state machine, enforcing caller roles and required-plan gates.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"path":    map[string]any{"type": "string", "description": "Project-relative artifact path."},
				"status":  map[string]any{"type": "string", "description": "Target lifecycle status (e.g. draft, clarifying, planning, in-development, in-qa, approved, done, blocked, rejected, abandoned)."},
				"note":    map[string]any{"type": "string", "description": "Optional transition note or reviewer comment."},
			},
			"required": []string{"path", "status"},
		},
	}, true, s.toolSetStatus)

	s.RegisterTool(ToolDefinition{
		Name:        "queue_work",
		Description: "Enqueue an artifact for agent execution in the global work queue. Infers the target agent from the artifact type when omitted.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"path":    map[string]any{"type": "string", "description": "Project-relative artifact path to enqueue."},
				"agent":   map[string]any{"type": "string", "description": "Optional configured agent name; inferred from artifact type when omitted."},
			},
			"required": []string{"path"},
		},
	}, true, s.toolQueueWork)

	s.RegisterTool(ToolDefinition{
		Name:        "start_run",
		Description: "Immediately dispatch an agent run without enqueuing. Restricted to approver, product-owner, or admin callers.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project": map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"agent":   map[string]any{"type": "string", "description": "Configured agent name to start."},
				"path":    map[string]any{"type": "string", "description": "Project-relative target artifact path."},
			},
			"required": []string{"agent", "path"},
		},
	}, true, s.toolStartRun)

	s.RegisterTool(ToolDefinition{
		Name:        "kill_run",
		Description: "Terminate an active agent run and transition its state to killed.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run_id":  map[string]any{"type": "string", "description": "Active agent run ID to terminate."},
				"reason":  map[string]any{"type": "string", "description": "Optional reason recorded in the audit and feed log."},
				"project": map[string]any{"type": "string", "description": "Optional project name (resolved across all projects if omitted)."},
			},
			"required": []string{"run_id"},
		},
	}, true, s.toolKillRun)

	s.RegisterTool(ToolDefinition{
		Name:        "raise_defect",
		Description: "Create a structured defect artifact under lifecycle/defects/ linked to an optional run ID and/or related artifact.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"project":          map[string]any{"type": "string", "description": "Registered project name (optional if session is bound to a project)."},
				"title":            map[string]any{"type": "string", "description": "Short defect title."},
				"description":      map[string]any{"type": "string", "description": "Detailed defect description and reproduction steps."},
				"from_run_id":      map[string]any{"type": "string", "description": "Optional agent run ID that discovered or caused the defect."},
				"related_artifact": map[string]any{"type": "string", "description": "Optional project-relative path to the related artifact."},
				"severity":         map[string]any{"type": "string", "description": "Optional severity/priority (e.g. low, medium, high, critical)."},
			},
			"required": []string{"title", "description"},
		},
	}, true, s.toolRaiseDefect)

	s.RegisterTool(ToolDefinition{
		Name:        "report_progress",
		Description: "Report completion of a plan milestone during an active agent run, updating agent_runs in real time and broadcasting agent.milestone_update.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"milestone": map[string]any{"type": "string", "description": "Completed milestone identifier (e.g. BE-3, FE-2, TEST-1)."},
				"next":      map[string]any{"type": "string", "description": "Optional next milestone identifier (e.g. BE-4)."},
				"note":      map[string]any{"type": "string", "description": "Optional summary note for this milestone completion."},
			},
			"required": []string{"milestone"},
		},
	}, true, s.toolReportProgress)
}

func (s *Server) toolCreateIdea(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	title := strArg(args, "title")
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrValidation)
	}
	body := strArg(args, "body")
	if body == "" {
		return nil, fmt.Errorf("%w: body is required", ErrValidation)
	}
	status := strings.ToLower(strArg(args, "status"))
	if status == "" {
		status = "draft"
	}
	if status != "raw" && status != "draft" {
		return nil, fmt.Errorf("%w: status must be \"raw\" or \"draft\", got %q", ErrValidation, status)
	}
	return s.backend.CreateIdea(ctx, caller, proj, CreateIdeaRequest{
		Title:    title,
		Body:     body,
		Labels:   strSliceArg(args, "labels"),
		Priority: strArg(args, "priority"),
		Status:   status,
	})
}

func (s *Server) toolAnswerQuestion(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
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
	qNum, hasNum, err := intArg(args, "question_number")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if !hasNum || qNum < 1 {
		return nil, fmt.Errorf("%w: question_number must be a positive 1-based integer", ErrValidation)
	}
	answer := strArg(args, "answer")
	if answer == "" {
		return nil, fmt.Errorf("%w: answer is required", ErrValidation)
	}
	return s.backend.AnswerQuestion(ctx, caller, proj, AnswerQuestionRequest{
		Path:           relPath,
		QuestionNumber: qNum,
		Answer:         answer,
	})
}

func (s *Server) toolSetStatus(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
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
	status := strArg(args, "status")
	if status == "" {
		return nil, fmt.Errorf("%w: status is required", ErrValidation)
	}
	return s.backend.SetStatus(ctx, caller, proj, SetStatusRequest{
		Path:   relPath,
		Status: status,
		Note:   strArg(args, "note"),
	})
}

func (s *Server) toolQueueWork(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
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
	return s.backend.QueueWork(ctx, caller, proj, QueueWorkRequest{
		Path:  relPath,
		Agent: strArg(args, "agent"),
	})
}

func (s *Server) toolStartRun(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	agentName := strArg(args, "agent")
	if agentName == "" {
		return nil, fmt.Errorf("%w: agent is required", ErrValidation)
	}
	relPath := strArg(args, "path")
	if relPath == "" {
		return nil, fmt.Errorf("%w: path is required", ErrValidation)
	}
	return s.backend.StartRun(ctx, caller, proj, StartRunRequest{
		Agent: agentName,
		Path:  relPath,
	})
}

func (s *Server) toolKillRun(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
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
	return s.backend.KillRun(ctx, caller, proj, KillRunRequest{
		RunID:  runID,
		Reason: strArg(args, "reason"),
	})
}

func (s *Server) toolRaiseDefect(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	proj, err := ResolveProject(caller, strArg(args, "project"))
	if err != nil {
		return nil, err
	}
	title := strArg(args, "title")
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrValidation)
	}
	desc := strArg(args, "description")
	if desc == "" {
		return nil, fmt.Errorf("%w: description is required", ErrValidation)
	}
	return s.backend.RaiseDefect(ctx, caller, proj, RaiseDefectRequest{
		Title:           title,
		Description:     desc,
		FromRunID:       strArg(args, "from_run_id"),
		RelatedArtifact: strArg(args, "related_artifact"),
		Severity:        strArg(args, "severity"),
	})
}

func (s *Server) toolReportProgress(ctx context.Context, caller CallerContext, args map[string]any) (any, error) {
	if s.backend == nil {
		return nil, fmt.Errorf("mcp backend not configured")
	}
	if !caller.IsAgent || strings.TrimSpace(caller.RunID) == "" {
		return nil, fmt.Errorf("%w: report_progress requires an active in-run agent session", ErrForbidden)
	}
	milestone := strArg(args, "milestone")
	if milestone == "" {
		return nil, fmt.Errorf("%w: milestone is required", ErrValidation)
	}
	res, err := s.backend.ReportProgress(ctx, caller, ReportProgressRequest{
		Milestone: milestone,
		Next:      strArg(args, "next"),
		Note:      strArg(args, "note"),
	})
	if err != nil {
		return nil, err
	}
	if res != nil {
		if res.MilestonesCompleted == nil {
			res.MilestonesCompleted = []string{}
		}
		if res.MilestonesRemaining == nil {
			res.MilestonesRemaining = []string{}
		}
	}
	return res, nil
}
