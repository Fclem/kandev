package sqlite

import (
	"testing"

	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestReview39IdleContextResetCAS(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) { testIdleContextResetCAS(t, newRepoForSessionTests(t)) })
	t.Run("Postgres", func(t *testing.T) {
		db := testutil.OpenIsolatedPostgres(t, testutil.PostgresDSNFromEnv(t))
		repo, err := NewWithDB(db, db, nil)
		require.NoError(t, err)
		testIdleContextResetCAS(t, repo)
	})
}

func testIdleContextResetCAS(t *testing.T, repo *Repository) {
	t.Helper()
	ctx := t.Context()
	session := &models.TaskSession{ID: "reset-session", TaskID: "reset-task", State: models.TaskSessionStateWaitingForInput,
		QueueIncarnationID: "reset-incarnation",
		Metadata:           map[string]any{"acp_session_id": "old-native", models.SessionMetaKeyContextWindow: map[string]any{"used": 15}, "other": "keep"},
	}
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: session.TaskID, Title: "Reset task"}))
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	const executionID = "idle-execution"
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		ID: "idle-row", SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: executionID,
		Status: models.ExecutorRunningStatusStopped, ResumeToken: "old-native", LastMessageUUID: "old-message",
	}))
	session, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	observed, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateResumeToken(ctx, session.ID, executionID, "new-native", "new-message"))
	require.ErrorIs(t, repo.ResetIdleContextIfCurrent(ctx, session, observed), models.ErrExecutionRotated)

	current, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, models.SessionMetaKeyAgentStartAttemptID, "successor-attempt"))
	require.ErrorIs(t, repo.ResetIdleContextIfCurrent(ctx, session, current), models.ErrExecutionRotated)
	latest, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	wrongIncarnation := *latest
	wrongIncarnation.QueueIncarnationID = "retired-incarnation"
	require.ErrorIs(t, repo.ResetIdleContextIfCurrent(ctx, &wrongIncarnation, current), models.ErrExecutionRotated)
	assertIdleResetState(t, repo, session.ID, "new-native", "new-message", "old-native", true)

	require.NoError(t, repo.ResetIdleContextIfCurrent(ctx, latest, current))
	assertIdleResetState(t, repo, session.ID, "", "", "", false)
}

func assertIdleResetState(t *testing.T, repo *Repository, sessionID, token, lastMessage, native string, hasContextWindow bool) {
	t.Helper()
	ctx := t.Context()
	row, err := repo.GetExecutorRunningBySessionID(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, token, row.ResumeToken)
	require.Equal(t, lastMessage, row.LastMessageUUID)
	session, err := repo.GetTaskSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, native, session.Metadata["acp_session_id"])
	require.Equal(t, "keep", session.Metadata["other"])
	require.Equal(t, "successor-attempt", session.Metadata[models.SessionMetaKeyAgentStartAttemptID])
	require.Equal(t, hasContextWindow, session.Metadata[models.SessionMetaKeyContextWindow] != nil)
}
