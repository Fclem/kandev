package lifecycle

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound16TrackedFallbackRechecksRestoredForward(t *testing.T) {
	for _, scenario := range []string{"restored", "unavailable", "exited"} {
		t.Run(scenario, func(t *testing.T) { testRound16TrackedFallback(t, "", scenario) })
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound16IdleFallbackRechecksRestoredForward(t *testing.T) {
	for _, phase := range []string{models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionAgentStopped} {
		t.Run(phase, func(t *testing.T) { testRound16TrackedFallback(t, phase, "restored") })
	}
}

func testRound16TrackedFallback(t *testing.T, idlePhase, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(config.producer)
	config.controlInventory.ChildGeneration = attempt.Request.ChildGeneration
	state := "running"
	if scenario == "exited" {
		state = "exited"
	}
	fixture := newRemoteDockerRecoveryFixture(t, state, config)
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	if idlePhase != "" {
		attempt.Reason = StopReasonIdleSuspension
		attempt.IdleSuspension = &IdleSuspensionIdentity{SessionID: row.SessionID, ExecutionID: row.AgentExecutionID}
		row.Resumable, row.ResumeToken = true, "retained-native-session"
		require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
		require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
			models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
	}
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	retention := &review15DockerRetention{Repository: repo, retained: true}
	manager.SetExecutorRunningWriter(retention)
	var available, sealed, reaped atomic.Bool
	setReview15DockerForward(t, fixture, config, &available, func(r *http.Request, request types.TeardownRequest) types.TeardownResult {
		if fixture.engine.mutationCalls() != 0 {
			t.Error("Engine mutated before guarded teardown resolved")
		}
		if r.URL.Path == "/api/v1/agent/teardown/seal" {
			checkReview15SavedFallbackRevoked(t, repo, row.SessionID, attempt)
			if request != attempt.Request {
				t.Errorf("seal used a different attempt: %+v", request)
			}
			sealed.Store(true)
			return types.TeardownResult{TeardownRequest: request, State: types.TeardownSealed}
		}
		if !sealed.Load() || request.AttemptID == attempt.Request.AttemptID || request.ProducerID != attempt.Request.ProducerID ||
			request.ChildGeneration != attempt.Request.ChildGeneration || request.Intent != types.TeardownRetained {
			t.Errorf("expected an exact guarded reap after sealing: %+v", request)
		}
		reaped.Store(true)
		return types.TeardownResult{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true}
	})
	trackRound16LocalDocker(t, manager, repo, row, fixture, config.requiredToken)
	stop := func() error {
		if attempt.IdleSuspension != nil {
			return manager.SuspendIdle(ctx, *attempt.IdleSuspension)
		}
		return manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false)
	}
	require.ErrorContains(t, stop(), "workspace retained")
	_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.True(t, saved.Confirmed && unreportedDockerFallback(saved))
	require.Zero(t, fixture.engine.mutationCalls())
	if idlePhase == models.ExecutorIdleSuspensionAgentStopped {
		require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, row.SessionID, row.AgentExecutionID, time.Time{},
			models.ExecutorIdleSuspensionInProgress, idlePhase))
	}
	available.Store(scenario != "unavailable")
	retention.retained = false
	require.NoError(t, stop())
	require.Equal(t, scenario == "restored", sealed.Load() && reaped.Load(), "restored control must seal and reap before Engine work")
	if scenario == "unavailable" {
		scenario = "running"
	}
	checkRound10TrackedStop(t, repo, fixture, manager, row, scenario)
	if idlePhase != "" {
		current, _ := readRound9DockerAttempt(t, repo, row.SessionID)
		require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
	}
}

