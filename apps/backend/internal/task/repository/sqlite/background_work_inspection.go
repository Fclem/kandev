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
// and the write serialize with settlement, the death fence, boundary changes,
// and every other applicator. decide returns false when the observation
// changes nothing; it gets the producer's freshness and fence judgement.
//
// With a ref, the write applies that observation effect: only a pending
// effect whose recorded session incarnation is still current runs, and the
// effect completes in the same transaction. A completed effect, a missing
// session, or another incarnation returns a nil workload and writes nothing
// to the workload.
func (r *Repository) ApplyInspectionObservation(
	ctx context.Context,
	sessionID, workID string,
	ref *models.BackgroundWorkObservationRef,
	facts models.InspectionWriteFacts,
	decide func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool),
) (*models.BackgroundWorkload, bool, error) {
	tx, err := r.beginBackgroundWorkTx(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	work, changed, err := r.applyInspectionObservationTx(ctx, tx, sessionID, workID, ref, facts, decide)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return work, changed, nil
}

func (r *Repository) applyInspectionObservationTx(
	ctx context.Context, tx *sqlx.Tx, sessionID, workID string,
	ref *models.BackgroundWorkObservationRef, facts models.InspectionWriteFacts,
	decide func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool),
) (*models.BackgroundWorkload, bool, error) {
	if ref != nil {
		arrival, runnable, err := r.observationEffectRunnableTx(ctx, tx, *ref, sessionID, facts.ProducerID)
		if err != nil {
			return nil, false, err
		}
		if !runnable {
			return r.enrichCompletedEffectOriginTx(ctx, tx, *ref, sessionID, workID, facts.LiveOriginTurnID)
		}
		facts.Historical = facts.Historical || arrival == models.BackgroundWorkObservationArrivalHistorical
		facts.QueueIncarnationID = "" // The effect already pinned the authoritative incarnation.
	}
	writeCtx, err := r.inspectionWriteContextTx(ctx, tx, sessionID, facts)
	if err != nil {
		return nil, false, err
	}
	work, changed, err := r.decideInspectionRowTx(ctx, tx, sessionID, workID, facts.QueueIncarnationID, func(existing *models.BackgroundWorkload) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
		return decide(existing, writeCtx)
	})
	if err != nil {
		return nil, false, err
	}
	if ref != nil {
		if err := completeObservationEffectTx(ctx, tx, *ref); err != nil {
			return nil, false, err
		}
	}
	return work, changed, nil
}

// decideInspectionRowTx locks the stored row, applies decide, fills an unset
// origin from the settled submission, and writes the result.
func (r *Repository) decideInspectionRowTx(
	ctx context.Context, tx *sqlx.Tx, sessionID, workID, expectedIncarnation string,
	decide func(existing *models.BackgroundWorkload) (*models.BackgroundWorkload, *models.BackgroundRun, bool),
) (*models.BackgroundWorkload, bool, error) {
	incarnation, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil || !found || (expectedIncarnation != "" && expectedIncarnation != incarnation) {
		return nil, false, err
	}
	existing, err := r.lockBackgroundWorkload(ctx, tx, sessionID, workID)
	if err != nil {
		return nil, false, err
	}
	work, run, changed := decide(existing)
	if !changed {
		work = existing
	}
	if work == nil {
		return nil, false, nil
	}
	work.QueueIncarnationID = incarnation
	storedOrigin := ""
	if existing != nil {
		storedOrigin = existing.OriginTurnID
	}
	filled, err := r.fillOriginFromSubmissionTx(ctx, tx, work, storedOrigin, changed)
	if err != nil {
		return nil, false, err
	}
	if !changed && !filled {
		return work, false, nil
	}
	return work, true, writeInspectionRowTx(ctx, tx, work, run)
}

func writeInspectionRowTx(ctx context.Context, tx *sqlx.Tx, work *models.BackgroundWorkload, run *models.BackgroundRun) error {
	now := time.Now().UTC()
	if work.CreatedAt.IsZero() {
		work.CreatedAt = now
	}
	work.UpdatedAt = now
	if err := writeBackgroundWorkloadTx(ctx, tx, work); err != nil {
		return err
	}
	if run == nil {
		return nil
	}
	return writeBackgroundRunTx(ctx, tx, run, now)
}

