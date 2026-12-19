// SPDX-License-Identifier: AGPL-3.0-or-later

package queue

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/hub"
)

func TestAutoContinueProgressAndDispatchOnInDevelopment(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	projHub := hub.New()
	appHub := hub.New()
	projCh := make(chan []byte, 64)
	projHub.Register(projCh)
	defer projHub.Unregister(projCh)

	var mu sync.Mutex
	var launchedPrompts []string
	var launchedCounts []int
	status := "approved"

	lookup := func(name string) (ProjectAccess, bool) {
		return ProjectAccess{
			ArtifactStatus: func(relPath string) string {
				mu.Lock()
				defer mu.Unlock()
				return status
			},
			Hub: projHub,
			StartRunWithOptions: func(ctx context.Context, agentName, targetPath, resumePrompt string, autoContinueCount int) (string, error) {
				mu.Lock()
				launchedPrompts = append(launchedPrompts, resumePrompt)
				launchedCounts = append(launchedCounts, autoContinueCount)
				call := len(launchedCounts)
				status = "in-development"
				mu.Unlock()

				runID := "run-" + string(rune('0'+call))
				go func() {
					time.Sleep(15 * time.Millisecond)
					if call == 1 {
						projHub.Broadcast(hub.Event{
							Type: "agent.finished",
							Payload: map[string]any{
								"run_id":               runID,
								"status":               "done",
								"completion_status":    "partial",
								"milestones_completed": []string{"BE-1", "BE-2"},
								"milestones_remaining": []string{"BE-3", "BE-4"},
								"next_milestone":       "BE-3",
								"forward_progress":     true,
							},
						})
					} else {
						projHub.Broadcast(hub.Event{
							Type: "agent.finished",
							Payload: map[string]any{
								"run_id":               runID,
								"status":               "done",
								"completion_status":    "complete",
								"milestones_completed": []string{"BE-1", "BE-2", "BE-3", "BE-4"},
								"milestones_remaining": []string{},
								"forward_progress":     true,
							},
						})
					}
				}()
				return runID, nil
			},
			MaxAutoContinues: func(agentName string) int { return 2 },
		}, true
	}

	d := New(store, lookup, appHub, Config{TickInterval: 20 * time.Millisecond})
	if err := store.Enqueue(Job{
		Project:      "demo",
		ArtifactPath: "lifecycle/backend-plans/demo-3-be.md",
		AgentName:    "backend-dev",
		EnqueuedBy:   "user@example.com",
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Start(ctx)

	deadline := time.After(3 * time.Second)
	for {
		mu.Lock()
		n := len(launchedCounts)
		mu.Unlock()
		if n >= 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for auto-continue run; launched=%d", n)
		case <-time.After(20 * time.Millisecond):
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if launchedCounts[0] != 0 || launchedCounts[1] != 1 {
		t.Fatalf("launchedCounts = %v, want [0 1]", launchedCounts)
	}
	wantPrefix := "RESUME INSTRUCTION: Previous run completed milestones [BE-1..BE-2]. Resume implementation at milestone BE-3. Remaining milestones: [BE-3..BE-4]."
	if launchedPrompts[1] != wantPrefix {
		t.Fatalf("resume prompt = %q, want %q", launchedPrompts[1], wantPrefix)
	}
}

func TestAutoContinueZeroProgressGuardAborts(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	projHub := hub.New()
	appHub := hub.New()
	projCh := make(chan []byte, 32)
	projHub.Register(projCh)
	defer projHub.Unregister(projCh)

	var feedEvents []string
	var launches int

	lookup := func(name string) (ProjectAccess, bool) {
		return ProjectAccess{
			ArtifactStatus: func(relPath string) string { return "approved" },
			Hub:            projHub,
			StartRunWithOptions: func(ctx context.Context, agentName, targetPath, resumePrompt string, autoContinueCount int) (string, error) {
				launches++
				go func() {
					time.Sleep(10 * time.Millisecond)
					projHub.Broadcast(hub.Event{
						Type: "agent.finished",
						Payload: map[string]any{
							"run_id":               "run-stalled",
							"status":               "done",
							"completion_status":    "partial",
							"milestones_completed": []string{"BE-1"},
							"milestones_remaining": []string{"BE-2"},
							"forward_progress":     false,
						},
					})
				}()
				return "run-stalled", nil
			},
			MaxAutoContinues: func(agentName string) int { return 3 },
			RecordFeedEvent: func(eventType, actor, artifactPath, runID, summary string) {
				feedEvents = append(feedEvents, eventType+":"+summary)
			},
		}, true
	}

	d := New(store, lookup, appHub, Config{TickInterval: 20 * time.Millisecond})
	if err := store.Enqueue(Job{
		Project:      "demo",
		ArtifactPath: "lifecycle/backend-plans/demo-3-be.md",
		AgentName:    "backend-dev",
		EnqueuedBy:   "user@example.com",
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	d.processNext(context.Background())

	if launches != 1 {
		t.Fatalf("launches = %d, want 1", launches)
	}
	pending, _ := store.ListByState(StatePending)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending jobs after zero-progress abort, got %d", len(pending))
	}
	if len(feedEvents) != 1 || !strings.HasPrefix(feedEvents[0], "agent_stalled:") {
		t.Fatalf("expected agent_stalled feed event, got %v", feedEvents)
	}

	sawStalled := false
	for len(projCh) > 0 {
		var ev hub.Event
		_ = json.Unmarshal(<-projCh, &ev)
		if ev.Type == "agent.auto_continue_stalled" {
			sawStalled = true
		}
	}
	if !sawStalled {
		t.Fatal("expected agent.auto_continue_stalled broadcast")
	}
}

func TestAutoContinueBudgetExhausted(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	projHub := hub.New()
	appHub := hub.New()
	projCh := make(chan []byte, 32)
	projHub.Register(projCh)
	defer projHub.Unregister(projCh)

	var feedEvents []string

	lookup := func(name string) (ProjectAccess, bool) {
		return ProjectAccess{
			ArtifactStatus: func(relPath string) string { return "in-development" },
			Hub:            projHub,
			StartRunWithOptions: func(ctx context.Context, agentName, targetPath, resumePrompt string, autoContinueCount int) (string, error) {
				go func() {
					time.Sleep(10 * time.Millisecond)
					projHub.Broadcast(hub.Event{
						Type: "agent.finished",
						Payload: map[string]any{
							"run_id":               "run-exhausted",
							"status":               "done",
							"completion_status":    "partial",
							"milestones_completed": []string{"BE-1", "BE-2"},
							"milestones_remaining": []string{"BE-3"},
							"forward_progress":     true,
						},
					})
				}()
				return "run-exhausted", nil
			},
			MaxAutoContinues: func(agentName string) int { return 2 },
			RecordFeedEvent: func(eventType, actor, artifactPath, runID, summary string) {
				feedEvents = append(feedEvents, eventType)
			},
		}, true
	}

	d := New(store, lookup, appHub, Config{TickInterval: 20 * time.Millisecond})
	if err := store.Enqueue(Job{
		Project:           "demo",
		ArtifactPath:      "lifecycle/backend-plans/demo-3-be.md",
		AgentName:         "backend-dev",
		EnqueuedBy:        "system:auto-continue",
		ResumePrompt:      "RESUME INSTRUCTION: ...",
		AutoContinueCount: 2,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	d.processNext(context.Background())

	pending, _ := store.ListByState(StatePending)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending jobs when max_auto_continues reached, got %d", len(pending))
	}
	if len(feedEvents) != 1 || feedEvents[0] != "agent_auto_continue_exhausted" {
		t.Fatalf("expected agent_auto_continue_exhausted feed event, got %v", feedEvents)
	}
	sawExhausted := false
	for len(projCh) > 0 {
		var ev hub.Event
		_ = json.Unmarshal(<-projCh, &ev)
		if ev.Type == "agent.auto_continue_exhausted" {
			sawExhausted = true
		}
	}
	if !sawExhausted {
		t.Fatal("expected agent.auto_continue_exhausted broadcast")
	}
}
