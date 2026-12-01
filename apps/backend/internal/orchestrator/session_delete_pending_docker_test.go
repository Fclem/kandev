package orchestrator

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/service"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestDeleteSessionWaitsForPendingRemoteDockerDisposal(t *testing.T) {
	ctx := t.Context()
	repo := setupTestRepo(t)
	peer := &pendingDockerDeletePeer{t: t}
	helper := httptest.NewServer(http.HandlerFunc(peer.agentctl))
	t.Cleanup(helper.Close)
	engine := httptest.NewServer(http.HandlerFunc(peer.engine(helper.Listener.Addr().(*net.TCPAddr).Port)))
	t.Cleanup(engine.Close)
	metadata := retainedDockerSSHMetadata(t, engine.Listener.Addr().String(), helper.Listener.Addr().String())
	metadata[lifecycle.MetadataKeyAuthTokenSecret] = "secret"
	metadata["agentctl_producer_id"] = retainedDockerProducer
	owner := seedAcknowledgedDockerObservation(t, repo, agentruntime.RuntimeRemoteDocker, models.ExecutorRunningStatusRunning, metadata)
	require.NoError(t, repo.UpdateTaskSessionState(ctx, owner.SessionID, models.TaskSessionStateWaitingForInput, ""))

	log := testLogger()
	registry := lifecycle.NewExecutorRegistry(log)
	registry.Register(lifecycle.NewRemoteDockerExecutor(log))
	manager := lifecycle.NewManager(nil, bus.NewMemoryEventBus(log), registry, nil, nil, nil, lifecycle.ExecutorFallbackDeny, t.TempDir(), log)
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(retainedDockerProbeSecret{})
	manager.SetWorkspaceInfoProvider(pendingDockerDeleteSnapshot{snapshot: lifecycle.RemoteRecoverySnapshot{
		TaskID: "task", SessionID: owner.SessionID, SessionIncarnationID: owner.IncarnationID,
		Runtime: string(agentruntime.RuntimeRemoteDocker), AgentExecutionID: retainedDockerInstance,
		SessionState: models.TaskSessionStateWaitingForInput, TaskWorkspaceID: "ws1", TaskEnvironmentID: "env",
		EnvironmentOwnerTaskID: "task", EnvironmentOwnershipGen: 1, EnvironmentStatus: "ready",
		EnvironmentExecutorType: string(agentruntime.RuntimeRemoteDocker), EnvironmentExecutorID: "executor",
	}})
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	require.NoError(t, manager.PrepareStartupRecovery(ctx))
	require.True(t, manager.HasPendingRemoteRecovery(owner.SessionID, retainedDockerInstance))
	_, tracked := manager.GetExecutionBySessionID(owner.SessionID)
	require.False(t, tracked)

	adapter := &pendingDockerDeleteAdapter{manager: manager}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), adapter)
	svc.executor = withTestCapabilities(executor.NewExecutor(adapter, repo, log, executor.ExecutorConfig{}))
	var fencedBeforeDelete atomic.Bool
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		if err := svc.BackgroundWorkProducerDisposed(ctx, sessionID, producerID); err != nil {
			return err
		}
		fence, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkOwnerSettledEffectKey(producerID, owner.StreamID))
		if err == nil && fence != nil && peer.finalReadback.Load() > 0 {
			fencedBeforeDelete.Store(true)
		}
		return err
	})
	svc.backgroundWorkObserver = service.NewService(service.Repos{BackgroundWork: repo}, nil, log, service.RepositoryDiscoveryConfig{})
	manager.SetSessionDeletionAdmission(svc.CheckSessionDeletionAdmission)
	t.Cleanup(svc.stopBackgroundWorkSettleWorkers)
	assertPendingDockerDelete(t, svc, owner)
	peer.allowAbsence.Store(true)
	require.NoError(t, svc.DeleteSession(ctx, owner.SessionID))
	require.True(t, fencedBeforeDelete.Load())
	_, err := repo.GetTaskSession(ctx, owner.SessionID)
	require.ErrorIs(t, err, models.ErrTaskSessionNotFound)
	require.Equal(t, int32(1), peer.stops.Load(), "one exact guarded stop; recover its receipt instead of redispatching")
	require.Greater(t, peer.finalReadback.Load(), int32(0))
}

