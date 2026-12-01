package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRemoteDockerUnsettledChildPreservesExactHelper(t *testing.T) {
	for _, childState := range []string{"stopping", "error"} {
		t.Run(childState, func(t *testing.T) {
			ctx := t.Context()
			fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{
				agentStatus: childState, producer: "surviving-helper", allowTerminalStop: true,
			})
			repo, _ := runOwnerTestRepository(t)
			record := fixture.record("", "")
			seedLaunchProducerSession(t, repo, record)
			record.Status = models.ExecutorRunningStatusRunning
			record.Metadata[metadataAgentctlProducerID] = "surviving-helper"
			manager := configureRemoteDockerProducerRecovery(t, repo, fixture, record)
			require.NoError(t, manager.Start(ctx))
			require.True(t, fixture.statusWasChecked())
			producer, err := repo.GetBackgroundWorkProducer(ctx, record.SessionID, "surviving-helper")
			require.NoError(t, err)
			require.Nil(t, producer, "a child transition must not commit a death fence for its helper")
			require.ErrorIs(t, manager.recoveryGuard.CheckLaunchAllowed(record.SessionID), ErrSessionRecoveryGuarded)
			current, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
			require.NoError(t, err)
			require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)

			fixture.instance.mu.Lock()
			fixture.instance.config.agentStatus = "running"
			fixture.instance.mu.Unlock()
			current.TransientAuthToken = "saved-token"
			attached, outcomes := recoverRemoteDockerCandidates(t, fixture.executor, []*models.ExecutorRunning{current})
			require.Empty(t, outcomes)
			require.Len(t, attached, 1)
			t.Cleanup(attached[0].DiscardRecovery)
			inventory, err := attached[0].Client.GetTeardownInventory(ctx)
			require.NoError(t, err)
			require.Equal(t, "surviving-helper", inventory.ProducerID)
			require.Zero(t, fixture.engineMutationCalls())
		})
	}
}

func TestRemoteDockerRecoveryRefreshesAuthenticatedProducer(t *testing.T) {
	for _, scenario := range []string{"proven", "association refused", "wrong incarnation", "producer disagrees", "rotated target",
		"obsolete running", "obsolete stopped", "generation rotates at write"} {
		t.Run(scenario, func(t *testing.T) { testRefreshRemoteDockerProducer(t, scenario) })
	}
}

func testRefreshRemoteDockerProducer(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := producerProofForScenario(t, repo, scenario)
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	record := fixture.record("", "")
	seedLaunchProducerSession(t, repo, record)
	generation := &models.HarnessSessionGeneration{
		SessionID: record.SessionID, IncarnationID: "incarnation", Generation: 1, NativeSessionID: "native", CreationReason: "native_started",
	}
	if scenario == "obsolete running" || scenario == "obsolete stopped" {
		generation.Generation, generation.NativeSessionID = 2, "successor-native"
	}
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, generation))
	record.Status = models.ExecutorRunningStatusRunning
	record.Metadata[metadataAgentctlProducerID] = "old-producer"
	record.ExecutionProfileID = "recovered-profile"
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, record)
	manager.SetAgentDeliveryRepository(repo)
	if scenario == "generation rotates at write" {
		manager.SetExecutorRunningWriter(&rotateDockerCheckpointGeneration{Repository: repo, t: t})
	}
	before, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
	require.NoError(t, err)

	require.NoError(t, manager.Start(ctx))
	require.True(t, fixture.statusWasChecked())
	current, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
	require.NoError(t, err)
	if scenario == "generation rotates at write" {
		generation, err := repo.GetCurrentHarnessSessionGeneration(ctx, record.SessionID, "incarnation")
		require.NoError(t, err)
		require.EqualValues(t, 2, generation.Generation)
	}
	switch scenario {
	case "rotated target":
		require.Equal(t, "reassigned-host-producer", current.Metadata[metadataAgentctlProducerID])
		require.Equal(t, "reassigned-docker-host", current.Metadata[MetadataKeySSHHost])
	case "proven":
		execution, ok := manager.GetExecutionBySessionID(record.SessionID)
		require.True(t, ok, "positive proof must recover the execution")
		require.Equal(t, config.association.NativeSessionID, execution.ACPSessionID)
		require.Equal(t, "authenticated-successor", current.Metadata[metadataAgentctlProducerID])
	default:
		require.Equal(t, "old-producer", current.Metadata[metadataAgentctlProducerID])
		require.True(t, before.UpdatedAt.Equal(current.UpdatedAt), "refused evidence must not write the row")
	}
	require.Zero(t, fixture.engineMutationCalls())
	if scenario != "rotated target" && scenario != "proven" {
		require.NoError(t, manager.Stop())
		gone := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
		assertFreshRemoteDockerAbsence(t, manager, repo, gone, current)
		producer, err := repo.GetBackgroundWorkProducer(ctx, record.SessionID, config.producer)
		require.NoError(t, err)
		require.Nil(t, producer, "Engine absence may fence only the producer in the proven checkpoint")
	}
}

