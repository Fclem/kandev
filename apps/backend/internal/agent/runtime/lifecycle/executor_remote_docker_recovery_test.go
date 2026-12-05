package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/docker"
	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

func TestIsAgentctlAuthErrorClassifiesHealthUnauthorizedOnly(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "health unauthorized", err: errors.New("health check failed: 401"), want: true},
		{name: "status unauthorized", err: errors.New("request failed with status 401"), want: true},
		{name: "service unavailable", err: errors.New("health check failed: 503"), want: false},
		{name: "timeout", err: context.DeadlineExceeded, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, isAgentctlAuthError(test.err))
		})
	}
}

// @covers AC-EXECUTORS-REMOTE-DOCKER-001.12
func TestRemoteDockerRecoveryUsesPersistedAdoptedAgentctlInstanceID(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	fixture.backendExecutionID = "new-backend-execution"

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.recordWithIDs("new-backend-execution", "adopted-agentctl-instance", "saved-token", ""),
	})

	require.Len(t, instances, 1)
	require.Empty(t, outcomes)
	got := instances[0]
	require.Equal(t, "new-backend-execution", got.InstanceID, "the backend execution identity must stay fenced")
	require.Equal(t, "adopted-agentctl-instance", got.Metadata[MetadataKeyRemoteDockerAgentctlInstanceID])
	require.True(t, fixture.controlReadWasFor("adopted-agentctl-instance"),
		"recovery must look up the actual remote instance, not the backend execution ID")
	require.True(t, fixture.statusWasChecked())
	require.Equal(t, "adopted-agentctl-instance", fixture.instance.agentctlIDForPath("/api/v1/status"),
		"the instance client must send the actual agentctl identity")
	require.Zero(t, fixture.createInstanceCalls(), "recovery must not create another instance")
	require.Zero(t, fixture.engineMutationCalls(), "recovery must not mutate the retained container")
}

func (h *remoteDockerRecoveryHTTP) agentctlIDForPath(path string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.seen) - 1; i >= 0; i-- {
		if h.seen[i].path == path {
			return h.seen[i].agentctlID
		}
	}
	return ""
}

func TestRemoteDockerRecoveryAttachesOnlyTheRecordedLiveContainerAndInstance(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	exec := fixture.executor

	instances, err := exec.RecoverInstances(context.Background(), []*models.ExecutorRunning{
		fixture.record("saved-token", ""),
	})

	require.NoError(t, err)
	require.Len(t, instances, 1)
	got := instances[0]
	require.Equal(t, "execution-1", got.InstanceID)
	require.Equal(t, "session-1", got.SessionID)
	require.Equal(t, "task-1", got.TaskID)
	require.Equal(t, "container-preserved", got.ContainerID)
	require.True(t, got.CopilotNativeSessionEvents, "recovery must preserve the adopted subscription state")
	require.NotNil(t, got.Client)
	require.Equal(t, "saved-token", got.AuthToken)
	require.True(t, fixture.statusWasChecked())
	require.True(t, fixture.controlOnlyReadRecordedInstance())
	require.True(t, fixture.engineOnlyInspectedRecordedContainer(), "engine requests=%+v", fixture.engine.requests())
	require.True(t, fixture.connectContextHadDeadline, "remote recovery bounds the host connection attempt")
	require.Zero(t, fixture.createInstanceCalls(), "recovery must not create an agentctl instance")
	require.Zero(t, fixture.engineMutationCalls(), "recovery must not start or mutate the Docker container")
	status, err := got.Client.GetStatus(context.Background())
	require.NoError(t, err, "the authenticated client remains usable after the bounded attempt returns")
	require.True(t, status.IsAgentRunning())

	exec.mu.Lock()
	trackedSession := exec.sessions[got.InstanceID]
	exec.mu.Unlock()
	require.Same(t, fixture.remoteSession, trackedSession, "the successful SSH-side transport stays tracked")
	require.NotNil(t, got.DiscardRecovery)
	successor := &remoteDockerSession{}
	successorTarget := map[string]interface{}{MetadataKeySSHHost: "successor-host"}
	exec.mu.Lock()
	exec.sessions[got.InstanceID] = successor
	exec.targets[got.InstanceID] = successorTarget
	exec.mu.Unlock()
	got.DiscardRecovery()
	exec.mu.Lock()
	require.Same(t, successor, exec.sessions[got.InstanceID], "discard cannot remove a replacement session")
	require.Equal(t, successorTarget, exec.targets[got.InstanceID], "discard cannot remove a replacement target")
	exec.mu.Unlock()
	require.Nil(t, fixture.remoteSession.takeAgentctlClient(), "discard closes the old attempt's authenticated client")
}

func TestRemoteDockerRecoveryAttachesStoppedAgentctlForLifecycleSettlement(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{agentStatus: "stopped"})

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.record("saved-token", ""),
	})

	require.Len(t, instances, 1, "the lifecycle manager must authenticate and inspect stopped-agent evidence")
	require.Empty(t, outcomes)
	status, err := instances[0].Client.GetStatus(context.Background())
	require.NoError(t, err)
	require.Equal(t, "stopped", status.AgentStatus)
	require.True(t, fixture.statusWasChecked())
	require.Zero(t, fixture.createInstanceCalls(), "recovery must not create another agentctl instance")
	require.Zero(t, fixture.engineMutationCalls(), "recovery must not start or mutate the retained container")
}

func TestRemoteDockerRecoveryDoesNotStartStoppedContainer(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "exited", remoteDockerRecoveryInstance{})

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.record("saved-token", ""),
	})
	require.Empty(t, instances)
	require.Equal(t, RecoveryOutcomeRecordedResourceStopped, outcomes["session-1"])
	require.True(t, fixture.engineOnlyInspectedRecordedContainer())
	require.Empty(t, fixture.controlRequests(), "a stopped container must not be started to inspect agentctl")
	require.Zero(t, fixture.engineMutationCalls(), "startup must preserve, not restart, the stopped container")
}

