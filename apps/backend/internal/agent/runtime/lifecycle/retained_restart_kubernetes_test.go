package lifecycle

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	kubeexecutor "github.com/kandev/kandev/internal/agent/kubernetes"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview38KubernetesStartupRetriesSavedReap(t *testing.T) {
	for _, mode := range []string{"exact", "rotated", "canceled"} {
		t.Run(mode, func(t *testing.T) { testKubernetesStartupRestart(t, mode) })
	}
}

func testKubernetesStartupRestart(t *testing.T, mode string) {
	t.Helper()
	fixture := newKubernetesRecoveryFixture(t, false)
	row := fixture.row
	row.Status = models.ExecutorRunningStatusRunning
	attempt := &retainedRestartStop{
		Request: types.TeardownRequest{AttemptID: "saved-restart", ProducerID: "original-producer",
			ChildGeneration: 3, Intent: types.TeardownRetained, RestartSubprocess: true},
		Deadline: time.Now().Add(-time.Minute), IncarnationID: "original-incarnation", Admitted: true,
	}
	row.Metadata[retainedRestartMetadataKey] = attempt
	manager, _ := newRuntimeSelectionManager(t, fixture.executor)
	manager.remoteStatusPollInterval = 30 * time.Millisecond
	repo, _ := runOwnerTestRepository(t)
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(newInMemorySecretStore())
	require.NoError(t, repo.CreateTask(t.Context(), &models.Task{ID: row.TaskID, Title: "Kubernetes restart"}))
	require.NoError(t, repo.CreateTaskSession(t.Context(), &models.TaskSession{
		ID: row.SessionID, TaskID: row.TaskID, QueueIncarnationID: attempt.IncarnationID,
	}))
	owner := &AgentExecution{ID: row.AgentExecutionID, TaskID: row.TaskID, SessionID: row.SessionID}
	_, err := manager.persistRuntimeSecretResult(t.Context(), fixture.created, owner, MetadataKeyAuthTokenSecret, "test", row.TransientAuthToken)
	require.NoError(t, err)
	row.Metadata[MetadataKeyAuthTokenSecret] = owner.metadataString(MetadataKeyAuthTokenSecret)
	require.NoError(t, repo.UpsertExecutorRunning(t.Context(), row))

	peer := newReview38KubernetesPeer(t, fixture, attempt)
	require.NoError(t, manager.PrepareStartupRecovery(t.Context()))
	require.NoError(t, manager.Start(t.Context()))
	t.Cleanup(func() { manager.closeStopCh(); manager.wg.Wait() })
	require.Positive(t, peer.controlReads.Load(), "startup must attempt exact discovery before scheduling retry")
	require.ErrorIs(t, manager.RecoveryGuard().CheckLaunchAllowed(row.SessionID), ErrSessionRecoveryGuarded)
	select {
	case <-peer.readStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("no bounded retry reached authenticated inventory after startup 503")
	}
	switch mode {
	case "rotated":
		row.AgentExecutionID = "replacement-execution"
		require.NoError(t, repo.UpsertExecutorRunning(t.Context(), row))
	case "canceled":
		manager.closeStopCh()
		manager.wg.Wait()
		select {
		case <-peer.readCanceled:
		case <-time.After(time.Second):
			t.Fatal("manager shutdown did not cancel the authenticated read")
		}
	}
	close(peer.reply)
	switch mode {
	case "exact":
		require.Eventually(t, func() bool {
			return manager.RecoveryGuard().CheckLaunchAllowed(row.SessionID) == nil
		}, 3*time.Second, 10*time.Millisecond)
	case "rotated":
		require.Eventually(t, func() bool {
			return manager.pendingRemoteRecoveryForSession(row.SessionID) == nil
		}, 3*time.Second, 10*time.Millisecond)
	}
	current, err := repo.GetExecutorRunningBySessionID(t.Context(), row.SessionID)
	require.NoError(t, err)
	require.Equal(t, row.AgentExecutionID, current.AgentExecutionID)
	if mode == "exact" {
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.False(t, hasRetainedRestart(current))
	} else {
		require.Equal(t, row.Status, current.Status)
		require.True(t, hasRetainedRestart(current))
	}
	require.Zero(t, peer.destructive.Load())
	require.Empty(t, fixture.recoveryExecs.requests)
	require.Empty(t, fixture.resources.deletedPods)
	require.Empty(t, fixture.resources.deletedPVCs)
}

type review38KubernetesPeer struct {
	controlReads, destructive atomic.Int32
	readStarted, readCanceled chan struct{}
	reply                     chan struct{}
}

func newReview38KubernetesPeer(t *testing.T, fixture *kubernetesRecoveryFixture, attempt *retainedRestartStop) *review38KubernetesPeer {
	t.Helper()
	peer := &review38KubernetesPeer{readStarted: make(chan struct{}), readCanceled: make(chan struct{}), reply: make(chan struct{})}
	row := *fixture.row
	info := agentctl.InstanceInfo{ID: row.AgentExecutionID, TaskID: row.TaskID, SessionID: row.SessionID,
		Port: 41001, WorkspacePath: kubernetesWorkspacePath, QueueIncarnationID: attempt.IncarnationID,
		Status: "stopped", TeardownInventory: types.TeardownInventory{
			ProducerID: attempt.Request.ProducerID, GuardedDispose: true, ChildGeneration: attempt.Request.ChildGeneration,
			TeardownAttempts: []types.TeardownResult{{TeardownRequest: attempt.Request, Deadline: attempt.Deadline,
				State: types.TeardownRetainedState, Reaped: true, FlushComplete: true}},
		}}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /health":
			w.WriteHeader(http.StatusOK)
		case "GET /api/v1/instances/" + info.ID:
			switch {
			case recoveryRequestToken(r) != row.TransientAuthToken:
				w.WriteHeader(http.StatusUnauthorized)
			case peer.controlReads.Add(1) == 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				_ = json.NewEncoder(w).Encode(info)
			}
		default:
			peer.destructive.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(control.Close)
	var reads atomic.Int32
	instance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /health":
			w.WriteHeader(http.StatusOK)
		case "GET /api/v1/status":
			_ = json.NewEncoder(w).Encode(map[string]string{"agent_status": "stopped"})
		case "GET /api/v1/agent/teardown":
			if recoveryRequestToken(r) != row.TransientAuthToken || r.Header.Get("X-Instance-ID") != info.ID {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			first := reads.Add(1) == 1
			if first {
				close(peer.readStarted)
			}
			select {
			case <-r.Context().Done():
				if first {
					close(peer.readCanceled)
				}
			case <-peer.reply:
				_ = json.NewEncoder(w).Encode(info.TeardownInventory)
			}
		default:
			peer.destructive.Add(1)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(instance.Close)
	servers := kubernetesRecoveryAgentctlServers{control: control, instance: instance}
	fixture.forwards.localPorts[uint16(kubeexecutor.DefaultAgentctlPort)] = servers.controlPort(t)
	fixture.forwards.localPorts[41001] = servers.instancePort(t)
	return peer
}
