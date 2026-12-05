package lifecycle

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound9RestartAfterEngineRemovalCleansTrackedRemoteLegacyBindSource(t *testing.T) {
	for _, scenario := range []string{"startup", "detached stopped", "rotated target", "retained workspace"} {
		t.Run(scenario, func(t *testing.T) { testRestartRemoteDockerBindCleanup(t, scenario) })
	}
}

func testRestartRemoteDockerBindCleanup(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.removed = true
	row := fixture.recordWithIDs(fixture.backendExecutionID, "retired-helper", "", "")
	row.Status = models.ExecutorRunningStatusRunning
	if scenario == "detached stopped" {
		row.Status = models.ExecutorRunningStatusStopped
	}
	row.Metadata[metadataAgentctlProducerID] = config.producer
	attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	attempt.Confirmed = true
	row.Metadata[executionTeardownMetadataKey] = attempt
	seedLaunchProducerSession(t, repo, row)
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	if scenario == "retained workspace" {
		manager.SetExecutorRunningWriter(round9RetainedBindSource{Repository: repo})
	}
	server, client := newTeardownSSHServer(t, "/home/captured", sshOK, func() {
		fixture.engine.mu.Lock()
		defer fixture.engine.mu.Unlock()
		if len(fixture.engine.seen) == 0 {
			t.Error("SSH cleanup started before reading Engine")
		} else if read := fixture.engine.seen[len(fixture.engine.seen)-1]; read.method != http.MethodGet ||
			!strings.HasSuffix(read.path, "/containers/"+row.ContainerID+"/json") {
			t.Errorf("SSH cleanup followed the wrong Engine request: %+v", read)
		}
		if scenario == "rotated target" {
			current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
			if err == nil {
				current.Metadata[MetadataKeySSHHost] = "rotated-host"
				err = repo.UpsertExecutorRunning(ctx, current)
			}
			if err != nil {
				t.Error(err)
			}
		}
	})
	fixture.remoteSession.sshClient = client
	connect := fixture.executor.connect
	fixture.executor.connect = func(ctx context.Context, req *ExecutorCreateRequest) (*remoteDockerSession, error) {
		if host := getMetadataString(req.Metadata, MetadataKeySSHHost); host != "build-box" {
			t.Errorf("unexpected cleanup destination %q", host)
		}
		return connect(ctx, req)
	}
	manager.SetBackgroundWorkProducerFenced(func(id, producer string) {
		if scenario == "startup" || scenario == "detached stopped" {
			if _, removed := server.lastCommandContaining("rm -rf"); !removed {
				t.Error("completion fenced the producer before issuing the SSH cleanup")
			}
		}
	})
	if scenario == "detached stopped" {
		session, err := repo.GetTaskSession(ctx, row.SessionID)
		require.NoError(t, err)
		require.NoError(t, manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, StopReasonSessionDeleted, true))
	} else {
		require.NoError(t, manager.Start(ctx))
	}
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	call, removed := server.lastCommandContaining("rm -rf")
	require.Zero(t, fixture.engine.mutationCalls(), "Engine NotFound must not cause another removal")
	if scenario == "rotated target" || scenario == "retained workspace" {
		require.False(t, removed || saved.Disposed)
		return
	}
	require.True(t, removed, "restart must issue the missing SSH cleanup before completing disposal")
	require.Equal(t, "rm -rf '/home/captured/.kandev/agent-sessions/retired-helper'", call.Command)
	require.True(t, saved.Disposed)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRemoteDockerAbsentCleanupFailureRetainsExactClaim(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.removed = true
	row := fixture.recordWithIDs(fixture.backendExecutionID, "retired-helper", "", "")
	row.Status = models.ExecutorRunningStatusStopped
	row.Metadata[metadataAgentctlProducerID] = config.producer
	attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	attempt.ControlIncarnationID, attempt.Confirmed = config.queueIncarnation, true
	row.Metadata[executionTeardownMetadataKey] = attempt
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	manager.closeStopCh()

	var failHome, failRemoval atomic.Bool
	failHome.Store(true)
	failRemoval.Store(true)
	server := newFakeSSHServer(t, func(command, _ string) sshExecResult {
		switch {
		case strings.Contains(command, remoteHomeCommand):
			if failHome.Load() {
				return sshFail("home unavailable")
			}
			return sshOut("/home/captured")
		case strings.HasPrefix(command, "rm -rf"):
			if failRemoval.Load() {
				return sshFail("bind source busy")
			}
			return sshOK
		default:
			return sshFail("unexpected cleanup command")
		}
	})
	t.Cleanup(server.Close)
	old := fixture.remoteSession
	fixture.executor.connect = func(context.Context, *ExecutorCreateRequest) (*remoteDockerSession, error) {
		client := server.dial(t)
		return &remoteDockerSession{dockerClient: old.dockerClient, endpoints: old.endpoints, sshClient: client}, nil
	}
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	stop := func() error {
		return manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, StopReasonSessionDeleted, true)
	}
	assertPending := func() {
		_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
		require.Equal(t, attempt.Request, saved.Request)
		require.False(t, saved.Disposed)
		producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, config.producer)
		require.NoError(t, err)
		require.Nil(t, producer)
	}

	require.Error(t, stop())
	_, called := server.lastCommandContaining("rm -rf")
	require.False(t, called)
	assertPending()
	failHome.Store(false)
	require.Error(t, stop())
	const remove = "rm -rf '/home/captured/.kandev/agent-sessions/retired-helper'"
	_, called = server.lastCommandContaining(remove)
	require.True(t, called)
	assertPending()

	failRemoval.Store(false)
	require.NoError(t, stop())
	require.Zero(t, fixture.engine.mutationCalls(), "the observed absent container must not be mutated on retry")
	assertReview17TerminalDisposal(t, repo, fixture, row, attempt, false)
}

type round9RetainedBindSource struct{ *tasksqlite.Repository }

func (round9RetainedBindSource) HasRetainedWorkspaceResource(context.Context, string, ...string) (bool, error) {
	return true, nil
}
