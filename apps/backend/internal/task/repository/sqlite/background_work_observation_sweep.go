package sqlite

import (
	"context"

	"github.com/kandev/kandev/internal/task/models"
)

// ListPendingBackgroundWorkObservations returns runnable observation effects
// with their retained inbox payloads, in stream-sequence order.
func (r *Repository) ListPendingBackgroundWorkObservations(
	ctx context.Context, limit int,
) ([]models.PendingBackgroundWorkObservation, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.QueryxContext(ctx, r.db.Rebind(`
		SELECT e.stream_id, e.sequence, e.session_id, COALESCE(ts.task_id, ''), i.payload
		FROM agent_delivery_effects e
		JOIN agent_delivery_inbox i ON i.stream_id = e.stream_id AND i.sequence = e.sequence
		LEFT JOIN task_sessions ts ON ts.id = e.session_id
		WHERE e.effect_type = 'background_work.observation' AND e.state = 'pending'
		ORDER BY e.stream_id, e.sequence
		LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var pending []models.PendingBackgroundWorkObservation
	for rows.Next() {
		var item models.PendingBackgroundWorkObservation
		if err := rows.Scan(&item.Ref.StreamID, &item.Ref.Sequence, &item.SessionID, &item.TaskID, &item.Payload); err != nil {
			return nil, err
		}
		pending = append(pending, item)
	}
	return pending, rows.Err()
}

// CompleteBackgroundWorkObservation completes an observation effect that
// cannot apply, such as one whose retained payload no longer decodes.
func (r *Repository) CompleteBackgroundWorkObservation(ctx context.Context, ref models.BackgroundWorkObservationRef) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := completeObservationEffectTx(ctx, tx, ref); err != nil {
		return err
	}
	return tx.Commit()
}

// FillBackgroundWorkOrigins fills origin_turn_id on the session's rows whose
// launch submission has settled with a terminal turn, advancing each row's
// public revision, and returns the changed rows. It runs in the session's
// background-work transaction, so it serializes with every row write.
func (r *Repository) FillBackgroundWorkOrigins(ctx context.Context, sessionID string) ([]*models.BackgroundWorkload, error) {
	tx, err := r.beginBackgroundWorkTx(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var ids []string
	if err := tx.SelectContext(ctx, &ids, tx.Rebind(`
		SELECT w.id FROM task_session_background_work w
		JOIN agent_delivery_submissions s ON s.id = w.origin_submission_id
		WHERE w.session_id = ? AND w.origin_turn_id = '' AND w.origin_submission_id <> ''
		  AND COALESCE(s.terminal_turn_id, '') <> ''
		ORDER BY w.id`), sessionID); err != nil {
		return nil, err
	}
	var filled []*models.BackgroundWorkload
	for _, id := range ids {
		work, err := r.lockBackgroundWorkload(ctx, tx, sessionID, id)
		if err != nil {
			return nil, err
		}
		if work == nil {
			continue
		}
		changed, err := r.fillOriginFromSubmissionTx(ctx, tx, work, false)
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		if err := writeInspectionRowTx(ctx, tx, work, nil); err != nil {
			return nil, err
		}
		filled = append(filled, work)
	}
	return filled, tx.Commit()
}

// ListSessionsWithUnresolvedBackgroundWorkOrigins returns sessions with rows
// whose launch submission has settled but whose origin is still unset.
func (r *Repository) ListSessionsWithUnresolvedBackgroundWorkOrigins(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	var sessions []string
	err := r.db.SelectContext(ctx, &sessions, r.db.Rebind(`
		SELECT DISTINCT w.session_id FROM task_session_background_work w
		JOIN agent_delivery_submissions s ON s.id = w.origin_submission_id
		WHERE w.origin_turn_id = '' AND w.origin_submission_id <> ''
		  AND COALESCE(s.terminal_turn_id, '') <> ''
		ORDER BY w.session_id
		LIMIT ?`), limit)
	return sessions, err
}
