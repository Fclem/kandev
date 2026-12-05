package lifecycle

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRemoteDockerTerminalControlSurvivesUnavailableForward(t *testing.T) {
	for _, scenario := range []string{"closing", "mismatch", "unreported"} {
		t.Run(scenario, func(t *testing.T) { testRemoteDockerTerminalControl(t, scenario) })
	}
}

func testRemoteDockerTerminalControl(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	attempt := round10ExpiredRetainedStop(config.producer)
	attempt.Reason, attempt.Force = StopReasonSessionDeleted, true
	attempt.Request.Intent, attempt.Request.ChildGeneration = types.TeardownTerminal, 0
	row := round10RetainedRow(fixture, attempt)
	attempt.ControlIncarnationID = config.queueIncarnation
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, config.queueIncarnation)
	seedLaunchProducerSession(t, repo, row)

	var observation atomic.Pointer[types.TeardownResult]
	var forwarded atomic.Int32
	reported := types.TeardownResult{TeardownRequest: attempt.Request, State: types.TeardownClosing}
	if scenario == "mismatch" {
		reported.ChildGeneration = 3
	}
	if scenario != "unreported" {
		observation.Store(&reported)
	}
	port := serveReview17DockerControl(t, config, &observation, &forwarded)
	endpoints := fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)
	endpoints[AgentCtlPort], endpoints[41001] = port, port
	manager := round10DockerManager(t, repo, fixture, row)
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	snapshot := task08RemoteSnapshot(current)
	snapshot.SessionIncarnationID = config.queueIncarnation
	manager.queueRemoteRecovery(current, snapshot)
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	stop := func() error {
		return manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, attempt.Reason, true)
	}
	if scenario == "unreported" {
		require.NoError(t, stop())
		require.NotZero(t, forwarded.Load())
		assertReview17TerminalDisposal(t, repo, fixture, row, saved, true)
		return
	}
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, saved)
	_, reportedAttempt := readRound9DockerAttempt(t, repo, row.SessionID)
	if scenario == "mismatch" {
		require.Equal(t, retainedStopRejected, reportedAttempt.StopReport)
	} else {
		require.Equal(t, types.TeardownClosing, reportedAttempt.RetainedState)
	}
	require.NoError(t, manager.Stop())

	observation.Store(nil)
	current, _ = readRound9DockerAttempt(t, repo, row.SessionID)
	manager = round10DockerManager(t, repo, fixture, current)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	require.NotZero(t, forwarded.Load(), "instance forward returned 503")
	assertRound10Unresolved(t, repo, fixture, row, saved)
	_, afterRestart := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, reportedAttempt.RetainedState, afterRestart.RetainedState)
	require.Equal(t, reportedAttempt.StopReport, afterRestart.StopReport)

	observation.Store(&types.TeardownResult{TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true})
	require.NoError(t, stop())
	assertReview17TerminalDisposal(t, repo, fixture, row, saved, false)
	for _, request := range fixture.engine.requests() {
		require.False(t, strings.HasSuffix(request.path, "/kill"), "matching reap makes kill unnecessary")
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRemoteDockerTerminalSealSuccessorRetainsClosingEvidence(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.controlInventory.ChildGeneration = 3
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	prior := round10ExpiredRetainedStop(config.producer)
	prior.Request.Intent, prior.Request.ChildGeneration = types.TeardownTerminal, 0
	prior.Reason, prior.Force = StopReasonSessionDeleted, true
	row := round10RetainedRow(fixture, prior)
	prior.PendingDockerOwner = capturePendingDockerTeardownOwner(row, config.queueIncarnation)
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	var available, finished atomic.Bool
	available.Store(true)
	setRound16SuccessorForward(t, fixture, config, prior.Request, types.TeardownTerminal, false, &available, &finished)
	require.NoError(t, manager.Start(ctx))
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	stop := func() error {
		return manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, prior.Reason, true)
	}

	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	_, successor := readRound9DockerAttempt(t, repo, row.SessionID)
	require.NotEqual(t, prior.Request.AttemptID, successor.Request.AttemptID)
	require.Equal(t, prior.PendingDockerOwner, successor.PendingDockerOwner)
	require.Equal(t, types.TeardownClosing, successor.RetainedState)
	require.True(t, prior.HardDeadline.Equal(successor.HardDeadline))
	available.Store(false)
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, successor)

	finished.Store(true)
	available.Store(true)
	require.NoError(t, stop())
	assertReview17TerminalDisposal(t, repo, fixture, row, successor, false)
}
