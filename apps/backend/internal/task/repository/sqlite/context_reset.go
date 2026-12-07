package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/kandev/kandev/internal/task/models"
)

// ResetIdleContextIfCurrent clears an untracked conversation only for the
// observed stopped row and session incarnation. The session version also
// qualifies the launch attempt; neither write can follow a rotated owner.
func (r *Repository) ResetIdleContextIfCurrent(ctx context.Context, session *models.TaskSession, running *models.ExecutorRunning) error {
	if session == nil || running == nil || session.ID != running.SessionID || session.TaskID != running.TaskID {
		return models.ErrExecutionRotated
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := r.lockIdleResetOwnerTx(ctx, tx, session); err != nil {
		return err
	}
	if err := r.retainQuickChatHistoryTx(ctx, tx, session.ID); err != nil {
		return err
	}
	now := time.Now().UTC()
	query := `UPDATE executors_running SET resume_token = '', last_message_uuid = '', updated_at = ?` +
		executorMetadataCheckpointPredicate + ` AND status = ?`
	args := append([]any{now}, executorMetadataCheckpointArgs(running)...)
	result, err := tx.ExecContext(ctx, tx.Rebind(query), append(args, models.ExecutorRunningStatusStopped)...)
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
	if err := r.clearIdleResetMetadataTx(ctx, tx, session.ID, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) lockIdleResetOwnerTx(ctx context.Context, tx *sqlx.Tx, session *models.TaskSession) error {
	if err := r.managedDeletionBarrierTx(ctx, tx, session.TaskID); err != nil {
		return err
	}
	if err := lockSessionTurnWrites(ctx, tx, tx.DriverName(), session.ID); err != nil {
		return err
	}
	if err := lockAgentDeliveryWrites(ctx, tx, tx.DriverName(), []string{session.ID}, nil); err != nil {
		return err
	}
	if _, err := lockTaskSessionRow(ctx, tx, session.ID); err != nil {
		return err
	}
	if err := r.ensureExecutorRunningAvailableTx(ctx, tx, session.ID); err != nil {
		return err
	}
	var one int
	err := tx.QueryRowContext(ctx, tx.Rebind(`SELECT 1 FROM task_sessions
		WHERE id = ? AND task_id = ? AND queue_incarnation_id = ? AND state = ? AND updated_at = ?`),
		session.ID, session.TaskID, session.QueueIncarnationID, session.State, session.UpdatedAt).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return models.ErrExecutionRotated
	}
	return err
}

func (r *Repository) clearIdleResetMetadataTx(ctx context.Context, tx *sqlx.Tx, sessionID string, now time.Time) error {
	driver := tx.DriverName()
	query := tx.Rebind(metadataKeyUpdateQuery("task_sessions", driver))
	for _, field := range [...]struct{ key, json string }{
		{"acp_session_id", `""`}, {models.SessionMetaKeyContextWindow, jsonNull},
	} {
		if _, err := tx.ExecContext(ctx, query, metadataKeyUpdateArgs(driver, field.key, field.json, now, sessionID)...); err != nil {
			return err
		}
	}
	return nil
}
