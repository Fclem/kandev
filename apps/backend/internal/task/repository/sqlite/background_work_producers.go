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

// backgroundWorkProducerSchema holds each producer's owner evidence, its
// freshness boundary, and its death fence. Boolean-like columns are integers
// so both dialects scan them alike.
const backgroundWorkProducerSchema = `CREATE TABLE IF NOT EXISTS task_session_background_producers (
	session_id TEXT NOT NULL,
	producer_id TEXT NOT NULL,
	instance_id TEXT NOT NULL DEFAULT '',
	stream_id TEXT NOT NULL DEFAULT '',
	last_epoch BIGINT NOT NULL DEFAULT 0,
	fresh_epoch BIGINT NOT NULL DEFAULT 0,
	boundary_pending INTEGER NOT NULL DEFAULT 0,
	transition_generation BIGINT NOT NULL DEFAULT 0,
	settled_at TIMESTAMP,
	updated_at TIMESTAMP NOT NULL,
	PRIMARY KEY (session_id, producer_id),
	FOREIGN KEY (session_id) REFERENCES task_sessions(id) ON DELETE CASCADE
)`

const backgroundWorkProducerStreamSchema = `CREATE TABLE IF NOT EXISTS task_session_background_producer_streams (
	session_id TEXT NOT NULL,
	producer_id TEXT NOT NULL,
	stream_id TEXT NOT NULL,
	PRIMARY KEY (session_id, producer_id, stream_id),
	FOREIGN KEY (session_id) REFERENCES task_sessions(id) ON DELETE CASCADE
)`

// producerSettlementPageSize bounds one producer-scoped settlement page.
const producerSettlementPageSize = 200

// backgroundWorkRowsPublisher publishes rows changed outside an applicator.
type backgroundWorkRowsPublisher func(sessionID string, rows []*models.BackgroundWorkload)

// SetBackgroundWorkRowsChanged installs the publisher for rows a producer
// transition changes, run after commit.
func (r *Repository) SetBackgroundWorkRowsChanged(publish func(sessionID string, rows []*models.BackgroundWorkload)) {
	value := backgroundWorkRowsPublisher(publish)
	r.backgroundWorkRowsChanged.Store(&value)
}

func (r *Repository) publishBackgroundWorkRows(sessionID string, rows []*models.BackgroundWorkload) {
	if len(rows) == 0 {
		return
	}
	if publish := r.backgroundWorkRowsChanged.Load(); publish != nil && *publish != nil {
		(*publish)(sessionID, rows)
	}
}

const backgroundWorkProducerColumns = `session_id, producer_id, instance_id, stream_id, last_epoch,
	fresh_epoch, boundary_pending, transition_generation, settled_at, updated_at`

func (r *Repository) initBackgroundWorkProducerSchema() error {
	if _, err := r.db.Exec(backgroundWorkProducerSchema); err != nil {
		return err
	}
	_, err := r.db.Exec(backgroundWorkProducerStreamSchema)
	return err
}

