// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaos-control/kaos-control/internal/agent"
	"github.com/kaos-control/kaos-control/internal/artifact"
	"github.com/kaos-control/kaos-control/internal/auth"
	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/index"
	"github.com/kaos-control/kaos-control/internal/lock"
	"github.com/kaos-control/kaos-control/internal/mcp"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/queue"
	"github.com/kaos-control/kaos-control/internal/release"
	"github.com/kaos-control/kaos-control/internal/sandbox"
	"github.com/kaos-control/kaos-control/internal/workflow"
)

// httpMCPBackend bridges internal/mcp to Server's live projects, SQLite
// indexes, agent managers, workflow engine, and work queue.
type httpMCPBackend struct {
	srv         *Server
	createLocks sync.Map // project name -> *sync.Mutex
}

func newHTTPMCPBackend(s *Server) *httpMCPBackend {
	return &httpMCPBackend{srv: s}
}

func (b *httpMCPBackend) createLockFor(projectName string) *sync.Mutex {
	if mu, ok := b.createLocks.Load(projectName); ok {
		return mu.(*sync.Mutex)
	}
	mu, _ := b.createLocks.LoadOrStore(projectName, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func (b *httpMCPBackend) getProject(name string) (*project.Project, error) {
	p, ok := b.srv.GetProject(name)
	if !ok || p == nil {
		return nil, fmt.Errorf("%w: project %q not found", mcp.ErrNotFound, name)
	}
	return p, nil
}

// ----- HTTP handlers for /mcp, /mcp/sse, /api/p/{project}/mcp, /api/p/{project}/mcp/sse -----

func (s *Server) handleMCPPost(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.buildMCPCaller(r, "")
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	s.mcpTransport.HandlePost(w, r, caller)
}

func (s *Server) handleMCPGet(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.buildMCPCaller(r, "")
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	s.mcpTransport.HandleSSE(w, r, caller, "/mcp")
}

func (s *Server) handleMCPDelete(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.buildMCPCaller(r, "")
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	s.mcpTransport.HandleDelete(w, r, caller)
}

func (s *Server) handleProjectMCPPost(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusNotFound, apiError("project_not_found", "project not found"))
		return
	}
	caller, ok := s.buildMCPCaller(r, p.Entry.Name)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	s.mcpTransport.HandlePost(w, r, caller)
}

func (s *Server) handleProjectMCPGet(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusNotFound, apiError("project_not_found", "project not found"))
		return
	}
	caller, ok := s.buildMCPCaller(r, p.Entry.Name)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	s.mcpTransport.HandleSSE(w, r, caller, "/api/p/"+p.Entry.Name+"/mcp")
}

func (s *Server) handleProjectMCPDelete(w http.ResponseWriter, r *http.Request) {
	p := projectFromCtx(r.Context())
	if p == nil {
		writeJSON(w, http.StatusNotFound, apiError("project_not_found", "project not found"))
		return
	}
	caller, ok := s.buildMCPCaller(r, p.Entry.Name)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	s.mcpTransport.HandleDelete(w, r, caller)
}

// buildMCPCaller constructs a verified mcp.CallerContext from the HTTP request.
// Cookie-only and unauthenticated requests are rejected (returns false -> 401).
// Loopback local-identity and stdio transport upgrade strictly check
// isLoopback(r.RemoteAddr) per ADR-0001.
func (s *Server) buildMCPCaller(r *http.Request, boundProject string) (mcp.CallerContext, bool) {
	ctx := r.Context()
	loopback := isLoopback(r.RemoteAddr)
	stdioUpgrade := loopback && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Kaos-MCP-Transport")), "stdio")

	// 1. In-run agent secret (Authorization: Bearer <run-secret> + X-Kaos-Run-Id).
	if ag := mcpAgentFromCtx(ctx); ag != nil {
		transport := "http"
		if stdioUpgrade {
			transport = "stdio"
		}
		proj := ag.ProjectName
		if proj == "" {
			proj = boundProject
		}
		return mcp.CallerContext{
			UserID:          "agent:" + ag.AgentName,
			IsAgent:         true,
			AgentName:       ag.AgentName,
			RunID:           ag.RunID,
			BoundProject:    proj,
			Roles:           append([]string(nil), ag.Roles...),
			MCPAllowedTools: append([]string(nil), ag.MCPAllowedTools...),
			Transport:       transport,
		}, true
	}

	// 2. Bearer user token (FR-1).
	if isBearerAuth(ctx) {
		user := userFromCtx(ctx)
		if user == nil {
			return mcp.CallerContext{}, false
		}
		transport := "http"
		if stdioUpgrade {
			transport = "stdio"
		}
		caller := mcp.CallerContext{
			UserID:       user.Email,
			Email:        user.Email,
			IsAdmin:      user.Admin,
			IsAgent:      false,
			BoundProject: boundProject,
			Transport:    transport,
		}
		if boundProject != "" {
			if p, ok := s.GetProject(boundProject); ok && p != nil {
				caller.Roles = p.Config().RolesFor(user.Email)
			}
		}
		return caller, true
	}

	// 3. Loopback local user (X-Kaos-Local-User gated strictly by isLoopback(r.RemoteAddr)).
	if isLocalIdentity(ctx) && loopback {
		user := userFromCtx(ctx)
		if user == nil {
			return mcp.CallerContext{}, false
		}
		caller := mcp.CallerContext{
			UserID:       user.Email,
			Email:        user.Email,
			IsAdmin:      user.Admin,
			IsAgent:      false,
			BoundProject: boundProject,
			Transport:    "stdio",
		}
		if boundProject != "" {
			if p, ok := s.GetProject(boundProject); ok && p != nil {
				caller.Roles = p.Config().RolesFor(user.Email)
			}
		}
		return caller, true
	}

	return mcp.CallerContext{}, false
}

