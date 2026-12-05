package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"

	kandevdb "github.com/kandev/kandev/internal/db"
	"github.com/kandev/kandev/internal/task/models"
)

const (
	dockerProducerMetadataKey           = "agentctl_producer_id"
	executorMetadataCheckpointPredicate = ` WHERE id = ? AND session_id = ? AND task_id = ? AND agent_execution_id = ?
		AND runtime = ? AND updated_at = ?`
)

type executorMetadataCompletion uint8

const (
	checkpointExecutorMetadata executorMetadataCompletion = iota
	completeExecutorStop
	completeExecutorDisposal
	completeExecutorIdleSuspension
)

// CheckpointExecutorRunningMetadataIfCurrent changes only lifecycle metadata
// on the observed runtime row while the session incarnation is locked.
func (r *Repository) CheckpointExecutorRunningMetadataIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation string) error {
	return r.checkpointExecutorRunningMetadata(ctx, observed, incarnation, nil, "", checkpointExecutorMetadata, "")
}

// CheckpointRecoveredDockerProducerIfCurrent atomically replaces the producer
// and fences its displaced predecessor under the exact runtime and delivery owner.
func (r *Repository) CheckpointRecoveredDockerProducerIfCurrent(ctx context.Context, observed *models.ExecutorRunning, generation *models.HarnessSessionGeneration, streamID string) error {
	if generation == nil || generation.Generation <= 0 || generation.NativeSessionID == "" || streamID == "" ||
		observed == nil || generation.SessionID != observed.SessionID {
		return models.ErrExecutionRotated
	}
	return r.checkpointExecutorRunningMetadata(ctx, observed, generation.IncarnationID, generation, streamID, checkpointExecutorMetadata, "")
}

// CompleteDockerTeardownForIncarnationIfCurrent stores a retained stop with its
// metadata while the observed queue incarnation is still current.
func (r *Repository) CompleteDockerTeardownForIncarnationIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation string) error {
	return r.checkpointExecutorRunningMetadata(ctx, observed, incarnation, nil, "", completeExecutorStop, "")
}

// CompleteDockerDisposalForIncarnationIfCurrent commits the exact stop receipt
// and the producer's delivery fence together after verified container absence.
func (r *Repository) CompleteDockerDisposalForIncarnationIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation, producer string) error {
	if producer == "" || observed == nil || observed.Metadata[dockerProducerMetadataKey] != producer {
		return models.ErrExecutionRotated
	}
	return r.checkpointExecutorRunningMetadata(ctx, observed, incarnation, nil, "", completeExecutorDisposal, producer)
}

// CompleteDockerIdleSuspensionIfCurrent commits retained stop metadata and
// suspension together for the exact saved runtime row and queue incarnation.
func (r *Repository) CompleteDockerIdleSuspensionIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation string) error {
	return r.checkpointExecutorRunningMetadata(ctx, observed, incarnation, nil, "", completeExecutorIdleSuspension, "")
}

