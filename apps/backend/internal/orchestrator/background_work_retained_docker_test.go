package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/common/config"
	"github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	sqliterepo "github.com/kandev/kandev/internal/task/repository/sqlite"
	taskservice "github.com/kandev/kandev/internal/task/service"
)

const (
	retainedDockerContainer = "retained-container"
	retainedDockerInstance  = "retained-instance"
	retainedDockerProducer  = "retained-producer"
	retainedDockerToken     = "retained-credential"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestStartupSweepsAcknowledgedRetainedDockerObservationWithoutResume(t *testing.T) {
	for _, runtime := range []agentruntime.Runtime{agentruntime.RuntimeDocker, agentruntime.RuntimeRemoteDocker} {
		t.Run(string(runtime), func(t *testing.T) {
			testStartupRetainedDockerProducer(t, runtime, models.ExecutorRunningStatusStopped, "live")
		})
	}
}

func TestStartupSweepsAcknowledgedRunningLocalDockerObservationWithoutResume(t *testing.T) {
	for _, scenario := range []string{"live", "absent", "rotate during deletion"} {
		t.Run(scenario, func(t *testing.T) {
			testStartupRetainedDockerProducer(t, agentruntime.RuntimeDocker, models.ExecutorRunningStatusRunning, scenario)
		})
	}
}

func TestFencedDockerProducerSettlesOnlyDisplacedEffects(t *testing.T) {
	ctx := t.Context()
	repo := setupTestRepo(t)
	event := seedAcknowledgedDockerObservation(t, repo, agentruntime.RuntimeRemoteDocker, models.ExecutorRunningStatusStopped, nil)
	const successor = "successor-producer"
	var update streams.AgentEvent
	require.NoError(t, json.Unmarshal(event.Payload, &update))
	update.BackgroundWork.ProducerID = successor
	update.BackgroundWork.WorkID, update.BackgroundWork.RunID = "omp:successor", "omp:successor"
	next := *event
	next.Sequence++
	var err error
	next.Payload, err = json.Marshal(update)
	require.NoError(t, err)
	received, err := repo.ReceiveAgentDeliveryEvent(ctx, &next, 0)
	require.NoError(t, err)
	require.True(t, received)
	pending, err := repo.ProjectInspectionDeliveryEvent(ctx, &next, nil, models.InspectionAdmission{
		ProducerID: successor, InstanceID: retainedDockerInstance,
	})
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, event.SessionID, retainedDockerProducer, event.IncarnationID))

	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), &mockAgentManager{})
	svc.backgroundWorkObserver = taskservice.NewService(taskservice.Repos{BackgroundWork: repo}, nil, testLogger(), taskservice.RepositoryDiscoveryConfig{})
	t.Cleanup(svc.stopBackgroundWorkSettleWorkers)
	svc.producerGates.gate(models.BackgroundWorkProducerRef{SessionID: event.SessionID, ProducerID: retainedDockerProducer}, false)
	svc.BackgroundWorkProducerFenced(event.SessionID, retainedDockerProducer)
	require.Eventually(t, func() bool {
		effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence))
		return err == nil && effect.State == models.DeliveryEffectCompleted
	}, 5*time.Second, 5*time.Millisecond)
	work, err := repo.GetBackgroundWorkload(ctx, event.SessionID, "omp:retained")
	require.NoError(t, err)
	require.Equal(t, string(streams.RunStateEnded), work.State)
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(next.StreamID, next.Sequence))
	require.NoError(t, err)
	require.Equal(t, models.DeliveryEffectPending, effect.State)
	producer, err := repo.GetBackgroundWorkProducer(ctx, event.SessionID, successor)
	require.NoError(t, err)
	require.NotNil(t, producer)
	require.Nil(t, producer.SettledAt)
}

