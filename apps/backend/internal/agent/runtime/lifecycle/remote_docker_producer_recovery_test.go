package lifecycle

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
	t.Run("same target", func(t *testing.T) { testRefreshRemoteDockerProducer(t, false) })
	t.Run("rotated target", func(t *testing.T) { testRefreshRemoteDockerProducer(t, true) })
}

func testRefreshRemoteDockerProducer(t *testing.T, rotate bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerRecoveryInstance{producer: "authenticated-successor", requiredToken: "saved-token"}
	if rotate {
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
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	record := fixture.record("", "")
	seedLaunchProducerSession(t, repo, record)
	record.Status = models.ExecutorRunningStatusRunning
	record.Metadata[metadataAgentctlProducerID] = "old-producer"
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, record)

	require.NoError(t, manager.Start(ctx))
	require.True(t, fixture.statusWasChecked())
	current, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
	require.NoError(t, err)
	if rotate {
		require.Equal(t, "reassigned-host-producer", current.Metadata[metadataAgentctlProducerID])
		require.Equal(t, "reassigned-docker-host", current.Metadata[MetadataKeySSHHost])
	} else {
		require.Equal(t, "authenticated-successor", current.Metadata[metadataAgentctlProducerID])
	}
	require.Zero(t, fixture.engineMutationCalls())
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
