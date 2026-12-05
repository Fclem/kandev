package lifecycle

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

func TestRound12DrainOnlyStopCompletesDurableDisposition(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  string
		idle   bool
		rotate bool
	}{
		{name: "ordinary after drain checkpoint", state: "running"},
		{name: "idle after drain checkpoint", state: "running", idle: true},
		{name: "ordinary after Engine readback", state: "exited"},
		{name: "idle after Engine readback", state: "exited", idle: true},
		{name: "target rotated during Engine readback", state: "running", rotate: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testRound12DrainOnlyStop(t, tc.state, tc.idle, tc.rotate) })
	}
}

func testRound12DrainOnlyStop(t *testing.T, state string, idle, rotate bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	peer := remoteDockerProducerProof()
	attempt := round12DrainAttempt(peer.producer, state)
	peer.controlInventory.ChildGeneration = 1
	peer.controlInventory.TeardownAttempts = []types.TeardownResult{{
		TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true,
	}}
	fixture := newRemoteDockerRecoveryFixture(t, state, peer)
	fixture.engine.allowRemoval = true
	row := round10RetainedRow(fixture, attempt)
	row.Resumable, row.ResumeToken = true, "retained-native-session"
	if idle {
		attempt.Reason = StopReasonIdleSuspension
		attempt.IdleSuspension = &IdleSuspensionIdentity{SessionID: row.SessionID, ExecutionID: row.AgentExecutionID}
	}
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	if idle {
		require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
			models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
	}
	if rotate {
		fixture.engine.beforeInspect = func() {
			if fixture.engine.mutationCalls() != 1 {
				return
			}
			current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
			if err != nil {
				t.Error(err)
				return
			}
			current.Metadata[MetadataKeySSHHost] = "successor-host"
			if err := repo.UpsertExecutorRunning(ctx, current); err != nil {
				t.Error(err)
			}
		}
	}
	require.NoError(t, manager.Start(ctx))
	var err error
	if idle {
		err = manager.SuspendIdle(ctx, *attempt.IdleSuspension)
	} else {
		err = manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false)
	}
	if rotate {
		require.ErrorIs(t, err, models.ErrExecutionRotated)
		current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
		require.Equal(t, "successor-host", current.Metadata[MetadataKeySSHHost])
		require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
		require.Equal(t, attempt.Request, saved.Request)
		require.False(t, saved.Disposed)
		return
	}
	require.NoError(t, err)
	checkRound10TrackedStop(t, repo, fixture, manager, row, state)
	current, _ := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, row.ResumeToken, current.ResumeToken)
	if idle {
		require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
	}
}

func TestRemoteDockerRecoversPreviouslySuspendedDrainOnly(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	peer := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "exited", peer)
	attempt := round12DrainAttempt(peer.producer, "exited")
	row := round10RetainedRow(fixture, attempt)
	row.Resumable, row.ResumeToken = true, "retained-native-session"
	row.Status = models.ExecutorRunningStatusStopped
	row.IdleSuspensionState = models.ExecutorIdleSuspensionSuspended
	attempt.Reason = StopReasonIdleSuspension
	attempt.IdleSuspension = &IdleSuspensionIdentity{SessionID: row.SessionID, ExecutionID: row.AgentExecutionID}
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)

	require.NoError(t, manager.Start(ctx))
	require.NoError(t, manager.ensureDurableExecutionSelectionCompatible(ctx, row.SessionID, "", "remote_docker", true))
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Nil(t, saved)
	require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
	require.Equal(t, row.ContainerID, current.ContainerID)
	require.Equal(t, row.ResumeToken, current.ResumeToken)
	require.Zero(t, fixture.engine.mutationCalls())
}

func round12DrainAttempt(producer, engineState string) *executionTeardownAttempt {
	attempt := round10ExpiredRetainedStop(producer)
	attempt.Request.Intent = types.TeardownDrainOnly
	attempt.StopReport = retainedStopAnswered
	if engineState == "exited" {
		attempt.Confirmed, attempt.AgentStopFailed = true, true
	}
	return attempt
}

func TestRound12AuxiliaryCleanupStopOnlyDoesNotTerminalDrain(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	peer := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(peer.producer)
	attempt.HardDeadline = time.Now().Add(time.Hour)
	attempt.StopReport = retainedStopUnobserved
	peer.controlInventory.ChildGeneration = 1
	peer.controlInventory.TeardownAttempts = []types.TeardownResult{{
		TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true, CleanupError: "auxiliary cleanup failed",
	}}
	fixture := newRemoteDockerRecoveryFixture(t, "running", peer)
	fixture.engine.allowRemoval = true
	delete(fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints), 41001)
	row := round10RetainedRow(fixture, attempt)
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
	checkRound10TrackedStop(t, repo, fixture, manager, row, "running")
}

func TestRound12DrainOnlyDisposalRequiresEngineAbsence(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	peer := remoteDockerProducerProof()
	attempt := round12DrainAttempt(peer.producer, "exited")
	attempt.Reason, attempt.Force = StopReasonSessionDeleted, true
	fixture := newRemoteDockerRecoveryFixture(t, "exited", peer)
	fixture.engine.allowRemoval = true
	fixture.engine.removalReply = http.StatusConflict
	row := round10RetainedRow(fixture, attempt)
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, attempt.Reason, true), ErrExecutionTeardownClosing)
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
	require.NotNil(t, saved)
	require.False(t, saved.Disposed)
	require.False(t, fixture.containerRemoved())
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer)
	fixture.engine.mu.Lock()
	fixture.engine.removed = true
	fixture.engine.mu.Unlock()
	require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, attempt.Reason, true))
	current, saved = readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.NotNil(t, saved)
	require.True(t, saved.Disposed)
	producer, err = repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.NotNil(t, producer)
	require.NotNil(t, producer.SettledAt)
}

func TestRound12DrainOnlyDisposalCannotFallbackAfterRefusal(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	attempt := round12DrainAttempt(remoteDockerProducerProof().producer, "running")
	attempt.Reason, attempt.Force, attempt.StopReport = StopReasonSessionDeleted, true, retainedStopRejected
	fixture := round12NonceControl(t, http.StatusServiceUnavailable)
	row := round10RetainedRow(fixture, attempt)
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round12NonceManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
}
