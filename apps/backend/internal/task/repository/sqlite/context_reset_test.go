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

func TestReview41RowlessIdleContextResetCAS(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) { testRowlessIdleContextResetCAS(t, newRepoForSessionTests(t)) })
	t.Run("Postgres", func(t *testing.T) {
		db := testutil.OpenIsolatedPostgres(t, testutil.PostgresDSNFromEnv(t))
		repo, err := NewWithDB(db, db, nil)
		require.NoError(t, err)
		testRowlessIdleContextResetCAS(t, repo)
	})
}

func TestReview42IdleResetPreservesExactGenerationAuthority(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) { testIdleResetGenerationAuthority(t, newRepoForSessionTests(t)) })
	t.Run("Postgres", func(t *testing.T) {
		db := testutil.OpenIsolatedPostgres(t, testutil.PostgresDSNFromEnv(t))
		repo, err := NewWithDB(db, db, nil)
		require.NoError(t, err)
		testIdleResetGenerationAuthority(t, repo)
	})
}

func testIdleResetGenerationAuthority(t *testing.T, repo *Repository) {
	t.Helper()
	ctx := t.Context()
	const oldExecution, newExecution, oldNative = "old-execution", "new-execution", "old-native"
	session := &models.TaskSession{ID: "generation-reset-session", TaskID: "generation-reset-task", QueueIncarnationID: "generation-reset-incarnation"}
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: session.TaskID, Title: "Reset generation"}))
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: session.ID, IncarnationID: session.QueueIncarnationID, Generation: 1, NativeSessionID: oldNative, CreationReason: "native_started",
	}))
	row := &models.ExecutorRunning{SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: oldExecution,
		Status: models.ExecutorRunningStatusStopped, ResumeToken: oldNative}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	observed, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	row, err = repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.NoError(t, repo.ResetIdleContextIfCurrent(ctx, observed, row))
	require.ErrorIs(t, repo.UpdateResumeToken(ctx, session.ID, oldExecution, oldNative, "late-cursor"), models.ErrExecutionRotated)
	assertIdleResetSuccessorCommit(t, repo, session, oldExecution, newExecution)
	assertIdleResetLaunchCannotReplaceRotatedRow(t, repo, session)
}

func assertIdleResetSuccessorCommit(t *testing.T, repo *Repository, session *models.TaskSession, oldExecution, newExecution string) {
	t.Helper()
	ctx := t.Context()
	row := &models.ExecutorRunning{SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: newExecution,
		Status: models.ExecutorRunningStatusRunning, ResumeToken: "new-native"}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	successor := &models.HarnessSessionGeneration{SessionID: session.ID, IncarnationID: session.QueueIncarnationID,
		Generation: 2, PredecessorGeneration: 1, NativeSessionID: row.ResumeToken, CreationReason: "context_continued"}
	committed, err := repo.CommitHarnessSessionGenerationForExecution(ctx, successor, 1, session.TaskID, newExecution)
	require.NoError(t, err)
	require.False(t, committed, "an unrelated continuation cannot settle the lazy reset")
	successor.CreationReason = nativeReplacementCreationReason
	committed, err = repo.CommitHarnessSessionGenerationForExecution(ctx, successor, 1, session.TaskID, oldExecution)
	require.NoError(t, err)
	require.False(t, committed, "retired runtime cannot commit the replacement")
	committed, err = repo.CommitHarnessSessionGenerationForExecution(ctx, successor, 1, session.TaskID, newExecution)
	require.NoError(t, err)
	require.True(t, committed)
	committed, err = repo.CommitHarnessSessionGenerationForExecution(ctx, successor, 1, session.TaskID, newExecution)
	require.NoError(t, err)
	require.False(t, committed, "retry cannot append a duplicate generation")
	var native string
	require.NoError(t, repo.db.GetContext(ctx, &native, repo.db.Rebind(`
		SELECT native_session_id FROM harness_session_generations
		WHERE session_id = ? AND incarnation_id = ? AND generation = ?`), session.ID, session.QueueIncarnationID, 1))
	require.Equal(t, "old-native", native)
}

