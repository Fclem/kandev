package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

func TestRetainedDockerProducerInventoryRejectsStaleOwner(t *testing.T) {
	for _, runtime := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		for _, rotate := range []bool{false, true} {
			name := string(runtime) + "/present"
			if rotate {
				name = string(runtime) + "/target rotated during inventory"
			}
			t.Run(name, func(t *testing.T) {
				testDetachedDockerProducerProbe(t, runtime, models.ExecutorRunningStatusStopped, rotate)
			})
		}
	}
	for _, rotate := range []bool{false, true} {
		name := "detached running local Docker"
		if rotate {
			name += "/target rotated during inventory"
		}
		t.Run(name, func(t *testing.T) {
			testDetachedDockerProducerProbe(t, executor.NameDocker, models.ExecutorRunningStatusRunning, rotate)
		})
	}
}

func testDetachedDockerProducerProbe(t *testing.T, runtime executor.Name, status string, rotate bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	const producerID = "retained-helper"
	config := remoteDockerRecoveryInstance{
		producer: producerID, requiredToken: "saved-token", queueIncarnation: "incarnation", journalIOStalled: true,
	}
	if rotate {
		config.beforeInventoryReply = func() {
			current, err := repo.GetExecutorRunningBySessionID(ctx, "session-1")
			if err != nil {
				t.Error(err)
				return
			}
			current.ContainerID = "replacement-container"
			current.Metadata[MetadataKeyContainerID] = current.ContainerID
			if err := repo.UpsertExecutorRunning(ctx, current); err != nil {
				t.Error(err)
			}
		}
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	backend := retainedDockerProbeBackend(runtime, fixture)
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.SetExecutorRunningWriter(repo)
	store := newInMemorySecretStore()
	manager.SetSecretStore(store)
	secret := &secrets.SecretWithValue{Value: "saved-token"}
	require.NoError(t, store.Create(ctx, secret))
	row := fixture.record("", "")
	row.Runtime, row.Status = runtime, status
	row.Metadata[MetadataKeyAuthTokenSecret], row.Metadata[metadataAgentctlProducerID] = secret.ID, producerID
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	seedRetainedDockerProbeCursor(t, repo, row)
	if status == models.ExecutorRunningStatusRunning {
		require.NoError(t, manager.StartDeferredRemoteRecovery(ctx))
	}

	alive, dead, err := manager.ProbeRetainedBackgroundWorkProducer(ctx, &models.BackgroundWorkProducer{
		SessionID: row.SessionID, InstanceID: row.AgentExecutionID, ProducerID: producerID, StreamID: "retained-stream",
	})
	require.NoError(t, err)
	require.Equal(t, !rotate, alive)
	require.False(t, dead)
	require.True(t, fixture.controlReadWasFor(row.AgentExecutionID))
	require.Empty(t, fixture.instance.snapshot(), "a stalled owner must not receive a journal-backed status read or stream attach")
	require.Zero(t, fixture.engineMutationCalls())
	_, tracked := manager.executionStore.Get(row.AgentExecutionID)
	require.False(t, tracked)
}

func retainedDockerProbeBackend(runtime executor.Name, fixture *remoteDockerRecoveryFixture) ExecutorBackend {
	if runtime == executor.NameRemoteDocker {
		return fixture.executor
	}
	return &DockerExecutor{
		docker: fixture.remoteSession.dockerClient, endpoints: fixture.remoteSession.endpoints,
		initialized: true, logger: newTestLogger(),
	}
}

func seedRetainedDockerProbeCursor(t *testing.T, repo *tasksqlite.Repository, row *models.ExecutorRunning) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: row.SessionID, IncarnationID: "incarnation", Generation: 1, NativeSessionID: "native", CreationReason: "native_started",
	}))
	received, err := repo.ReceiveAgentDeliveryEvent(ctx, &models.AgentDeliveryEvent{
		SessionID: row.SessionID, IncarnationID: "incarnation", HarnessGeneration: 1, StreamID: "retained-stream",
		Sequence: 1, EventType: "ignored", Payload: []byte(`{}`),
	}, 0)
	require.NoError(t, err)
	require.True(t, received)
}