// validateActiveAgentRun searches registered projects for an active run
// matching (runID, secret) via constant-time comparison.
func (s *Server) validateActiveAgentRun(runID, secret string) *mcpAgentIdentity {
	if runID == "" || secret == "" {
		return nil
	}
	s.projectsMu.RLock()
	projs := make([]*project.Project, 0, len(s.projects))
	for _, p := range s.projects {
		projs = append(projs, p)
	}
	s.projectsMu.RUnlock()

	for _, p := range projs {
		if p == nil || p.Agents == nil {
			continue
		}
		row, agCfg, ok := p.Agents.ValidateActiveRunSecret(runID, secret)
		if ok && row != nil && agCfg != nil {
			return &mcpAgentIdentity{
				RunID:           row.RunID,
				AgentName:       agCfg.Name,
				ProjectName:     p.Entry.Name,
				Roles:           append([]string(nil), agCfg.Roles...),
				MCPAllowedTools: append([]string(nil), agCfg.MCPAllowedTools...),
			}
		}
	}
	return nil
}

// ----- Resources & Audit (BE-2) -----

func (b *httpMCPBackend) ReadArtifactRaw(_ context.Context, projectName, relPath string) ([]byte, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	absPath, err := sandbox.Resolve(p.Entry.Path, relPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: artifact %q not found", mcp.ErrNotFound, relPath)
		}
		return nil, err
	}
	return data, nil
}

func (b *httpMCPBackend) ListArtifactResources(_ context.Context, projectName string, limit int) ([]mcp.Resource, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 200
	}
	rows, _, err := p.Idx.List(index.Filter{Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]mcp.Resource, 0, len(rows))
	for _, row := range rows {
		name := row.Title
		if name == "" {
			name = row.Path
		}
		out = append(out, mcp.Resource{
			URI:      fmt.Sprintf("kaos-control://%s/artifact/%s", p.Entry.Name, row.Path),
			Name:     name,
			MimeType: mcp.ArtifactResourceMimeType,
		})
	}
	return out, nil
}

func (b *httpMCPBackend) RecordAuditEvent(_ context.Context, projectName string, entry mcp.AuditEntry) error {
	p, err := b.getProject(projectName)
	if err != nil {
		return err
	}
	payloadBytes, _ := json.Marshal(entry)
	payloadStr := string(payloadBytes)
	var artifactPath *string
	if entry.Arguments != nil {
		if ap, ok := entry.Arguments["path"].(string); ok && ap != "" {
			apCopy := ap
			artifactPath = &apCopy
		}
	}
	ev := &index.EventRow{
		EventType:    "mcp_tool_call",
		Timestamp:    time.Now().Unix(),
		Actor:        entry.Caller,
		ArtifactPath: artifactPath,
		Summary:      fmt.Sprintf("MCP %s (%s)", entry.Tool, entry.Outcome),
		PayloadJSON:  &payloadStr,
	}
	if err := p.Idx.InsertEvent(ev); err != nil {
		return err
	}
	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: ev})
	}
	return nil
}

// ----- Read Tools (BE-3) -----

func (b *httpMCPBackend) ListProjects(_ context.Context) ([]mcp.ProjectInfo, error) {
	b.srv.projectsMu.RLock()
	out := make([]mcp.ProjectInfo, 0, len(b.srv.projects))
	for _, p := range b.srv.projects {
		sum := projectToSummary(p)
		out = append(out, mcp.ProjectInfo{
			Name:         sum.Name,
			Path:         sum.Path,
			HealthStatus: sum.Status,
		})
	}
	b.srv.projectsMu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (b *httpMCPBackend) ListArtifacts(_ context.Context, projectName string, filter mcp.ArtifactFilter) ([]mcp.ArtifactSummary, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	rows, _, err := p.Idx.List(index.Filter{
		Type:      filter.Type,
		Status:    filter.Status,
		Release:   filter.Release,
		Lineage:   filter.Lineage,
		Unlimited: true,
	})
	if err != nil {
		return nil, err
	}
	out := make([]mcp.ArtifactSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, artifactRowToSummary(r))
	}
	return out, nil
}

func (b *httpMCPBackend) GetArtifact(_ context.Context, projectName, relPath string) (*mcp.ArtifactDetail, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	absPath, err := sandbox.Resolve(p.Entry.Path, relPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: artifact %q not found", mcp.ErrNotFound, relPath)
		}
		return nil, err
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	normRel := filepath.ToSlash(strings.TrimPrefix(relPath, "/"))
	parsed := artifact.Parse(raw, normRel, info.ModTime())
	rawFM := extractRawFrontmatter(raw)
	sum := sha256.Sum256(raw)

	return &mcp.ArtifactDetail{
		Path:           normRel,
		Frontmatter:    parsed.FM,
		RawFrontmatter: rawFM,
		Body:           parsed.Body,
		FileSHA:        hex.EncodeToString(sum[:]),
	}, nil
}