func TestRemoteDockerRecoveryKeepsAmbiguousContainerStatesGuarded(t *testing.T) {
	for _, state := range []string{"created", "paused", "restarting", "removing", "dead", "unknown"} {
		t.Run(state, func(t *testing.T) {
			fixture := newRemoteDockerRecoveryFixture(t, state, remoteDockerRecoveryInstance{})

			instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
				fixture.record("saved-token", ""),
			})

			require.Empty(t, instances)
			require.Equal(t, RecoveryOutcomeUnknown, outcomes["session-1"])
			require.True(t, fixture.engineOnlyInspectedRecordedContainer())
			require.Empty(t, fixture.controlRequests(), "ambiguous container state cannot authenticate a stopped association")
			require.Zero(t, fixture.engineMutationCalls(), "recovery must not mutate an ambiguously stopped container")
		})
	}
}

func TestRemoteDockerRecoveryDoesNotRecreateMissingAgentctlInstance(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{missing: true})

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.record("saved-token", ""),
	})
	require.Empty(t, instances)
	require.Equal(t, RecoveryOutcomeNoMatchingInstance, outcomes["session-1"])
	require.True(t, fixture.controlReadWasFor("execution-1"))
	require.Zero(t, fixture.createInstanceCalls(), "a missing instance must not be recreated")
	require.Zero(t, fixture.engineMutationCalls(), "a missing agentctl instance must not mutate its container")
}

func TestRemoteDockerRecoveryAuthFailureWithoutNonceStaysUnknown(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{requiredToken: "rotated-token"})

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.record("stale-token", ""),
	})
	require.Empty(t, instances)
	require.Equal(t, RecoveryOutcomeUnknown, outcomes["session-1"])
	require.True(t, fixture.controlReadWasFor("execution-1"))
	require.Zero(t, fixture.handshakeCalls(), "without the saved nonce the adapter cannot refresh auth")
	require.Zero(t, fixture.createInstanceCalls(), "auth failure must never fall through to instance creation")
	require.Zero(t, fixture.engineMutationCalls())
	require.Empty(t, fixture.executor.sessions, "failed recovery must close its temporary host transport")
}

func TestRemoteDockerRecoveryRefreshesAuthOnSameSavedInstance(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{requiredToken: "rotated-token"})
	fixture.nonce = "saved-bootstrap-nonce"

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.record("stale-token", fixture.nonce),
	})
	require.Len(t, instances, 1)
	require.Empty(t, outcomes)
	require.Equal(t, "rotated-token", instances[0].AuthToken)
	require.Equal(t, "execution-1", instances[0].InstanceID)
	require.Equal(t, "container-preserved", instances[0].ContainerID)
	require.Equal(t, 1, fixture.handshakeCalls(), "control requests=%+v instance requests=%+v",
		fixture.control.snapshot(), fixture.instance.snapshot())
	require.True(t, fixture.handshakeUsedNonce(fixture.nonce))
	require.True(t, fixture.controlReadWasFor("execution-1"))
	require.True(t, fixture.statusWasChecked())
	require.Zero(t, fixture.createInstanceCalls(), "credential refresh may only reattach the exact recorded instance")
	require.Zero(t, fixture.engineMutationCalls())
}

func TestRemoteDockerRecoveryRejectsChangedInstancePortDuringAuthRefresh(t *testing.T) {
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{
		instanceRequiredToken: "rotated-token",
		refreshedPort:         41002,
	})
	fixture.nonce = "saved-bootstrap-nonce"

	instances, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{
		fixture.record("stale-token", fixture.nonce),
	})

	require.Empty(t, instances)
	require.Equal(t, RecoveryOutcomeUnknown, outcomes["session-1"])
	require.Equal(t, 1, fixture.handshakeCalls(), "control requests=%+v instance requests=%+v",
		fixture.control.snapshot(), fixture.instance.snapshot())
	require.True(t, fixture.handshakeUsedNonce(fixture.nonce))
	require.False(t, fixture.statusWasChecked(), "a changed controller port cannot reuse the stale endpoint")
	require.Zero(t, fixture.createInstanceCalls())
	require.Zero(t, fixture.engineMutationCalls())
	require.Empty(t, fixture.executor.sessions)
}

func recoverRemoteDockerCandidates(
	t *testing.T,
	exec *RemoteDockerExecutor,
	records []*models.ExecutorRunning,
) ([]*ExecutorInstance, map[string]RecoveryCandidateOutcome) {
	t.Helper()
	recovery, ok := any(exec).(DetailedRecoveryBackend)
	require.True(t, ok, "remote Docker recovery must preserve per-candidate uncertainty")
	instances, outcomes, err := recovery.RecoverInstancesDetailed(context.Background(), records)
	require.NoError(t, err)
	return instances, outcomes
}

