package types

import "time"

// TeardownTargetMismatch is the guarded endpoint's terminal identity refusal.
// Other conflicts can still be resolved by polling for the exact receipt.
const TeardownTargetMismatch = "teardown target no longer owns the instance"

// TeardownIntent describes what can happen to the captured producer. A
// retained stop names one child; it cannot close the producer's journal.
type TeardownIntent string

const (
	TeardownRetained  TeardownIntent = "retain"
	TeardownTerminal  TeardownIntent = "terminal"
	TeardownDrain     TeardownIntent = "drain"
	TeardownDrainOnly TeardownIntent = "drain-only"
	TeardownNoDrain   TeardownIntent = "no-drain"
)

type TeardownRequest struct {
	AttemptID       string         `json:"attempt_id"`
	ProducerID      string         `json:"producer_id"`
	ChildGeneration uint64         `json:"child_generation,omitempty"`
	Intent          TeardownIntent `json:"intent"`
	// RestartSubprocess keeps the exact child claim until the retained reader
	// has acknowledged the flush. It never grants instance disposal.
	RestartSubprocess bool `json:"restart_subprocess,omitempty"`
}

type TeardownState string

const (
	TeardownRunning       TeardownState = "running"
	TeardownClosing       TeardownState = "closing"
	TeardownRetainedState TeardownState = "retained"
	TeardownDisposed      TeardownState = "disposed"
	TeardownAbandoned     TeardownState = "abandoned"
	TeardownSealed        TeardownState = "sealed"
)

const TeardownDrainBudget = 5 * time.Second
const TeardownHardLimit = 60 * time.Second

// TeardownResult reports the exact attempt, independently of HTTP status or
// the request's lifetime. Reaped describes only the native process tree;
// CleanupError reports a separate failure disposing of other resources.
type TeardownResult struct {
	TeardownRequest
	InstanceID       string        `json:"instance_id,omitempty"`
	State            TeardownState `json:"state"`
	Reaped           bool          `json:"reaped"`
	CleanupError     string        `json:"cleanup_error,omitempty"`
	StreamID         string        `json:"stream_id,omitempty"`
	FlushTarget      uint64        `json:"flush_target,omitempty"`
	FlushComplete    bool          `json:"flush_complete,omitempty"`
	Deadline         time.Time     `json:"deadline,omitempty"`
	JournalIOStalled bool          `json:"journal_io_stalled,omitempty"`
}

// TeardownInventory carries producer-qualified evidence that can be read
// without touching the instance's journal.
type TeardownInventory struct {
	ProducerID        string           `json:"producer_id,omitempty"`
	GuardedDispose    bool             `json:"guarded_dispose,omitempty"`
	RestartSubprocess bool             `json:"restart_subprocess,omitempty"`
	ChildGeneration   uint64           `json:"child_generation,omitempty"`
	JournalIOStalled  bool             `json:"journal_io_stalled,omitempty"`
	TeardownAttempts  []TeardownResult `json:"teardown_attempts,omitempty"`
}