func assertIdleResetLaunchCannotReplaceRotatedRow(t *testing.T, repo *Repository, session *models.TaskSession) {
	t.Helper()
	ctx := t.Context()
	observed, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	require.NoError(t, repo.DeleteExecutorRunningBySessionID(ctx, session.ID))
	require.NoError(t, repo.ResetIdleContextIfCurrent(ctx, observed, nil))
	reset, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	intent, ok := models.LoadIdleContextResetIntent(reset.Metadata)
	require.True(t, ok)
	launch := models.WithIdleContextResetLaunch(ctx, intent, nil)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: "different-owner",
		Status: models.ExecutorRunningStatusStopped, ResumeToken: "different-native",
	}))
	candidate := &models.ExecutorRunning{SessionID: session.ID, TaskID: session.TaskID,
		AgentExecutionID: "late-candidate", Status: models.ExecutorRunningStatusStarting}
	require.ErrorIs(t, repo.UpsertExecutorRunning(launch, candidate), models.ErrExecutionRotated)
	current, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, "different-owner", current.AgentExecutionID)
	require.Equal(t, "different-native", current.ResumeToken)
}

func testRowlessIdleContextResetCAS(t *testing.T, repo *Repository) {
	t.Helper()
	ctx := t.Context()
	const id = "rowless-session"
	session := &models.TaskSession{ID: id, TaskID: "rowless-task", State: models.TaskSessionStateWaitingForInput,
		QueueIncarnationID: "incarnation", DownstreamACPSessionID: "old-route",
		Metadata: map[string]any{
			"acp_session_id": "old-native", "acp": map[string]any{"session_id": "old-mirror", "title": "keep"},
			models.SessionMetaKeyContextWindow: map[string]any{"used": 95},
		},
	}
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: session.TaskID, Title: "Reset task"}))
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	observed, err := repo.GetTaskSession(ctx, id)
	require.NoError(t, err)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: id, TaskID: session.TaskID, AgentExecutionID: "successor", Status: models.ExecutorRunningStatusStopped,
		ResumeToken: "successor-native",
	}))
	require.ErrorIs(t, repo.ResetIdleContextIfCurrent(ctx, observed, nil), models.ErrExecutionRotated)
	row, err := repo.GetExecutorRunningBySessionID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "successor-native", row.ResumeToken)
	require.NoError(t, repo.DeleteExecutorRunningBySessionID(ctx, id))

	require.NoError(t, repo.SetSessionMetadataKey(ctx, id, models.SessionMetaKeyAgentStartAttemptID, "new-attempt"))
	require.ErrorIs(t, repo.ResetIdleContextIfCurrent(ctx, observed, nil), models.ErrExecutionRotated)
	latest, err := repo.GetTaskSession(ctx, id)
	require.NoError(t, err)
	require.Equal(t, session.DownstreamACPSessionID, latest.DownstreamACPSessionID)
	require.Equal(t, session.Metadata["acp"], latest.Metadata["acp"])
	retired := *latest
	retired.QueueIncarnationID = "retired-incarnation"
	require.ErrorIs(t, repo.ResetIdleContextIfCurrent(ctx, &retired, nil), models.ErrExecutionRotated)

	require.NoError(t, repo.ResetIdleContextIfCurrent(ctx, latest, nil))
	current, err := repo.GetTaskSession(ctx, id)
	require.NoError(t, err)
	require.Empty(t, current.DownstreamACPSessionID)
	require.Empty(t, current.Metadata["acp_session_id"])
	require.Equal(t, map[string]any{"title": "keep"}, current.Metadata["acp"])
	require.Nil(t, current.Metadata[models.SessionMetaKeyContextWindow])
	require.Equal(t, "new-attempt", current.Metadata[models.SessionMetaKeyAgentStartAttemptID])
	_, err = repo.GetExecutorRunningBySessionID(ctx, id)
	require.ErrorIs(t, err, models.ErrExecutorRunningNotFound)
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
