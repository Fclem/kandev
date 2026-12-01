package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	kandevdb "github.com/kandev/kandev/internal/db"
	"github.com/kandev/kandev/internal/task/models"
)

// CheckpointExecutorRunningMetadataIfCurrent changes only lifecycle metadata
// on the observed runtime row while the session incarnation is locked.
func (r *Repository) CheckpointExecutorRunningMetadataIfCurrent(ctx context.Context, observed *models.ExecutorRunning, incarnation string) error {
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
	result, err := tx.ExecContext(ctx, r.db.Rebind(`
		UPDATE executors_running SET metadata = ?, updated_at = ?
		WHERE id = ? AND session_id = ? AND task_id = ? AND agent_execution_id = ?
		  AND runtime = ? AND updated_at = ?
	`), string(metadata), time.Now().UTC(), observed.ID, observed.SessionID, observed.TaskID,
		observed.AgentExecutionID, observed.Runtime, observed.UpdatedAt)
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

func validExecutorMetadataCheckpoint(observed *models.ExecutorRunning, incarnation string) bool {
	return observed != nil && observed.ID != "" && observed.SessionID != "" && observed.TaskID != "" &&
		observed.AgentExecutionID != "" && !observed.UpdatedAt.IsZero() && incarnation != ""
}