func testStartupRetainedDockerProducer(t *testing.T, runtime agentruntime.Runtime, status, scenario string) {
	t.Helper()
	ctx := t.Context()
	absent := scenario != "live"
	repo := setupTestRepo(t)
	controlRead := &retainedDockerInventoryRead{retry: make(chan struct{}), reply: make(chan struct{})}
	manager, metadata := detachedDockerProbeManager(t, repo, runtime, controlRead, absent)
	event := seedAcknowledgedDockerObservation(t, repo, runtime, status, metadata)
	require.NoError(t, repo.UpdateTaskSessionState(ctx, event.SessionID, models.TaskSessionStateWaitingForInput, ""))
	adapter := &retainedDockerProbeAdapter{pendingDockerDeleteAdapter: pendingDockerDeleteAdapter{manager: manager}}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), adapter)
	svc.executor = withTestCapabilities(executor.NewExecutor(adapter, repo, testLogger(), executor.ExecutorConfig{}))
	manager.SetSessionDeletionAdmission(svc.CheckSessionDeletionAdmission)
	manager.SetBackgroundWorkProducerDisposed(svc.BackgroundWorkProducerDisposed)
	svc.recoveryLifecycleCtx = ctx
	svc.backgroundWorkObserver = taskservice.NewService(taskservice.Repos{BackgroundWork: repo}, nil, testLogger(), taskservice.RepositoryDiscoveryConfig{})
	t.Cleanup(svc.stopBackgroundWorkSettleWorkers)
	require.NoError(t, svc.prepareBackgroundWorkProducerSettlement(ctx))
	if status == models.ExecutorRunningStatusRunning {
		require.NoError(t, manager.StartDeferredRemoteRecovery(ctx))
	}
	require.NoError(t, svc.startBackgroundWorkProducerSettlement(ctx))
	svc.startBackgroundWorkSweeper(ctx)
	t.Cleanup(func() {
		require.Eventually(t, func() bool {
			svc.backgroundWorkSweeper.mu.Lock()
			defer svc.backgroundWorkSweeper.mu.Unlock()
			return !svc.backgroundWorkSweeper.running
		}, 5*time.Second, 5*time.Millisecond)
	})
	effectKey := models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence)
	if !absent {
		assertMismatchedDockerProducerHeld(t, repo, svc, event, effectKey, controlRead)
	}
	require.Eventually(t, func() bool {
		effect, err := repo.GetAgentDeliveryEffect(ctx, effectKey)
		return err == nil && effect != nil && effect.State == models.DeliveryEffectCompleted
	}, 5*time.Second, 5*time.Millisecond, "the ACKed observation must not pin retention after startup")
	work, err := repo.GetBackgroundWorkload(ctx, event.SessionID, "omp:retained")
	require.NoError(t, err)
	require.NotNil(t, work)
	if absent {
		require.Equal(t, string(streams.RunStateEnded), work.State)
		fence, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkOwnerSettledEffectKey(retainedDockerProducer, event.StreamID))
		require.NoError(t, err)
		require.NotNil(t, fence)
		require.Zero(t, controlRead.calls.Load(), "Engine absence does not reach agentctl")
	} else {
		require.Equal(t, string(streams.RunStateUnknown), work.State)
		require.False(t, svc.producerGates.gated(event.SessionID, retainedDockerProducer))
	}
	_, tracked := manager.GetExecutionBySessionID(event.SessionID)
	require.False(t, tracked, "startup producer proof must not attach an execution")
	if status == models.ExecutorRunningStatusRunning {
		assertStartupDockerDeletion(t, svc, repo, controlRead, event.SessionID, scenario)
	}
}