func trackRound16LocalDocker(t *testing.T, manager *Manager, repo *tasksqlite.Repository, row *models.ExecutorRunning,
	fixture *remoteDockerRecoveryFixture, token string,
) *AgentExecution {
	t.Helper()
	manager.closeStopCh() // Drive all continuations explicitly.
	current, attempt := readRound9DockerAttempt(t, repo, row.SessionID)
	execution := &AgentExecution{
		ID: row.AgentExecutionID, TaskID: row.TaskID, SessionID: row.SessionID, ContainerID: row.ContainerID,
		RuntimeName: executor.NameDocker, Status: v1.AgentStatusRunning, DeliveryIncarnationID: "incarnation", metadata: current.Metadata,
	}
	if port := fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)[41001]; port != 0 {
		execution.agentctl = agentctl.NewClient("127.0.0.1", int(port), newTestLogger(), agentctl.WithAuthToken(token))
		t.Cleanup(execution.agentctl.Close)
	}
	execution.teardownAttempt.Store(attempt)
	require.NoError(t, manager.executionStore.Add(execution))
	return execution
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound16LocalSealSuccessorKeepsClosingEvidence(t *testing.T) {
	testRound16DockerSuccessor(t, types.TeardownRetained, false)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound16LocalDrainSuccessorKeepsEvidence(t *testing.T) {
	t.Run("closing", func(t *testing.T) { testRound16DockerSuccessor(t, types.TeardownDrainOnly, false) })
	t.Run("refused", func(t *testing.T) { testRound16DockerSuccessor(t, types.TeardownDrainOnly, true) })
}

func testRound16DockerSuccessor(t *testing.T, intent types.TeardownIntent, refuse bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	prior := round10ExpiredRetainedStop(config.producer)
	config.controlInventory.ChildGeneration = prior.Request.ChildGeneration
	if intent == types.TeardownDrainOnly {
		prior.Reason, prior.Force = StopReasonSessionDeleted, true
		config.controlInventory = review15AuxiliaryReapInventory(prior)
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	row := seedLocalDockerRetain(t, repo, fixture, prior)
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	var available, finished atomic.Bool
	available.Store(true)
	setRound16SuccessorForward(t, fixture, config, prior.Request, intent, refuse, &available, &finished)
	trackRound16LocalDocker(t, manager, repo, row, fixture, config.requiredToken)
	stop := func() error { return manager.StopAgentWithReason(ctx, row.AgentExecutionID, prior.Reason, prior.Force) }
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	_, successor := readRound9DockerAttempt(t, repo, row.SessionID)
	require.NotEqual(t, prior.Request.AttemptID, successor.Request.AttemptID)
	require.Equal(t, intent, successor.Request.Intent)
	require.Equal(t, prior.PendingDockerOwner, successor.PendingDockerOwner)
	require.True(t, prior.HardDeadline.Equal(successor.HardDeadline))
	if refuse {
		require.Equal(t, retainedStopRejected, successor.StopReport)
	} else {
		require.Equal(t, types.TeardownClosing, successor.RetainedState)
	}
	available.Store(false)
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, successor)
	require.NoError(t, manager.Stop())

	fixture = newRemoteDockerRecoveryFixture(t, "running", config)
	manager = localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	manager.closeStopCh()
	setRound16SuccessorForward(t, fixture, config, prior.Request, intent, refuse, &available, &finished)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, successor)
	_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, successor.RetainedState, saved.RetainedState)
	require.Equal(t, successor.StopReport, saved.StopReport)

	finished.Store(true)
	available.Store(true)
	require.NoError(t, stop())
	if intent == types.TeardownDrainOnly {
		require.True(t, fixture.containerRemoved())
		current, completed := readRound9DockerAttempt(t, repo, row.SessionID)
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.Equal(t, successor.Request, completed.Request)
		require.True(t, completed.Disposed)
	} else {
		checkRound10TrackedStop(t, repo, fixture, manager, row, "retained")
	}
}