func producerProofForScenario(t *testing.T, repo *tasksqlite.Repository, scenario string) remoteDockerRecoveryInstance {
	t.Helper()
	ctx := t.Context()
	config := remoteDockerProducerProof()
	config.delivery.StreamID = "incarnation:g1"
	config.recoveryUpdatesStream = scenario == "proven"
	switch scenario {
	case "association refused":
		config.association = nil
	case "wrong incarnation":
		config.queueIncarnation = "different-incarnation"
	case "producer disagrees":
		config.delivery.ProcessManagerID = "different-producer"
	case "obsolete stopped":
		config.agentStatus = "stopped"
		config.association.AgentStatus = "stopped"
	case "rotated target":
		config.beforeInventoryReply = func() {
			current, err := repo.GetExecutorRunningBySessionID(ctx, "session-1")
			if err != nil {
				t.Error(err)
				return
			}
			current.Metadata[MetadataKeySSHHost] = "reassigned-docker-host"
			current.Metadata[metadataAgentctlProducerID] = "reassigned-host-producer"
			if err := repo.UpsertExecutorRunning(ctx, current); err != nil {
				t.Error(err)
			}
		}
	}
	return config
}

func remoteDockerProducerProof() remoteDockerRecoveryInstance {
	return remoteDockerRecoveryInstance{
		producer: "authenticated-successor", requiredToken: "saved-token", queueIncarnation: "incarnation",
		association: &agentctl.AgentSessionAssociation{
			InstanceID: "execution-1", SessionID: "session-1", IncarnationID: "incarnation",
			HarnessGeneration: 1, NativeSessionID: "native", AgentStatus: "running",
		},
		delivery: &agentctl.DeliveryStatus{
			SessionID: "session-1", IncarnationID: "incarnation", HarnessGeneration: 1, StreamID: "stream",
			StorageCapability: journal.StorageCapability{Version: journal.CurrentProtocolVersion, Durable: true},
			ProcessManagerID:  "authenticated-successor",
		},
	}
}

func configureRemoteDockerProducerRecovery(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture, record *models.ExecutorRunning) *Manager {
	t.Helper()
	ctx := t.Context()
	store := newInMemorySecretStore()
	secret := &secrets.SecretWithValue{Value: "saved-token"}
	require.NoError(t, store.Create(ctx, secret))
	record.Metadata[MetadataKeyAuthTokenSecret] = secret.ID
	require.NoError(t, repo.UpsertExecutorRunning(ctx, record))
	manager, _ := task08ManagerWithBackend(t, fixture.executor)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	manager.SetPassthroughLookup(alwaysNotPassthrough)
	manager.SetRecoveryDeadline(time.Second)
	snapshot := task08RemoteSnapshot(record)
	snapshot.SessionIncarnationID = "incarnation"
	manager.workspaceInfoProvider = &task08RemoteSnapshotProvider{snapshots: map[string]*RemoteRecoverySnapshot{record.SessionID: snapshot}}
	manager.SetSecretStore(store)
	return manager
}

type rotateDockerCheckpointGeneration struct {
	*tasksqlite.Repository
	t *testing.T
}

func (r *rotateDockerCheckpointGeneration) CheckpointRecoveredDockerProducerIfCurrent(ctx context.Context, row *models.ExecutorRunning, generation *models.HarnessSessionGeneration, streamID string) error {
	r.t.Helper()
	require.NoError(r.t, r.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: row.SessionID, IncarnationID: generation.IncarnationID, Generation: 2, PredecessorGeneration: 1,
		NativeSessionID: "successor-native", CreationReason: "native_replacement",
	}))
	return r.Repository.CheckpointRecoveredDockerProducerIfCurrent(ctx, row, generation, streamID)
}

func (r *rotateDockerCheckpointGeneration) CheckpointExecutorRunningMetadataIfCurrent(ctx context.Context, row *models.ExecutorRunning, incarnation string) error {
	r.t.Helper()
	require.NoError(r.t, r.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: row.SessionID, IncarnationID: incarnation, Generation: 2, PredecessorGeneration: 1,
		NativeSessionID: "successor-native", CreationReason: "native_replacement",
	}))
	return r.Repository.CheckpointExecutorRunningMetadataIfCurrent(ctx, row, incarnation)
}
