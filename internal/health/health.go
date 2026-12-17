// Package health records what `run` is doing and judges whether that is healthy.
//
// While `run` is active a Recorder keeps a Snapshot in a JSON file and refreshes
// it on a timer, so a file that stops changing means the process is gone or
// stuck. `sbx-runner health` reads the file; the optional /healthz endpoint
// serves the same judgement from memory.
package health

import (
	"fmt"
	"time"
)

// Defaults for judging a Snapshot.
const (
	// DefaultStaleAfter is how long a snapshot may go without a refresh before
	// the process is considered dead or hung. The Recorder refreshes every 15
	// seconds, so this tolerates several missed writes.
	DefaultStaleAfter = 2 * time.Minute
	// FailingAfter is the number of failed cycles in a row at which the status
	// turns from ok to failing. One failed cycle is routine; the supervisor
	// already backs off and retries.
	FailingAfter = 3
)

// Level is the verdict on a Snapshot.
type Level string

// The levels. Only LevelOK is healthy.
const (
	LevelOK      Level = "ok"
	LevelFailing Level = "failing" // running, but the last cycles failed
	LevelStale   Level = "stale"   // not refreshed recently: dead or hung
	LevelStopped Level = "stopped" // stopped cleanly
)

// Snapshot is the state `run` records. It is written as JSON, so the field
// names are part of the file format.
type Snapshot struct {
	PID        int       `json:"pid"`
	Version    string    `json:"version"`
	StartedAt  time.Time `json:"started_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	State      string    `json:"state"`
	StateSince time.Time `json:"state_since"`

	// Cycles counts finished cycles, including failed ones.
	Cycles int `json:"cycles"`
	// ConsecutiveFailures counts failed cycles since the last one that was not.
	ConsecutiveFailures int `json:"consecutive_failures"`
	// LastCycle is the most recent finished cycle. Nil before the first.
	LastCycle *CycleInfo `json:"last_cycle,omitempty"`
	// LastSuccess is when the last cycle that did not fail finished.
	LastSuccess *time.Time `json:"last_success,omitempty"`
}

// CycleInfo describes one finished cycle.
type CycleInfo struct {
	At          time.Time `json:"at"`
	Outcome     string    `json:"outcome"`
	JobPickedUp bool      `json:"job_picked_up"`
	// ExitCode is the guest's exit code. It is not the job's result: see
	// DESIGN.md section 14.2.
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

// Report is a Snapshot with the verdict on it.
type Report struct {
	Status   Level    `json:"status"`
	Reasons  []string `json:"reasons,omitempty"`
	Snapshot Snapshot `json:"snapshot"`
}

// Healthy reports whether the status is ok.
func (r Report) Healthy() bool { return r.Status == LevelOK }

// Evaluate judges s at time now. staleAfter <= 0 selects DefaultStaleAfter.
// Staleness is checked before anything else, because a dead process cannot say
// it stopped.
func (s Snapshot) Evaluate(now time.Time, staleAfter time.Duration) Report {
	if staleAfter <= 0 {
		staleAfter = DefaultStaleAfter
	}
	r := Report{Status: LevelOK, Snapshot: s}
	if s.State == "stopped" {
		r.Status = LevelStopped
		r.Reasons = []string{"the runner stopped"}
		return r
	}
	if age := now.Sub(s.UpdatedAt); age > staleAfter {
		r.Status = LevelStale
		r.Reasons = []string{fmt.Sprintf("not updated for %s (limit %s): the process has died or is hung", age.Round(time.Second), staleAfter)}
		return r
	}
	if s.ConsecutiveFailures >= FailingAfter {
		r.Status = LevelFailing
		reason := fmt.Sprintf("%d cycles failed in a row", s.ConsecutiveFailures)
		if s.LastCycle != nil && s.LastCycle.Error != "" {
			reason += ": " + s.LastCycle.Error
		}
		r.Reasons = []string{reason}
	}
	return r
}