func assertPendingDockerDelete(t *testing.T, svc *Service, owner *models.AgentDeliveryEvent) {
	t.Helper()
	ctx := t.Context()
	for _, reason := range []string{"lost guarded response", "Engine removal still in progress"} {
		require.ErrorIs(t, svc.DeleteSession(ctx, owner.SessionID), lifecycle.ErrExecutionTeardownClosing, reason)
		_, err := svc.repo.GetTaskSession(ctx, owner.SessionID)
		require.NoError(t, err)
	}
}

type pendingDockerDeleteAdapter struct {
	mockAgentManager
	manager *lifecycle.Manager
}

func (a *pendingDockerDeleteAdapter) StopAgentWithReason(ctx context.Context, id, reason string, force bool) error {
	return a.manager.StopAgentWithReason(ctx, id, reason, force)
}

func (a *pendingDockerDeleteAdapter) GetExecutionIDForSession(ctx context.Context, id string) (string, error) {
	return a.manager.GetExecutionIDForSession(ctx, id)
}

type pendingDockerDeleteSnapshot struct {
	lifecycle.WorkspaceInfoProvider
	snapshot lifecycle.RemoteRecoverySnapshot
}

func (s pendingDockerDeleteSnapshot) GetRemoteRecoverySnapshot(context.Context, string) (*lifecycle.RemoteRecoverySnapshot, error) {
	return &s.snapshot, nil
}

type pendingDockerDeletePeer struct {
	t             *testing.T
	allowAbsence  atomic.Bool
	removed       atomic.Bool
	finalReadback atomic.Int32
	stops         atomic.Int32
	mu            sync.Mutex
	receipts      []types.TeardownResult
}

func (p *pendingDockerDeletePeer) agentctl(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+retainedDockerToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/instances/" + retainedDockerInstance:
		_ = json.NewEncoder(w).Encode(agentctl.InstanceInfo{ID: retainedDockerInstance, TaskID: "task", SessionID: "session",
			QueueIncarnationID: "incarnation", Port: 41001,
			TeardownInventory: types.TeardownInventory{ProducerID: retainedDockerProducer, GuardedDispose: true, JournalIOStalled: true}})
	case "GET /api/v1/agent/teardown":
		p.mu.Lock()
		defer p.mu.Unlock()
		_ = json.NewEncoder(w).Encode(types.TeardownInventory{ProducerID: retainedDockerProducer, GuardedDispose: true, TeardownAttempts: p.receipts})
	case "POST /api/v1/agent/teardown/seal", "POST /api/v1/agent/teardown/stop":
		p.guarded(w, r)
	default:
		p.t.Errorf("unexpected agentctl I/O during detached deletion: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func (p *pendingDockerDeletePeer) guarded(w http.ResponseWriter, r *http.Request) {
	var request types.TeardownRequest
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.ProducerID != retainedDockerProducer ||
		request.AttemptID == "" || request.Intent != types.TeardownTerminal {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/seal") {
		_ = json.NewEncoder(w).Encode(types.TeardownResult{TeardownRequest: request, State: types.TeardownSealed})
		return
	}
	p.stops.Add(1)
	p.mu.Lock()
	p.receipts = append(p.receipts, types.TeardownResult{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true})
	p.mu.Unlock()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		p.t.Error(err)
		return
	}
	_ = conn.Close()
}

func (p *pendingDockerDeletePeer) engine(port int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.51")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/_ping":
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/version"):
			_, _ = w.Write([]byte(`{"ApiVersion":"1.51","Arch":"amd64"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+retainedDockerContainer+"/json"):
			if p.removed.Load() {
				p.finalReadback.Add(1)
				http.NotFound(w, r)
				return
			}
			binding := []map[string]string{{"HostIp": "127.0.0.1", "HostPort": strconv.Itoa(port)}}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": retainedDockerContainer,
				"State": map[string]string{"Status": "running"}, "NetworkSettings": map[string]any{"Ports": map[string]any{
					strconv.Itoa(lifecycle.AgentCtlPort) + "/tcp": binding, "41001/tcp": binding,
				}}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+retainedDockerContainer+"/kill"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/"+retainedDockerContainer):
			if p.allowAbsence.Load() {
				p.removed.Store(true)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"removal of container is already in progress"}`))
		default:
			p.t.Errorf("unexpected Engine I/O: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}
}