func (b *httpMCPBackend) GetLineage(_ context.Context, projectName, slug string) (*mcp.LineageResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	rows, _, err := p.Idx.List(index.Filter{Lineage: slug, Unlimited: true})
	if err != nil {
		return nil, err
	}
	items := make([]mcp.LineageArtifact, 0, len(rows))
	for _, r := range rows {
		items = append(items, mcp.LineageArtifact{
			Path:   r.Path,
			Title:  r.Title,
			Type:   r.Type,
			Stage:  r.Stage,
			Index:  r.Index,
			Status: r.Status,
			Parent: r.FM.Parent,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Index != items[j].Index {
			return items[i].Index < items[j].Index
		}
		return items[i].Path < items[j].Path
	})
	return &mcp.LineageResult{
		Slug:      slug,
		Artifacts: items,
	}, nil
}

func (b *httpMCPBackend) ListQuestions(_ context.Context, projectName string) ([]mcp.ArtifactQuestions, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	rows, _, err := p.Idx.List(index.Filter{AwaitingAnswers: true, Unlimited: true})
	if err != nil {
		return nil, err
	}
	out := make([]mcp.ArtifactQuestions, 0, len(rows))
	for _, r := range rows {
		absPath, err := sandbox.Resolve(p.Entry.Path, r.Path)
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(absPath)
		if err != nil {
			continue
		}
		parsed := artifact.Parse(raw, r.Path, r.Mtime)
		qs, found := artifact.ParseOpenQuestions(parsed.Body)
		if !found || len(qs) == 0 {
			continue
		}
		items := make([]mcp.OpenQuestionItem, 0, len(qs))
		for i, q := range qs {
			items = append(items, mcp.OpenQuestionItem{
				Number: i + 1,
				Text:   q.Text,
				Answer: q.Answer,
			})
		}
		out = append(out, mcp.ArtifactQuestions{
			Path:      r.Path,
			Title:     r.Title,
			Assignees: r.FM.Assignees,
			Questions: items,
		})
	}
	return out, nil
}

func (b *httpMCPBackend) ReleaseStatus(_ context.Context, projectName, releaseRef string) (*mcp.ReleaseStatusResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	store := release.NewStore(p.Idx.DB())
	id, ok, err := resolveReleaseID(store, p.Entry.Name, releaseRef)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: release %q not found", mcp.ErrNotFound, releaseRef)
	}
	rel, err := store.Get(p.Entry.Name, id)
	if err != nil || rel == nil {
		return nil, fmt.Errorf("%w: release %q not found", mcp.ErrNotFound, releaseRef)
	}
	items, err := store.ListArtifacts(p.Entry.Name, id)
	if err != nil {
		return nil, err
	}

	byStatus := make(map[string]int)
	var done, inProgress, blocked int
	for _, item := range items {
		byStatus[item.Status]++
		switch item.Status {
		case "done":
			done++
		case "blocked":
			blocked++
		case "clarifying", "planning", "in-development", "in-qa":
			inProgress++
		}
	}
	total := len(items)
	pct := 0.0
	if total > 0 {
		pct = math.Round(float64(done)*10000/float64(total)) / 100
	}

	meta := mcp.ReleaseMeta{
		ID:          rel.ID,
		Slug:        rel.Slug,
		Title:       rel.Name,
		Status:      rel.Status,
		Goal:        rel.Goal,
		Description: rel.Description,
	}
	if rel.StartDate != nil {
		meta.StartDate = rel.StartDate.Format("2006-01-02")
	}
	if rel.EndDate != nil {
		meta.EndDate = rel.EndDate.Format("2006-01-02")
		days := int(math.Ceil(time.Until(*rel.EndDate).Hours() / 24))
		meta.DaysRemaining = &days
	}

	return &mcp.ReleaseStatusResult{
		Release: meta,
		Counts: mcp.ReleaseCounts{
			Total:             total,
			Done:              done,
			InProgress:        inProgress,
			Blocked:           blocked,
			ByStatus:          byStatus,
			CompletionPercent: pct,
		},
	}, nil
}

func (b *httpMCPBackend) QueueStatus(_ context.Context) (*mcp.QueueStatusResult, error) {
	if b.srv.queue == nil {
		return &mcp.QueueStatusResult{Pending: []mcp.QueueJobSummary{}}, nil
	}
	snap, err := b.srv.queue.StateSnapshot()
	if err != nil {
		return nil, err
	}
	res := &mcp.QueueStatusResult{
		Paused:       snap.Paused,
		PauseReason:  snap.PauseReason,
		PausedUntil:  snap.PausedUntil,
		PendingCount: len(snap.Pending),
		Pending:      make([]mcp.QueueJobSummary, 0, len(snap.Pending)),
	}
	if snap.Running != nil {
		j := queueJobToSummary(snap.Running)
		res.Running = &j
	}
	for _, pJob := range snap.Pending {
		res.Pending = append(res.Pending, queueJobToSummary(pJob))
	}
	if len(res.Pending) > 0 {
		next := res.Pending[0]
		res.NextJob = &next
	}
	return res, nil
}

func (b *httpMCPBackend) ListRuns(_ context.Context, projectName, agentName string, limit int) ([]mcp.RunSummary, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if p.Agents == nil {
		return []mcp.RunSummary{}, nil
	}
	rows, err := p.Agents.ListRunsFiltered(agentName, "", "", limit)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.RunSummary, 0, len(rows))
	for _, r := range rows {
		var finStr *string
		end := time.Now()
		if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
			s := r.FinishedAt.UTC().Format(time.RFC3339)
			finStr = &s
			end = *r.FinishedAt
		}
		dur := 0.0
		if !r.StartedAt.IsZero() {
			dur = math.Max(0, end.Sub(r.StartedAt).Seconds())
		}
		out = append(out, mcp.RunSummary{
			RunID:            r.RunID,
			Agent:            r.AgentName,
			TargetArtifact:   r.TargetPath,
			Status:           effectiveRunStatus(r),
			RunStatus:        r.Status,
			CompletionStatus: r.CompletionStatus,
			StartedAt:        r.StartedAt.UTC().Format(time.RFC3339),
			FinishedAt:       finStr,
			DurationSeconds:  math.Round(dur*100) / 100,
			CostUSD:          r.TotalCostUSD,
		})
	}
	return out, nil
}

