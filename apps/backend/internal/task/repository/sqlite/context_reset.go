package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/kandev/kandev/internal/db/dialect"
	"github.com/kandev/kandev/internal/task/models"
)

// ResetIdleContextIfCurrent clears an untracked conversation only for the
// observed stopped row (nil means exact absence) and session revision.
// The session incarnation and revision also qualify the launch attempt.
func (r *Repository) ResetIdleContextIfCurrent(ctx context.Context, session *models.TaskSession, running *models.ExecutorRunning) error {
	if session == nil || (running != nil && (session.ID != running.SessionID || session.TaskID != running.TaskID)) {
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
	now := time.Now().UTC()
	if err := r.clearIdleResetRuntimeTx(ctx, tx, session.ID, running, now); err != nil {
		return err
	}
	intent, err := r.captureIdleResetIntentTx(ctx, tx, session, running)
	if err != nil {
		return err
	}
	if err := clearIdleResetMetadataTx(ctx, tx, session.ID, now, intent); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Repository) clearIdleResetRuntimeTx(ctx context.Context, tx *sqlx.Tx, sessionID string, running *models.ExecutorRunning, now time.Time) error {
	if running == nil {
		// The session row and writer locks also serialize runtime insertion.
		exists, err := r.executorRunningRowExistsTx(ctx, tx, sessionID)
		if err == nil && exists {
			return models.ErrExecutionRotated
		}
		return err
	}
	if err := r.retainQuickChatHistoryTx(ctx, tx, sessionID); err != nil {
		return err
	}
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
	return nil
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

func (r *Repository) captureIdleResetIntentTx(ctx context.Context, tx *sqlx.Tx, session *models.TaskSession, running *models.ExecutorRunning) ([]byte, error) {
	intent := models.IdleContextResetIntent{IncarnationID: session.QueueIncarnationID}
	if intent.IncarnationID == "" {
		intent.IncarnationID = session.ID
	}
	if running != nil {
		intent.RetiredExecutionID = running.AgentExecutionID
	}
	err := tx.QueryRowContext(ctx, tx.Rebind(`
		SELECT generation, native_session_id FROM harness_session_generations
		WHERE session_id = ? AND incarnation_id = ? ORDER BY generation DESC LIMIT 1
	`), session.ID, intent.IncarnationID).Scan(&intent.Predecessor, &intent.NativeSessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return json.Marshal(intent)
}

func clearIdleResetMetadataTx(ctx context.Context, tx *sqlx.Tx, sessionID string, now time.Time, intent []byte) error {
	contextKey, intentKey := jsonPath(models.SessionMetaKeyContextWindow), jsonPath(models.SessionMetaKeyIdleContextReset)
	metadata := `json_remove(json_set(` + sqliteMetadataObject + `, '$.acp_session_id', '', ?, json('null'), ?, json(?)), '$.acp.session_id')`
	if dialect.IsPostgres(tx.DriverName()) {
		contextKey, intentKey = models.SessionMetaKeyContextWindow, models.SessionMetaKeyIdleContextReset
		metadata = `(CASE WHEN jsonb_typeof((` + postgresMetadataObject + `)->'acp') = 'object'
			THEN (` + postgresMetadataObject + `) #- '{acp,session_id}' ELSE ` + postgresMetadataObject + ` END
			|| jsonb_build_object('acp_session_id', ''::text, ?::text, NULL::text, ?::text, ?::jsonb))::text`
	}
	query := `UPDATE task_sessions SET updated_at = ?, downstream_acp_session_id = '', metadata = ` + metadata + ` WHERE id = ?`
	_, err := tx.ExecContext(ctx, tx.Rebind(query), now, contextKey, intentKey, string(intent), sessionID)
	return err
}

func (r *Repository) checkIdleResetLaunchTx(ctx context.Context, tx *sqlx.Tx, running *models.ExecutorRunning) error {
	launch, ok := models.IdleContextResetLaunchFromContext(ctx)
	if !ok {
		return nil
	}
	if running.AgentExecutionID == "" || running.AgentExecutionID == launch.Intent.RetiredExecutionID {
		return models.ErrExecutionRotated
	}
	var currentID, taskID sql.NullString
	err := tx.QueryRowContext(ctx, tx.Rebind(`
		SELECT er.agent_execution_id, er.task_id FROM task_sessions ts
		LEFT JOIN executors_running er ON er.session_id = ts.id
		WHERE ts.id = ? AND ts.task_id = ? AND COALESCE(NULLIF(ts.queue_incarnation_id, ''), ts.id) = ?
	`), running.SessionID, running.TaskID, launch.Intent.IncarnationID).Scan(&currentID, &taskID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && currentID.Valid && taskID.String != running.TaskID) {
		return models.ErrExecutionRotated
	}
	if err != nil || currentID.String == running.AgentExecutionID {
		return err
	}
	intent, present, err := r.loadIdleResetIntentTx(ctx, tx.Tx, running.SessionID)
	if err != nil {
		return err
	}
	if !present || intent != launch.Intent {
		return models.ErrExecutionRotated
	}
	return matchIdleResetLaunchInventoryTx(ctx, tx, launch.Previous, currentID)
}

func matchIdleResetLaunchInventoryTx(ctx context.Context, tx *sqlx.Tx, previous *models.ExecutorRunning, currentID sql.NullString) error {
	if previous == nil {
		if currentID.Valid {
			return models.ErrExecutionRotated
		}
		return nil
	}
	var one int
	query := `SELECT 1 FROM executors_running` + executorMetadataCheckpointPredicate + ` AND status = ?`
	args := append(executorMetadataCheckpointArgs(previous), models.ExecutorRunningStatusStopped)
	if err := tx.QueryRowContext(ctx, tx.Rebind(query), args...).Scan(&one); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return models.ErrExecutionRotated
}

func (r *Repository) loadIdleResetIntentTx(ctx context.Context, tx *sql.Tx, sessionID string) (models.IdleContextResetIntent, bool, error) {
	path, extract, rowLock := jsonPath(models.SessionMetaKeyIdleContextReset), `json_extract(`+sqliteMetadataObject+`, ?)`, ""
	if dialect.IsPostgres(r.db.DriverName()) {
		path, extract, rowLock = models.SessionMetaKeyIdleContextReset, `(`+postgresMetadataObject+`->?::text)::text`, forUpdateClause
	}
	var raw sql.NullString
	var intent models.IdleContextResetIntent
	query := `SELECT ` + extract + ` FROM task_sessions WHERE id = ?` + rowLock
	err := tx.QueryRowContext(ctx, r.db.Rebind(query), path, sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!raw.Valid || raw.String == jsonNull)) {
		return intent, false, nil
	}
	if err != nil {
		return intent, false, err
	}
	err = json.Unmarshal([]byte(raw.String), &intent)
	return intent, true, err
}

// Bound to the same writer locks as generation and runtime ownership. A
// failed generation insert rolls back intent retirement as well.
func (r *Repository) retireIdleContextResetTx(
	ctx context.Context, tx *sql.Tx, generation *models.HarnessSessionGeneration, predecessor int64, executionID string,
) (bool, error) {
	intent, present, err := r.loadIdleResetIntentTx(ctx, tx, generation.SessionID)
	if err != nil || !present {
		return !present, err
	}
	reason := nativeReplacementCreationReason
	if predecessor == 0 {
		reason = nativeStartCreationReason
	}
	if !intent.Valid() || intent.IncarnationID != generation.IncarnationID || intent.Predecessor != predecessor ||
		generation.CreationReason != reason || !intent.AllowsSuccessor(executionID, generation.NativeSessionID) {
		return false, nil
	}
	path, remove := jsonPath(models.SessionMetaKeyIdleContextReset), `json_remove(`+sqliteMetadataObject+`, ?)`
	if dialect.IsPostgres(r.db.DriverName()) {
		path, remove = models.SessionMetaKeyIdleContextReset, `(`+postgresMetadataObject+` - ?::text)::text`
	}
	query := `UPDATE task_sessions SET metadata = ` + remove + `, updated_at = ? WHERE id = ?`
	_, err = tx.ExecContext(ctx, r.db.Rebind(query), path, time.Now().UTC(), generation.SessionID)
	return err == nil, err
}

func idleResetResumeTokenPredicate(driver string) string {
	key := models.SessionMetaKeyIdleContextReset
	retiredExec := `json_extract(` + sqliteMetadataObject + `, '$.` + key + `.retired_execution_id')`
	retiredNative := `json_extract(` + sqliteMetadataObject + `, '$.` + key + `.native_session_id')`
	if dialect.IsPostgres(driver) {
		intent := `(` + postgresMetadataObject + `->'` + key + `')`
		retiredExec, retiredNative = intent+`->>'retired_execution_id'`, intent+`->>'native_session_id'`
	}
	return ` AND NOT EXISTS (
		SELECT 1 FROM task_sessions WHERE id = executors_running.session_id
		AND (` + retiredExec + ` = executors_running.agent_execution_id OR ` + retiredNative + ` = ?))`
}
