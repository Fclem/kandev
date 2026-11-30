package sqlite

import (
	"context"
	"strings"

	"github.com/jmoiron/sqlx"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

// ListPendingBackgroundWorkObservations returns runnable observation effects
// after the given stream and sequence, with their retained inbox payloads,
// in stream-sequence order, so a pass moves past effects it leaves pending.
func (r *Repository) ListPendingBackgroundWorkObservations(
	ctx context.Context, after models.BackgroundWorkObservationRef, limit int,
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
		  AND (e.stream_id > ? OR (e.stream_id = ? AND e.sequence > ?))
		ORDER BY e.stream_id, e.sequence
		LIMIT ?`), after.StreamID, after.StreamID, after.Sequence, limit)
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

// SettleBackgroundWorkProducerEffects commits one bounded page of a fenced
// producer's pending effects under the same transaction as the row writes.
func (r *Repository) SettleBackgroundWorkProducerEffects(
	ctx context.Context, sessionID, producerID string, decide models.SettledInspectionReducer,
) ([]*models.BackgroundWorkload, bool, error) {
	tx, err := r.beginBackgroundWorkTx(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	producer, err := r.getBackgroundWorkProducerTx(ctx, tx, sessionID, producerID)
	if err != nil || producer == nil || producer.SettledAt == nil {
		return nil, false, err
	}
	pending, err := pendingProducerEffectsTx(ctx, tx, sessionID, producerID)
	if err != nil {
		return nil, false, err
	}
	var changed []*models.BackgroundWorkload
	for _, item := range pending {
		work, err := r.applySettledProducerEffectTx(ctx, tx, item, producerID, decide)
		if err != nil {
			return nil, false, err
		}
		if work != nil {
			changed = append(changed, work)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return changed, len(pending) == producerSettlementPageSize, nil
}

func pendingProducerEffectsTx(ctx context.Context, tx *sqlx.Tx, sessionID, producerID string) ([]models.PendingBackgroundWorkObservation, error) {
	rows, err := tx.QueryxContext(ctx, tx.Rebind(`
		SELECT e.stream_id, e.sequence, e.session_id, ts.task_id, i.payload
		FROM agent_delivery_effects e
		JOIN agent_delivery_inbox i ON i.stream_id = e.stream_id AND i.sequence = e.sequence
		JOIN task_sessions ts ON ts.id = e.session_id
		WHERE e.effect_type = 'background_work.observation' AND e.state = 'pending'
		  AND e.session_id = ? AND e.producer_id = ? AND e.producer_id <> ''
		ORDER BY e.stream_id, e.sequence LIMIT ?`), sessionID, producerID, producerSettlementPageSize)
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

func (r *Repository) applySettledProducerEffectTx(
	ctx context.Context, tx *sqlx.Tx, item models.PendingBackgroundWorkObservation,
	producerID string, decide models.SettledInspectionReducer,
) (*models.BackgroundWorkload, error) {
	obs := inspectionObservationPayload(&models.AgentDeliveryEvent{Payload: item.Payload, EventType: streams.EventTypeBackgroundWorkUpdated})
	if obs == nil || obs.ProducerID != producerID {
		return nil, completeObservationEffectTx(ctx, tx, item.Ref)
	}
	facts := models.InspectionWriteFacts{ProducerID: producerID, AttachEpoch: obs.AttachEpoch, Nonterminal: !obs.State.IsTerminal()}
	work, changed, err := r.applyInspectionObservationTx(ctx, tx, item.SessionID, strings.TrimSpace(obs.WorkID), &item.Ref, facts,
		func(existing *models.BackgroundWorkload, judgement models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			return decide(existing, *obs, item.TaskID, item.SessionID, judgement)
		})
	if !changed {
		return nil, err
	}
	return work, err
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
	incarnation, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil || !found {
		return nil, err
	}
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
		changed, err := r.fillOriginFromSubmissionTx(ctx, tx, work, work.OriginTurnID, false)
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		if err := writeInspectionRowTx(ctx, tx, work, nil); err != nil {
			return nil, err
		}
		work.QueueIncarnationID = incarnation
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