func TestRemoteDockerRecoversExactTeardownWithoutStatus(t *testing.T) {
	for _, tc := range []struct {
		name, producer string
		unreported     bool
	}{
		{name: "original", producer: "original"},
		{name: "replacement", producer: "replacement"},
		{name: "unreachable instance", producer: "original", unreported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := executionTeardownAttempt{
				Request: types.TeardownRequest{AttemptID: "pending", ProducerID: "original", Intent: types.TeardownTerminal},
				Reason:  StopReasonSessionDeleted, Force: true, HardDeadline: time.Now().Add(time.Minute),
			}
			fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{
				closing: &attempt, producer: tc.producer, unreported: tc.unreported,
			})
			record := fixture.record("saved", "")
			record.Metadata[executionTeardownMetadataKey] = attempt
			record.Metadata[metadataAgentctlProducerID] = attempt.Request.ProducerID
			ctx := t.Context()
			repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
			require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: record.TaskID, Title: "Recover exact closing owner"}))
			require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: record.SessionID, TaskID: record.TaskID}))
			record.Status = models.ExecutorRunningStatusStopped
			require.NoError(t, repo.UpsertExecutorRunning(ctx, record))
			record, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
			require.NoError(t, err)
			record.TransientAuthToken = "saved"
			instances, outcomes, err := fixture.executor.RecoverInstancesDetailed(t.Context(), []*models.ExecutorRunning{record})
			require.NoError(t, err)
			for _, req := range fixture.instance.snapshot() {
				require.Equal(t, "/api/v1/agent/teardown", req.path, "closing owners cannot enter normal status recovery")
			}
			if tc.producer != attempt.Request.ProducerID {
				require.Empty(t, instances)
				require.Equal(t, RecoveryOutcomeUnknown, outcomes[record.SessionID])
				return
			}
			require.Len(t, instances, 1)
			t.Cleanup(instances[0].DiscardRecovery)
			stored, err := loadExecutionTeardown(&models.ExecutorRunning{Metadata: instances[0].Metadata})
			require.NoError(t, err)
			require.Equal(t, attempt.Request, stored.Request)
			require.True(t, attempt.HardDeadline.Equal(stored.HardDeadline))

			manager, _ := newRuntimeSelectionManager(t, fixture.executor)
			t.Cleanup(func() {
				manager.closeStopCh()
				manager.wg.Wait()
			})
			manager.SetExecutorRunningWriter(repo)
			inventory, err := manager.ListLiveRemoteExecutorsRunning(ctx)
			require.NoError(t, err)
			require.Len(t, inventory, 1, "the terminal-at-rest row still owns an unresolved attempt")
			record = inventory[0]
			task08SetSnapshots(manager, []*models.ExecutorRunning{record})
			entry := manager.queueRemoteRecovery(record, task08RemoteSnapshot(record))
			require.NoError(t, manager.processRecoveredRemoteInstance(ctx, entry, instances[0]))
			execution, exists := manager.executionStore.Get(record.AgentExecutionID)
			require.True(t, exists)
			require.Equal(t, attempt.Request, execution.teardownAttempt.Load().Request)
			require.False(t, execution.isSessionInitialized(), "recovery is teardown-only")
			require.ErrorIs(t, manager.ensureDurableExecutionSelectionCompatible(ctx, record.SessionID, "", "", false), ErrExecutionTeardownClosing)
		})
	}
}

func TestLocalDockerRecoversExactTeardownWithoutStartingContainer(t *testing.T) {
	t.Run("closing", func(t *testing.T) { testLocalDockerTeardownRecovery(t, false, false) })
	t.Run("already removed", func(t *testing.T) { testLocalDockerTeardownRecovery(t, true, false) })
	t.Run("control listener down", func(t *testing.T) { testLocalDockerTeardownRecovery(t, false, true) })
	t.Run("control listener down before deadline", func(t *testing.T) {
		testLocalDockerTeardownRecoveryAt(t, false, true, time.Now().Add(2*time.Second))
	})
}

func testLocalDockerTeardownRecovery(t *testing.T, removed, controlDown bool) {
	t.Helper()
	testLocalDockerTeardownRecoveryAt(t, removed, controlDown, time.Now().Add(-time.Second))
}

func testLocalDockerTeardownRecoveryAt(t *testing.T, removed, controlDown bool, hardDeadline time.Time) {
	t.Helper()
	attempt := executionTeardownAttempt{
		Request: types.TeardownRequest{AttemptID: "pending", ProducerID: "producer", Intent: types.TeardownTerminal},
		Reason:  StopReasonSessionDeleted, Force: true, HardDeadline: time.Now().Add(time.Minute),
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{closing: &attempt, producer: "producer"})
	if controlDown {
		attempt.HardDeadline = hardDeadline
		fixture.control.server.Close()
	}
	fixture.engine.mu.Lock()
	fixture.engine.removed = removed
	fixture.engine.allowRemoval = controlDown
	fixture.engine.mu.Unlock()
	runtime := &DockerExecutor{
		docker: fixture.remoteSession.dockerClient, endpoints: fixture.remoteSession.endpoints,
		initialized: true, logger: newTestLogger(),
	}
	record := fixture.record("saved", "")
	record.Runtime = executor.NameDocker
	record.Metadata[executionTeardownMetadataKey] = attempt
	record.Metadata[metadataAgentctlProducerID] = attempt.Request.ProducerID
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: record.TaskID, Title: "Restore Docker teardown before admission"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: record.SessionID, TaskID: record.TaskID}))
	store := newInMemorySecretStore()
	secret := &secrets.SecretWithValue{Value: "saved"}
	require.NoError(t, store.Create(ctx, secret))
	record.Metadata[MetadataKeyAuthTokenSecret] = secret.ID
	record.Status = models.ExecutorRunningStatusRunning
	require.NoError(t, repo.UpsertExecutorRunning(ctx, record))
	manager, _ := newRuntimeSelectionManager(t, runtime)
	t.Cleanup(func() {
		manager.closeStopCh()
		manager.wg.Wait()
	})
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(store)
	disposed := make(chan string, 1)
	manager.SetBackgroundWorkProducerDisposed(func(_ context.Context, _, producer string) error {
		disposed <- producer
		return nil
	})
	require.NoError(t, manager.StartDeferredRemoteRecovery(ctx))
	if controlDown {
		if time.Now().Before(attempt.HardDeadline) {
			require.Zero(t, fixture.engine.mutationCalls(), "startup cannot advance the saved hard deadline")
		}
		require.Eventually(t, func() bool {
			row, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
			if err != nil {
				return false
			}
			done, _ := hasPersistedDeletionDisposal(row, "incarnation")
			return done
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, attempt.Request.ProducerID, <-disposed)
		require.Greater(t, fixture.engine.mutationCalls(), 0)
		require.Empty(t, fixture.instance.snapshot())
		return
	}
	recovered, exists := manager.executionStore.Get(record.AgentExecutionID)
	if removed {
		require.False(t, exists)
		require.Equal(t, attempt.Request.ProducerID, <-disposed)
		row, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
		require.NoError(t, err)
		done, err := hasPersistedDeletionDisposal(row, "incarnation")
		require.NoError(t, err)
		require.True(t, done)
		require.Zero(t, fixture.engine.mutationCalls())
		require.Empty(t, fixture.instance.snapshot())
		return
	}
	require.True(t, exists)
	require.Equal(t, record.ContainerID, recovered.ContainerID)
	require.Equal(t, attempt.Request, recovered.teardownAttempt.Load().Request)
	require.False(t, recovered.isSessionInitialized())
	require.ErrorIs(t, manager.ensureDurableExecutionSelectionCompatible(ctx, record.SessionID, "", "", false), ErrExecutionTeardownClosing)
	require.Zero(t, fixture.engine.mutationCalls())
	for _, req := range fixture.instance.snapshot() {
		require.Equal(t, "/api/v1/agent/teardown", req.path)
	}
}