// observationEffectRunnableTx reports whether ref is a pending observation
// effect whose recorded session incarnation is still the session's current
// one, with its recorded arrival. Any other effect it completes as a no-op.
func (r *Repository) observationEffectRunnableTx(
	ctx context.Context, tx *sqlx.Tx, ref models.BackgroundWorkObservationRef, expectedSession, expectedProducer string,
) (arrival string, runnable bool, err error) {
	var state, sessionID, incarnation, producerID string
	err = tx.QueryRowxContext(ctx, tx.Rebind(`
		SELECT state, session_id, incarnation_id, outcome, producer_id FROM agent_delivery_effects WHERE effect_key = ?`),
		models.BackgroundWorkObservationEffectKey(ref.StreamID, ref.Sequence)).Scan(&state, &sessionID, &incarnation, &arrival, &producerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil || state != models.DeliveryEffectPending {
		return "", false, err
	}
	if sessionID != expectedSession || producerID != expectedProducer {
		return "", false, errors.New("inspection observation effect owner mismatch")
	}
	current, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil {
		return "", false, err
	}
	if found && current == incarnation {
		return arrival, true, nil
	}
	return "", false, completeObservationEffectTx(ctx, tx, ref)
}

func completeObservationEffectTx(ctx context.Context, tx *sqlx.Tx, ref models.BackgroundWorkObservationRef) error {
	_, err := tx.ExecContext(ctx, tx.Rebind(`
		UPDATE agent_delivery_effects SET state = ?, completed_at = ?
		WHERE effect_key = ? AND state = ?`),
		models.DeliveryEffectCompleted, time.Now().UTC(),
		models.BackgroundWorkObservationEffectKey(ref.StreamID, ref.Sequence), models.DeliveryEffectPending)
	return err
}

// enrichCompletedEffectOriginTx fills an unset origin from the live callback's
// same-epoch resolution after the sweeper already completed the effect from
// its retained payload, which never carries that origin. It writes only when
// the effect's session incarnation is still current and the row has no
// origin; a stored origin is kept.
func (r *Repository) enrichCompletedEffectOriginTx(
	ctx context.Context, tx *sqlx.Tx, ref models.BackgroundWorkObservationRef, sessionID, workID, originTurnID string,
) (*models.BackgroundWorkload, bool, error) {
	if originTurnID == "" {
		return nil, false, nil
	}
	var state, effectSession, incarnation string
	err := tx.QueryRowxContext(ctx, tx.Rebind(`
		SELECT state, session_id, incarnation_id FROM agent_delivery_effects WHERE effect_key = ?`),
		models.BackgroundWorkObservationEffectKey(ref.StreamID, ref.Sequence)).Scan(&state, &effectSession, &incarnation)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (state != models.DeliveryEffectCompleted || effectSession != sessionID)) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	current, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil || !found || current != incarnation {
		return nil, false, err
	}
	work, err := r.lockBackgroundWorkload(ctx, tx, sessionID, workID)
	if err != nil || work == nil || work.OriginTurnID != "" {
		return nil, false, err
	}
	work.OriginTurnID = originTurnID
	work.Revision++
	work.QueueIncarnationID = incarnation
	return work, true, writeInspectionRowTx(ctx, tx, work, nil)
}

// fillOriginFromSubmissionTx resolves the origin turn from the settled launch
// submission inside the write's transaction. It takes precedence over an
// origin this write is about to fill from the live generation fallback, but
// never replaces storedOrigin. The public revision advances unless the
// caller's decision already advanced it.
func (r *Repository) fillOriginFromSubmissionTx(
	ctx context.Context, tx *sqlx.Tx, work *models.BackgroundWorkload, storedOrigin string, revised bool,
) (bool, error) {
	if storedOrigin != "" || work.OriginSubmissionID == "" {
		return false, nil
	}
	turnID, err := settledSubmissionTurnTx(ctx, tx, work.OriginSubmissionID)
	if err != nil || turnID == "" || turnID == work.OriginTurnID {
		return false, err
	}
	work.OriginTurnID = turnID
	if !revised {
		work.Revision++
	}
	return true, nil
}

func settledSubmissionTurnTx(ctx context.Context, tx *sqlx.Tx, submissionID string) (string, error) {
	var turnID sql.NullString
	err := tx.QueryRowxContext(ctx, tx.Rebind(
		`SELECT terminal_turn_id FROM agent_delivery_submissions WHERE id = ?`), submissionID).Scan(&turnID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return turnID.String, err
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