func assertStartupDockerDeletion(t *testing.T, svc *Service, repo *sqliterepo.Repository, read *retainedDockerInventoryRead,
	sessionID, scenario string,
) {
	t.Helper()
	ctx := t.Context()
	if scenario == "rotate during deletion" {
		onInspect := func() {
			row, err := repo.GetExecutorRunningBySessionID(ctx, sessionID)
			if err == nil {
				row.ContainerID = "successor-container"
				row.Metadata["agentctl_producer_id"] = "successor-producer"
				err = repo.UpsertExecutorRunning(ctx, row)
			}
			if err != nil {
				t.Error(err)
			}
		}
		read.onInspect.Store(&onInspect)
	}
	deleteErr := svc.DeleteSession(ctx, sessionID)
	_, sessionErr := repo.GetTaskSession(ctx, sessionID)
	switch scenario {
	case "absent":
		require.NoError(t, deleteErr)
		require.ErrorIs(t, sessionErr, models.ErrTaskSessionNotFound)
	case "live":
		require.ErrorIs(t, deleteErr, lifecycle.ErrExecutionTeardownClosing)
		require.NoError(t, sessionErr)
	case "rotate during deletion":
		require.ErrorIs(t, deleteErr, models.ErrExecutionRotated)
		require.NoError(t, sessionErr)
		row, err := repo.GetExecutorRunningBySessionID(ctx, sessionID)
		require.NoError(t, err)
		require.Equal(t, "successor-container", row.ContainerID)
		require.Equal(t, models.ExecutorRunningStatusRunning, row.Status)
		require.False(t, lifecycle.HasPersistedExecutionTeardown(row))
	}
}

func assertMismatchedDockerProducerHeld(t *testing.T, repo *sqliterepo.Repository, svc *Service,
	event *models.AgentDeliveryEvent, effectKey string, read *retainedDockerInventoryRead,
) {
	t.Helper()
	defer close(read.reply)
	select {
	case <-read.retry:
	case <-time.After(10 * time.Second):
		t.Fatal("startup did not retry authenticated inventory after the first reply named a different producer")
	}
	effect, err := repo.GetAgentDeliveryEffect(t.Context(), effectKey)
	require.NoError(t, err)
	require.NotNil(t, effect)
	require.Equal(t, models.DeliveryEffectPending, effect.State)
	require.True(t, svc.producerGates.gated(event.SessionID, retainedDockerProducer))
}

func seedAcknowledgedDockerObservation(t *testing.T, repo *sqliterepo.Repository,
	runtime agentruntime.Runtime, status string, metadata map[string]interface{},
) *models.AgentDeliveryEvent {
	t.Helper()
	ctx := t.Context()
	const sessionID, taskID, incarnation = "session", "task", "incarnation"
	seedSession(t, repo, taskID, sessionID, "step1", incarnation)
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: sessionID, IncarnationID: incarnation, Generation: 1, NativeSessionID: "native", CreationReason: "native_started",
	}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		ID: sessionID, SessionID: sessionID, TaskID: taskID, AgentExecutionID: retainedDockerInstance,
		Runtime: runtime, Status: status, ContainerID: retainedDockerContainer,
		Metadata: metadata,
	}))
	obs := streams.WorkloadRunObservation{
		WorkID: "omp:retained", RunID: "omp:retained", Kind: streams.WorkloadKindShell, State: streams.RunStateRunning,
		ProducerID: retainedDockerProducer, NativeSessionID: "native", InspectionOnly: true, Revision: 1,
		RequiresCurrentNativeSession: true, AttachEpoch: 5,
	}
	payload, err := json.Marshal(streams.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs})
	require.NoError(t, err)
	event := &models.AgentDeliveryEvent{SessionID: sessionID, IncarnationID: incarnation, HarnessGeneration: 1,
		StreamID: "stream", Sequence: 1, EventType: streams.EventTypeBackgroundWorkUpdated, Payload: payload}
	j, err := journal.Open(journal.Config{Path: filepath.Join(t.TempDir(), "delivery.bbolt")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = j.Close() })
	_, err = j.Append(ctx, journal.Event{SessionID: sessionID, IncarnationID: incarnation, HarnessGeneration: 1,
		StreamID: event.StreamID, Type: event.EventType, Payload: payload})
	require.NoError(t, err)
	received, err := repo.ReceiveAgentDeliveryEvent(ctx, event, 0)
	require.NoError(t, err)
	require.True(t, received)
	pending, err := repo.ProjectInspectionDeliveryEvent(ctx, event, nil, models.InspectionAdmission{
		ProducerID: retainedDockerProducer, InstanceID: retainedDockerInstance,
	})
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, j.Acknowledge(ctx, event.StreamID, 1))
	return event
}