func (b *httpMCPBackend) GetRun(_ context.Context, projectName, runID string) (*mcp.RunDetail, error) {
	p, row, err := b.findRunProject(projectName, runID)
	if err != nil {
		return nil, err
	}

	var finStr *string
	end := time.Now()
	if row.FinishedAt != nil && !row.FinishedAt.IsZero() {
		s := row.FinishedAt.UTC().Format(time.RFC3339)
		finStr = &s
		end = *row.FinishedAt
	}
	dur := 0.0
	if !row.StartedAt.IsZero() {
		dur = math.Max(0, end.Sub(row.StartedAt).Seconds())
	}

	// Best-effort result_text parsed from the run log.
	resultText := ""
	if p.Agents != nil {
		if logPath := p.Agents.LogPath(runID); logPath != "" {
			if data, readErr := os.ReadFile(logPath); readErr == nil {
				driver := row.Driver
				if driver == "" {
					if ag, ok := p.Agents.GetAgent(row.AgentName); ok && ag != nil {
						driver = ag.Driver
					}
				}
				if parsed, parseErr := agent.ParseRunResult(driver, string(data)); parseErr == nil && parsed != nil {
					resultText = parsed.Result
				}
			}
		}
	}

	// Associated git commits authored during [started_at, finished_at/now].
	commits := make([]mcp.CommitSummary, 0)
	if p.Git != nil && !row.StartedAt.IsZero() {
		authorEmail := ""
		if p.Agents != nil {
			if ag, ok := p.Agents.GetAgent(row.AgentName); ok && ag != nil {
				authorEmail = ag.GitIdentity.Email
			}
		}
		if found, gerr := p.Git.CommitsBetween(row.StartedAt, end, authorEmail); gerr == nil {
			for _, c := range found {
				commits = append(commits, mcp.CommitSummary{
					Hash:    c.SHA,
					Message: c.Message,
					Author:  c.Author,
					Date:    c.When.UTC().Format(time.RFC3339),
				})
			}
		}
	}

	return &mcp.RunDetail{
		RunID:               row.RunID,
		Project:             p.Entry.Name,
		Agent:               row.AgentName,
		Role:                row.Role,
		TargetArtifact:      row.TargetPath,
		Status:              effectiveRunStatus(row),
		RunStatus:           row.Status,
		CompletionStatus:    row.CompletionStatus,
		ResultText:          resultText,
		MilestonesTotal:     row.MilestonesTotal,
		MilestonesCompleted: nonNilStrings(row.MilestonesCompleted),
		MilestonesRemaining: nonNilStrings(row.MilestonesRemaining),
		MilestoneReports:    nonNilMilestoneReports(row.MilestoneReports),
		ArtifactsProduced:   nonNilStrings(row.ArtifactsProduced),
		Commits:             commits,
		DeniedToolCalls:     nonNilDenials(row.DeniedToolCalls),
		StartedAt:           row.StartedAt.UTC().Format(time.RFC3339),
		FinishedAt:          finStr,
		DurationSeconds:     math.Round(dur*100) / 100,
		CostUSD:             row.TotalCostUSD,
		FailureReason:       row.FailureReason,
	}, nil
}

// ----- Write & Progress Tools (BE-4) -----

func (b *httpMCPBackend) CreateIdea(_ context.Context, caller mcp.CallerContext, projectName string, req mcp.CreateIdeaRequest) (*mcp.CreateIdeaResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if !callerHasRole(p, caller, RolesArtifactAuthors...) {
		return nil, fmt.Errorf("%w: role required: %s", mcp.ErrForbidden, strings.Join(RolesArtifactAuthors, ", "))
	}

	mu := b.createLockFor(p.Entry.Name)
	mu.Lock()
	defer mu.Unlock()

	baseSlug := slugifyMCP(req.Title)
	if baseSlug == "" {
		baseSlug = "idea"
	}

	slug := baseSlug
	var relPath, absPath string
	for attempt := 1; attempt <= 1000; attempt++ {
		if attempt > 1 {
			slug = fmt.Sprintf("%s-%d", baseSlug, attempt)
		}
		relPath = path.Join("lifecycle", "ideas", slug+".md")
		var rErr error
		absPath, rErr = sandbox.Resolve(p.Entry.Path, relPath)
		if rErr != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, rErr)
		}
		_, statErr := os.Stat(absPath)
		diskExists := statErr == nil
		nextIdx, idxErr := p.Idx.NextIndexForLineage(slug)
		if idxErr != nil {
			return nil, idxErr
		}
		if !diskExists && nextIdx <= 1 {
			break
		}
	}

	fm := artifact.Frontmatter{
		Title:    req.Title,
		Type:     "idea",
		Status:   req.Status,
		Lineage:  slug,
		Created:  time.Now().UTC().Format(time.RFC3339),
		Labels:   req.Labels,
		Priority: req.Priority,
	}
	content, err := buildMarkdown(fm, req.Body)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(absPath, []byte(content)); err != nil {
		return nil, err
	}
	if err := p.Idx.IndexFile(absPath); err != nil {
		return nil, err
	}

	if p.Git != nil {
		authorName, authorEmail := p.Git.ResolveIdentity()
		msg := fmt.Sprintf("create(ideas): %s", relPath)
		if _, gerr := p.Git.AddAndCommit([]string{relPath}, msg, authorName, authorEmail); gerr == nil {
			if summary, serr := p.Git.Status(); serr == nil && p.Hub != nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		}
	}

	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{
			Type:    "artifact.indexed",
			Payload: map[string]any{"path": relPath, "action": "created"},
		})
	}
	relCopy := relPath
	ev := &index.EventRow{
		EventType:    "artifact_created",
		Timestamp:    time.Now().Unix(),
		Actor:        caller.CallerLabel(),
		ArtifactPath: &relCopy,
		Summary:      fmt.Sprintf("Created idea %s via MCP", relPath),
	}
	if err := p.Idx.InsertEvent(ev); err == nil && p.Hub != nil {
		p.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: ev})
	}

	var sum *mcp.ArtifactSummary
	if row, _ := p.Idx.Get(relPath); row != nil {
		s := artifactRowToSummary(row)
		sum = &s
	}
	return &mcp.CreateIdeaResult{
		Path:     relPath,
		Slug:     slug,
		Status:   req.Status,
		Artifact: sum,
	}, nil
}

