package models

import (
	"time"
)

// BackgroundWorkload is the durable projection model for an agent background workload.
type BackgroundWorkload struct {
	ID              string  `json:"id" db:"id"`
	TaskID          string  `json:"task_id" db:"task_id"`
	SessionID       string  `json:"session_id" db:"session_id"`
	Kind            string  `json:"kind" db:"kind"`
	Title           string  `json:"title" db:"title"`
	State           string  `json:"state" db:"state"`
	ParentWorkID    *string `json:"parent_work_id,omitempty" db:"parent_work_id"`
	OriginTurnID    string  `json:"origin_turn_id,omitempty" db:"origin_turn_id"`
	SourceMessageID string  `json:"source_message_id,omitempty" db:"source_message_id"`
	SourceCallID    string  `json:"source_call_id,omitempty" db:"source_call_id"`
	// Capabilities is the adapter's JSON-encoded capability declaration for
	// this workload. Empty means no verified declaration was recorded, which
	// readers treat as unavailable rather than inventing a surface.
	Capabilities    string     `json:"-" db:"capabilities"`
	ExitCode        *int       `json:"exit_code,omitempty" db:"exit_code"`
	Output          string     `json:"output,omitempty" db:"output"`
	OutputTruncated bool       `json:"output_truncated,omitempty" db:"output_truncated"`
	OutputOffset    int64      `json:"output_offset,omitempty" db:"output_offset"`
	StartedAt       *time.Time `json:"started_at,omitempty" db:"started_at"`
	FinishedAt      *time.Time `json:"finished_at,omitempty" db:"finished_at"`
	Revision        int64      `json:"revision" db:"revision"`
	// AdapterRevision is the last applied adapter revision of an inspection
	// observation; Revision stays the public projection revision.
	AdapterRevision int64 `json:"-" db:"adapter_revision"`
	// OriginSubmissionID is the launch's delivery submission, kept so the
	// origin turn can be filled once that submission settles.
	OriginSubmissionID string `json:"-" db:"origin_submission_id"`
	// InspectionOnly marks a workload-only row that never counts as
	// cancellable foreground work.
	InspectionOnly bool `json:"-" db:"inspection_only"`
	// OwnerProducerID is the agentctl process-manager ID that wrote the row.
	OwnerProducerID string    `json:"-" db:"owner_producer_id"`
	CreatedAt       time.Time `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time `json:"updated_at" db:"updated_at"`

	// QueueIncarnationID is the session incarnation captured with this row.
	QueueIncarnationID string `json:"queue_incarnation_id" db:"queue_incarnation_id"`
}

// BackgroundWorkSnapshot binds workload and optional usage data to a session.
type BackgroundWorkSnapshot struct {
	QueueIncarnationID string
	Workloads          []*BackgroundWorkload
	Subagents          []*SubagentContext
}

// BackgroundWorkSessionAccess identifies exactly the session registration
// authorized to receive an observation.
type BackgroundWorkSessionAccess struct {
	TaskID             string
	WorkspaceID        string
	QueueIncarnationID string
}

// BackgroundRun tracks an individual execution run of a workload.
type BackgroundRun struct {
	ID             string     `json:"id" db:"id"`
	WorkloadID     string     `json:"workload_id" db:"workload_id"`
	SessionID      string     `json:"session_id" db:"session_id"`
	ProviderRunKey string     `json:"provider_run_key,omitempty" db:"provider_run_key"`
	State          string     `json:"state" db:"state"`
	ExitCode       *int       `json:"exit_code,omitempty" db:"exit_code"`
	StartedAt      *time.Time `json:"started_at,omitempty" db:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty" db:"finished_at"`
	CreatedAt      time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at" db:"updated_at"`

	QueueIncarnationID string `json:"-" db:"-"`
}

// BackgroundActionReceipt records an action execution attempt on a workload.
type BackgroundActionReceipt struct {
	ID          string    `json:"id" db:"id"`
	SessionID   string    `json:"session_id" db:"session_id"`
	WorkloadID  string    `json:"workload_id" db:"workload_id"`
	RunID       string    `json:"run_id,omitempty" db:"run_id"`
	Action      string    `json:"action" db:"action"`
	OperationID string    `json:"operation_id" db:"operation_id"`
	Status      string    `json:"status" db:"status"`
	Error       string    `json:"error,omitempty" db:"error"`
	Uncertain   bool      `json:"uncertain" db:"uncertain"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
	UpdatedAt   time.Time `json:"updated_at" db:"updated_at"`
}