type retainedDockerInventoryRead struct {
	calls     atomic.Int32
	retry     chan struct{}
	reply     chan struct{}
	onInspect atomic.Pointer[func()]
}

func detachedDockerProbeManager(t *testing.T, repo *sqliterepo.Repository,
	runtime agentruntime.Runtime, read *retainedDockerInventoryRead, absent bool,
) (*lifecycle.Manager, map[string]interface{}) {
	t.Helper()
	control := retainedDockerControl(t, read)
	engine := retainedDockerEngine(t, read, control.Listener.Addr().(*net.TCPAddr).Port, absent)
	log := testLogger()
	registry := lifecycle.NewExecutorRegistry(log)
	metadata := make(map[string]interface{})
	if runtime == agentruntime.RuntimeRemoteDocker {
		metadata = retainedDockerSSHMetadata(t, engine.Listener.Addr().String(), control.Listener.Addr().String())
		registry.Register(lifecycle.NewRemoteDockerExecutor(log))
	} else {
		registry.Register(lifecycle.NewDockerExecutor(config.DockerConfig{Host: "tcp://" + engine.Listener.Addr().String()}, t.TempDir(), log))
	}
	metadata[lifecycle.MetadataKeyAuthTokenSecret] = "secret"
	metadata["agentctl_producer_id"] = retainedDockerProducer
	manager := lifecycle.NewManager(nil, nil, registry, nil, nil, nil, lifecycle.ExecutorFallbackDeny, t.TempDir(), log)
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(retainedDockerProbeSecret{})
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	return manager, metadata
}

func retainedDockerControl(t *testing.T, read *retainedDockerInventoryRead) *httptest.Server {
	t.Helper()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/health" {
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/instances/"+retainedDockerInstance ||
			r.Header.Get("Authorization") != "Bearer "+retainedDockerToken {
			t.Errorf("unexpected retained producer I/O: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		producer := retainedDockerProducer
		switch read.calls.Add(1) {
		case 1:
			producer = "different-producer"
		case 2:
			close(read.retry)
			select {
			case <-read.reply:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(agentctl.InstanceInfo{ID: retainedDockerInstance, TaskID: "task", SessionID: "session",
			QueueIncarnationID: "incarnation", Port: 41001,
			TeardownInventory: types.TeardownInventory{ProducerID: producer, GuardedDispose: true, JournalIOStalled: true}})
	}))
	t.Cleanup(control.Close)
	return control
}

func retainedDockerEngine(t *testing.T, read *retainedDockerInventoryRead, controlPort int, absent bool) *httptest.Server {
	t.Helper()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.51")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/_ping":
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+retainedDockerContainer+"/json"):
			if callback := read.onInspect.Swap(nil); callback != nil {
				(*callback)()
			}
			if absent {
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `{"Id":%q,"State":{"Status":"running"},"NetworkSettings":{"Networks":{"bridge":{"IPAddress":"127.0.0.1"}},"Ports":{"%d/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}}`, retainedDockerContainer, lifecycle.AgentCtlPort, controlPort)
		default:
			t.Errorf("unexpected retained Docker Engine I/O: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(engine.Close)
	return engine
}

type retainedDockerProbeSecret struct{ secrets.SecretStore }

func (retainedDockerProbeSecret) Reveal(_ context.Context, id string) (string, error) {
	if id == "secret" {
		return retainedDockerToken, nil
	}
	return "", secrets.ErrNotFound
}

type retainedDockerProbeAdapter struct {
	pendingDockerDeleteAdapter
}

func (a *retainedDockerProbeAdapter) ProbeBackgroundWorkProducer(ctx context.Context, instanceID, producerID string) (bool, bool, error) {
	return a.manager.ProbeBackgroundWorkProducer(ctx, instanceID, producerID)
}

func (a *retainedDockerProbeAdapter) ProbeRetainedBackgroundWorkProducer(ctx context.Context, producer *models.BackgroundWorkProducer) (bool, bool, error) {
	return a.manager.ProbeRetainedBackgroundWorkProducer(ctx, producer)
}