func (b *httpMCPBackend) AnswerQuestion(_ context.Context, caller mcp.CallerContext, projectName string, req mcp.AnswerQuestionRequest) (*mcp.AnswerQuestionResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if !callerHasRole(p, caller, RoleProductOwner) {
		return nil, fmt.Errorf("%w: role required: %s", mcp.ErrForbidden, RoleProductOwner)
	}

	absPath, err := sandbox.Resolve(p.Entry.Path, req.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	relPath := filepath.ToSlash(strings.TrimPrefix(req.Path, "/"))

	mu := transitionLockFor(absPath)
	mu.Lock()
	defer mu.Unlock()

	raw, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: artifact %q not found", mcp.ErrNotFound, relPath)
		}
		return nil, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}

	parsed := artifact.Parse(raw, relPath, info.ModTime())
	questions, found := artifact.ParseOpenQuestions(parsed.Body)
	if !found || len(questions) == 0 {
		return nil, fmt.Errorf("%w: artifact %q has no open questions", mcp.ErrValidation, relPath)
	}
	if req.QuestionNumber < 1 || req.QuestionNumber > len(questions) {
		return nil, fmt.Errorf("%w: question_number %d out of range (1..%d)", mcp.ErrValidation, req.QuestionNumber, len(questions))
	}

	answers := make(map[int]string, len(questions))
	for i, q := range questions {
		if strings.TrimSpace(q.Answer) != "" {
			answers[i] = q.Answer
		}
	}
	answers[req.QuestionNumber-1] = req.Answer

	complete := true
	for i := range questions {
		if strings.TrimSpace(answers[i]) == "" {
			complete = false
			break
		}
	}

	format := p.Config().OpenQuestions.EffectiveFormat()
	newBody, err := artifact.ApplyAnswers(parsed.Body, answers, format, complete)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrValidation, err)
	}

	content, err := buildMarkdown(parsed.FM, newBody)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(absPath, []byte(content)); err != nil {
		return nil, err
	}

	// Synchronous re-index triggers autoblock/autoUnblock (blocked -> draft when
	// ## Open Questions was renamed to ## Resolved Questions).
	if err := p.Idx.IndexFile(absPath); err != nil {
		return nil, err
	}

	updatedStatus := parsed.FM.Status
	if row, _ := p.Idx.Get(relPath); row != nil {
		updatedStatus = row.Status
	}

	if p.Git != nil {
		authorName, authorEmail := p.Git.ResolveIdentity()
		msg := fmt.Sprintf("answer(%s): question %d", relPath, req.QuestionNumber)
		if _, gerr := p.Git.AddAndCommit([]string{relPath}, msg, authorName, authorEmail); gerr == nil {
			if summary, serr := p.Git.Status(); serr == nil && p.Hub != nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		}
	}

	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{
			Type:    "artifact.indexed",
			Payload: map[string]any{"path": relPath, "action": "updated"},
		})
	}

	return &mcp.AnswerQuestionResult{
		Path:           relPath,
		QuestionNumber: req.QuestionNumber,
		Resolved:       complete,
		Status:         updatedStatus,
	}, nil
}

func (b *httpMCPBackend) SetStatus(_ context.Context, caller mcp.CallerContext, projectName string, req mcp.SetStatusRequest) (*mcp.SetStatusResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if _, err := sandbox.Resolve(p.Entry.Path, req.Path); err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	relPath := filepath.ToSlash(strings.TrimPrefix(req.Path, "/"))

	row, err := p.Idx.Get(relPath)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("%w: artifact %q not found", mcp.ErrNotFound, relPath)
	}

	userRoles := effectiveCallerRoles(p, caller)
	if !p.Workflow.CanTransition(row.Status, req.Status, userRoles, row.Type) {
		allowed := p.Workflow.AllowedTargets(row.Status, userRoles, row.Type)
		return nil, fmt.Errorf("%w: role(s) %v cannot transition %q (%s) from %q to %q (allowed: %v)",
			mcp.ErrForbidden, userRoles, relPath, row.Type, row.Status, req.Status, allowed)
	}

	if !workflow.HasProductOwner(userRoles) && row.Status == "planning" && req.Status == "in-development" {
		required := p.Config().RequiredPlans[row.Type]
		ok, missing, gateErr := workflow.GateReady(p.Idx, row.FM.Lineage, required)
		if gateErr != nil {
			return nil, gateErr
		}
		if !ok {
			return nil, fmt.Errorf("%w: required plans are not yet approved for lineage %q; missing: %s",
				mcp.ErrConflict, row.FM.Lineage, strings.Join(missing, ", "))
		}
	}

	fromStatus := row.Status
	if err := applyTransition(p, row, relPath, req.Status, caller.CallerLabel(), req.Note); err != nil {
		return nil, err
	}

	var sum *mcp.ArtifactSummary
	if updated, _ := p.Idx.Get(relPath); updated != nil {
		s := artifactRowToSummary(updated)
		sum = &s
	}
	return &mcp.SetStatusResult{
		Path:     relPath,
		From:     fromStatus,
		To:       req.Status,
		Artifact: sum,
	}, nil
}

