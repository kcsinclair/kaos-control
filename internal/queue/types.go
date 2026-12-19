// SPDX-License-Identifier: AGPL-3.0-or-later

// Package queue implements the agent work queue: a SQLite-backed FIFO of
// pending agent runs with rate-limit auto-pause and WebSocket event
// broadcasting.
package queue

import "time"

// JobState is the lifecycle state of a queued job.
type JobState string

const (
	StatePending   JobState = "pending"
	StateRunning   JobState = "running"
	StateCompleted JobState = "completed"
	StateFailed    JobState = "failed"
	StateSkipped   JobState = "skipped"
	StateCancelled JobState = "cancelled"
)

// terminalStates is the set of states from which no further transitions occur.
var terminalStates = map[JobState]bool{
	StateCompleted: true,
	StateFailed:    true,
	StateSkipped:   true,
	StateCancelled: true,
}

// isTerminal reports whether s is a terminal state.
func isTerminal(s JobState) bool { return terminalStates[s] }

// IsValidState reports whether s is one of the six known JobState values.
func IsValidState(s JobState) bool {
	switch s {
	case StatePending, StateRunning, StateCompleted, StateFailed, StateSkipped, StateCancelled:
		return true
	default:
		return false
	}
}

// Job is one unit of work in the queue.
type Job struct {
	ID           string    `json:"id"`
	Project      string    `json:"project"`
	ArtifactPath string    `json:"artifact_path"`
	AgentName    string    `json:"agent_name"`
	State        JobState  `json:"state"`
	Reason       string    `json:"reason,omitempty"`
	Attempts     int       `json:"attempts"`
	EnqueuedAt   time.Time `json:"enqueued_at"`
	StartedAt    time.Time `json:"started_at,omitempty"`
	FinishedAt   time.Time `json:"finished_at,omitempty"`
	Position          int64     `json:"position"`
	EnqueuedBy        string    `json:"enqueued_by"`
	ResumePrompt      string    `json:"resume_prompt,omitempty"`
	AutoContinueCount int       `json:"auto_continue_count,omitempty"`
}
