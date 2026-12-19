// SPDX-License-Identifier: AGPL-3.0-or-later

package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/config"
	"github.com/kaos-control/kaos-control/internal/hub"
	"github.com/kaos-control/kaos-control/internal/project"
	"github.com/kaos-control/kaos-control/internal/queue"
)

func newTestQueueServer(t *testing.T) (*Server, *queue.Store, *hub.Hub) {
	t.Helper()
	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("queue.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	appHub := hub.New()
	disp := queue.New(store, nil, appHub, queue.Config{})

	proj := &project.Project{
		Entry: &config.ProjectEntry{Name: "proj-a", Path: t.TempDir()},
		Cfg: &config.Project{
			Roles: []string{"product-owner", "devops", "analyst", "backend-developer"},
			Agents: []config.AgentConfig{
				{Name: "backend-developer", Roles: []string{"backend-developer"}},
			},
			Users: []config.UserBinding{
				{Email: "po@test", Roles: []string{"product-owner"}},
				{Email: "devops@test", Roles: []string{"devops"}},
				{Email: "analyst@test", Roles: []string{"analyst"}},
			},
		},
	}

	s := New(ServerConfig{
		Queue:  disp,
		AppHub: appHub,
	}, map[string]*project.Project{"proj-a": proj})
	return s, store, appHub
}

func TestHandleListQueueJobs_FiltersAndValidation(t *testing.T) {
	s, store, _ := newTestQueueServer(t)

	// Seed 12 completed jobs in proj-a, 1 pending in proj-a, 1 pending in proj-b.
	for i := 0; i < 12; i++ {
		_ = store.Enqueue(queue.Job{
			Project:      "proj-a",
			ArtifactPath: "lifecycle/ideas/c-" + string(rune('a'+i)) + ".md",
			AgentName:    "backend-developer",
			EnqueuedBy:   "po@test",
		})
		dq, _ := store.Dequeue()
		_ = store.MarkTerminal(dq.ID, queue.StateCompleted, "")
	}
	_ = store.Enqueue(queue.Job{Project: "proj-a", ArtifactPath: "lifecycle/ideas/p1.md", AgentName: "backend-developer", EnqueuedBy: "po@test"})
	_ = store.Enqueue(queue.Job{Project: "proj-b", ArtifactPath: "lifecycle/ideas/p2.md", AgentName: "backend-developer", EnqueuedBy: "po@test"})

	// All completed jobs (>10).
	req := withProjectAndUser(httptest.NewRequest(http.MethodGet, "/api/queue/jobs?state=completed", nil), nil, "po@test")
	w := httptest.NewRecorder()
	s.handleListQueueJobs(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Jobs []*queue.Job `json:"jobs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Jobs) != 12 {
		t.Fatalf("expected 12 completed jobs, got %d", len(resp.Jobs))
	}

	// Filter by project and limit.
	req = withProjectAndUser(httptest.NewRequest(http.MethodGet, "/api/queue/jobs?project=proj-a&limit=3", nil), nil, "po@test")
	w = httptest.NewRecorder()
	s.handleListQueueJobs(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp.Jobs = nil
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if len(resp.Jobs) != 3 {
		t.Fatalf("expected 3 jobs, got %d", len(resp.Jobs))
	}
	if resp.Jobs[0].State != queue.StatePending {
		t.Errorf("expected pending job first, got %q", resp.Jobs[0].State)
	}

	// Invalid state -> 400.
	req = withProjectAndUser(httptest.NewRequest(http.MethodGet, "/api/queue/jobs?state=bogus", nil), nil, "po@test")
	w = httptest.NewRecorder()
	s.handleListQueueJobs(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("invalid state: expected 400, got %d", w.Code)
	}

	// Negative limit -> 400.
	req = withProjectAndUser(httptest.NewRequest(http.MethodGet, "/api/queue/jobs?limit=-5", nil), nil, "po@test")
	w = httptest.NewRecorder()
	s.handleListQueueJobs(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("negative limit: expected 400, got %d", w.Code)
	}
}

func TestHandlePauseQueue_CustomReasonAndDefault(t *testing.T) {
	s, store, appHub := newTestQueueServer(t)

	evCh := make(chan []byte, 4)
	appHub.Register(evCh)
	defer appHub.Unregister(evCh)

	// Custom reason.
	body := bytes.NewBufferString(`{"reason":"deploy maintenance"}`)
	req := withProjectAndUser(httptest.NewRequest(http.MethodPost, "/api/queue/pause", body), nil, "devops@test")
	w := httptest.NewRecorder()
	s.handlePauseQueue(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d body=%s", w.Code, w.Body.String())
	}

	paused, _, reason, err := store.GetPauseState()
	if err != nil || !paused || reason != "deploy maintenance" {
		t.Fatalf("store pause state: paused=%v reason=%q err=%v", paused, reason, err)
	}

	select {
	case raw := <-evCh:
		var evt struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(raw, &evt); err != nil {
			t.Fatalf("unmarshal ws event: %v", err)
		}
		if evt.Type != "queue.paused" {
			t.Fatalf("event type=%q, want queue.paused", evt.Type)
		}
		if evt.Payload["reason"] != "deploy maintenance" || evt.Payload["pause_reason"] != "deploy maintenance" {
			t.Errorf("ws payload missing reason/pause_reason: %+v", evt.Payload)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for queue.paused WS event")
	}

	// Empty body defaults to "manual".
	req2 := withProjectAndUser(httptest.NewRequest(http.MethodPost, "/api/queue/pause", nil), nil, "po@test")
	w2 := httptest.NewRecorder()
	s.handlePauseQueue(w2, req2)
	if w2.Code != http.StatusNoContent {
		t.Fatalf("empty body pause: expected 204, got %d", w2.Code)
	}
	_, _, reason2, _ := store.GetPauseState()
	if reason2 != "manual" {
		t.Errorf("empty body pause reason=%q, want manual", reason2)
	}

	// Unauthorized role -> 403.
	req3 := withProjectAndUser(httptest.NewRequest(http.MethodPost, "/api/queue/pause", nil), nil, "analyst@test")
	w3 := httptest.NewRecorder()
	s.handlePauseQueue(w3, req3)
	if w3.Code != http.StatusForbidden {
		t.Errorf("unauthorized pause: expected 403, got %d", w3.Code)
	}
}

func TestHandleEnqueue_ForbiddenReportsRequiredRoles(t *testing.T) {
	s, _, _ := newTestQueueServer(t)

	body := bytes.NewBufferString(`{"project":"proj-a","artifact_path":"lifecycle/backend-plans/x.md","agent":"backend-developer"}`)
	req := withProjectAndUser(httptest.NewRequest(http.MethodPost, "/api/queue", body), nil, "analyst@test")
	w := httptest.NewRecorder()
	s.handleEnqueue(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "role required: product-owner,backend-developer") {
		t.Errorf("expected required roles in 403 body, got %s", w.Body.String())
	}
}
