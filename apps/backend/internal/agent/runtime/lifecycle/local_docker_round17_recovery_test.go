package lifecycle

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview17TerminalControlClosingSurvivesUnavailableForward(t *testing.T) {
	for _, scenario := range []string{"closing", "running", "mismatch", "unreported"} {
		t.Run(scenario, func(t *testing.T) { testReview17TerminalControl(t, scenario) })
	}
}

func testReview17TerminalControl(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	attempt := round10ExpiredRetainedStop(config.producer)
	attempt.Reason, attempt.Force = StopReasonSessionDeleted, true
	attempt.Request.Intent, attempt.Request.ChildGeneration = types.TeardownTerminal, 0
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	attempt.PendingDockerOwner = nil
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))

	var observation atomic.Pointer[types.TeardownResult]
	var forwarded atomic.Int32
	reported := types.TeardownResult{TeardownRequest: attempt.Request, State: types.TeardownClosing}
	if scenario == "running" {
		reported.State = types.TeardownRunning
	}
	if scenario == "mismatch" {
		reported.ChildGeneration = 3 // Same attempt ID, not the unpinned request we sent.
	}
	if scenario != "unreported" {
		observation.Store(&reported)
	}
	port := serveReview17DockerControl(t, config, &observation, &forwarded)
	start := func() *Manager {
		manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
		manager.closeStopCh() // Exercise retries through the public API, not a timer.
		endpoints := fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)
		endpoints[AgentCtlPort], endpoints[41001] = port, port
		require.NoError(t, manager.Start(ctx))
		return manager
	}
	manager := start()
	stop := func() error { return manager.StopAgentWithReason(ctx, row.AgentExecutionID, attempt.Reason, true) }
	if scenario == "unreported" {
		require.NoError(t, stop())
		require.NotZero(t, forwarded.Load(), "the forward really returned 503")
		assertReview17TerminalDisposal(t, repo, fixture, row, attempt, true)
		return
	}
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	if scenario == "mismatch" {
		require.Equal(t, retainedStopRejected, saved.StopReport)
	} else {
		require.NotZero(t, forwarded.Load(), "the forward really returned 503")
		require.Equal(t, reported.State, saved.RetainedState)
	}
	require.NoError(t, manager.Stop())

	observation.Store(nil) // Only the durable evidence survives; the forward still returns 503.
	manager = start()
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	_, recovered := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, saved.RetainedState, recovered.RetainedState)
	require.Equal(t, saved.StopReport, recovered.StopReport)

	observation.Store(&types.TeardownResult{TeardownRequest: attempt.Request, State: types.TeardownRetainedState, Reaped: true})
	require.NoError(t, stop())
	assertReview17TerminalDisposal(t, repo, fixture, row, attempt, false)
}

func serveReview17DockerControl(t *testing.T, config remoteDockerRecoveryInstance,
	observation *atomic.Pointer[types.TeardownResult], forwarded *atomic.Int32,
) uint16 {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+config.requiredToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/instances/execution-1":
			info := agentctl.InstanceInfo{
				ID: "execution-1", TaskID: "task-1", SessionID: "session-1", Port: 41001,
				QueueIncarnationID: config.queueIncarnation,
				TeardownInventory:  types.TeardownInventory{ProducerID: config.producer, GuardedDispose: true, ChildGeneration: 3},
			}
			if result := observation.Load(); result != nil {
				info.TeardownAttempts = []types.TeardownResult{*result}
			}
			_ = json.NewEncoder(w).Encode(info)
		case "/api/v1/agent/teardown":
			forwarded.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected peer request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return uint16(server.Listener.Addr().(*net.TCPAddr).Port)
}

