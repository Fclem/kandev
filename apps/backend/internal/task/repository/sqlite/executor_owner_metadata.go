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

// CheckpointExecutorRunningMetadataIfCurrent changes only lifecycle metadata
// on the observed runtime row while the session incarnation is locked.
func (r *Repository) CheckpointExecutorRunningMetadataIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation string) error {
	return r.checkpointExecutorRunningMetadata(ctx, observed, incarnation, nil, "", false)
}

// CheckpointRecoveredDockerProducerIfCurrent binds the metadata write to the
// delivery generation and stream under the same locks used by their writers.
func (r *Repository) CheckpointRecoveredDockerProducerIfCurrent(ctx context.Context, observed *models.ExecutorRunning, generation *models.HarnessSessionGeneration, streamID string) error {
	if generation == nil || generation.Generation <= 0 || generation.NativeSessionID == "" || streamID == "" ||
		observed == nil || generation.SessionID != observed.SessionID {
		return models.ErrExecutionRotated
	}
	return r.checkpointExecutorRunningMetadata(ctx, observed, generation.IncarnationID, generation, streamID, false)
}

// CompleteDockerTeardownForIncarnationIfCurrent stores exact disposal with
// the stopped state while the observed queue incarnation is still current.
func (r *Repository) CompleteDockerTeardownForIncarnationIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation string) error {
	return r.checkpointExecutorRunningMetadata(ctx, observed, incarnation, nil, "", true)
}

func (r *Repository) checkpointExecutorRunningMetadata(ctx context.Context, observed *models.ExecutorRunning, incarnation string, generation *models.HarnessSessionGeneration, streamID string, complete bool) error {
	if !validExecutorMetadataCheckpoint(observed, incarnation) {
		return errors.New("exact runtime row and session incarnation are required")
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
	if err := r.lockDockerProducerGenerationTx(ctx, tx, generation, streamID); err != nil {
		return err
	}
	current, found, err := r.sessionQueueIncarnationTx(ctx, tx, observed.SessionID)
	if err != nil {
		return err
	}
	if !found || current != incarnation {
		return models.ErrExecutionRotated
	}
	if err := r.ensureExecutorRunningAvailableTx(ctx, tx, observed.SessionID); err != nil {
		return err
	}
	now := time.Now().UTC()
	query := `UPDATE executors_running SET metadata = ?, updated_at = ?`
	args := []any{string(metadata), now}
	if complete {
		query += `, status = ?, local_pid = 0, last_seen_at = ?`
		args = append(args, models.ExecutorRunningStatusStopped, now)
	}
	query += ` WHERE id = ? AND session_id = ? AND task_id = ? AND agent_execution_id = ?
		AND runtime = ? AND updated_at = ?`
	args = append(args, observed.ID, observed.SessionID, observed.TaskID, observed.AgentExecutionID, observed.Runtime, observed.UpdatedAt)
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
	return tx.Commit()
}

func (r *Repository) lockDockerProducerGenerationTx(ctx context.Context, tx *sqlx.Tx, generation *models.HarnessSessionGeneration, streamID string) error {
	if generation == nil {
		return nil
	}
	if err := lockAgentDeliveryEventWrites(ctx, tx, r.db.DriverName(), []string{generation.SessionID}, []string{streamID}); err != nil {
		return err
	}
	return r.validateDockerProducerGenerationTx(ctx, tx, generation, streamID)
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
