package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/db/dialect"
	"github.com/kandev/kandev/internal/task/models"
)

// forShareClause is the Postgres shared row-lock suffix for a conditionally
// built SELECT.
const forShareClause = " FOR SHARE"

// SetBackgroundWorkObservationArm installs the callback run after any commit
// that leaves a pending observation effect, so the sweeper always has an
// applicator whether or not a lifecycle callback follows.
func (r *Repository) SetBackgroundWorkObservationArm(arm func()) {
	r.backgroundWorkObservationArm.Store(&arm)
}

func (r *Repository) armBackgroundWorkObservations() {
	if arm := r.backgroundWorkObservationArm.Load(); arm != nil && *arm != nil {
		(*arm)()
	}
}

// ProjectInspectionDeliveryEvent projects an inbox event with the projecting
// route's admission facts and reports whether it left a pending observation
// effect, which the caller's callback then completes.
func (r *Repository) ProjectInspectionDeliveryEvent(
	ctx context.Context,
	event *models.AgentDeliveryEvent,
	effect *models.AgentDeliveryEffect,
	admission models.InspectionAdmission,
) (bool, error) {
	_, pending, err := r.projectAgentDeliveryEvent(ctx, event, effect, admission)
	return pending, err
}

// inspectionObservationEffectTx is the inspection projector: it decides once,
// inside the transaction that projects the inbox event, whether an
// inspection-only background-work event may apply. An authorized event gets
// a pending effect; a rejected one gets the same effect already completed.
// Any other event gets none.
func (r *Repository) inspectionObservationEffectTx(
	ctx context.Context, tx *sqlx.Tx, stored *models.AgentDeliveryEvent, admission models.InspectionAdmission,
) (*models.AgentDeliveryEffect, error) {
	obs := inspectionObservationPayload(stored)
	if obs == nil {
		return nil, nil
	}
	incarnation, found, err := r.sessionQueueIncarnationTx(ctx, tx, stored.SessionID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	effect := &models.AgentDeliveryEffect{
		EffectKey:         models.BackgroundWorkObservationEffectKey(stored.StreamID, stored.Sequence),
		StreamID:          stored.StreamID,
		Sequence:          stored.Sequence,
		EffectType:        models.DeliveryBackgroundWorkObservationEffectType,
		State:             models.DeliveryEffectCompleted,
		SessionID:         stored.SessionID,
		IncarnationID:     incarnation,
		HarnessGeneration: stored.HarnessGeneration,
		Outcome:           inspectionArrival(admission),
		ProducerID:        obs.ProducerID,
		CreatedAt:         now,
		CompletedAt:       &now,
	}
	if !found || incarnation != stored.IncarnationID || admission.StaleOwner {
		return effect, nil
	}
	authorized, err := r.inspectionObservationAuthorizedTx(ctx, tx, stored.SessionID, obs, admission, &deliveryOwner{
		incarnationID: stored.IncarnationID, harnessGeneration: stored.HarnessGeneration,
	})
	if err != nil {
		return nil, err
	}
	if authorized {
		if err := r.recordInspectionProducerTx(ctx, tx, stored, obs.ProducerID, admission, now); err != nil {
			return nil, err
		}
		effect.State = models.DeliveryEffectPending
		effect.CompletedAt = nil
		effect.TurnID = admission.LiveOriginTurnID
	}
	return effect, nil
}

// deliveryOwner is the authenticated delivery owner of a sequenced event.
type deliveryOwner struct {
	incarnationID     string
	harnessGeneration int64
}

// inspectionObservationAuthorizedTx decides admission. A death fence does not
// reject: every applicator reads the fence in its own transaction and stores
// a fenced producer's nonterminal observation as ended, keeping a real
// outcome. Without a live native session, a sequenced event is checked
// against its own delivery owner's committed native binding; only legacy
// unsequenced delivery, which has no owner, reads the runtime row.
func (r *Repository) inspectionObservationAuthorizedTx(
	ctx context.Context, tx *sqlx.Tx, sessionID string, obs *streams.WorkloadRunObservation,
	admission models.InspectionAdmission, owner *deliveryOwner,
) (bool, error) {
	if obs.ScopeRetirement {
		return streams.ScopeRetirementStateAllowed(obs.State), nil
	}
	if !obs.RequiresCurrentNativeSession {
		return true, nil
	}
	current := admission.LiveNativeSessionID
	if current == "" {
		var err error
		if owner != nil {
			current, err = r.ownerNativeSessionTx(ctx, tx, sessionID, *owner)
		} else {
			current, err = r.persistedNativeSessionTx(ctx, tx, sessionID)
		}
		if err != nil {
			return false, err
		}
	}
	return current != "" && current == obs.NativeSessionID, nil
}

// AuthorizeInspectionObservation runs the inspection projector's admission
// rules for an unsequenced observation in legacy delivery, which has no
// inbox event or effect. An authorized observation is then applied directly
// through the conditional store write.
func (r *Repository) AuthorizeInspectionObservation(
	ctx context.Context, sessionID string, obs streams.WorkloadRunObservation, admission models.InspectionAdmission,
) (bool, error) {
	if admission.StaleOwner {
		return false, nil
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID); err != nil || !found {
		return false, err
	}
	authorized, err := r.inspectionObservationAuthorizedTx(ctx, tx, sessionID, &obs, admission, nil)
	if err != nil {
		return false, err
	}
	return authorized, tx.Commit()
}

func inspectionArrival(admission models.InspectionAdmission) string {
	if admission.LiveAttach {
		return models.BackgroundWorkObservationArrivalLive
	}
	return models.BackgroundWorkObservationArrivalHistorical
}

// inspectionObservationPayload decodes an inspection-only background-work
// observation from a stored inbox event, or returns nil.
func inspectionObservationPayload(stored *models.AgentDeliveryEvent) *streams.WorkloadRunObservation {
	if stored == nil || stored.EventType != streams.EventTypeBackgroundWorkUpdated {
		return nil
	}
	var wire streams.AgentEvent
	if json.Unmarshal(stored.Payload, &wire) != nil || wire.BackgroundWork == nil || !wire.BackgroundWork.InspectionOnly {
		return nil
	}
	return wire.BackgroundWork
}

// sessionQueueIncarnationTx reads the session's current incarnation. On
// PostgreSQL the row is read FOR SHARE so the check serializes with a
// deleting transaction; SQLite's single writer serializes them already.
func (r *Repository) sessionQueueIncarnationTx(ctx context.Context, tx *sqlx.Tx, sessionID string) (string, bool, error) {
	query := `SELECT queue_incarnation_id FROM task_sessions WHERE id = ?`
	if dialect.IsPostgres(r.db.DriverName()) {
		query += forShareClause
	}
	var incarnation string
	err := tx.QueryRowxContext(ctx, r.db.Rebind(query), sessionID).Scan(&incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return incarnation, err == nil, err
}

// persistedNativeSessionTx reads the runtime row's native session handle for
// legacy unsequenced delivery, which has no delivery owner.
func (r *Repository) persistedNativeSessionTx(ctx context.Context, tx *sqlx.Tx, sessionID string) (string, error) {
	var token sql.NullString
	err := tx.QueryRowxContext(ctx, r.db.Rebind(
		`SELECT resume_token FROM executors_running WHERE session_id = ?`), sessionID).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return token.String, err
}

// ownerNativeSessionTx reads the native session committed for the delivery
// owner's harness generation.
func (r *Repository) ownerNativeSessionTx(ctx context.Context, tx *sqlx.Tx, sessionID string, owner deliveryOwner) (string, error) {
	var nativeSessionID string
	err := tx.QueryRowxContext(ctx, r.db.Rebind(`
		SELECT native_session_id FROM harness_session_generations
		WHERE session_id = ? AND incarnation_id = ? AND generation = ?`),
		sessionID, owner.incarnationID, owner.harnessGeneration).Scan(&nativeSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return nativeSessionID, err
}