func TestDetachedDockerDeletionRequiresExactTerminalDisposition(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		t.Run(string(name), func(t *testing.T) {
			testDetachedDockerDeletion(t, name, "")
		})
	}
	t.Run("remote_docker_rotated_attempt", func(t *testing.T) {
		testDetachedDockerDeletion(t, executor.NameRemoteDocker, "readback")
	})
	t.Run("remote_docker_rotated_at_storage", func(t *testing.T) {
		testDetachedDockerDeletion(t, executor.NameRemoteDocker, "storage")
	})
}

func testDetachedDockerDeletion(t *testing.T, name executor.Name, rotate string) {
	ctx := t.Context()
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{producer: "producer", allowTerminalStop: true})
	fixture.engine.mu.Lock()
	fixture.engine.allowRemoval = true
	fixture.engine.mu.Unlock()
	var backend ExecutorBackend = fixture.executor
	if name == executor.NameDocker {
		backend = &DockerExecutor{
			docker: fixture.remoteSession.dockerClient, endpoints: fixture.remoteSession.endpoints,
			initialized: true, logger: newTestLogger(),
		}
	}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.closeStopCh() // Drive all continuations explicitly.
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	record := fixture.record("saved", "")
	record.Runtime, record.Status = name, models.ExecutorRunningStatusStopped
	record.Metadata[metadataAgentctlProducerID] = "producer"
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: record.TaskID, Title: "Delete detached Docker owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: record.SessionID, TaskID: record.TaskID}))
	store := newInMemorySecretStore()
	secret := &secrets.SecretWithValue{Value: "saved"}
	require.NoError(t, store.Create(ctx, secret))
	record.Metadata[MetadataKeyAuthTokenSecret] = secret.ID
	require.NoError(t, repo.UpsertExecutorRunning(ctx, record))
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(store)
	var dead []string
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		dead = append(dead, producer)
		return nil
	}
	manager.SetBackgroundWorkProducerFenced(func(sessionID, producer string) {
		t.Helper()
		committed, receipt := readRound9DockerAttempt(t, repo, sessionID)
		require.Equal(t, models.ExecutorRunningStatusStopped, committed.Status)
		require.True(t, receipt.Disposed)
		fence, err := repo.GetBackgroundWorkProducer(ctx, sessionID, producer)
		require.NoError(t, err)
		require.NotNil(t, fence)
		dead = append(dead, producer)
	})
	session, err := repo.GetTaskSession(ctx, record.SessionID)
	require.NoError(t, err)
	deleteCtx := WithSessionDeletionIdentity(ctx, session)
	switch rotate {
	case "readback":
		rotateDetachedDockerAttemptAtReadback(t, fixture, repo, record.SessionID)
	case "storage":
		manager.SetExecutorRunningWriter(rotateDockerDisposalAtStorage{Repository: repo, t: t})
	}
	stopErr := manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true)
	if rotate != "" {
		require.ErrorIs(t, stopErr, models.ErrExecutionRotated)
		require.Empty(t, dead, "a rotated attempt must not inherit the previous Engine readback")
		_, successor := readRound9DockerAttempt(t, repo, record.SessionID)
		require.Equal(t, "successor-attempt", successor.Request.AttemptID)
		require.False(t, successor.Disposed)
		fence, err := repo.GetBackgroundWorkProducer(ctx, record.SessionID, "producer")
		require.NoError(t, err)
		require.Nil(t, fence)
		return
	}
	require.NoError(t, stopErr)
	require.Equal(t, []string{"producer"}, dead)
	removed := fixture.engine.mutationCalls()
	require.Greater(t, removed, 0, "disposition must reach the exact container")
	for _, req := range fixture.instance.snapshot() {
		require.NotEqual(t, "/api/v1/status", req.path)
		require.NotEqual(t, "/api/v1/stop", req.path)
	}
	stopped, receipt := readRound9DockerAttempt(t, repo, record.SessionID)
	require.Equal(t, models.ExecutorRunningStatusStopped, stopped.Status)
	require.Equal(t, record.ContainerID, stopped.ContainerID)
	require.Equal(t, session.QueueIncarnationID, receipt.ControlIncarnationID)
	require.True(t, receipt.Confirmed && receipt.Disposed)
	restarted, _ := newRuntimeSelectionManager(t)
	restarted.SetExecutorRunningWriter(repo)
	requests := fixture.engine.requests()
	require.NoError(t, restarted.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
	require.Equal(t, requests, fixture.engine.requests(), "the exact receipt must suffice without contacting Docker")
}

type rotateDockerDisposalAtStorage struct {
	*tasksqlite.Repository
	t *testing.T
}

