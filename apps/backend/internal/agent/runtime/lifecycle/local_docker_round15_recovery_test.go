package lifecycle

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview15LocalSavedFallbackRechecksRestoredForward(t *testing.T) {
	for _, scenario := range []string{"running", "restored after startup", "exited"} {
		t.Run(scenario, func(t *testing.T) { testReview15LocalSavedFallback(t, scenario) })
	}
}

func testReview15LocalSavedFallback(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(config.producer)
	attempt.Confirmed, attempt.AgentStopFailed = true, true
	config.controlInventory.ChildGeneration = attempt.Request.ChildGeneration
	state := "running"
	if scenario == "exited" {
		state = "exited"
	}
	fixture := newRemoteDockerRecoveryFixture(t, state, config)
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	var available atomic.Bool
	available.Store(scenario != "restored after startup")
	var sealed, reaped atomic.Bool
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
	require.NoError(t, manager.Start(ctx))
	available.Store(true)
	if scenario != "exited" {
		require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
		require.True(t, sealed.Load() && reaped.Load(), "empty inventory is not a seal or a reap")
	} else {
		require.False(t, sealed.Load() || reaped.Load(), "exact exited readback is already stop-only proof")
	}
	checkRound10TrackedStop(t, repo, fixture, manager, row, "retained")
}

func checkReview15SavedFallbackRevoked(t *testing.T, repo *tasksqlite.Repository, sessionID string, attempt *executionTeardownAttempt) {
	t.Helper()
	row, err := repo.GetExecutorRunningBySessionID(t.Context(), sessionID)
	if err != nil {
		t.Error(err)
		return
	}
	saved, err := loadExecutionTeardown(row)
	if err != nil || saved == nil || saved.Confirmed || saved.AgentStopFailed ||
		saved.Request != attempt.Request || !saved.HardDeadline.Equal(attempt.HardDeadline) {
		t.Errorf("seal must use the revoked, exact saved claim: %+v, error: %v", saved, err)
	}
}

