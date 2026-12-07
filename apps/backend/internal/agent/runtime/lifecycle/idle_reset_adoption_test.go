package lifecycle

import (
	"path/filepath"
	"testing"

	"github.com/kandev/kandev/internal/task/models"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview42DurableAdoptionRequiresCommittedIdleResetSuccessor(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "reset.db")
	repo, db := openRetentionLifecycleRepository(t, path)
	status := durableAdoptionStatus()
	status.Stream.HighWater, status.Stream.Acknowledged, status.Stream.FirstRetained = 0, 0, 1
	status.StreamID = status.IncarnationID + ":g2"
	status.Stream.StreamID = status.StreamID
	session := &models.TaskSession{ID: status.SessionID, TaskID: "task", QueueIncarnationID: status.IncarnationID}
	const workspaceID = "reset-adoption-workspace"
	require.NoError(t, repo.CreateWorkspace(ctx, &models.Workspace{ID: workspaceID, Name: "Reset adoption"}))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: session.TaskID, WorkspaceID: workspaceID, Title: "Idle context reset"}))
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: session.ID, IncarnationID: status.IncarnationID, Generation: 1, NativeSessionID: "old-native",
	}))
	observed, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	require.NoError(t, repo.ResetIdleContextIfCurrent(ctx, observed, nil))
	row := &models.ExecutorRunning{SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: "successor",
		Status: models.ExecutorRunningStatusRunning, ResumeToken: "new-native"}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	instance := &ExecutorInstance{ProviderSessionID: row.ResumeToken, DeliveryStatus: status}
	candidate := &AgentExecution{SessionID: session.ID, ID: row.AgentExecutionID}
	err = newAdoptionManager(repo).restoreRecoveredDelivery(ctx, candidate, instance)
	require.ErrorIs(t, err, ErrDurableAdoptionIdentityMismatch, "a token alone cannot authorize adoption")
	committed, err := repo.CommitHarnessSessionGenerationForExecution(ctx, &models.HarnessSessionGeneration{
		SessionID: session.ID, IncarnationID: status.IncarnationID, Generation: 2, PredecessorGeneration: 1,
		NativeSessionID: row.ResumeToken, CreationReason: "native_replaced",
	}, 1, session.TaskID, row.AgentExecutionID)
	require.NoError(t, err)
	require.True(t, committed)
	require.NoError(t, db.Close())
	reopened, _ := openRetentionLifecycleRepository(t, path)
	restarted := newAdoptionManager(reopened)
	require.NoError(t, restarted.restoreRecoveredDelivery(ctx, candidate, instance))
	require.Equal(t, row.ResumeToken, candidate.ACPSessionID)
	require.Equal(t, DurableDeliveryV1, candidate.DeliveryMode)
	require.Equal(t, status.StreamID, candidate.DeliveryStreamID)
	require.EqualValues(t, 2, candidate.DeliveryHarnessGeneration)
	instance.ProviderSessionID = "old-native"
	require.ErrorIs(t, restarted.restoreRecoveredDelivery(ctx, &AgentExecution{SessionID: session.ID}, instance), ErrDurableAdoptionIdentityMismatch)
}