func (b *httpMCPBackend) QueueWork(_ context.Context, caller mcp.CallerContext, projectName string, req mcp.QueueWorkRequest) (*mcp.QueueWorkResult, error) {
	if b.srv.queue == nil {
		return nil, fmt.Errorf("work queue is not configured")
	}
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if _, err := sandbox.Resolve(p.Entry.Path, req.Path); err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	relPath := filepath.ToSlash(strings.TrimPrefix(req.Path, "/"))

	row, err := p.Idx.Get(relPath)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("%w: artifact %q not found", mcp.ErrNotFound, relPath)
	}

	cfg := p.Config()
	agentName := strings.TrimSpace(req.Agent)
	if agentName == "" {
		agentName = inferAgentForArtifact(cfg, row)
		if agentName == "" {
			return nil, fmt.Errorf("%w: could not infer agent for artifact %q (type=%q); specify agent explicitly", mcp.ErrValidation, relPath, row.Type)
		}
	}

	var agentCfg *config.AgentConfig
	for i := range cfg.Agents {
		if cfg.Agents[i].Name == agentName {
			agentCfg = &cfg.Agents[i]
			break
		}
	}
	if agentCfg == nil {
		return nil, fmt.Errorf("%w: agent %q not configured in project %q", mcp.ErrNotFound, agentName, p.Entry.Name)
	}

	allowed := append([]string{RoleProductOwner}, agentCfg.Roles...)
	if !callerHasRole(p, caller, allowed...) {
		return nil, fmt.Errorf("%w: role required to queue %s: %s", mcp.ErrForbidden, agentName, strings.Join(allowed, ", "))
	}

	job := queue.Job{
		Project:      p.Entry.Name,
		ArtifactPath: relPath,
		AgentName:    agentName,
		EnqueuedBy:   caller.CallerLabel(),
	}
	if err := b.srv.queue.Enqueue(job); err != nil {
		if errors.Is(err, queue.ErrDuplicateActive) {
			return nil, fmt.Errorf("%w: an active job for %q already exists in the queue", mcp.ErrConflict, relPath)
		}
		return nil, err
	}

	id := ""
	pos := 0
	if active, findErr := b.srv.queue.FindActiveByPath(p.Entry.Name, relPath); findErr == nil && active != nil {
		id = active.ID
		pos = int(active.Position)
	}
	return &mcp.QueueWorkResult{
		ID:       id,
		Position: pos,
		Project:  p.Entry.Name,
		Path:     relPath,
		Agent:    agentName,
	}, nil
}

func (b *httpMCPBackend) StartRun(ctx context.Context, caller mcp.CallerContext, projectName string, req mcp.StartRunRequest) (*mcp.StartRunResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	if p.Agents == nil {
		return nil, fmt.Errorf("agents are not configured for project %q", p.Entry.Name)
	}
	// FR-18: strictly restricted to approver, product-owner, or admin.
	if !callerHasRole(p, caller, RoleApprover, RoleProductOwner) {
		return nil, fmt.Errorf("%w: start_run requires approver, product-owner, or admin role", mcp.ErrForbidden)
	}

	if _, err := sandbox.Resolve(p.Entry.Path, req.Path); err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	relPath := filepath.ToSlash(strings.TrimPrefix(req.Path, "/"))

	runID, err := p.Agents.StartRun(ctx, req.Agent, relPath, "", &auth.User{
		Email: caller.CallerLabel(),
		Admin: caller.IsAdmin,
	})
	if err != nil {
		switch {
		case errors.Is(err, agent.ErrNotFound):
			return nil, fmt.Errorf("%w: agent %q not configured", mcp.ErrNotFound, req.Agent)
		case errors.Is(err, agent.ErrBusy):
			return nil, fmt.Errorf("%w: agent concurrency limit reached", mcp.ErrConflict)
		case errors.Is(err, lock.ErrLocked):
			return nil, fmt.Errorf("%w: %v", mcp.ErrConflict, err)
		default:
			return nil, err
		}
	}
	return &mcp.StartRunResult{
		RunID:   runID,
		Project: p.Entry.Name,
		Agent:   req.Agent,
		Path:    relPath,
	}, nil
}

func (b *httpMCPBackend) KillRun(_ context.Context, caller mcp.CallerContext, projectName string, req mcp.KillRunRequest) (*mcp.KillRunResult, error) {
	p, row, err := b.findRunProject(projectName, req.RunID)
	if err != nil {
		return nil, err
	}

	allowed := []string{RoleProductOwner, RoleDevops}
	cfg := p.Config()
	for i := range cfg.Agents {
		if cfg.Agents[i].Name == row.AgentName {
			allowed = append(allowed, cfg.Agents[i].Roles...)
			break
		}
	}
	if !callerHasRole(p, caller, allowed...) {
		return nil, fmt.Errorf("%w: role required to kill run: %s", mcp.ErrForbidden, strings.Join(allowed, ", "))
	}

	if err := p.Agents.Kill(req.RunID); err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrConflict, err)
	}

	runIDCopy := req.RunID
	summary := fmt.Sprintf("Killed agent run %s via MCP", req.RunID)
	if req.Reason != "" {
		summary += ": " + req.Reason
	}
	ev := &index.EventRow{
		EventType: "agent_killed",
		Timestamp: time.Now().Unix(),
		Actor:     caller.CallerLabel(),
		RunID:     &runIDCopy,
		Summary:   summary,
	}
	if err := p.Idx.InsertEvent(ev); err == nil && p.Hub != nil {
		p.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: ev})
	}

	return &mcp.KillRunResult{
		OK:     true,
		RunID:  req.RunID,
		Status: "killed",
		Reason: req.Reason,
	}, nil
}

