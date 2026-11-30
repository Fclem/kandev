package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/repository/repoerrors"
)

// ReadBackgroundWorkSnapshot reads only the incarnation previously authorized
// by the caller, with all returned data bound to the same SQL snapshot.
func (r *Repository) ReadBackgroundWorkSnapshot(ctx context.Context, session *models.TaskSession, workID string, usage bool) (models.BackgroundWorkSnapshot, error) {
	tx, err := r.ro.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return models.BackgroundWorkSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var snapshot models.BackgroundWorkSnapshot
	if err := tx.GetContext(ctx, &snapshot.QueueIncarnationID, tx.Rebind(`SELECT queue_incarnation_id FROM task_sessions
		WHERE id = ? AND task_id = ? AND queue_incarnation_id = ?`), session.ID, session.TaskID, session.QueueIncarnationID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = repoerrors.ErrTaskNotFound
		}
		return models.BackgroundWorkSnapshot{}, err
	}
	query := `SELECT ` + backgroundWorkloadColumns + ` FROM task_session_background_work WHERE session_id = ?`
	args := []any{session.ID}
	if workID != "" {
		query += ` AND id = ?`
		args = append(args, workID)
	} else {
		query += ` ORDER BY created_at ASC`
	}
	if err := tx.SelectContext(ctx, &snapshot.Workloads, tx.Rebind(query), args...); err != nil {
		return models.BackgroundWorkSnapshot{}, err
	}
	for _, work := range snapshot.Workloads {
		work.QueueIncarnationID = snapshot.QueueIncarnationID
	}
	if usage && len(snapshot.Workloads) == 1 && snapshot.Workloads[0].Kind == "subagent" {
		snapshot.Subagents, err = r.listSubagentContexts(ctx, tx, "task_session_id", session.ID)
		if err != nil {
			return models.BackgroundWorkSnapshot{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return models.BackgroundWorkSnapshot{}, err
	}
	return snapshot, nil
}
