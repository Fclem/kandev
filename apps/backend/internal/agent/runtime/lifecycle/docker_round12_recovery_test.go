package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/task/models"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound12DetachedIdleCompletionRefusesRotatedIncarnation(t *testing.T) {
	for _, scenario := range []string{"matching", "rotated", "old suspended row", "old suspended retry", "rotated suspended row"} {
		t.Run(scenario, func(t *testing.T) { testRound12DetachedIdleCompletion(t, scenario) })
	}
}

func testRound12DetachedIdleCompletion(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, db := runOwnerTestRepository(t)
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerProducerProof())
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	row := round10RetainedRow(fixture, attempt)
	row.Resumable, row.ResumeToken = true, "retained-native-session"
	identity := IdleSuspensionIdentity{SessionID: row.SessionID, ExecutionID: row.AgentExecutionID}
	attempt.IdleSuspension, attempt.Reason = &identity, StopReasonIdleSuspension
	attempt.Confirmed, attempt.StopReport = true, retainedStopAnswered
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	manager.profileResolver = failingRecoveryProfileResolver{}
	require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
		models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
	phase := models.ExecutorIdleSuspensionInProgress
	status := models.ExecutorRunningStatusRunning
	if scenario != "matching" && scenario != "rotated" {
		phase, status = models.ExecutorIdleSuspensionSuspended, models.ExecutorRunningStatusStopped
		_, err := db.ExecContext(ctx, `UPDATE executors_running SET idle_suspension_state = ?, status = ? WHERE session_id = ?`, phase, status, row.SessionID)
		require.NoError(t, err)
	}
	rotated := scenario == "rotated" || scenario == "rotated suspended row"
	if rotated {
		_, err := db.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = ? WHERE id = ?`, "successor", row.SessionID)
		require.NoError(t, err)
	}
	if phase == models.ExecutorIdleSuspensionInProgress || scenario == "old suspended retry" {
		err := manager.SuspendIdle(ctx, identity)
		if rotated {
			require.ErrorIs(t, err, models.ErrExecutionRotated)
		} else {
			require.NoError(t, err)
		}
	}
	_, err := manager.Launch(ctx, &LaunchRequest{
		TaskID: row.TaskID, SessionID: row.SessionID, PreviousExecutionID: row.AgentExecutionID,
		ACPSessionID: row.ResumeToken, ExecutorType: "remote_docker", StartAgent: true,
	})
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	if rotated {
		require.ErrorIs(t, err, ErrExecutionTeardownClosing)
		require.Equal(t, phase, current.IdleSuspensionState)
		require.Equal(t, status, current.Status)
		require.NotNil(t, saved)
		require.Equal(t, attempt.Request, saved.Request)
	} else {
		require.ErrorIs(t, err, context.DeadlineExceeded, "resume reaches profile resolution after consuming the exact guard")
		require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.Nil(t, saved)
	}
	require.Equal(t, row.ResumeToken, current.ResumeToken)
	require.Zero(t, fixture.engine.mutationCalls())
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer)
}