func setReview15DockerForward(t *testing.T, fixture *remoteDockerRecoveryFixture, config remoteDockerRecoveryInstance,
	available *atomic.Bool, stop func(*http.Request, types.TeardownRequest) types.TeardownResult,
) {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+config.requiredToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !available.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agent/teardown":
			inventory := config.controlInventory
			inventory.ProducerID, inventory.GuardedDispose = config.producer, true
			_ = json.NewEncoder(w).Encode(inventory)
		case r.Method == http.MethodPost && (r.URL.Path == "/api/v1/agent/teardown/stop" || r.URL.Path == "/api/v1/agent/teardown/seal"):
			var request types.TeardownRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(stop(r, request))
		default:
			t.Errorf("unexpected instance request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints)[41001] = uint16(server.Listener.Addr().(*net.TCPAddr).Port)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview15LocalAbsenceDeletionRetainsStartupVeto(t *testing.T) {
	for _, scenario := range []string{"existing attempt", "new attempt", "rotated claim"} {
		t.Run(scenario, func(t *testing.T) { testReview15LocalAbsenceDeletion(t, scenario) })
	}
}

func testReview15LocalAbsenceDeletion(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, db := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	if scenario == "new attempt" {
		delete(row.Metadata, executionTeardownMetadataKey)
		require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	}
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	backend, err := manager.executorRegistry.GetBackend(executor.NameDocker)
	require.NoError(t, err)
	runtime := backend.(*DockerExecutor)
	runtime.kandevHomeDir = t.TempDir()
	root := InstanceSessionRoot(runtime.kandevHomeDir, row.AgentExecutionID)
	artifact := filepath.Join(root, "journal", "fixture")
	require.NoError(t, os.MkdirAll(filepath.Dir(artifact), 0o700))
	require.NoError(t, os.WriteFile(artifact, []byte("captured state"), 0o600))
	require.NoError(t, fixture.remoteSession.dockerClient.RemoveContainer(ctx, row.ContainerID, true))

	store := &review15DockerRetention{Repository: repo, retained: true}
	manager.SetExecutorRunningWriter(store)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		_, err := os.Stat(root)
		assertAbsentBeforeFence(t, err)
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, "incarnation")
	})
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	deleteCtx := WithSessionDeletionIdentity(ctx, session)
	require.NoError(t, manager.Start(ctx))
	assertReview15LocalAbsenceStillOwned(t, repo, row, artifact)
	require.ErrorContains(t, manager.StopAgentWithReason(deleteCtx, row.AgentExecutionID, StopReasonSessionDeleted, true), "workspace retained")
	assertReview15LocalAbsenceStillOwned(t, repo, row, artifact)

	store.retained = false
	if scenario == "rotated claim" {
		store.beforeAllow = func(ctx context.Context) error {
			_, err := db.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = ? WHERE id = ?`, "successor", row.SessionID)
			return err
		}
	}
	err = manager.StopAgentWithReason(deleteCtx, row.AgentExecutionID, StopReasonSessionDeleted, true)
	if scenario == "rotated claim" {
		require.ErrorIs(t, err, models.ErrExecutionRotated)
		assertReview15LocalAbsenceStillOwned(t, repo, row, artifact)
	} else {
		require.NoError(t, err)
		require.NoDirExists(t, root)
		current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.True(t, saved.Disposed && saved.Confirmed)
		producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
		require.NoError(t, err)
		require.NotNil(t, producer)
	}
	require.Equal(t, 1, fixture.engine.mutationCalls(), "only the fixture's original removal is allowed")
}

func assertReview15LocalAbsenceStillOwned(t *testing.T, repo *tasksqlite.Repository, row *models.ExecutorRunning, artifact string) {
	t.Helper()
	require.FileExists(t, artifact)
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
	require.True(t, saved == nil || !saved.Disposed)
	producer, err := repo.GetBackgroundWorkProducer(t.Context(), row.SessionID, getMetadataString(row.Metadata, metadataAgentctlProducerID))
	require.NoError(t, err)
	require.Nil(t, producer)
}

type review15DockerRetention struct {
	*tasksqlite.Repository
	retained    bool
	beforeAllow func(context.Context) error
}

func (s *review15DockerRetention) HasRetainedWorkspaceResource(ctx context.Context, _ string, _ ...string) (bool, error) {
	if s.beforeAllow != nil {
		return false, s.beforeAllow(ctx)
	}
	return s.retained, nil
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview15LocalReapWithAuxiliaryErrorDoesNotNeedForwardForPlainStop(t *testing.T) {
	t.Run("local", func(t *testing.T) { testReview15DockerAuxiliaryReap(t, executor.NameDocker) })
	t.Run("remote", func(t *testing.T) { testReview15DockerAuxiliaryReap(t, executor.NameRemoteDocker) })
}

func testReview15DockerAuxiliaryReap(t *testing.T, runtime executor.Name) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(config.producer)
	config.controlInventory = review15AuxiliaryReapInventory(attempt)
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	row := round10RetainedRow(fixture, attempt)
	row.Runtime, row.Resumable, row.ResumeToken = runtime, true, "retained-native-session"
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	delete(fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints), 41001)
	var manager *Manager
	if runtime == executor.NameDocker {
		manager = localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	} else {
		manager = round10DockerManager(t, repo, fixture, row)
	}
	require.NoError(t, manager.Start(ctx))
	require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
	checkRound10TrackedStop(t, repo, fixture, manager, row, "running")
	requests := fixture.engine.requests()
	containerPath := "/v1.51/containers/" + row.ContainerID
	stop := slices.Index(requests, remoteDockerEngineRequest{method: http.MethodPost, path: containerPath + "/stop"})
	require.NotEqual(t, -1, stop)
	require.Contains(t, requests[stop+1:], remoteDockerEngineRequest{method: http.MethodGet, path: containerPath + "/json"})
	current, _ := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, row.ContainerID, current.ContainerID)
	require.True(t, current.Resumable)
	require.Equal(t, row.ResumeToken, current.ResumeToken)
	require.Empty(t, fixture.instance.snapshot(), "authenticated control receipt is sufficient for stop-only")
}

func review15AuxiliaryReapInventory(attempt *executionTeardownAttempt) types.TeardownInventory {
	return types.TeardownInventory{
		ChildGeneration: attempt.Request.ChildGeneration,
		TeardownAttempts: []types.TeardownResult{{
			InstanceID: "execution-1", TeardownRequest: attempt.Request,
			State: types.TeardownRetainedState, Reaped: true, CleanupError: "auxiliary cleanup failed",
		}},
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview15LocalAuxiliaryReapRequiresTerminalDrain(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(config.producer)
	attempt.Reason, attempt.Force = StopReasonSessionDeleted, true
	config.controlInventory = review15AuxiliaryReapInventory(attempt)
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	row := seedLocalDockerRetain(t, repo, fixture, attempt)
	manager := localDockerEvidenceManager(t, repo, fixture, row, MetadataKeyAuthTokenSecret, config.requiredToken)
	var available, drained atomic.Bool
	setReview15DockerForward(t, fixture, config, &available, func(r *http.Request, request types.TeardownRequest) types.TeardownResult {
		if r.URL.Path != "/api/v1/agent/teardown/stop" || request.Intent != types.TeardownDrainOnly ||
			request.AttemptID == attempt.Request.AttemptID || request.ProducerID != attempt.Request.ProducerID ||
			request.ChildGeneration != attempt.Request.ChildGeneration || fixture.engine.mutationCalls() != 0 {
			t.Errorf("expected a new exact terminal drain before any Engine mutation: %+v", request)
		}
		drained.Store(true)
		return types.TeardownResult{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true}
	})
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	deleteCtx := WithSessionDeletionIdentity(ctx, session)
	require.NoError(t, manager.Start(ctx))
	require.ErrorIs(t, manager.StopAgentWithReason(deleteCtx, row.AgentExecutionID, attempt.Reason, true), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fixture, row, attempt)

	available.Store(true)
	require.NoError(t, manager.StopAgentWithReason(deleteCtx, row.AgentExecutionID, attempt.Reason, true))
	require.True(t, drained.Load())
	require.True(t, fixture.containerRemoved())
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.True(t, saved.Disposed)
}
