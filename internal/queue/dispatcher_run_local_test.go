// SPDX-License-Identifier: AGPL-3.0-or-later

package queue

import (
	"context"
	"testing"
	"time"
)

// TestDispatcher_RunLocalFailureReasonsFailWithoutPausingQueue verifies that
// process/runner-level failure reasons (post_result_hang, process_killed,
// agent_error) mark the job StateFailed without pausing the queue as a
// rate-limit when they are absent from FailoverPolicy.Actions.
func TestDispatcher_RunLocalFailureReasonsFailWithoutPausingQueue(t *testing.T) {
	for _, reason := range []string{"post_result_hang", "process_killed", "agent_error"} {
		t.Run(reason, func(t *testing.T) {
			h := newFailoverTestHarness(t)
			h.simulateAgentFailed = true
			h.simulateFailureReason = reason
			h.failoverPolicy = FailoverPolicy{
				Actions: map[string]string{
					"rate_limit": "pause_queue",
					"timeout":    "fail_run",
				},
			}

			d := h.dispatcher(time.Now())
			events, stopCollect := collectAppEvents(t, h.appHub)
			defer stopCollect()

			h.enqueue(t, 1)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			d.Start(ctx)

			var failed []*Job
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				failed, _ = h.store.ListByState(StateFailed)
				if len(failed) > 0 {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if len(failed) == 0 {
				t.Fatalf("timed out waiting for job to reach StateFailed for reason %q", reason)
			}
			if failed[0].Reason != reason {
				t.Errorf("failed job reason = %q, want %q", failed[0].Reason, reason)
			}

			paused, _, _, err := h.store.GetPauseState()
			if err != nil {
				t.Fatal(err)
			}
			if paused {
				t.Errorf("queue was paused for run-local failure reason %q; want unpaused", reason)
			}
			stopCollect()
			if containsEvent(events, "queue.paused") {
				t.Errorf("unexpected queue.paused broadcast for run-local failure reason %q; got %v", reason, events())
			}
		})
	}
}