func assertReview17TerminalDisposal(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture,
	row *models.ExecutorRunning, attempt *executionTeardownAttempt, fallback bool,
) {
	t.Helper()
	require.True(t, fixture.containerRemoved())
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Equal(t, attempt.Request, saved.Request)
	require.True(t, saved.Confirmed && saved.Disposed)
	require.Equal(t, fallback, saved.AgentStopFailed)
	producer, err := repo.GetBackgroundWorkProducer(t.Context(), row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.NotNil(t, producer, "exact Engine absence fences the producer")
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview17TerminalSealSuccessorKeepsClosingEvidence(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.controlInventory.ChildGeneration = 3
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	prior := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	prior.ControlIncarnationID, prior.HardDeadline = "incarnation", time.Now().Add(-time.Minute).UTC()
	row := seedLocalDockerRetain(t, repo, fixture, prior)
	prior.PendingDockerOwner = nil
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	var available, finished atomic.Bool
	available.Store(true)
	setRound16SuccessorForward(t, fixture, config, prior.Request, types.TeardownTerminal, false, &available, &finished)
	trackRound16LocalDocker(t, manager, repo, row, fixture, config.requiredToken)
	stop := func() error { return manager.StopAgentWithReason(ctx, row.AgentExecutionID, prior.Reason, true) }

	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	_, successor := readRound9DockerAttempt(t, repo, row.SessionID)
	require.NotEqual(t, prior.Request.AttemptID, successor.Request.AttemptID)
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

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview17TrackedIdleExitWithoutPendingOwnerAllowsResume(t *testing.T) {
	for _, phase := range []string{models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionAgentStopped} {
		for _, rotation := range []string{"none", "target", "incarnation"} {
			t.Run(phase+"/"+rotation, func(t *testing.T) { testReview17TrackedIdleExit(t, phase, rotation) })
		}
	}
}

func testReview17TrackedIdleExit(t *testing.T, phase, rotation string) {
	t.Helper()
	ctx := t.Context()
	repo, db := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "exited", config)
	attempt := round10ExpiredRetainedStop(config.producer)
	attempt.Reason, attempt.Confirmed, attempt.AgentStopFailed = StopReasonIdleSuspension, true, true
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	attempt.IdleSuspension = &IdleSuspensionIdentity{SessionID: row.SessionID, ExecutionID: row.AgentExecutionID}
	attempt.PendingDockerOwner = nil
	row.Resumable, row.ResumeToken = true, "retained-native-session"
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
		models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
	if phase == models.ExecutorIdleSuspensionAgentStopped {
		require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
			models.ExecutorIdleSuspensionInProgress, phase))
	}
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	trackRound16LocalDocker(t, manager, repo, row, fixture, config.requiredToken)
	armReview17IdleRotation(t, repo, db, row, fixture, rotation)
	stopErr := manager.SuspendIdle(ctx, *attempt.IdleSuspension)
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Zero(t, fixture.engine.mutationCalls(), "Engine already reported the target exited")
	require.False(t, fixture.containerRemoved())
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer, "a stopped container is not producer death")
	require.True(t, current.Resumable)
	require.Equal(t, row.ResumeToken, current.ResumeToken)
	require.Equal(t, attempt.Request.ProducerID, getMetadataString(current.Metadata, metadataAgentctlProducerID))
	if rotation != "none" {
		require.ErrorIs(t, stopErr, models.ErrExecutionRotated)
		require.Equal(t, phase, current.IdleSuspensionState)
		require.Equal(t, attempt.Request, saved.Request)
		if rotation == "target" {
			require.Equal(t, "successor-container", current.ContainerID)
		} else {
			session, sessionErr := repo.GetTaskSession(ctx, row.SessionID)
			require.NoError(t, sessionErr)
			require.Equal(t, "successor", session.QueueIncarnationID)
		}
		return
	}

	require.NoError(t, stopErr)
	require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Equal(t, row.ContainerID, current.ContainerID)
	require.NoError(t, manager.Stop())
	restarted := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	restarted.profileResolver = failingRecoveryProfileResolver{}
	_, err = restarted.Launch(ctx, &LaunchRequest{
		TaskID: row.TaskID, SessionID: row.SessionID, PreviousExecutionID: row.AgentExecutionID,
		ACPSessionID: row.ResumeToken, ExecutorType: "local_docker", StartAgent: true,
	})
	require.ErrorIs(t, err, context.DeadlineExceeded, "cold Resume must pass the durable admission gates and reach profile resolution")
	require.Nil(t, saved, "SuspendIdle must atomically retire the non-disposed guard")
	require.Zero(t, fixture.engine.mutationCalls())
}

func armReview17IdleRotation(t *testing.T, repo *tasksqlite.Repository, db *sqlx.DB, row *models.ExecutorRunning,
	fixture *remoteDockerRecoveryFixture, rotation string,
) {
	t.Helper()
	var inspections atomic.Int32
	fixture.engine.mu.Lock()
	defer fixture.engine.mu.Unlock()
	fixture.engine.beforeInspect = func() {
		if inspections.Add(1) != 2 || rotation == "none" {
			return
		}
		ctx := t.Context()
		var err error
		if rotation == "incarnation" {
			_, err = db.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = ? WHERE id = ?`, "successor", row.SessionID)
		} else {
			var current *models.ExecutorRunning
			current, err = repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
			if err == nil {
				current.ContainerID = "successor-container"
				current.Metadata[MetadataKeyContainerID] = current.ContainerID
				err = repo.UpsertExecutorRunning(ctx, current)
			}
		}
		if err != nil {
			t.Error(err)
		}
	}
}