func (r rotateDockerDisposalAtStorage) CompleteDockerDisposalForIncarnationIfCurrent(ctx context.Context, row *models.ExecutorRunning, incarnation, producer string) error {
	r.t.Helper()
	rotateDetachedDockerAttempt(r.t, r.Repository, row.SessionID)
	return r.Repository.CompleteDockerDisposalForIncarnationIfCurrent(ctx, row, incarnation, producer)
}

func rotateDetachedDockerAttemptAtReadback(t *testing.T, fixture *remoteDockerRecoveryFixture, repo *tasksqlite.Repository, sessionID string) {
	t.Helper()
	var once sync.Once
	fixture.engine.mu.Lock()
	defer fixture.engine.mu.Unlock()
	fixture.engine.beforeInspect = func() {
		if !fixture.containerRemoved() {
			return
		}
		once.Do(func() { rotateDetachedDockerAttempt(t, repo, sessionID) })
	}
}

func rotateDetachedDockerAttempt(t *testing.T, repo *tasksqlite.Repository, sessionID string) {
	t.Helper()
	ctx := t.Context()
	current, err := repo.GetExecutorRunningBySessionID(ctx, sessionID)
	if err != nil {
		t.Error(err)
		return
	}
	attempt, err := loadExecutionTeardown(current)
	if err != nil || attempt == nil {
		t.Errorf("no attempt to rotate: %v", err)
		return
	}
	attempt.Request.AttemptID = "successor-attempt"
	current.Metadata[executionTeardownMetadataKey] = attempt
	if err := repo.UpsertExecutorRunning(ctx, current); err != nil {
		t.Error(err)
	}
}

type remoteDockerRecoveryInstance struct {
	missing               bool
	agentStatus           string
	requiredToken         string
	instanceRequiredToken string
	refreshedPort         int
	wrongOwner            bool
	closing               *executionTeardownAttempt
	producer              string
	allowTerminalStop     bool
	queueIncarnation      string
	journalIOStalled      bool
	beforeInventoryReply  func()
	unreported            bool
	association           *agentctl.AgentSessionAssociation
	delivery              *agentctl.DeliveryStatus
	loseGuardedStopReply  bool
	recoveryUpdatesStream bool
	controlInventory      types.TeardownInventory
}

type remoteDockerRecoveryFixture struct {
	executor                  *RemoteDockerExecutor
	remoteSession             *remoteDockerSession
	engine                    *remoteDockerRecoveryEngine
	control                   *remoteDockerRecoveryHTTP
	instance                  *remoteDockerRecoveryHTTP
	nonce                     string
	containerState            string
	backendExecutionID        string
	connectContextHadDeadline bool
}

func newRemoteDockerRecoveryFixture(
	t *testing.T,
	containerState string,
	instance remoteDockerRecoveryInstance,
) *remoteDockerRecoveryFixture {
	t.Helper()
	fixture := &remoteDockerRecoveryFixture{containerState: containerState, backendExecutionID: "execution-1"}
	fixture.control = newRemoteDockerRecoveryHTTP(t, true, instance)
	fixture.instance = newRemoteDockerRecoveryHTTP(t, false, instance)
	controlPort := fixture.control.port(t)
	instancePort := fixture.instance.port(t)
	fixture.engine = newRemoteDockerRecoveryEngine(t, containerState)
	dockerClient, err := docker.NewRemoteClient(docker.RemoteTransport{
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", fixture.engine.address())
		},
	}, dialerTestLogger(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dockerClient.Close() })

	fixture.executor = NewRemoteDockerExecutor(dialerTestLogger(t))
	fixture.remoteSession = &remoteDockerSession{
		dockerClient: dockerClient,
		endpoints: remoteDockerRecoveryEndpoints{
			AgentCtlPort: controlPort,
			41001:        instancePort,
			41002:        instancePort,
		},
	}
	fixture.executor.connect = func(ctx context.Context, req *ExecutorCreateRequest) (*remoteDockerSession, error) {
		_, fixture.connectContextHadDeadline = ctx.Deadline()
		if req.InstanceID != fixture.backendExecutionID || req.SessionID != "session-1" || req.TaskID != "task-1" {
			return nil, fmt.Errorf("unexpected saved identity in recovery request: %#v", req)
		}
		return fixture.remoteSession, nil
	}
	fixture.executor.watchTransport = func(string, *remoteDockerSession) {}
	fixture.executor.reconnect = func(context.Context, *remoteDockerSession, *ExecutorCreateRequest) (*ExecutorInstance, error) {
		t.Fatal("startup recovery called the resume reconnect path")
		return nil, nil
	}
	fixture.executor.launch = func(context.Context, *remoteDockerSession, *ExecutorCreateRequest) (*ExecutorInstance, error) {
		t.Fatal("startup recovery attempted to launch a container")
		return nil, nil
	}
	t.Cleanup(func() { _ = fixture.executor.Close() })
	return fixture
}

func (f *remoteDockerRecoveryFixture) record(token, nonce string) *models.ExecutorRunning {
	return f.recordWithIDs(f.backendExecutionID, "", token, nonce)
}

func (f *remoteDockerRecoveryFixture) recordWithIDs(
	agentExecutionID, agentctlInstanceID, token, nonce string,
) *models.ExecutorRunning {
	metadata := map[string]interface{}{
		MetadataKeySSHHost:            "build-box",
		MetadataKeySSHHostFingerprint: "SHA256:pinned",
		MetadataKeyContainerID:        "container-preserved",
	}
	if agentctlInstanceID != "" {
		metadata[MetadataKeyRemoteDockerAgentctlInstanceID] = agentctlInstanceID
	}
	return &models.ExecutorRunning{
		ID: "inventory-row", AgentExecutionID: agentExecutionID, SessionID: "session-1", TaskID: "task-1",
		Runtime: agentruntime.RuntimeRemoteDocker, ContainerID: "container-preserved",
		TransientAuthToken: token, TransientBootstrapNonce: nonce,
		Metadata: metadata,
	}
}

type remoteDockerRecoveryEndpoints map[int]uint16