func (r *Repository) getBackgroundWorkProducerTx(
	ctx context.Context, tx *sqlx.Tx, sessionID, producerID string,
) (*models.BackgroundWorkProducer, error) {
	var producer models.BackgroundWorkProducer
	err := tx.GetContext(ctx, &producer, tx.Rebind(`SELECT `+backgroundWorkProducerColumns+`
		FROM task_session_background_producers WHERE session_id = ? AND producer_id = ?`), sessionID, producerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &producer, nil
}

// CommitBackgroundWorkAttachBoundary commits one attach's freshness boundary
// before any of its events enter SQL: the attach's epoch becomes both the
// boundary and the last-known epoch. A superseded attach's late commit and a
// fenced producer are no-ops.
func (r *Repository) CommitBackgroundWorkAttachBoundary(ctx context.Context, boundary models.BackgroundWorkAttachBoundary) (bool, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockAgentDeliveryWrites(ctx, tx, r.db.DriverName(), []string{boundary.SessionID}, []string{boundary.StreamID}); err != nil {
		return false, err
	}
	if err := r.lockBackgroundWorkOnTx(ctx, tx, boundary.SessionID); err != nil {
		return false, err
	}
	existing, err := r.getBackgroundWorkProducerTx(ctx, tx, boundary.SessionID, boundary.ProducerID)
	if err != nil {
		return false, err
	}
	if existing != nil {
		if existing.SettledAt != nil || existing.TransitionGeneration > boundary.Generation || existing.LastEpoch > boundary.Epoch {
			return false, tx.Commit()
		}
		if existing.LastEpoch == boundary.Epoch {
			return existing.TransitionGeneration == boundary.Generation && existing.BoundaryPending == 0 &&
				existing.InstanceID == boundary.InstanceID && existing.StreamID == boundary.StreamID, tx.Commit()
		}
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, tx.Rebind(`
		INSERT INTO task_session_background_producers (`+backgroundWorkProducerColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?, NULL, ?)
		ON CONFLICT (session_id, producer_id) DO UPDATE SET
			instance_id = excluded.instance_id, stream_id = excluded.stream_id,
			last_epoch = excluded.last_epoch, fresh_epoch = excluded.fresh_epoch,
			boundary_pending = 0, transition_generation = excluded.transition_generation,
			updated_at = excluded.updated_at`),
		boundary.SessionID, boundary.ProducerID, boundary.InstanceID, boundary.StreamID,
		boundary.Epoch, boundary.Epoch, boundary.Generation, now); err != nil {
		return false, err
	}
	if err := registerBackgroundWorkProducerStreamTx(ctx, tx, boundary.SessionID, boundary.ProducerID, boundary.StreamID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// BeginBackgroundWorkProducerTransportLoss runs the transport-loss transition
// for one producer before a reconnect's preflight: the boundary becomes
// pending at the last-known epoch, and the producer's running rows age to
// unknown. A transition older than the producer's latest is a no-op.
func (r *Repository) BeginBackgroundWorkProducerTransportLoss(
	ctx context.Context, sessionID, producerID string, generation uint64,
) ([]*models.BackgroundWorkload, error) {
	tx, err := r.beginBackgroundWorkTx(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	incarnation, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil || !found {
		return nil, err
	}
	existing, err := r.getBackgroundWorkProducerTx(ctx, tx, sessionID, producerID)
	if err != nil {
		return nil, err
	}
	if existing == nil && generation != 0 {
		// The superseded handshake may not have written its first row yet.
		// Install the newer loss generation so a late commit cannot win.
		if _, err := tx.ExecContext(ctx, tx.Rebind(`
			INSERT INTO task_session_background_producers
				(session_id, producer_id, boundary_pending, transition_generation, updated_at)
			VALUES (?, ?, 1, ?, ?)`),
			sessionID, producerID, generation, time.Now().UTC()); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	if existing == nil || existing.SettledAt != nil || (generation != 0 && existing.TransitionGeneration > generation) {
		return nil, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, tx.Rebind(`
		UPDATE task_session_background_producers
		SET boundary_pending = 1, transition_generation = ?, updated_at = ?
		WHERE session_id = ? AND producer_id = ?`),
		generation, time.Now().UTC(), sessionID, producerID); err != nil {
		return nil, err
	}
	aged, err := r.ageProducerRunningRowsTx(ctx, tx, sessionID, producerID, incarnation)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.publishBackgroundWorkRows(sessionID, aged)
	return aged, nil
}

// MarkBackgroundWorkProducersPendingOnStartup sets every unfenced producer's
// boundary pending at its last-known epoch, because a backend restart is
// transport loss for every producer, and ages their running rows to unknown.
func (r *Repository) MarkBackgroundWorkProducersPendingOnStartup(ctx context.Context) ([]*models.BackgroundWorkload, error) {
	var producers []models.BackgroundWorkProducer
	if err := r.db.SelectContext(ctx, &producers, `SELECT `+backgroundWorkProducerColumns+`
		FROM task_session_background_producers WHERE settled_at IS NULL ORDER BY session_id, producer_id`); err != nil {
		return nil, err
	}
	var aged []*models.BackgroundWorkload
	for _, producer := range producers {
		rows, err := r.BeginBackgroundWorkProducerTransportLoss(
			ctx, producer.SessionID, producer.ProducerID, 0)
		if err != nil {
			return aged, err
		}
		aged = append(aged, rows...)
	}
	return aged, nil
}

func (r *Repository) ageProducerRunningRowsTx(
	ctx context.Context, tx *sqlx.Tx, sessionID, producerID, incarnation string,
) ([]*models.BackgroundWorkload, error) {
	var ids []string
	if err := tx.SelectContext(ctx, &ids, tx.Rebind(`
		SELECT id FROM task_session_background_work
		WHERE session_id = ? AND owner_producer_id = ? AND state = ? ORDER BY id`),
		sessionID, producerID, streams.RunStateRunning); err != nil {
		return nil, err
	}
	aged := make([]*models.BackgroundWorkload, 0, len(ids))
	for _, id := range ids {
		work, err := r.lockBackgroundWorkload(ctx, tx, sessionID, id)
		if err != nil {
			return nil, err
		}
		if work == nil || work.State != string(streams.RunStateRunning) {
			continue
		}
		work.QueueIncarnationID = incarnation
		work.State = string(streams.RunStateUnknown)
		work.Revision++
		if err := writeProducerRowTx(ctx, tx, work); err != nil {
			return nil, err
		}
		aged = append(aged, work)
	}
	return aged, nil
}

// inspectionWriteContextTx judges an observation against its producer's
// owner evidence inside the applicator's transaction. Without evidence the
// boundary is pending at epoch 0.
func (r *Repository) inspectionWriteContextTx(
	ctx context.Context, tx *sqlx.Tx, sessionID string, facts models.InspectionWriteFacts,
) (models.InspectionWriteContext, error) {
	if facts.ProducerID == "" {
		return models.InspectionWriteContext{Stale: facts.Nonterminal && facts.Historical}, nil
	}
	producer, err := r.getBackgroundWorkProducerTx(ctx, tx, sessionID, facts.ProducerID)
	if err != nil {
		return models.InspectionWriteContext{}, err
	}
	if producer == nil {
		return models.InspectionWriteContext{Stale: facts.Nonterminal}, nil
	}
	writeCtx := models.InspectionWriteContext{Fenced: producer.SettledAt != nil}
	if facts.Nonterminal {
		pending := producer.BoundaryPending != 0
		writeCtx.Stale = facts.Historical ||
			(pending && facts.AttachEpoch <= producer.LastEpoch) ||
			(!pending && facts.AttachEpoch < producer.FreshEpoch)
	}
	return writeCtx, nil
}

// InstallBackgroundWorkOwnerFence writes a verified-dead producer's durable
// death fence in one transaction: the delivery-write locks in their
// established order, then the background-work lock on the same transaction,
// then the producer's settled mark and its owner_settled effect at sequence
// 0 of its delivery stream. Death is final: an installed fence is never
// removed.
func (r *Repository) InstallBackgroundWorkOwnerFence(ctx context.Context, sessionID, producerID string) error {
	return r.installBackgroundWorkOwnerFence(ctx, sessionID, producerID, "")
}

func (r *Repository) InstallBackgroundWorkOwnerFenceForIncarnation(ctx context.Context, sessionID, producerID, incarnationID string) error {
	if incarnationID == "" {
		return models.ErrExecutionRotated
	}
	return r.installBackgroundWorkOwnerFence(ctx, sessionID, producerID, incarnationID)
}

func (r *Repository) installBackgroundWorkOwnerFence(ctx context.Context, sessionID, producerID, incarnationID string) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	streams, err := r.lockBackgroundWorkOwnerFenceTx(ctx, tx, sessionID, producerID)
	if err != nil {
		return err
	}
	incarnation, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if incarnationID != "" && (!found || incarnationID != incarnation) {
		return models.ErrExecutionRotated
	}
	if !found {
		return nil
	}
	if err := writeBackgroundWorkOwnerFenceTx(ctx, tx, sessionID, incarnation, producerID, streams, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) lockBackgroundWorkOwnerFenceTx(ctx context.Context, tx *sqlx.Tx, sessionID, producerID string) ([]string, error) {
	if err := lockAgentDeliveryWrites(ctx, tx, r.db.DriverName(), []string{sessionID}, nil); err != nil {
		return nil, err
	}
	streams, err := loadBackgroundWorkProducerStreamsTx(ctx, tx, sessionID, producerID)
	if err != nil {
		return nil, err
	}
	if err := lockAgentDeliveryWrites(ctx, tx, r.db.DriverName(), nil, streams); err != nil {
		return nil, err
	}
	return streams, r.lockBackgroundWorkOnTx(ctx, tx, sessionID)
}

func loadBackgroundWorkProducerStreamsTx(ctx context.Context, tx *sqlx.Tx, sessionID, producerID string) ([]string, error) {
	var streams []string
	err := tx.SelectContext(ctx, &streams, tx.Rebind(`SELECT stream_id FROM task_session_background_producer_streams
		WHERE session_id = ? AND producer_id = ?`), sessionID, producerID)
	return streams, err
}

func writeBackgroundWorkOwnerFenceTx(ctx context.Context, tx *sqlx.Tx, sessionID, incarnation, producerID string, streams []string, now time.Time) error {
	if err := upsertBackgroundWorkOwnerFenceTx(ctx, tx, sessionID, producerID, now); err != nil {
		return err
	}
	for _, streamID := range streams {
		if err := writeProducerFenceTx(ctx, tx, sessionID, incarnation, producerID, streamID, now); err != nil {
			return err
		}
	}
	return nil
}

// A producer's first receipt inherits a settled placeholder when death was
// verified before the producer registered.
func upsertBackgroundWorkOwnerFenceTx(ctx context.Context, tx *sqlx.Tx, sessionID, producerID string, now time.Time) error {
	_, err := tx.ExecContext(ctx, tx.Rebind(`
		INSERT INTO task_session_background_producers (session_id, producer_id, settled_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (session_id, producer_id) DO UPDATE SET
			settled_at = COALESCE(task_session_background_producers.settled_at, excluded.settled_at)`),
		sessionID, producerID, now, now)
	return err
}

func registerBackgroundWorkProducerStreamTx(ctx context.Context, tx *sqlx.Tx, sessionID, producerID, streamID string) error {
	_, err := tx.ExecContext(ctx, tx.Rebind(`
		INSERT INTO task_session_background_producer_streams (session_id, producer_id, stream_id)
		VALUES (?, ?, ?) ON CONFLICT (session_id, producer_id, stream_id) DO NOTHING`), sessionID, producerID, streamID)
	return err
}

// Admission holds the delivery locks, so it sees an installed fence or adds
// this stream to the set that the fence transaction will cover.
func (r *Repository) recordInspectionProducerTx(
	ctx context.Context, tx *sqlx.Tx, event *models.AgentDeliveryEvent,
	producerID string, admission models.InspectionAdmission, now time.Time,
) error {
	if producerID == "" {
		return nil
	}
	if err := registerBackgroundWorkProducerStreamTx(ctx, tx, event.SessionID, producerID, event.StreamID); err != nil {
		return err
	}
	producer, err := r.getBackgroundWorkProducerTx(ctx, tx, event.SessionID, producerID)
	if err != nil {
		return err
	}
	if producerID == admission.ProducerID && admission.InstanceID != "" &&
		(producer == nil || producer.InstanceID == "" || producer.StreamID == "") {
		if err := recordInspectionProducerIdentityTx(ctx, tx, event, producerID, admission.InstanceID, now); err != nil {
			return err
		}
	}
	if producer != nil && producer.SettledAt != nil {
		return writeProducerFenceTx(ctx, tx, event.SessionID, event.IncarnationID, producerID, event.StreamID, *producer.SettledAt)
	}
	return nil
}

func recordInspectionProducerIdentityTx(
	ctx context.Context, tx *sqlx.Tx, event *models.AgentDeliveryEvent, producerID, instanceID string, now time.Time,
) error {
	_, err := tx.ExecContext(ctx, tx.Rebind(`
		INSERT INTO task_session_background_producers (session_id, producer_id, instance_id, stream_id, boundary_pending, updated_at)
		VALUES (?, ?, ?, ?, 1, ?)
		ON CONFLICT (session_id, producer_id) DO UPDATE SET
			instance_id = COALESCE(NULLIF(task_session_background_producers.instance_id, ''), excluded.instance_id),
			stream_id = COALESCE(NULLIF(task_session_background_producers.stream_id, ''), excluded.stream_id)`),
		event.SessionID, producerID, instanceID, event.StreamID, now)
	return err
}

func writeProducerFenceTx(ctx context.Context, tx *sqlx.Tx, sessionID, incarnation, producerID, streamID string, now time.Time) error {
	_, err := insertDeliveryEffectTx(ctx, tx, tx.Rebind, &models.AgentDeliveryEffect{
		EffectKey: models.BackgroundWorkOwnerSettledEffectKey(producerID, streamID),
		StreamID:  streamID, SessionID: sessionID, IncarnationID: incarnation, ProducerID: producerID,
		EffectType: models.DeliveryBackgroundWorkOwnerSettledEffectType, State: models.DeliveryEffectCompleted,
		CreatedAt: now, CompletedAt: &now,
	})
	return err
}

// lockBackgroundWorkOnTx takes the session's background-work lock on an
// existing transaction. On SQLite the transaction's single writer already
// serializes it with every background-work transaction.
func (r *Repository) lockBackgroundWorkOnTx(ctx context.Context, tx *sqlx.Tx, sessionID string) error {
	if !dialect.IsPostgres(r.db.DriverName()) {
		return nil
	}
	_, err := tx.ExecContext(ctx, tx.Rebind(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`), "background-work:"+sessionID)
	return err
}

// SettleBackgroundWorkProducerPage settles one bounded page of a fenced
// producer's open rows: a nonterminal row becomes ended with an unknown
// outcome. Only rows the producer owns are selected, so a successor on the
// same stream is never touched. more reports a full page.
func (r *Repository) SettleBackgroundWorkProducerPage(
	ctx context.Context, sessionID, producerID string, finishedAt time.Time,
) (settled []*models.BackgroundWorkload, more bool, err error) {
	tx, err := r.beginBackgroundWorkTx(ctx, sessionID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	incarnation, found, err := r.sessionQueueIncarnationTx(ctx, tx, sessionID)
	if err != nil || !found {
		return nil, false, err
	}
	producer, err := r.getBackgroundWorkProducerTx(ctx, tx, sessionID, producerID)
	if err != nil || producer == nil || producer.SettledAt == nil {
		return nil, false, err
	}
	query, args, err := sqlx.In(`SELECT id FROM task_session_background_work
		WHERE session_id = ? AND owner_producer_id = ? AND state NOT IN (?) ORDER BY id LIMIT ?`,
		sessionID, producerID, streams.TerminalRunStates, producerSettlementPageSize)
	if err != nil {
		return nil, false, err
	}
	var ids []string
	if err := tx.SelectContext(ctx, &ids, tx.Rebind(query), args...); err != nil {
		return nil, false, err
	}
	for _, id := range ids {
		work, err := r.lockBackgroundWorkload(ctx, tx, sessionID, id)
		if err != nil {
			return nil, false, err
		}
		if work == nil {
			continue
		}
		work.QueueIncarnationID = incarnation
		work.State = string(streams.RunStateEnded)
		work.FinishedAt = &finishedAt
		work.Revision++
		if err := writeProducerRowTx(ctx, tx, work); err != nil {
			return nil, false, err
		}
		settled = append(settled, work)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return settled, len(ids) == producerSettlementPageSize, nil
}

// ListBackgroundWorkProducerCandidates returns the producers a settlement
// decision must classify, each on its own even when the session's current
// execution is a live successor: owners of either open rows or pending
// observation effects.
func (r *Repository) ListBackgroundWorkProducerCandidates(ctx context.Context) ([]models.BackgroundWorkProducerRef, error) {
	query, args, err := sqlx.In(`
		SELECT session_id, owner_producer_id AS producer_id FROM task_session_background_work
		WHERE owner_producer_id <> '' AND state NOT IN (?)
		UNION
		SELECT session_id, producer_id FROM agent_delivery_effects
		WHERE producer_id <> '' AND effect_type = 'background_work.observation' AND state = 'pending'
		ORDER BY session_id, producer_id`, streams.TerminalRunStates)
	if err != nil {
		return nil, err
	}
	var producers []models.BackgroundWorkProducerRef
	err = r.db.SelectContext(ctx, &producers, r.db.Rebind(query), args...)
	return producers, err
}

// GetBackgroundWorkProducer returns a producer's owner evidence, or nil.
func (r *Repository) GetBackgroundWorkProducer(ctx context.Context, sessionID, producerID string) (*models.BackgroundWorkProducer, error) {
	var producer models.BackgroundWorkProducer
	err := r.db.GetContext(ctx, &producer, r.db.Rebind(`SELECT `+backgroundWorkProducerColumns+`
		FROM task_session_background_producers WHERE session_id = ? AND producer_id = ?`), sessionID, producerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &producer, nil
}

// writeProducerRowTx writes a row a producer transition decided and moves its
// open runs to the row's state.
func writeProducerRowTx(ctx context.Context, tx *sqlx.Tx, work *models.BackgroundWorkload) error {
	if err := writeInspectionRowTx(ctx, tx, work, nil); err != nil {
		return err
	}
	query, args, err := sqlx.In(`UPDATE task_session_background_runs
		SET state = ?, finished_at = ?, updated_at = ?
		WHERE session_id = ? AND workload_id = ? AND state NOT IN (?)`,
		work.State, work.FinishedAt, work.UpdatedAt, work.SessionID, work.ID, streams.TerminalRunStates)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, tx.Rebind(query), args...)
	return err
}
