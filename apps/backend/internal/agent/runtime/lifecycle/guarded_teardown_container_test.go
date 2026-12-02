package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/common/config"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

func TestTerminalContainerFallbackFencesProducerOnlyAfterExactStop(t *testing.T) {
	ctx := t.Context()
	request := types.TeardownRequest{AttemptID: "original-stop", ProducerID: "original-producer", Intent: types.TeardownTerminal}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/teardown" || r.Method != http.MethodGet {
			t.Errorf("fallback unexpectedly sent %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(types.TeardownInventory{
			ProducerID: request.ProducerID, GuardedDispose: true,
			TeardownAttempts: []types.TeardownResult{{TeardownRequest: request, State: types.TeardownClosing}},
		})
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Stop the exact stuck container"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	fixture.engine.allowRemoval = true
	fixture.engine.removalReply = http.StatusConflict
	docker := &DockerExecutor{docker: fixture.remoteSession.dockerClient, initialized: true, logger: newTestLogger()}
	manager, _ := newRuntimeSelectionManager(t, docker)
	manager.SetExecutorRunningWriter(repo)
	manager.closeStopCh() // drive retries explicitly
	execution := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", ContainerID: fixture.record("", "").ContainerID,
		RuntimeName: executor.NameDocker, Status: v1.AgentStatusRunning, agentctl: agentctl.NewClient(host, port, newTestLogger()),
	}
	execution.teardownAttempt.Store(&executionTeardownAttempt{
		Request: request, Reason: StopReasonSessionDeleted, Force: true, HardDeadline: time.Now().Add(-time.Second),
	})
	require.NoError(t, manager.executionStore.Add(execution))
	sessionForStop, err := repo.GetTaskSession(ctx, execution.SessionID)
	require.NoError(t, err)
	terminal := execution.teardownAttempt.Load()
	retained := *terminal
	retained.Request.Intent = types.TeardownRetained
	retained.Reason, retained.Force, retained.Confirmed = "", false, true
	execution.teardownAttempt.Store(&retained)
	require.ErrorIs(t, manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, sessionForStop),
		execution.ID, StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
	require.Zero(t, fixture.engine.mutationCalls(), "a retained stop cannot satisfy a deletion claim")
	execution.teardownAttempt.Store(terminal)
	require.NoError(t, manager.persistExecutorRunningResult(ctx, execution))
	var dead []string
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		dead = append(dead, producer)
		return nil
	}
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
	require.Empty(t, dead, "failed fallback cannot prove producer death")
	stillTracked, exists := manager.executionStore.Get(execution.ID)
	require.True(t, exists)
	require.Same(t, execution, stillTracked)
	fixture.engine.mu.Lock()
	fixture.engine.removalReply = 0
	fixture.engine.mu.Unlock()
	require.NoError(t, manager.StopAgentWithReason(ctx, execution.ID, StopReasonSessionDeleted, true))
	require.Equal(t, []string{request.ProducerID}, dead)
	require.Equal(t, 4, fixture.engine.mutationCalls())
	require.True(t, fixture.containerRemoved())
	stored, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(stored)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	require.True(t, attempt.Disposed)
	require.Equal(t, request, attempt.Request)
	session, err := repo.GetTaskSession(ctx, execution.SessionID)
	require.NoError(t, err)
	deletionCtx := WithSessionDeletionIdentity(ctx, session)
	require.NoError(t, manager.StopAgentWithReason(deletionCtx, execution.ID, StopReasonSessionDeleted, true),
		"deletion retry must resolve the exact durable disposal")
	require.Equal(t, 4, fixture.engine.mutationCalls(), "completed disposal must not stop the container again")
	stale := *session
	stale.QueueIncarnationID = "different-incarnation"
	require.ErrorIs(t, manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, &stale), execution.ID,
		StopReasonSessionDeleted, true), models.ErrExecutionRotated)
}

func TestRetainedDockerStopReleasesDurableResumeGateAfterRuntimeSucceeds(t *testing.T) {
	ctx := t.Context()
	request := types.TeardownRequest{AttemptID: "retained-stop", ProducerID: "producer", Intent: types.TeardownRetained}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/teardown" {
			t.Errorf("retained stop unexpectedly requested %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(types.TeardownInventory{
			ProducerID: request.ProducerID, GuardedDispose: true,
			TeardownAttempts: []types.TeardownResult{{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true, JournalIOStalled: true}},
		})
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Keep retained Docker owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	failure := errors.New("retained runtime cleanup failed")
	backend := &MockExecutor{name: executor.NameDocker, stopInstanceErr: failure}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.closeStopCh()
	manager.SetExecutorRunningWriter(repo)
	execution := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", ContainerID: "exact-container",
		RuntimeName: executor.NameDocker, Status: v1.AgentStatusRunning, agentctl: agentctl.NewClient(host, port, newTestLogger()),
	}
	execution.teardownAttempt.Store(&executionTeardownAttempt{Request: request, HardDeadline: time.Now().Add(-time.Second)})
	require.NoError(t, manager.executionStore.Add(execution))
	require.NoError(t, manager.persistExecutorRunningResult(ctx, execution))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, "", false), failure)
	require.ErrorIs(t, manager.ensureDurableExecutionSelectionCompatible(ctx, execution.SessionID, "", "", false), ErrExecutionTeardownClosing)
	backend.stopInstanceErr = nil
	require.NoError(t, manager.StopAgentWithReason(ctx, execution.ID, "", false))
	require.NoError(t, manager.ensureDurableExecutionSelectionCompatible(ctx, execution.SessionID, "", "", false))
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	require.Equal(t, models.ExecutorRunningStatusStopped, row.Status)
	require.Equal(t, execution.ContainerID, row.ContainerID)
	for _, stop := range backend.stopInstanceCalls {
		require.False(t, stop.AgentStopFailed || stop.verifyContainerTeardown, "retained stall does not authorize stopping the container")
	}
}

