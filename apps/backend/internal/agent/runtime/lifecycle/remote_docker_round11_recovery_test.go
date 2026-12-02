package lifecycle

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound11ExpiredRetainControlUnavailable(t *testing.T) {
	for _, outage := range []string{"no forward", "health 503", "get 503", "404 then list 503"} {
		t.Run(outage, func(t *testing.T) {
			repo, _ := runOwnerTestRepository(t)
			attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
			fixture := round11UnavailableDocker(t, outage)
			row := round10RetainedRow(fixture, attempt)
			seedLaunchProducerSession(t, repo, row)
			manager := round10DockerManager(t, repo, fixture, row)
			require.NoError(t, manager.Start(t.Context()))
			require.NoError(t, manager.StopAgentWithReason(t.Context(), row.AgentExecutionID, "", false))
			checkRound10TrackedStop(t, repo, fixture, manager, row, "running")
		})
	}
}

func TestRound11RefusedRetainCannotFallBackOnLaterOutage(t *testing.T) {
	for _, refusal := range []string{"get 401", "get 403", "404 then list 403", "wrong attempt"} {
		t.Run(refusal, func(t *testing.T) { testRound11RefusedRetain(t, refusal) })
	}
}

func testRound11RefusedRetain(t *testing.T, refusal string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	fixture := round11UnavailableDocker(t, refusal)
	row := round10RetainedRow(fixture, attempt)
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, manager.Stop())
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, retainedStopRejected, saved.StopReport)
	fixture = round11UnavailableDocker(t, "get 503")
	restarted := round10DockerManager(t, repo, fixture, current)
	require.NoError(t, restarted.Start(ctx))
	require.ErrorIs(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, restarted.Stop())
	current, _ = readRound9DockerAttempt(t, repo, row.SessionID)
	resolveRound10RetainedReceipt(t, repo, current, attempt.Request)
}

func TestRound11StopOnlyReadbackRefusesRotatedTarget(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	fixture := round11UnavailableDocker(t, "get 503")
	row := round10RetainedRow(fixture, attempt)
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	rotated := make(chan error, 1)
	var once sync.Once
	fixture.engine.beforeInspect = func() {
		if fixture.engine.mutationCalls() != 1 {
			return
		}
		once.Do(func() {
			current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
			if err == nil {
				current.Metadata[MetadataKeySSHHost] = "successor-host"
				err = repo.UpsertExecutorRunning(ctx, current)
			}
			rotated <- err
		})
	}
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), models.ErrExecutionRotated)
	select {
	case err := <-rotated:
		require.NoError(t, err)
	default:
		t.Fatal("the readback after Engine Stop did not cross the rotation barrier")
	}
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, "successor-host", current.Metadata[MetadataKeySSHHost])
	require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
	require.Equal(t, attempt.Request, saved.Request)
	require.False(t, saved.Disposed)
	require.Equal(t, 1, fixture.engine.mutationCalls())
	require.False(t, fixture.containerRemoved())
}

func TestRound11FirstAvailabilityObservationAfterChildCheckpoint(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "before deadline"
		if expired {
			name = "after deadline"
		}
		t.Run(name, func(t *testing.T) { testRound11UnobservedRetain(t, expired) })
	}
}

func testRound11UnobservedRetain(t *testing.T, expired bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	attempt.StopReport = retainedStopUnobserved
	if !expired {
		attempt.HardDeadline = time.Now().Add(time.Hour)
	}
	fixture := round11UnavailableDocker(t, "404 with empty inventory")
	row := round10RetainedRow(fixture, attempt)
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	if expired {
		require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
		checkRound10TrackedStop(t, repo, fixture, manager, row, "running")
		return
	}
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, manager.Stop())
	savedRow, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, retainedStopUnavailable, saved.StopReport)
	fixture = round11UnavailableDocker(t, "get 503")
	restarted := round10DockerManager(t, repo, fixture, savedRow)
	require.NoError(t, restarted.Start(ctx))
	require.ErrorIs(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, restarted.Stop())
	current, _ := readRound9DockerAttempt(t, repo, row.SessionID)
	resolveRound10RetainedReceipt(t, repo, current, attempt.Request)
}

func round11UnavailableDocker(t *testing.T, outage string) *remoteDockerRecoveryFixture {
	t.Helper()
	config := remoteDockerProducerProof()
	config.missing = true
	if outage == "wrong attempt" {
		config.missing = false
		config.controlInventory.ChildGeneration = 1
		config.controlInventory.TeardownAttempts = []types.TeardownResult{{
			TeardownRequest: types.TeardownRequest{
				AttemptID: "different-attempt", ProducerID: config.producer, Intent: types.TeardownRetained, ChildGeneration: 1,
			},
			State: types.TeardownClosing,
		}}
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	endpoints := fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)
	if outage == "no forward" {
		delete(endpoints, AgentCtlPort)
		return fixture
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round11DockerControlResponse(t, fixture, outage, w, r)
	}))
	t.Cleanup(server.Close)
	endpoints[AgentCtlPort] = uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	return fixture
}