func (r *Repository) checkpointExecutorRunningMetadata(ctx context.Context, observed *models.ExecutorRunning, incarnation string,
	generation *models.HarnessSessionGeneration, streamID string, completion executorMetadataCompletion, disposedProducer string,
) error {
	if !validExecutorMetadataCheckpoint(observed, incarnation) {
		return errors.New("exact runtime row and session incarnation are required")
	}
	if completion == completeExecutorIdleSuspension && !dockerIdleCompletionPhase(observed.IdleSuspensionState) {
		return models.ErrExecutionRotated
	}
	metadata, err := json.Marshal(observed.Metadata)
	if err != nil {
		return err
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := kandevdb.LockTaskRowInTx(ctx, tx, r.db.DriverName(), observed.TaskID); err != nil {
		return err
	}
	if err := r.ensureExecutorRunningAvailableTx(ctx, tx, observed.SessionID); err != nil {
		return err
	}
	fence, err := r.prepareExecutorMetadataFenceTx(ctx, tx, observed, generation, streamID, disposedProducer)
	if err != nil {
		return err
	}
	current, found, err := r.sessionQueueIncarnationTx(ctx, tx, observed.SessionID)
	if err != nil {
		return err
	}
	if !found || current != incarnation {
		return models.ErrExecutionRotated
	}
	now := time.Now().UTC()
	if err := r.updateExecutorRunningMetadataTx(ctx, tx, observed, metadata, now, completion); err != nil {
		return err
	}
	if fence.producerID != "" {
		if err := writeBackgroundWorkOwnerFenceTx(ctx, tx, observed.SessionID, incarnation, fence.producerID, fence.streams, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func executorMetadataCheckpointArgs(observed *models.ExecutorRunning) []any {
	return []any{observed.ID, observed.SessionID, observed.TaskID, observed.AgentExecutionID, observed.Runtime, observed.UpdatedAt}
}

func (r *Repository) updateExecutorRunningMetadataTx(ctx context.Context, tx *sqlx.Tx, observed *models.ExecutorRunning, metadata []byte, now time.Time, completion executorMetadataCompletion) error {
	query := `UPDATE executors_running SET metadata = ?, updated_at = ?`
	args := []any{string(metadata), now}
	if completion != checkpointExecutorMetadata {
		query += `, status = ?, local_pid = 0, last_seen_at = ?`
		args = append(args, models.ExecutorRunningStatusStopped, now)
	}
	if completion == completeExecutorIdleSuspension {
		query += `, idle_suspension_state = ?`
		args = append(args, models.ExecutorIdleSuspensionSuspended)
	}
	query += executorMetadataCheckpointPredicate
	args = append(args, executorMetadataCheckpointArgs(observed)...)
	if completion == completeExecutorIdleSuspension {
		query += ` AND idle_suspension_state = ?`
		args = append(args, observed.IdleSuspensionState)
	}
	if completion == completeExecutorDisposal {
		query += ` AND COALESCE(container_id, '') = ?`
		args = append(args, observed.ContainerID)
	}
	result, err := tx.ExecContext(ctx, r.db.Rebind(query), args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return models.ErrExecutionRotated
	}
	return nil
}

func dockerIdleCompletionPhase(phase string) bool {
	switch phase {
	case models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionAgentStopped, models.ExecutorIdleSuspensionSuspended:
		return true
	default:
		return false
	}
}

type recoveredDockerProducerFence struct {
	producerID string
	streams    []string
}

func (r *Repository) prepareExecutorMetadataFenceTx(ctx context.Context, tx *sqlx.Tx, observed *models.ExecutorRunning,
	generation *models.HarnessSessionGeneration, streamID, disposedProducer string,
) (recoveredDockerProducerFence, error) {
	if disposedProducer == "" {
		return r.prepareRecoveredDockerProducerFenceTx(ctx, tx, observed, generation, streamID)
	}
	streams, err := r.lockBackgroundWorkOwnerFenceTx(ctx, tx, observed.SessionID, disposedProducer)
	return recoveredDockerProducerFence{producerID: disposedProducer, streams: streams}, err
}

func (r *Repository) prepareRecoveredDockerProducerFenceTx(ctx context.Context, tx *sqlx.Tx,
	observed *models.ExecutorRunning, generation *models.HarnessSessionGeneration, streamID string,
) (recoveredDockerProducerFence, error) {
	var fence recoveredDockerProducerFence
	if generation == nil {
		return fence, nil
	}
	if err := lockAgentDeliveryEventWrites(ctx, tx, r.db.DriverName(), []string{generation.SessionID}, nil); err != nil {
		return fence, err
	}
	var err error
	fence.producerID, err = r.displacedDockerProducerTx(ctx, tx, observed)
	if err != nil {
		return fence, err
	}
	if fence.producerID != "" {
		fence.streams, err = loadBackgroundWorkProducerStreamsTx(ctx, tx, observed.SessionID, fence.producerID)
		if err != nil {
			return fence, err
		}
	}
	if err := lockAgentDeliveryWrites(ctx, tx, r.db.DriverName(), nil, append(fence.streams, streamID)); err != nil {
		return fence, err
	}
	if err := r.validateDockerProducerGenerationTx(ctx, tx, generation, streamID); err != nil {
		return fence, err
	}
	if fence.producerID != "" {
		err = r.lockBackgroundWorkOnTx(ctx, tx, observed.SessionID)
	}
	return fence, err
}

func (r *Repository) displacedDockerProducerTx(ctx context.Context, tx *sqlx.Tx, observed *models.ExecutorRunning) (string, error) {
	const query = `SELECT metadata FROM executors_running` + executorMetadataCheckpointPredicate
	var current string
	if err := tx.GetContext(ctx, &current, r.db.Rebind(query), executorMetadataCheckpointArgs(observed)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", models.ErrExecutionRotated
		}
		return "", err
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(current), &metadata); err != nil {
		return "", err
	}
	prior, _ := metadata[dockerProducerMetadataKey].(string)
	next, _ := observed.Metadata[dockerProducerMetadataKey].(string)
	if next == "" || prior == next {
		return "", nil
	}
	return prior, nil
}

func (r *Repository) validateDockerProducerGenerationTx(ctx context.Context, tx *sqlx.Tx, expected *models.HarnessSessionGeneration, streamID string) error {
	var generation int64
	var native string
	err := tx.QueryRowContext(ctx, r.db.Rebind(`
		SELECT generation, native_session_id FROM harness_session_generations
		WHERE session_id = ? AND incarnation_id = ? ORDER BY generation DESC LIMIT 1
	`), expected.SessionID, expected.IncarnationID).Scan(&generation, &native)
	if errors.Is(err, sql.ErrNoRows) {
		return models.ErrExecutionRotated
	}
	if err != nil {
		return err
	}
	if generation != expected.Generation || native != expected.NativeSessionID {
		return models.ErrExecutionRotated
	}
	cursor, found, err := r.loadAgentDeliveryCursorTx(ctx, tx, streamID)
	if err != nil {
		return err
	}
	if !found && streamID != expected.IncarnationID+":g"+strconv.FormatInt(generation, 10) {
		return models.ErrExecutionRotated
	}
	if found && (cursor.SessionID != expected.SessionID || cursor.IncarnationID != expected.IncarnationID || cursor.HarnessGeneration != generation) {
		return models.ErrExecutionRotated
	}
	return nil
}

func validExecutorMetadataCheckpoint(observed *models.ExecutorRunning, incarnation string) bool {
	return observed != nil && observed.ID != "" && observed.SessionID != "" && observed.TaskID != "" &&
		observed.AgentExecutionID != "" && !observed.UpdatedAt.IsZero() && incarnation != ""
}