func TestUnreportedRetainedStopFencesUntilExactContainerFallback(t *testing.T) {
	t.Run("unreported", func(t *testing.T) { testUnreportedRetainedStop(t, false) })
	t.Run("replaced", func(t *testing.T) { testUnreportedRetainedStop(t, true) })
}

func testUnreportedRetainedStop(t *testing.T, replace bool) {
	t.Helper()
	ctx := t.Context()
	var replaced atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/teardown" || r.Method != http.MethodGet {
			t.Errorf("unreachable retained peer received %s %s", r.Method, r.URL.Path)
		}
		if replaced.Load() {
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{GuardedDispose: true, ProducerID: "replacement"})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Wait for retained stop evidence"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	backend := &MockExecutor{name: executor.NameDocker}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.closeStopCh()
	manager.SetExecutorRunningWriter(repo)
	execution := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", ContainerID: "exact-container",
		RuntimeName: executor.NameDocker, Status: v1.AgentStatusRunning, agentctl: agentctl.NewClient(host, port, newTestLogger()),
		metadata: map[string]interface{}{metadataAgentctlProducerID: "producer"},
	}
	require.NoError(t, manager.executionStore.Add(execution))
	require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, "", false), ErrExecutionTeardownClosing)
	require.Empty(t, backend.stopInstanceCalls)
	if replace {
		replaced.Store(true)
		require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, "", false), errTeardownPeerChanged)
		replaced.Store(false)
	}
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	require.NotNil(t, attempt, "an unavailable first probe still fences replacement and survives restart")
	require.Equal(t, types.TeardownRetained, attempt.Request.Intent)
	attempt.HardDeadline = time.Now().Add(-time.Second)
	require.NoError(t, manager.persistExecutionTeardown(ctx, execution, attempt))
	var producerDead string
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		producerDead = producer
		return nil
	}
	if replace {
		require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, "", false), ErrExecutionTeardownClosing)
		require.Empty(t, backend.stopInstanceCalls)
		require.Empty(t, producerDead, "a temporary inventory outage cannot conceal known replacement evidence")
		return
	}
	require.NoError(t, manager.StopAgentWithReason(ctx, execution.ID, "", false))
	require.Len(t, backend.stopInstanceCalls, 1)
	stop := backend.stopInstanceCalls[0]
	require.Equal(t, execution.ContainerID, stop.ContainerID)
	require.True(t, stop.AgentStopFailed && stop.verifyContainerTeardown)
	require.Empty(t, producerDead, "stop without Engine absence cannot fence the producer")
}

func TestScopedStandaloneStopRejectsStaleInventoryBeforeRuntimeContact(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Stop detached owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	manager, _ := newRuntimeSelectionManager(t, &MockExecutor{name: executor.NameStandalone})
	manager.SetExecutorRunningWriter(repo)
	execution := &AgentExecution{ID: "execution", TaskID: "task", SessionID: "session",
		RuntimeName: executor.NameStandalone, Status: v1.AgentStatusRunning}
	require.NoError(t, manager.persistExecutorRunningResult(ctx, execution))
	session, err := repo.GetTaskSession(ctx, execution.SessionID)
	require.NoError(t, err)
	stale, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	require.NotNil(t, stale)
	stale.UpdatedAt = stale.UpdatedAt.Add(-time.Second)
	require.ErrorIs(t, manager.stopPersistedStandaloneRecord(WithSessionDeletionIdentity(ctx, session),
		stale, StopReasonSessionDeleted, true, nil), models.ErrExecutionRotated)
}

func TestGuardedDockerFallbackWaitsForRemovalAlreadyInProgress(t *testing.T) {
	const exactID = "exact-container"
	var absent atomic.Bool
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+exactID+"/kill"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/"+exactID):
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"removal of container exact-container is already in progress"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+exactID+"/json"):
			if absent.Load() {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"No such container: exact-container"}`))
				return
			}
			_, _ = w.Write([]byte(`{"Id":"exact-container","State":{"Status":"removing"}}`))
		default:
			t.Errorf("daemon received unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(daemon.Close)
	logger := newTestLogger()
	cfg := config.DockerConfig{Host: "tcp://" + strings.TrimPrefix(daemon.URL, "http://"), APIVersion: "1.44"}
	runtime := NewDockerExecutor(cfg, "", logger)
	t.Cleanup(func() { _ = runtime.Close() })
	instance := &ExecutorInstance{ContainerID: exactID, AgentStopFailed: true, verifyContainerTeardown: true}
	require.ErrorIs(t, runtime.StopInstance(t.Context(), instance, true), ErrExecutionTeardownClosing)
	absent.Store(true)
	require.NoError(t, runtime.StopInstance(t.Context(), instance, true))
}
