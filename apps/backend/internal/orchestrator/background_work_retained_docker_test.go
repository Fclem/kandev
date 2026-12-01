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
	ctx := t.Context()
	repo := setupTestRepo(t)
	event := seedAcknowledgedDockerObservation(t, repo)
	manager := stoppedDockerProbeManager(t, repo)
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), &retainedDockerProbeAdapter{manager: manager})
	svc.recoveryLifecycleCtx = ctx
	svc.backgroundWorkObserver = taskservice.NewService(taskservice.Repos{BackgroundWork: repo}, nil, testLogger(), taskservice.RepositoryDiscoveryConfig{})
	t.Cleanup(svc.stopBackgroundWorkSettleWorkers)
	require.NoError(t, svc.prepareBackgroundWorkProducerSettlement(ctx))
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
	require.Eventually(t, func() bool {
		effect, err := repo.GetAgentDeliveryEffect(ctx, effectKey)
		return err == nil && effect != nil && effect.State == models.DeliveryEffectCompleted
	}, 5*time.Second, 5*time.Millisecond, "the ACKed observation must not pin retention after startup")
	work, err := repo.GetBackgroundWorkload(ctx, event.SessionID, "omp:retained")
	require.NoError(t, err)
	require.NotNil(t, work)
	require.Equal(t, string(streams.RunStateUnknown), work.State)
	require.False(t, svc.producerGates.gated(event.SessionID, retainedDockerProducer))
	_, tracked := manager.GetExecutionBySessionID(event.SessionID)
	require.False(t, tracked, "startup producer proof must not attach an execution")
}

func seedAcknowledgedDockerObservation(t *testing.T, repo *sqliterepo.Repository) *models.AgentDeliveryEvent {
	t.Helper()
	ctx := t.Context()
	const sessionID, taskID, incarnation = "session", "task", "incarnation"
	seedSession(t, repo, taskID, sessionID, "step1", incarnation)
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: sessionID, IncarnationID: incarnation, Generation: 1, NativeSessionID: "native", CreationReason: "native_started",
	}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		ID: sessionID, SessionID: sessionID, TaskID: taskID, AgentExecutionID: retainedDockerInstance,
		Runtime: agentruntime.RuntimeDocker, Status: models.ExecutorRunningStatusStopped, ContainerID: retainedDockerContainer,
		Metadata: map[string]interface{}{lifecycle.MetadataKeyAuthTokenSecret: "secret"},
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

func stoppedDockerProbeManager(t *testing.T, repo *sqliterepo.Repository) *lifecycle.Manager {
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
		_ = json.NewEncoder(w).Encode(agentctl.InstanceInfo{ID: retainedDockerInstance, TaskID: "task", SessionID: "session",
			QueueIncarnationID: "incarnation", Port: 41001,
			TeardownInventory: types.TeardownInventory{ProducerID: retainedDockerProducer, GuardedDispose: true, JournalIOStalled: true}})
	}))
	t.Cleanup(control.Close)
	controlPort := control.Listener.Addr().(*net.TCPAddr).Port
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.51")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/_ping":
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+retainedDockerContainer+"/json"):
			_, _ = fmt.Fprintf(w, `{"Id":%q,"State":{"Status":"running"},"NetworkSettings":{"Networks":{"bridge":{"IPAddress":"127.0.0.1"}},"Ports":{"%d/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}}}`, retainedDockerContainer, lifecycle.AgentCtlPort, controlPort)
		default:
			t.Errorf("unexpected retained Docker Engine I/O: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(engine.Close)
	log := testLogger()
	registry := lifecycle.NewExecutorRegistry(log)
	registry.Register(lifecycle.NewDockerExecutor(config.DockerConfig{Host: "tcp://" + engine.Listener.Addr().String()}, t.TempDir(), log))
	manager := lifecycle.NewManager(nil, nil, registry, nil, nil, nil, lifecycle.ExecutorFallbackDeny, t.TempDir(), log)
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(retainedDockerProbeSecret{})
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	return manager
}

type retainedDockerProbeSecret struct{ secrets.SecretStore }

func (retainedDockerProbeSecret) Reveal(_ context.Context, id string) (string, error) {
	if id == "secret" {
		return retainedDockerToken, nil
	}
	return "", secrets.ErrNotFound
}

type retainedDockerProbeAdapter struct {
	mockAgentManager
	manager *lifecycle.Manager
}

func (a *retainedDockerProbeAdapter) ProbeBackgroundWorkProducer(ctx context.Context, instanceID, producerID string) (bool, bool, error) {
	return a.manager.ProbeBackgroundWorkProducer(ctx, instanceID, producerID)
}

func (a *retainedDockerProbeAdapter) ProbeRetainedBackgroundWorkProducer(ctx context.Context, producer *models.BackgroundWorkProducer) (bool, bool, error) {
	return a.manager.ProbeRetainedBackgroundWorkProducer(ctx, producer)
}