func (e remoteDockerRecoveryEndpoints) Resolve(
	_ context.Context, _ string, containerPort int, _ string,
) (string, int, error) {
	port := e[containerPort]
	if port == 0 {
		return "", 0, fmt.Errorf("no test endpoint for container port %d", containerPort)
	}
	return "127.0.0.1", int(port), nil
}

func (remoteDockerRecoveryEndpoints) Close() error { return nil }

type remoteDockerRecoveryEngine struct {
	server        *httptest.Server
	mu            sync.Mutex
	seen          []remoteDockerEngineRequest
	allowRemoval  bool
	removalReply  int
	removed       bool
	allowCreate   bool
	beforeInspect func()
	legacyMount   string
}

type remoteDockerEngineRequest struct {
	method string
	path   string
}

func newRemoteDockerRecoveryEngine(t *testing.T, state string) *remoteDockerRecoveryEngine {
	t.Helper()
	engine := &remoteDockerRecoveryEngine{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, request *http.Request) {
		engine.mu.Lock()
		engine.seen = append(engine.seen, remoteDockerEngineRequest{method: request.Method, path: request.URL.Path})
		path := request.URL.Path
		allowRemoval, removed := engine.allowRemoval, engine.removed
		beforeInspect := engine.beforeInspect
		legacyMount := engine.legacyMount
		allowCreate := engine.allowCreate
		containerState := state
		if allowRemoval && request.Method == http.MethodPost && strings.HasSuffix(path, "/containers/container-preserved/stop") {
			state = "exited"
			engine.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if engine.removalReply != 0 && request.Method == http.MethodDelete && strings.HasSuffix(path, "/containers/container-preserved") {
			status := engine.removalReply
			engine.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"removal of container container-preserved is already in progress"}`))
			return
		}
		if allowRemoval && request.Method == http.MethodDelete && strings.HasSuffix(path, "/containers/container-preserved") {
			engine.removed = true
			engine.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		engine.mu.Unlock()
		if allowRemoval && request.Method == http.MethodPost && strings.HasSuffix(path, "/containers/container-preserved/kill") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if allowCreate && path == "/v1.51/containers/create" && request.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Id":"container-preserved"}`))
			return
		}
		if allowCreate && strings.HasSuffix(path, "/containers/container-preserved/start") && request.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if allowCreate && strings.HasSuffix(path, "/networks/bridge") && request.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Name":"bridge","Driver":"bridge"}`))
			return
		}
		w.Header().Set("Api-Version", "1.51")
		w.Header().Set("Ostype", "linux")
		if request.Method == http.MethodHead && strings.HasSuffix(request.URL.Path, "/_ping") {
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.HasSuffix(request.URL.Path, "/version") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ApiVersion":"1.51","Arch":"amd64"}`))
			return
		}
		if beforeInspect != nil && request.Method == http.MethodGet && strings.HasSuffix(path, "/containers/container-preserved/json") {
			beforeInspect()
		}
		if !removed && strings.HasSuffix(request.URL.Path, "/containers/container-preserved/json") && request.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"Id": "container-preserved", "Name": "/kandev-preserved",
				"Config": map[string]interface{}{"Image": "example.test/agent:latest"},
				"State":  map[string]interface{}{"Status": containerState},
				"Mounts": []map[string]string{{"Type": "bind", "Source": legacyMount}},
			})
			return
		}
		http.NotFound(w, request)
	})
	engine.server = httptest.NewServer(mux)
	t.Cleanup(engine.server.Close)
	return engine
}

func (e *remoteDockerRecoveryEngine) address() string {
	return strings.TrimPrefix(e.server.URL, "http://")
}

func (e *remoteDockerRecoveryEngine) mutationCalls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	count := 0
	for _, request := range e.seen {
		if request.method != http.MethodGet && !isDockerEnginePing(request) {
			count++
		}
	}
	return count
}

type remoteDockerRecoveryHTTP struct {
	server           *httptest.Server
	mu               sync.Mutex
	seen             []remoteDockerHTTPRequest
	control          bool
	config           remoteDockerRecoveryInstance
	nonce            string
	legacyDeleted    bool
	forgetOnDelete   bool
	loseDeleteReply  bool
	dropBeforeDelete bool
	otherLiveOwner   bool
	guardedReceipt   *types.TeardownResult
}

type remoteDockerHTTPRequest struct {
	method     string
	path       string
	token      string
	nonce      string
	agentctlID string
}

func newRemoteDockerRecoveryHTTP(
	t *testing.T,
	control bool,
	config remoteDockerRecoveryInstance,
) *remoteDockerRecoveryHTTP {
	t.Helper()
	httpFixture := &remoteDockerRecoveryHTTP{control: control, config: config}
	mux := http.NewServeMux()
	mux.HandleFunc("/", httpFixture.serve)
	httpFixture.server = httptest.NewServer(mux)
	t.Cleanup(httpFixture.server.Close)
	return httpFixture
}

func (h *remoteDockerRecoveryHTTP) serve(w http.ResponseWriter, request *http.Request) {
	seen, refreshed := h.recordRequest(request)
	if h.serveHealth(w, request, seen) {
		return
	}
	if h.control && h.serveControl(w, request, seen, refreshed) {
		return
	}
	if !h.control && h.serveInstance(w, request, seen) {
		return
	}
	http.NotFound(w, request)
}

func (h *remoteDockerRecoveryHTTP) recordRequest(request *http.Request) (remoteDockerHTTPRequest, bool) {
	seen := remoteDockerHTTPRequest{
		method: request.Method, path: request.URL.Path,
		token:      strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer "),
		agentctlID: request.Header.Get("X-Instance-ID"),
	}
	if request.URL.Path == "/auth/handshake" && request.Method == http.MethodPost {
		var body map[string]string
		_ = json.NewDecoder(request.Body).Decode(&body)
		seen.nonce = body["nonce"]
	}
	h.mu.Lock()
	h.seen = append(h.seen, seen)
	if h.control && request.URL.Path == "/auth/handshake" && request.Method == http.MethodPost {
		h.nonce = seen.nonce
	}
	refreshed := h.nonce != ""
	h.mu.Unlock()
	return seen, refreshed
}