func (b *httpMCPBackend) RaiseDefect(_ context.Context, caller mcp.CallerContext, projectName string, req mcp.RaiseDefectRequest) (*mcp.RaiseDefectResult, error) {
	p, err := b.getProject(projectName)
	if err != nil {
		return nil, err
	}
	// Allowed for RolesArtifactEditors AND for active in-run agents (FR-23).
	if !caller.IsAgent && !callerHasRole(p, caller, RolesArtifactEditors...) {
		return nil, fmt.Errorf("%w: role required: %s", mcp.ErrForbidden, strings.Join(RolesArtifactEditors, ", "))
	}

	parentPath := ""
	lineage := ""
	if req.RelatedArtifact != "" {
		if _, err := sandbox.Resolve(p.Entry.Path, req.RelatedArtifact); err != nil {
			return nil, fmt.Errorf("%w: related_artifact: %v", mcp.ErrPathSecurity, err)
		}
		parentPath = filepath.ToSlash(strings.TrimPrefix(req.RelatedArtifact, "/"))
		if relRow, _ := p.Idx.Get(parentPath); relRow != nil && relRow.FM.Lineage != "" {
			lineage = relRow.FM.Lineage
		}
	}

	var runExcerpt string
	if req.FromRunID != "" && p.Agents != nil {
		if runRow, _ := p.Agents.GetRun(req.FromRunID); runRow != nil {
			if parentPath == "" && runRow.TargetPath != "" {
				parentPath = runRow.TargetPath
				if targetRow, _ := p.Idx.Get(parentPath); targetRow != nil && targetRow.FM.Lineage != "" {
					lineage = targetRow.FM.Lineage
				}
			}
			if logPath := p.Agents.LogPath(req.FromRunID); logPath != "" {
				if data, readErr := os.ReadFile(logPath); readErr == nil && len(data) > 0 {
					const maxTail = 2048
					if len(data) > maxTail {
						data = data[len(data)-maxTail:]
					}
					runExcerpt = strings.TrimSpace(string(data))
				}
			}
		}
	}

	mu := b.createLockFor(p.Entry.Name)
	mu.Lock()
	defer mu.Unlock()

	baseSlug := slugifyMCP(req.Title)
	if baseSlug == "" {
		baseSlug = "defect"
	}
	if lineage == "" {
		lineage = baseSlug
	}

	nextIdx, err := p.Idx.NextIndexForLineage(lineage)
	if err != nil {
		return nil, err
	}
	filename := buildFilename(baseSlug, nextIdx, "defects")
	relPath := path.Join("lifecycle", "defects", filename)
	absPath, err := sandbox.Resolve(p.Entry.Path, relPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
	}
	for attempt := 1; attempt <= 1000; attempt++ {
		if _, statErr := os.Stat(absPath); os.IsNotExist(statErr) {
			break
		}
		nextIdx++
		filename = buildFilename(baseSlug, nextIdx, "defects")
		relPath = path.Join("lifecycle", "defects", filename)
		absPath, err = sandbox.Resolve(p.Entry.Path, relPath)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrPathSecurity, err)
		}
	}

	var body strings.Builder
	body.WriteString("# ")
	body.WriteString(req.Title)
	body.WriteString("\n\n")
	body.WriteString(req.Description)
	body.WriteString("\n")
	if req.FromRunID != "" || parentPath != "" {
		body.WriteString("\n## Context\n\n")
		if req.FromRunID != "" {
			body.WriteString("- **Run ID:** `")
			body.WriteString(req.FromRunID)
			body.WriteString("`\n")
		}
		if parentPath != "" {
			body.WriteString("- **Related Artifact:** `")
			body.WriteString(parentPath)
			body.WriteString("`\n")
		}
	}
	if runExcerpt != "" {
		body.WriteString("\n## Run Log Excerpt\n\n```\n")
		body.WriteString(runExcerpt)
		body.WriteString("\n```\n")
	}

	fm := artifact.Frontmatter{
		Title:    req.Title,
		Type:     "defect",
		Status:   "draft",
		Lineage:  lineage,
		Parent:   parentPath,
		Created:  time.Now().UTC().Format(time.RFC3339),
		Labels:   []string{"defect"},
		Priority: req.Severity,
	}
	content, err := buildMarkdown(fm, body.String())
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(absPath, []byte(content)); err != nil {
		return nil, err
	}
	if err := p.Idx.IndexFile(absPath); err != nil {
		return nil, err
	}

	if p.Git != nil {
		authorName, authorEmail := p.Git.ResolveIdentity()
		msg := fmt.Sprintf("create(defects): %s", relPath)
		if _, gerr := p.Git.AddAndCommit([]string{relPath}, msg, authorName, authorEmail); gerr == nil {
			if summary, serr := p.Git.Status(); serr == nil && p.Hub != nil {
				p.Hub.Broadcast(hub.Event{Type: "git.status", Payload: summary})
			}
		}
	}

	if p.Hub != nil {
		p.Hub.Broadcast(hub.Event{
			Type:    "artifact.indexed",
			Payload: map[string]any{"path": relPath, "action": "created"},
		})
	}
	relCopy := relPath
	ev := &index.EventRow{
		EventType:    "artifact_created",
		Timestamp:    time.Now().Unix(),
		Actor:        caller.CallerLabel(),
		ArtifactPath: &relCopy,
		Summary:      fmt.Sprintf("Raised defect %s via MCP", relPath),
	}
	if err := p.Idx.InsertEvent(ev); err == nil && p.Hub != nil {
		p.Hub.Broadcast(hub.Event{Type: "feed.new", Payload: ev})
	}

	var sum *mcp.ArtifactSummary
	if row, _ := p.Idx.Get(relPath); row != nil {
		s := artifactRowToSummary(row)
		sum = &s
	}
	return &mcp.RaiseDefectResult{
		Path:     relPath,
		Artifact: sum,
	}, nil
}

