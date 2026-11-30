package lifecycle

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
)

// A Docker row stopped before the upgrade carries neither a teardown attempt
// nor producer evidence. Deletion probes the exact saved container and the
// authenticated control inventory instead of staying closing forever: a
// guarded peer is disposed under its authenticated producer, an old peer is
// disposed through its exact legacy instance and container, an exited exact
// container is removed, and a container proven gone completes.
func TestDetachedDockerDeletionResolvesUpgradeShapedRows(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		t.Run(string(name)+"/guarded peer", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead := upgradeShapedDockerDeletion(t, name, "producer", "running")
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Equal(t, []string{"producer"}, *dead)
			require.Greater(t, fixture.engine.mutationCalls(), 0, "disposition must reach the exact container")
		})
		t.Run(string(name)+"/old peer", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead := upgradeShapedDockerDeletion(t, name, "", "running")
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true),
				"an authenticated old peer is disposed by its exact legacy instance and container")
			require.Empty(t, *dead)
			require.True(t, slices.ContainsFunc(fixture.controlRequests(), func(r remoteDockerHTTPRequest) bool {
				return r.method == http.MethodDelete && strings.HasPrefix(r.path, "/api/v1/instances/")
			}), "the exact legacy instance must be stopped: %+v", fixture.controlRequests())
			require.True(t, fixture.containerRemoved(), "the exact old container must be removed")
		})
		t.Run(string(name)+"/exited container", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead := upgradeShapedDockerDeletion(t, name, "", "exited")
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Empty(t, *dead)
			require.True(t, fixture.containerRemoved(), "the exact exited container must be removed")
		})
		t.Run(string(name)+"/container gone", func(t *testing.T) {
			manager, deleteCtx, record, _, dead := upgradeShapedDockerDeletion(t, name, "", "gone")
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Empty(t, *dead)
		})
	}
}

// upgradeShapedDockerDeletion builds a detached Docker row with no teardown
// attempt or producer evidence; state is the exact container's engine state,
// or "gone" when the container no longer exists.
func upgradeShapedDockerDeletion(
	t *testing.T, name executor.Name, peerProducer, state string,
) (*Manager, context.Context, *models.ExecutorRunning, *remoteDockerRecoveryFixture, *[]string) {
	t.Helper()
	ctx := t.Context()
	engineState := state
	if state == "gone" {
		engineState = "running"
	}
	fixture := newRemoteDockerRecoveryFixture(t, engineState, remoteDockerRecoveryInstance{producer: peerProducer, allowTerminalStop: true})
	fixture.engine.mu.Lock()
	fixture.engine.allowRemoval = true
	fixture.engine.removed = state == "gone"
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