func (h *remoteDockerRecoveryHTTP) serveHealth(
	w http.ResponseWriter,
	request *http.Request,
	seen remoteDockerHTTPRequest,
) bool {
	if request.URL.Path != "/health" || request.Method != http.MethodGet {
		return false
	}
	if !h.control && !h.authorizedInstanceRequest(w, seen) {
		return true
	}
	w.WriteHeader(http.StatusOK)
	return true
}

func (h *remoteDockerRecoveryHTTP) serveControl(
	w http.ResponseWriter,
	request *http.Request,
	seen remoteDockerHTTPRequest,
	refreshed bool,
) bool {
	if request.Method == http.MethodPost && request.URL.Path == "/auth/handshake" {
		if seen.nonce == "" {
			http.Error(w, `{"error":"nonce required"}`, http.StatusUnauthorized)
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "rotated-token"})
		return true
	}
	if request.Method == http.MethodGet && request.URL.Path == "/api/v1/instances" {
		h.serveLegacyInventory(w)
		return true
	}
	if request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/api/v1/instances/") {
		h.serveControlInstance(w, request, seen, refreshed)
		return true
	}
	if request.Method == http.MethodDelete && strings.HasPrefix(request.URL.Path, "/api/v1/instances/") {
		h.mu.Lock()
		if !h.dropBeforeDelete {
			h.legacyDeleted = true
		}
		lost := h.dropBeforeDelete || h.loseDeleteReply
		h.mu.Unlock()
		if lost {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return true
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if request.Method == http.MethodPost && request.URL.Path == "/api/v1/instances" {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(agentctl.CreateInstanceResponse{
			ID: "execution-1", Port: 41001, ProducerID: h.config.producer, GuardedDispose: h.config.producer != "",
		})
		return true
	}
	return false
}

func (h *remoteDockerRecoveryHTTP) serveLegacyInventory(w http.ResponseWriter) {
	h.mu.Lock()
	missing := h.config.missing || (h.forgetOnDelete && h.legacyDeleted)
	other := h.otherLiveOwner
	h.mu.Unlock()
	instances := []*agentctl.InstanceInfo{}
	if !missing {
		instances = append(instances, &agentctl.InstanceInfo{ID: "execution-1", TaskID: "task-1", SessionID: "session-1", Port: 41001})
	}
	if other {
		instances = append(instances, &agentctl.InstanceInfo{ID: "replacement", TaskID: "other-task", SessionID: "other-session", Port: 41002})
	}
	_ = json.NewEncoder(w).Encode(instances)
}

func (h *remoteDockerRecoveryHTTP) serveControlInstance(
	w http.ResponseWriter,
	request *http.Request,
	seen remoteDockerHTTPRequest,
	refreshed bool,
) {
	if h.config.requiredToken != "" && seen.token != h.config.requiredToken {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	h.mu.Lock()
	missing := h.config.missing || (h.forgetOnDelete && h.legacyDeleted)
	h.mu.Unlock()
	if missing {
		http.NotFound(w, request)
		return
	}
	id := strings.TrimPrefix(request.URL.Path, "/api/v1/instances/")
	ownerSession, ownerTask := "session-1", "task-1"
	if h.config.wrongOwner {
		ownerSession = "another-session"
	}
	port := 41001
	if refreshed && h.config.refreshedPort > 0 {
		port = h.config.refreshedPort
	}
	if h.config.beforeInventoryReply != nil {
		h.config.beforeInventoryReply()
	}
	_ = json.NewEncoder(w).Encode(agentctl.InstanceInfo{
		ID: id, Port: port, SessionID: ownerSession, TaskID: ownerTask,
		CopilotNativeSessionEvents: true,
		QueueIncarnationID:         h.config.queueIncarnation,
		TeardownInventory:          h.controlTeardownInventory(),
	})
}

func (h *remoteDockerRecoveryHTTP) controlTeardownInventory() types.TeardownInventory {
	inventory := h.config.controlInventory
	inventory.ProducerID = h.config.producer
	inventory.GuardedDispose = h.config.producer != ""
	inventory.JournalIOStalled = h.config.journalIOStalled
	return inventory
}

func (h *remoteDockerRecoveryHTTP) serveInstance(
	w http.ResponseWriter,
	request *http.Request,
	seen remoteDockerHTTPRequest,
) bool {
	if h.config.recoveryUpdatesStream && request.URL.Path == "/api/v1/agent/stream" {
		if h.authorizedInstanceRequest(w, seen) {
			serveRecoveryUpdatesWebSocket(w, request)
		}
		return true
	}
	if h.config.allowTerminalStop && strings.HasPrefix(request.URL.Path, "/api/v1/agent/teardown") {
		h.serveTerminalStop(w, request, seen)
		return true
	}
	if request.Method == http.MethodGet && request.URL.Path == "/api/v1/agent/teardown" && h.config.closing != nil {
		if h.authorizedInstanceRequest(w, seen) {
			if h.config.unreported {
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{
				ProducerID: h.config.producer, GuardedDispose: true,
				TeardownAttempts: []types.TeardownResult{{TeardownRequest: h.config.closing.Request, State: types.TeardownClosing}},
			})
		}
		return true
	}
	if h.serveSessionEvidence(w, request, seen) {
		return true
	}
	if request.Method != http.MethodGet || request.URL.Path != "/api/v1/status" {
		return false
	}
	if !h.authorizedInstanceRequest(w, seen) {
		return true
	}
	h.mu.Lock()
	status := h.config.agentStatus
	h.mu.Unlock()
	if status == "" {
		status = "running"
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"agent_status": status})
	return true
}

func serveRecoveryUpdatesWebSocket(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (h *remoteDockerRecoveryHTTP) serveSessionEvidence(w http.ResponseWriter, r *http.Request, seen remoteDockerHTTPRequest) bool {
	if r.Method != http.MethodGet {
		return false
	}
	var response any
	switch {
	case r.URL.Path == "/api/v1/agent/submissions" && h.config.agentStatus == "stopped":
		response = []journal.Submission{}
	case r.URL.Path == "/api/v1/agent/session" && h.config.association != nil:
		response = h.config.association
	case r.URL.Path == "/api/v1/agent/delivery" && h.config.delivery != nil:
		response = h.config.delivery
	default:
		return false
	}
	if h.authorizedInstanceRequest(w, seen) {
		_ = json.NewEncoder(w).Encode(response)
	}
	return true
}

func (h *remoteDockerRecoveryHTTP) serveTerminalStop(w http.ResponseWriter, r *http.Request, seen remoteDockerHTTPRequest) {
	if !h.authorizedInstanceRequest(w, seen) {
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/agent/teardown" {
		h.mu.Lock()
		var attempts []types.TeardownResult
		if h.guardedReceipt != nil {
			attempts = append(attempts, *h.guardedReceipt)
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(types.TeardownInventory{
			ProducerID: h.config.producer, GuardedDispose: true, ChildGeneration: 1, TeardownAttempts: attempts,
		})
		return
	}
	var request types.TeardownRequest
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&request) != nil ||
		(request.Intent != types.TeardownTerminal && request.Intent != types.TeardownRetained) ||
		(request.Intent == types.TeardownRetained && request.ChildGeneration != 1) || request.ProducerID != h.config.producer {
		w.WriteHeader(http.StatusConflict)
		return
	}
	result := types.TeardownResult{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true}
	if r.URL.Path == "/api/v1/agent/teardown/seal" {
		result.State, result.Reaped = types.TeardownSealed, false
	}
	if h.config.loseGuardedStopReply && result.Reaped {
		h.mu.Lock()
		h.guardedReceipt = &result
		h.mu.Unlock()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}

func (h *remoteDockerRecoveryHTTP) authorizedInstanceRequest(
	w http.ResponseWriter,
	seen remoteDockerHTTPRequest,
) bool {
	requiredToken := h.config.requiredToken
	if h.config.instanceRequiredToken != "" {
		requiredToken = h.config.instanceRequiredToken
	}
	if requiredToken != "" && seen.token != requiredToken {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return false
	}
	return true
}

func (h *remoteDockerRecoveryHTTP) port(t *testing.T) uint16 {
	t.Helper()
	_, rawPort, err := net.SplitHostPort(strings.TrimPrefix(h.server.URL, "http://"))
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	return uint16(port)
}

func (h *remoteDockerRecoveryHTTP) snapshot() []remoteDockerHTTPRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]remoteDockerHTTPRequest(nil), h.seen...)
}

