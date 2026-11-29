package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/db/dialect"
	"github.com/kandev/kandev/internal/task/models"
)

// ApplyInspectionObservation reads the stored workload and writes the decided
// row and run in the session's background-work transaction, so the decision
// and the write serialize with settlement and every other applicator.
// decide returns false when the observation changes nothing.
func (r *Repository) ApplyInspectionObservation(
	ctx context.Context,
	sessionID, workID string,
	decide func(existing *models.BackgroundWorkload) (*models.BackgroundWorkload, *models.BackgroundRun, bool),
) (*models.BackgroundWorkload, bool, error) {
	tx, err := r.beginBackgroundWorkTx(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := r.lockBackgroundWorkload(ctx, tx, sessionID, workID)
	if err != nil {
		return nil, false, err
	}
	work, run, changed := decide(existing)
	if !changed {
		return existing, false, tx.Commit()
	}
	now := time.Now().UTC()
	if work.CreatedAt.IsZero() {
		work.CreatedAt = now
	}
	work.UpdatedAt = now
	if err := writeBackgroundWorkloadTx(ctx, tx, work); err != nil {
		return nil, false, err
	}
	if run != nil {
		if err := writeBackgroundRunTx(ctx, tx, run, now); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return work, true, nil
}

func (r *Repository) lockBackgroundWorkload(ctx context.Context, tx *sqlx.Tx, sessionID, workID string) (*models.BackgroundWorkload, error) {
	query := `SELECT ` + backgroundWorkloadColumns + `
	   FROM task_session_background_work WHERE session_id = ? AND id = ?`
	if dialect.IsPostgres(r.db.DriverName()) {
		query += forUpdateClause
	}
	var work models.BackgroundWorkload
	err := tx.GetContext(ctx, &work, tx.Rebind(query), sessionID, workID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &work, nil
}

// writeBackgroundWorkloadTx stores the decided row as is. The caller holds
// the background-work transaction and has already applied every precedence
// rule.
func writeBackgroundWorkloadTx(ctx context.Context, tx *sqlx.Tx, work *models.BackgroundWorkload) error {
	_, err := tx.ExecContext(ctx, tx.Rebind(`INSERT INTO task_session_background_work (
			id, task_id, session_id, kind, title, state, parent_work_id,
			origin_turn_id, source_message_id, source_call_id, capabilities, exit_code,
			output, output_truncated, output_offset, started_at, finished_at,
			revision, adapter_revision, origin_submission_id, inspection_only, owner_producer_id,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (session_id, id) DO UPDATE SET
			title = excluded.title, state = excluded.state, parent_work_id = excluded.parent_work_id,
			origin_turn_id = excluded.origin_turn_id, source_message_id = excluded.source_message_id,
			source_call_id = excluded.source_call_id, capabilities = excluded.capabilities,
			exit_code = excluded.exit_code, output = excluded.output,
			output_truncated = excluded.output_truncated, output_offset = excluded.output_offset,
			started_at = excluded.started_at, finished_at = excluded.finished_at,
			revision = excluded.revision, adapter_revision = excluded.adapter_revision,
			origin_submission_id = excluded.origin_submission_id,
			inspection_only = excluded.inspection_only, owner_producer_id = excluded.owner_producer_id,
			updated_at = excluded.updated_at`),
		work.ID, work.TaskID, work.SessionID, work.Kind, work.Title, work.State, work.ParentWorkID,
		work.OriginTurnID, work.SourceMessageID, work.SourceCallID, work.Capabilities, work.ExitCode,
		work.Output, work.OutputTruncated, work.OutputOffset, work.StartedAt, work.FinishedAt,
		work.Revision, work.AdapterRevision, work.OriginSubmissionID, work.InspectionOnly, work.OwnerProducerID,
		work.CreatedAt, work.UpdatedAt,
	)
	return err
}

func writeBackgroundRunTx(ctx context.Context, tx *sqlx.Tx, run *models.BackgroundRun, now time.Time) error {
	if run.CreatedAt.IsZero() {
		run.CreatedAt = now
	}
	run.UpdatedAt = now
	write, err := reconcileBackgroundRun(ctx, tx, run)
	if err != nil || !write {
		return err
	}
	_, err = tx.ExecContext(ctx, tx.Rebind(`INSERT INTO task_session_background_runs (
			id, workload_id, session_id, provider_run_key, state, exit_code,
			started_at, finished_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (session_id, id) DO UPDATE SET
			state = excluded.state, exit_code = excluded.exit_code,
			started_at = COALESCE(task_session_background_runs.started_at, excluded.started_at),
			finished_at = excluded.finished_at, updated_at = excluded.updated_at`),
		run.ID, run.WorkloadID, run.SessionID, run.ProviderRunKey, run.State, run.ExitCode,
		run.StartedAt, run.FinishedAt, run.CreatedAt, run.UpdatedAt,
	)
	return err
}

// SessionHasOpenCancellableBackgroundWork reports an open workload or run
// that a cancellation must reach. Inspection-only rows never count.
func (r *Repository) SessionHasOpenCancellableBackgroundWork(ctx context.Context, sessionID string) (bool, error) {
	query, args, err := sqlx.In(`SELECT COUNT(*) FROM (
  SELECT w.id FROM task_session_background_work w
   WHERE w.session_id = ? AND w.state NOT IN (?) AND w.inspection_only = ?
  UNION ALL
  SELECT r.id FROM task_session_background_runs r
   WHERE r.session_id = ? AND r.state NOT IN (?) AND NOT EXISTS (
    SELECT 1 FROM task_session_background_work w WHERE w.session_id = r.session_id
     AND w.id = r.workload_id AND w.inspection_only = ?)) open_work`,
		sessionID, streams.TerminalRunStates, false, sessionID, streams.TerminalRunStates, true)
	if err != nil {
		return false, err
	}
	var count int
	if err := r.ro.GetContext(ctx, &count, r.ro.Rebind(query), args...); err != nil {
		return false, err
	}
	return count > 0, nil
}