func (b *httpMCPBackend) ReportProgress(_ context.Context, caller mcp.CallerContext, req mcp.ReportProgressRequest) (*mcp.ReportProgressResult, error) {
	p, _, err := b.findRunProject(caller.BoundProject, caller.RunID)
	if err != nil {
		return nil, err
	}
	if p.Agents == nil {
		return nil, fmt.Errorf("agents are not configured for project %q", p.Entry.Name)
	}
	upd, err := p.Agents.ReportProgress(caller.RunID, req.Milestone, req.Next, req.Note)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", mcp.ErrConflict, err)
	}
	return &mcp.ReportProgressResult{
		RunID:               upd.RunID,
		Milestone:           upd.Milestone,
		Next:                upd.Next,
		MilestonesCompleted: upd.MilestonesCompleted,
		MilestonesRemaining: upd.MilestonesRemaining,
	}, nil
}

// ----- Helpers -----

func (b *httpMCPBackend) findRunProject(projectName, runID string) (*project.Project, *index.AgentRunRow, error) {
	if projectName != "" {
		p, err := b.getProject(projectName)
		if err != nil {
			return nil, nil, err
		}
		if p.Agents == nil {
			return nil, nil, fmt.Errorf("%w: run %q not found", mcp.ErrNotFound, runID)
		}
		row, err := p.Agents.GetRun(runID)
		if err != nil {
			return nil, nil, err
		}
		if row == nil {
			return nil, nil, fmt.Errorf("%w: run %q not found in project %q", mcp.ErrNotFound, runID, projectName)
		}
		return p, row, nil
	}

	b.srv.projectsMu.RLock()
	names := make([]string, 0, len(b.srv.projects))
	for name := range b.srv.projects {
		names = append(names, name)
	}
	sort.Strings(names)
	projs := make([]*project.Project, 0, len(names))
	for _, name := range names {
		projs = append(projs, b.srv.projects[name])
	}
	b.srv.projectsMu.RUnlock()

	for _, p := range projs {
		if p == nil || p.Agents == nil {
			continue
		}
		if row, err := p.Agents.GetRun(runID); err == nil && row != nil {
			return p, row, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: run %q not found", mcp.ErrNotFound, runID)
}

func effectiveCallerRoles(p *project.Project, caller mcp.CallerContext) []string {
	var roles []string
	if caller.IsAgent {
		roles = append(roles, caller.Roles...)
	} else if p != nil {
		roles = append(roles, p.Config().RolesFor(caller.Email)...)
	}
	if caller.IsAdmin && !workflow.HasProductOwner(roles) {
		roles = append(roles, RoleProductOwner)
	}
	return roles
}

func callerHasRole(p *project.Project, caller mcp.CallerContext, allowed ...string) bool {
	if caller.IsAdmin {
		return true
	}
	return hasAnyRole(effectiveCallerRoles(p, caller), allowed...)
}

func artifactRowToSummary(r *index.ArtifactRow) mcp.ArtifactSummary {
	return mcp.ArtifactSummary{
		Path:      r.Path,
		Title:     r.Title,
		Type:      r.Type,
		Status:    r.Status,
		Lineage:   r.FM.Lineage,
		Priority:  r.FM.Priority,
		Release:   r.FM.Release,
		Assignees: r.FM.Assignees,
	}
}

func queueJobToSummary(j *queue.Job) mcp.QueueJobSummary {
	created := ""
	if !j.EnqueuedAt.IsZero() {
		created = j.EnqueuedAt.UTC().Format(time.RFC3339)
	}
	return mcp.QueueJobSummary{
		ID:         j.ID,
		Project:    j.Project,
		Agent:      j.AgentName,
		TargetPath: j.ArtifactPath,
		State:      string(j.State),
		Position:   int(j.Position),
		CreatedAt:  created,
	}
}

func effectiveRunStatus(r *index.AgentRunRow) string {
	switch r.Status {
	case "running":
		return "running"
	case "killed", "killed-timeout":
		return "killed"
	case "failed":
		return "failed"
	case "done":
		if r.CompletionStatus != nil && *r.CompletionStatus != "" {
			return *r.CompletionStatus
		}
		return "complete"
	default:
		return r.Status
	}
}

func inferAgentForArtifact(cfg *config.Project, row *index.ArtifactRow) string {
	switch row.Type {
	case "idea":
		return "requirements-analyst"
	case "requirement", "ticket":
		return "planning-analyst"
	case "plan-backend":
		return "backend-developer"
	case "plan-frontend":
		return "frontend-developer"
	case "plan-test":
		return "test-developer"
	case "test":
		return "qa"
	case "doc":
		return "tech-writer"
	case "defect":
		if cfg != nil && len(row.FM.Assignees) > 0 {
			wantRole := row.FM.Assignees[0].Role
			for _, ag := range cfg.Agents {
				for _, r := range ag.Roles {
					if r == wantRole {
						return ag.Name
					}
				}
			}
		}
		return ""
	default:
		return ""
	}
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugifyMCP(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 64 {
		s = strings.TrimRight(s[:64], "-")
	}
	return s
}

func extractRawFrontmatter(raw []byte) string {
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return ""
	}
	rest := s[len("---\n"):]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			return rest[:len(rest)-len("\n---")]
		}
		return ""
	}
	return rest[:idx]
}

func writeFileAtomic(absPath string, data []byte) error {
	dir := filepath.Dir(absPath)
	tmp, err := os.CreateTemp(dir, ".kc-mcp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, absPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilMilestoneReports(s []index.MilestoneReport) []index.MilestoneReport {
	if s == nil {
		return []index.MilestoneReport{}
	}
	return s
}

func nonNilDenials(s []map[string]any) []map[string]any {
	if s == nil {
		return []map[string]any{}
	}
	return s
}