func (f *remoteDockerRecoveryFixture) controlRequests() []remoteDockerHTTPRequest {
	return f.control.snapshot()
}

func (f *remoteDockerRecoveryFixture) controlReadWasFor(id string) bool {
	for _, request := range f.control.snapshot() {
		if request.method == http.MethodGet && request.path == "/api/v1/instances/"+id {
			return true
		}
	}
	return false
}

func (f *remoteDockerRecoveryFixture) controlOnlyReadRecordedInstance() bool {
	seenInstance := false
	for _, request := range f.control.snapshot() {
		if request.path == "/health" && request.method == http.MethodGet {
			continue
		}
		if request.method == http.MethodGet && request.path == "/api/v1/instances/execution-1" {
			seenInstance = true
			continue
		}
		if request.method == http.MethodPost && request.path == "/auth/handshake" && request.nonce != "" {
			continue
		}
		return false
	}
	return seenInstance
}

func (f *remoteDockerRecoveryFixture) createInstanceCalls() int {
	count := 0
	for _, request := range f.control.snapshot() {
		if request.method == http.MethodPost && request.path == "/api/v1/instances" {
			count++
		}
	}
	return count
}

func (f *remoteDockerRecoveryFixture) handshakeCalls() int {
	count := 0
	for _, request := range f.control.snapshot() {
		if request.method == http.MethodPost && request.path == "/auth/handshake" {
			count++
		}
	}
	return count
}

func (f *remoteDockerRecoveryFixture) handshakeUsedNonce(nonce string) bool {
	for _, request := range f.control.snapshot() {
		if request.method == http.MethodPost && request.path == "/auth/handshake" && request.nonce == nonce {
			return true
		}
	}
	return false
}

func (f *remoteDockerRecoveryFixture) statusWasChecked() bool {
	for _, request := range f.instance.snapshot() {
		if request.method == http.MethodGet && request.path == "/api/v1/status" {
			return true
		}
	}
	return false
}

func (f *remoteDockerRecoveryFixture) engineOnlyInspectedRecordedContainer() bool {
	for _, request := range f.engine.requests() {
		if isDockerEnginePing(request) {
			continue
		}
		if request.method != http.MethodGet || !strings.HasSuffix(request.path, "/containers/container-preserved/json") &&
			!strings.HasSuffix(request.path, "/version") {
			return false
		}
	}
	return true
}

func isDockerEnginePing(request remoteDockerEngineRequest) bool {
	return request.method == http.MethodHead && strings.HasSuffix(request.path, "/_ping")
}

func (f *remoteDockerRecoveryFixture) engineMutationCalls() int { return f.engine.mutationCalls() }

func (f *remoteDockerRecoveryFixture) containerRemoved() bool {
	f.engine.mu.Lock()
	defer f.engine.mu.Unlock()
	return f.engine.removed
}

func (e *remoteDockerRecoveryEngine) requests() []remoteDockerEngineRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]remoteDockerEngineRequest(nil), e.seen...)
}
