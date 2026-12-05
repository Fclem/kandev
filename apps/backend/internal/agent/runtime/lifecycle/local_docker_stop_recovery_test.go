package lifecycle

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

func TestLocalDockerRestartsAuthorizedRemovalOfExitedContainer(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	peer := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "exited", peer)
	fixture.engine.allowRemoval = true
	attempt := round10ExpiredRetainedStop(peer.producer)
	attempt.Request.Intent = types.TeardownTerminal
	attempt.Reason, attempt.Force, attempt.Confirmed = StopReasonSessionDeleted, true, true
	row := round10RetainedRow(fixture, attempt)
	row.Runtime = executor.NameDocker
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	runtime := &DockerExecutor{
		docker: fixture.remoteSession.dockerClient, endpoints: fixture.remoteSession.endpoints,
		initialized: true, logger: newTestLogger(),
	}
	manager, _ := newRuntimeSelectionManager(t, runtime)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, "incarnation")
	})
	require.NoError(t, manager.Start(ctx))
	require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, attempt.Reason, attempt.Force))
	require.True(t, fixture.containerRemoved(), "Engine exit is not terminal disposition")
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.NotNil(t, producer, "exact Engine absence must fence the producer")
}

func TestRound12LocalStopOnlyCrashRestoresDisposition(t *testing.T) {
	for _, scenario := range []string{"matching", "rotated incarnation", "rotated target during readback"} {
		t.Run(scenario, func(t *testing.T) { testRound12LocalStopOnlyCrash(t, scenario) })
	}
}

func testRound12LocalStopOnlyCrash(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, db := runOwnerTestRepository(t)
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerProducerProof())
	fixture.engine.allowRemoval = true
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	attempt.Confirmed, attempt.AgentStopFailed = true, true
	row := round10RetainedRow(fixture, attempt)
	row.Runtime = executor.NameDocker
	row.Resumable, row.ResumeToken = true, "retained-native-session"
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	engine := fixture.remoteSession.dockerClient
	// The guarded stop reached the Engine, but the backend died before committing STOPPED.
	require.NoError(t, engine.StopContainer(ctx, row.ContainerID, dockerStopContainerTimeout))
	if scenario == "rotated incarnation" {
		_, err := db.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = ? WHERE id = ?`, "successor", row.SessionID)
		require.NoError(t, err)
	}
	if scenario == "rotated target during readback" {
		var once sync.Once
		fixture.engine.beforeInspect = func() {
			once.Do(func() {
				current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
				if err != nil {
					t.Error(err)
					return
				}
				current.ContainerID = "successor-container"
				current.Metadata[MetadataKeyContainerID] = current.ContainerID
				if err := repo.UpsertExecutorRunning(ctx, current); err != nil {
					t.Error(err)
				}
			})
		}
	}
	runtime := &DockerExecutor{docker: engine, endpoints: fixture.remoteSession.endpoints, initialized: true, logger: newTestLogger()}
	manager, _ := newRuntimeSelectionManager(t, runtime)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, "incarnation")
	})
	manager.profileResolver = failingRecoveryProfileResolver{}
	require.NoError(t, manager.Start(ctx))
	_, tracked := manager.GetExecutionBySessionID(row.SessionID)
	require.False(t, tracked)
	_, err := manager.Launch(ctx, &LaunchRequest{
		TaskID: row.TaskID, SessionID: row.SessionID, PreviousExecutionID: row.AgentExecutionID,
		ACPSessionID: row.ResumeToken, ExecutorType: "local_docker", StartAgent: true,
	})
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	if scenario == "matching" {
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.Nil(t, saved)
	} else {
		require.ErrorIs(t, err, ErrExecutionTeardownClosing)
		require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
		require.NotNil(t, saved)
		require.Equal(t, attempt.Request, saved.Request)
		if scenario == "rotated target during readback" {
			require.Equal(t, "successor-container", current.ContainerID)
		}
	}
	require.Equal(t, row.ResumeToken, current.ResumeToken)
	require.Equal(t, row.Resumable, current.Resumable)
	require.Equal(t, 1, fixture.engine.mutationCalls())
	require.False(t, fixture.containerRemoved())
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer)
}