func setRound16SuccessorForward(t *testing.T, fixture *remoteDockerRecoveryFixture, config remoteDockerRecoveryInstance,
	prior types.TeardownRequest, intent types.TeardownIntent, refuse bool, available, finished *atomic.Bool,
) {
	t.Helper()
	setReview15DockerForward(t, fixture, config, available, func(r *http.Request, request types.TeardownRequest) types.TeardownResult {
		result := types.TeardownResult{TeardownRequest: request, State: types.TeardownClosing}
		if request == prior && r.URL.Path == "/api/v1/agent/teardown/seal" {
			result.State = types.TeardownSealed
			return result
		}
		if request.AttemptID == prior.AttemptID || request.ProducerID != prior.ProducerID ||
			request.ChildGeneration != prior.ChildGeneration || request.Intent != intent || fixture.engine.mutationCalls() != 0 {
			t.Errorf("expected an exact successor before Engine mutation: %+v", request)
		}
		if finished.Load() {
			result.State, result.Reaped = types.TeardownRetainedState, true
		} else if refuse {
			result.ChildGeneration++ // The HTTP client rejects a different child.
		}
		return result
	})
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound16TrackedAbsentDockerDoesNotFenceBeforeCleanup(t *testing.T) {
	for _, scenario := range []string{"already absent", "removed by Stop", "tracked without pending owner", "rotated incarnation", "rotated row at readback"} {
		t.Run(scenario, func(t *testing.T) { testRound16TrackedDockerCleanup(t, scenario) })
	}
}

func testRound16TrackedDockerCleanup(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, db := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.removed = scenario != "removed by Stop"
	attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	attempt.ControlIncarnationID, attempt.Confirmed = "incarnation", true
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	if scenario == "tracked without pending owner" {
		attempt.PendingDockerOwner = nil
		require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	}
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	retention := &review15DockerRetention{Repository: repo, retained: true}
	manager.SetExecutorRunningWriter(retention)
	backend, err := manager.executorRegistry.GetBackend(executor.NameDocker)
	require.NoError(t, err)
	runtime := backend.(*DockerExecutor)
	runtime.kandevHomeDir = t.TempDir()
	root := InstanceSessionRoot(runtime.kandevHomeDir, row.AgentExecutionID)
	artifact := filepath.Join(root, "journal")
	require.NoError(t, os.MkdirAll(root, 0o700))
	require.NoError(t, os.WriteFile(artifact, []byte("retained journal"), 0o600))
	trackRound16LocalDocker(t, manager, repo, row, fixture, config.requiredToken)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, session, producer string) error {
		_, err := os.Stat(root)
		assertAbsentBeforeFence(t, err)
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, session, producer, BackgroundWorkDisposalIncarnation(ctx, session))
	})
	manager.SetBackgroundWorkProducerInstanceResolved(func(_, _, _, _ string, absent bool) {
		if absent {
			t.Error("guarded absence must not schedule an independent producer fence")
		}
	})
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	stop := func() error {
		return manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, attempt.Reason, attempt.Force)
	}

	require.ErrorContains(t, stop(), "workspace retained")
	assertReview15LocalAbsenceStillOwned(t, repo, row, artifact)
	require.Zero(t, fixture.engine.mutationCalls())
	retention.retained = false
	switch scenario {
	case "rotated incarnation":
		retention.beforeAllow = func(ctx context.Context) error {
			_, err := db.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = ? WHERE id = ?`, "successor", row.SessionID)
			return err
		}
	case "rotated row at readback":
		fixture.engine.mu.Lock()
		fixture.engine.beforeInspect = func() {
			current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
			if err == nil {
				current.Metadata["independent_owner_update"] = true
				err = repo.UpsertExecutorRunning(ctx, current)
			}
			if err != nil {
				t.Error(err)
			}
		}
		fixture.engine.mu.Unlock()
	}
	if scenario == "rotated incarnation" || scenario == "rotated row at readback" {
		require.ErrorIs(t, stop(), models.ErrExecutionRotated)
		assertReview15LocalAbsenceStillOwned(t, repo, row, artifact)
		require.Zero(t, fixture.engine.mutationCalls())
		return
	}
	requireRound16DockerCleanupRetry(t, repo, fixture, row, attempt, root, artifact, scenario == "removed by Stop", stop)
}

func requireRound16DockerCleanupRetry(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture,
	row *models.ExecutorRunning, attempt *executionTeardownAttempt, root, artifact string, removedByStop bool, stop func() error,
) {
	t.Helper()
	blockRound16DockerCleanup(t, root)
	require.ErrorIs(t, stop(), os.ErrPermission)
	assertReview15LocalAbsenceStillOwned(t, repo, row, artifact)
	_, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, attempt.Request, saved.Request)
	require.True(t, attempt.HardDeadline.Equal(saved.HardDeadline))
	require.Equal(t, attempt.PendingDockerOwner, saved.PendingDockerOwner)
	mutations := fixture.engine.mutationCalls()
	if removedByStop {
		require.Equal(t, 2, mutations, "the running target must be removed before file cleanup")
	} else {
		require.Zero(t, mutations)
	}
	require.NoError(t, os.Chmod(root, 0o700))
	require.NoError(t, stop())
	require.NoDirExists(t, root)
	require.Equal(t, mutations, fixture.engine.mutationCalls(), "the retry only performs filesystem cleanup and disposition")
	current, completed := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Equal(t, attempt.Request, completed.Request)
	require.True(t, completed.Disposed)
	producer, err := repo.GetBackgroundWorkProducer(t.Context(), row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.NotNil(t, producer)
}

func blockRound16DockerCleanup(t *testing.T, root string) {
	t.Helper()
	probe := filepath.Join(root, "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	require.NoError(t, os.Chmod(root, 0o500))
	t.Cleanup(func() {
		if err := os.Chmod(root, 0o700); err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	})
	err := os.Remove(probe)
	if err == nil {
		t.Skip("filesystem does not enforce directory write permissions")
	}
	require.ErrorIs(t, err, os.ErrPermission)
}
