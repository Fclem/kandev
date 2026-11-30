package lifecycle

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
)

// A Docker row stopped before the upgrade carries neither a teardown attempt
// nor producer evidence. Deletion probes the exact saved container and the
// authenticated control inventory instead of staying closing forever: a
// guarded peer is disposed under its authenticated producer, an old peer
// negotiates the legacy path, and a container proven gone completes.
func TestDetachedDockerDeletionResolvesUpgradeShapedRows(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		t.Run(string(name)+"/guarded peer", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead := upgradeShapedDockerDeletion(t, name, "producer", false)
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Equal(t, []string{"producer"}, *dead)
			require.Greater(t, fixture.engine.mutationCalls(), 0, "disposition must reach the exact container")
		})
		t.Run(string(name)+"/old peer", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead := upgradeShapedDockerDeletion(t, name, "", false)
			err := manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true)
			require.ErrorIs(t, err, ErrExecutionNotFound, "an old peer takes the pre-guarded deletion path")
			require.Empty(t, *dead)
			require.Zero(t, fixture.engine.mutationCalls())
		})
		t.Run(string(name)+"/container gone", func(t *testing.T) {
			manager, deleteCtx, record, _, dead := upgradeShapedDockerDeletion(t, name, "", true)
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Empty(t, *dead)
		})
	}
}

func upgradeShapedDockerDeletion(
	t *testing.T, name executor.Name, peerProducer string, containerGone bool,
) (*Manager, context.Context, *models.ExecutorRunning, *remoteDockerRecoveryFixture, *[]string) {
	t.Helper()
	ctx := t.Context()
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{producer: peerProducer, allowTerminalStop: true})
	fixture.engine.mu.Lock()
	fixture.engine.allowRemoval = true
	fixture.engine.removed = containerGone
	fixture.engine.mu.Unlock()
	var backend ExecutorBackend = fixture.executor
	if name == executor.NameDocker {
		backend = &DockerExecutor{
			docker: fixture.remoteSession.dockerClient, endpoints: fixture.remoteSession.endpoints,
			initialized: true, logger: newTestLogger(),
		}
	}
	manager, _ := newRuntimeSelectionManager(t, backend)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	record := fixture.record("saved", "")
	record.Runtime, record.Status = name, models.ExecutorRunningStatusStopped
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: record.TaskID, Title: "Delete an upgraded Docker owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: record.SessionID, TaskID: record.TaskID}))
	store := newInMemorySecretStore()
	secret := &secrets.SecretWithValue{Value: "saved"}
	require.NoError(t, store.Create(ctx, secret))
	record.Metadata[MetadataKeyAuthTokenSecret] = secret.ID
	require.NoError(t, repo.UpsertExecutorRunning(ctx, record))
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(store)
	dead := &[]string{}
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		*dead = append(*dead, producer)
		return nil
	}
	session, err := repo.GetTaskSession(ctx, record.SessionID)
	require.NoError(t, err)
	return manager, WithSessionDeletionIdentity(ctx, session), record, fixture, dead
}