func round11DockerControlResponse(t *testing.T, fixture *remoteDockerRecoveryFixture, outage string, w http.ResponseWriter, r *http.Request) {
	get := r.URL.Path == "/api/v1/instances/execution-1"
	list := r.URL.Path == "/api/v1/instances"
	if r.URL.Path != "/health" && r.Header.Get("Authorization") != "Bearer saved-token" {
		t.Error("control inventory was requested without the saved token")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case (outage == "health 503" && r.URL.Path == "/health") || (outage == "get 503" && get) || (outage == "404 then list 503" && list):
		w.WriteHeader(http.StatusServiceUnavailable)
	case outage == "get 401" && get:
		w.WriteHeader(http.StatusUnauthorized)
	case (outage == "get 403" && get) || (outage == "404 then list 403" && list):
		w.WriteHeader(http.StatusForbidden)
	default:
		fixture.control.serve(w, r)
	}
}

func TestRound11IdleFallbackDoesNotReclaimSuspendedRowOnNextRestart(t *testing.T) {
	for _, crash := range []bool{false, true} {
		name := "committed"
		if crash {
			name = "crash before commit"
		}
		t.Run(name, func(t *testing.T) { testRound11IdleFallback(t, crash) })
	}
}

func testRound11IdleFallback(t *testing.T, crash bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	fixture := round11UnavailableDocker(t, "404 with empty inventory")
	attempt := round10ExpiredRetainedStop(remoteDockerProducerProof().producer)
	row := round10RetainedRow(fixture, attempt)
	row.Resumable, row.ResumeToken = true, "retained-native-session"
	attempt.Reason = StopReasonIdleSuspension
	attempt.IdleSuspension = &IdleSuspensionIdentity{SessionID: row.SessionID, ExecutionID: row.AgentExecutionID}
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
		models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
	if crash {
		manager.SetExecutorRunningWriter(&round11InterruptIdleCommit{repo})
	}
	require.NoError(t, manager.Start(ctx))
	if crash {
		require.ErrorIs(t, manager.SuspendIdle(ctx, *attempt.IdleSuspension), errRound11IdleCommitInterrupted)
	} else {
		require.NoError(t, manager.SuspendIdle(ctx, *attempt.IdleSuspension))
	}
	require.Equal(t, 1, fixture.engine.mutationCalls())
	require.NoError(t, manager.Stop())
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	if crash {
		require.Equal(t, models.ExecutorIdleSuspensionInProgress, current.IdleSuspensionState)
		require.NotNil(t, saved)
		require.True(t, saved.Confirmed && saved.AgentStopFailed, "the exact attempt still owns the unfinished idle stop")
		fixture = newRemoteDockerRecoveryFixture(t, "exited", remoteDockerProducerProof())
		manager = round10DockerManager(t, repo, fixture, current)
		require.NoError(t, manager.Start(ctx))
		require.NoError(t, manager.SuspendIdle(ctx, *attempt.IdleSuspension))
		require.NoError(t, manager.Stop())
		current, _ = readRound9DockerAttempt(t, repo, row.SessionID)
	}
	require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
	restarted := round10DockerManager(t, repo, fixture, current)
	restarted.profileResolver = failingRecoveryProfileResolver{}
	require.NoError(t, restarted.Start(ctx))
	_, tracked := restarted.GetExecutionBySessionID(row.SessionID)
	require.False(t, tracked, "startup must not reclaim a completed suspension")
	_, err := restarted.Launch(ctx, &LaunchRequest{
		TaskID: row.TaskID, SessionID: row.SessionID, PreviousExecutionID: row.AgentExecutionID,
		ACPSessionID: row.ResumeToken, ExecutorType: "remote_docker", StartAgent: true,
	})
	require.ErrorIs(t, err, context.DeadlineExceeded, "Resume must reach profile resolution after passing both admission gates")
	if crash {
		require.Zero(t, fixture.engine.mutationCalls(), "readback recovery must not stop again")
	} else {
		require.Equal(t, 1, fixture.engine.mutationCalls())
	}
	require.False(t, fixture.containerRemoved())
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer)
}

var errRound11IdleCommitInterrupted = errors.New("backend interrupted before suspension completion")

type round11InterruptIdleCommit struct{ *tasksqlite.Repository }

func (r *round11InterruptIdleCommit) CompareAndSetExecutorRunningIdleSuspension(ctx context.Context, session, execution string, version time.Time, from, to string) error {
	if to == models.ExecutorIdleSuspensionSuspended {
		return errRound11IdleCommitInterrupted
	}
	return r.Repository.CompareAndSetExecutorRunningIdleSuspension(ctx, session, execution, version, from, to)
}

func (*round11InterruptIdleCommit) CompleteDockerIdleSuspensionIfCurrent(context.Context, *models.ExecutorRunning, string) error {
	return errRound11IdleCommitInterrupted
}
