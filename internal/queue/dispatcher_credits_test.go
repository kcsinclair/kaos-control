// SPDX-License-Identifier: AGPL-3.0-or-later

package queue

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaos-control/kaos-control/internal/hub"
)

type creditsError struct{}

func (creditsError) Error() string {
	return "HTTP 402: This request would exceed your available credits. Retry after in-flight requests settle, or add credits."
}
func (creditsError) FailureKind() string { return "insufficient_credits" }

// TestDispatcher_InsufficientCreditsPausesQueue covers both ways an empty
// provider account surfaces: mid-run (a hub event) and at start (StartRun
// returns a classified error). Either must pause with its own reason and keep
// the work queued, not fail each queued job in turn.
func TestDispatcher_InsufficientCreditsPausesQueue(t *testing.T) {
	for _, atStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("atStart=%v", atStart), func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "queue.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			projHub := hub.New()
			var starts atomic.Int32
			lookup := func(string) (ProjectAccess, bool) {
				return ProjectAccess{
					StartRun: func(context.Context, string, string) (string, error) {
						starts.Add(1)
						if atStart {
							return "", fmt.Errorf("starting process: %w", creditsError{})
						}
						go func() {
							time.Sleep(10 * time.Millisecond)
							projHub.Broadcast(hub.Event{Type: "queue.rate_limit", Payload: map[string]any{
								"run_id": "test-run", "raw_text": creditsError{}.Error(), "kind": "insufficient_credits",
							}})
						}()
						return "test-run", nil
					},
					ArtifactStatus: func(string) string { return "approved" },
					Hub:            projHub,
				}, true
			}
			d := New(s, lookup, hub.New(), Config{TickInterval: 20 * time.Millisecond, MaxAttempts: 5, FallbackPause: 45 * time.Minute})
			for _, a := range []string{"a", "b"} {
				if err := s.Enqueue(Job{Project: "proj", ArtifactPath: "lifecycle/ideas/" + a + ".md", AgentName: "analyst", EnqueuedBy: "x", Attempts: 1}); err != nil {
					t.Fatal(err)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			d.Start(ctx)

			var paused bool
			var until time.Time
			var reason string
			for deadline := time.Now().Add(2 * time.Second); !paused && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				paused, until, reason, _ = s.GetPauseState()
			}
			if !paused || reason != "insufficient_credits" {
				t.Fatalf("paused=%v reason=%q, want paused for insufficient_credits", paused, reason)
			}
			if time.Until(until) < 40*time.Minute {
				t.Errorf("paused until %v, want the fallback pause", until)
			}
			time.Sleep(100 * time.Millisecond) // several ticks: nothing else may start
			if n := starts.Load(); n != 1 {
				t.Errorf("%d runs started, want 1", n)
			}
		})
	}
}
