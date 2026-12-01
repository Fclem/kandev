package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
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
			manager, deleteCtx, record, fixture, dead, _ := upgradeShapedDockerDeletion(t, name, "producer", "running")
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Equal(t, []string{"producer"}, *dead)
			require.Greater(t, fixture.engine.mutationCalls(), 0, "disposition must reach the exact container")
		})
		t.Run(string(name)+"/old peer", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead, sessionRoot := upgradeShapedDockerDeletion(t, name, "", "running")
			useMetadataOnlyDockerTarget(t, manager, deleteCtx, record)
			requireSessionDeletionSucceeds(t, manager, deleteCtx, record, sessionRoot)
			require.Empty(t, *dead)
			require.True(t, slices.ContainsFunc(fixture.controlRequests(), func(r remoteDockerHTTPRequest) bool {
				return r.method == http.MethodDelete && strings.HasPrefix(r.path, "/api/v1/instances/")
			}), "the exact legacy instance must be stopped: %+v", fixture.controlRequests())
			require.True(t, fixture.containerRemoved(), "the exact old container must be removed")
		})
		t.Run(string(name)+"/exited container", func(t *testing.T) {
			manager, deleteCtx, record, fixture, dead, sessionRoot := upgradeShapedDockerDeletion(t, name, "", "exited")
			useMetadataOnlyDockerTarget(t, manager, deleteCtx, record)
			requireSessionDeletionSucceeds(t, manager, deleteCtx, record, sessionRoot)
			require.Empty(t, *dead)
			require.True(t, fixture.containerRemoved(), "the exact exited container must be removed")
		})
		t.Run(string(name)+"/container gone", func(t *testing.T) {
			manager, deleteCtx, record, _, dead, _ := upgradeShapedDockerDeletion(t, name, "", "gone")
			require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true))
			require.Empty(t, *dead)
		})
	}
}

func TestDetachedDockerDeletionRequiresEngineAbsenceAfterControlDisposal(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		for _, state := range []string{"running", "exited"} {
			t.Run(string(name)+"/"+state, func(t *testing.T) {
				manager, ctx, record, fixture, _, sessionRoot := upgradeShapedDockerDeletion(t, name, "", state)
				useMetadataOnlyDockerTarget(t, manager, ctx, record)
				fixture.control.mu.Lock()
				fixture.control.forgetOnDelete = true
				fixture.control.mu.Unlock()
				fixture.engine.mu.Lock()
				fixture.engine.removalReply = http.StatusConflict
				if state == "running" {
					fixture.engine.removalReply = http.StatusForbidden
				}
				fixture.engine.mu.Unlock()

				err := manager.StopAgentWithReason(ctx, record.AgentExecutionID, StopReasonSessionDeleted, true)
				require.ErrorIs(t, err, ErrExecutionTeardownClosing)
				require.False(t, fixture.containerRemoved())
				if sessionRoot != "" {
					require.DirExists(t, sessionRoot)
				}
				fixture.engine.mu.Lock()
				fixture.engine.removalReply = 0
				fixture.engine.mu.Unlock()
				backend, err := manager.executorRegistry.GetBackend(name)
				require.NoError(t, err)
				restarted, _ := newRuntimeSelectionManager(t, backend)
				restarted.SetExecutorRunningWriter(manager.runningWriter)
				restarted.SetSecretStore(manager.secretStore)
				requireSessionDeletionSucceeds(t, restarted, ctx, record, sessionRoot)
				require.True(t, fixture.containerRemoved())
				wantDeletes := 0
				if state == "running" {
					wantDeletes = 1
				}
				deletes := 0
				for _, request := range fixture.controlRequests() {
					if request.method == http.MethodDelete {
						deletes++
					}
				}
				require.Equal(t, wantDeletes, deletes)
			})
		}
	}
}

func TestLegacyDockerCleanupSurvivesInterruptedControlPhase(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		for _, sqlRefusal := range []bool{false, true} {
			scenario := "lost control response"
			if sqlRefusal {
				scenario = "SQL refusal"
			}
			t.Run(string(name)+"/"+scenario, func(t *testing.T) {
				manager, ctx, record, fixture, _, sessionRoot := upgradeShapedDockerDeletion(t, name, "", "running")
				repo := manager.runningWriter.(*tasksqlite.Repository)
				fixture.control.mu.Lock()
				fixture.control.forgetOnDelete = true
				fixture.control.loseDeleteReply = !sqlRefusal
				fixture.control.mu.Unlock()
				if sqlRefusal {
					manager.SetExecutorRunningWriter(&refuseLegacyDockerClaim{Repository: repo})
				}
				require.ErrorIs(t, manager.StopAgentWithReason(ctx, record.AgentExecutionID, StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
				require.False(t, fixture.containerRemoved())
				fixture.control.mu.Lock()
				deleted := fixture.control.legacyDeleted
				fixture.control.loseDeleteReply = false
				fixture.control.mu.Unlock()
				require.Equal(t, !sqlRefusal, deleted, "legacy control dispatch requires a committed cleanup claim")

				backend, err := manager.executorRegistry.GetBackend(name)
				require.NoError(t, err)
				restarted, _ := newRuntimeSelectionManager(t, backend)
				restarted.SetExecutorRunningWriter(repo)
				restarted.SetSecretStore(manager.secretStore)
				if !sqlRefusal {
					fixture.control.mu.Lock()
					fixture.control.otherLiveOwner = true
					fixture.control.mu.Unlock()
					require.ErrorIs(t, restarted.StopAgentWithReason(ctx, record.AgentExecutionID, StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
					require.Zero(t, fixture.engineMutationCalls(), "the claim cannot remove a container that now has another owner")
					fixture.control.mu.Lock()
					fixture.control.otherLiveOwner = false
					fixture.control.mu.Unlock()
				}
				requireSessionDeletionSucceeds(t, restarted, ctx, record, sessionRoot)
				require.True(t, fixture.containerRemoved())
			})
		}
	}
}

func TestLegacyDockerCleanupDoesNotRetryUnobservedDelete(t *testing.T) {
	for _, runtime := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		t.Run(string(runtime), func(t *testing.T) {
			manager, ctx, record, fixture, _, sessionRoot := upgradeShapedDockerDeletion(t, runtime, "", "running")
			repo := manager.runningWriter.(*tasksqlite.Repository)
			fixture.control.mu.Lock()
			fixture.control.dropBeforeDelete = true
			fixture.control.mu.Unlock()
			require.ErrorIs(t, manager.StopAgentWithReason(ctx, record.AgentExecutionID, StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
			claimed, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
			require.NoError(t, err)
			require.Equal(t, record.ContainerID, claimed.Metadata[legacyDockerDisposedTargetKey])
			before := len(fixture.controlRequests())
			fixture.control.mu.Lock()
			fixture.control.dropBeforeDelete = false
			fixture.control.mu.Unlock()

			backend, err := manager.executorRegistry.GetBackend(runtime)
			require.NoError(t, err)
			restarted, _ := newRuntimeSelectionManager(t, backend)
			restarted.SetExecutorRunningWriter(repo)
			restarted.SetSecretStore(manager.secretStore)
			require.ErrorIs(t, restarted.StopAgentWithReason(ctx, record.AgentExecutionID, StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
			requests := fixture.controlRequests()
			require.Greater(t, len(requests), before, "recovery must recheck the potentially live owner")
			var deletes int
			for _, request := range requests {
				if request.method == http.MethodDelete {
					deletes++
				}
			}
			require.Equal(t, 1, deletes, "recovery must not reissue an ID-only DELETE")
			require.Zero(t, fixture.engineMutationCalls())
			require.False(t, fixture.containerRemoved())
			if sessionRoot != "" {
				require.DirExists(t, sessionRoot)
			}
		})
	}
}

type refuseLegacyDockerClaim struct{ *tasksqlite.Repository }

func (*refuseLegacyDockerClaim) CheckpointExecutorRunningMetadataIfCurrent(context.Context, *models.ExecutorRunning, string) error {
	return errors.New("injected SQL refusal")
}

func TestDetachedDockerMissingLegacyInventoryDoesNotAuthorizeEngineRemoval(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		t.Run(string(name), func(t *testing.T) {
			manager, ctx, record, fixture, _, sessionRoot := upgradeShapedDockerDeletion(t, name, "", "running")
			useMetadataOnlyDockerTarget(t, manager, ctx, record)
			fixture.control.mu.Lock()
			fixture.control.forgetOnDelete = true
			fixture.control.legacyDeleted = true
			fixture.control.mu.Unlock()
			err := manager.StopAgentWithReason(ctx, record.AgentExecutionID, StopReasonSessionDeleted, true)
			require.ErrorIs(t, err, ErrExecutionTeardownClosing)
			require.Zero(t, fixture.engine.mutationCalls())
			if sessionRoot != "" {
				require.DirExists(t, sessionRoot)
			}
		})
	}
}

func useMetadataOnlyDockerTarget(t *testing.T, manager *Manager, ctx context.Context, record *models.ExecutorRunning) {
	t.Helper()
	repo := manager.runningWriter.(*tasksqlite.Repository)
	require.NotEmpty(t, record.ContainerID)
	record.Metadata[MetadataKeyContainerID] = record.ContainerID
	record.ContainerID = ""
	require.NoError(t, repo.UpsertExecutorRunning(ctx, record))
	retainDockerContainer(t, repo, "unrelated-task", "unrelated-container")
}

// The old-peer and exited-container cleanup destroys the container, so it is
// held to the same retention fence as every other provider stop: a retained
// workspace keeps its container and the deletion fails.
func TestDetachedDockerDeletionPreservesRetainedWorkspace(t *testing.T) {
	for _, name := range []executor.Name{executor.NameDocker, executor.NameRemoteDocker} {
		for _, state := range []string{"running", "exited"} {
			t.Run(string(name)+"/"+state, func(t *testing.T) {
				manager, deleteCtx, record, fixture, _, sessionRoot := upgradeShapedDockerDeletion(t, name, "", state)
				repo := manager.runningWriter.(*tasksqlite.Repository)
				exact := record.ContainerID
				useMetadataOnlyDockerTarget(t, manager, deleteCtx, record)
				retainDockerContainer(t, repo, "retaining-task", exact)
				err := manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true)
				require.False(t, fixture.containerRemoved(), "the retained workspace's container was removed: %v", err)
				require.ErrorContains(t, err, "workspace retained")
				require.False(t, slices.ContainsFunc(fixture.controlRequests(), func(r remoteDockerHTTPRequest) bool {
					return r.method == http.MethodDelete
				}), "the retained workspace's agentctl instance was stopped")
				if sessionRoot != "" {
					require.DirExists(t, sessionRoot)
				}
			})
		}
	}
}

func retainDockerContainer(t *testing.T, repo *tasksqlite.Repository, taskID, containerID string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: taskID, Title: taskID}))
	snapshot, err := json.Marshal(map[string]any{
		"workspace_cleanup": "retain", "retention_inventory_captured": true,
		"task_environment": &models.TaskEnvironment{ContainerID: containerID},
	})
	require.NoError(t, err)
	require.NoError(t, repo.CreateTaskResourceCleanupJob(ctx, &models.TaskResourceCleanupJob{
		OperationID: taskID, TaskID: taskID, Trigger: models.TaskResourceCleanupTriggerDelete,
		ResourceSnapshot: string(snapshot),
	}))
}

// requireSessionDeletionSucceeds runs the session deletion's runtime stop and
// then removes the session as the orchestrator does after a successful stop.
// A local Docker deletion also removes the per-instance session dir.
func requireSessionDeletionSucceeds(
	t *testing.T, manager *Manager, deleteCtx context.Context, record *models.ExecutorRunning, sessionRoot string,
) {
	t.Helper()
	require.NoError(t, manager.StopAgentWithReason(deleteCtx, record.AgentExecutionID, StopReasonSessionDeleted, true),
		"the deletion's runtime stop must succeed")
	if sessionRoot != "" {
		require.NoDirExists(t, sessionRoot, "the per-instance session dir must be cleaned")
	}
	identity, ok := deleteCtx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity)
	require.True(t, ok)
	repo := manager.runningWriter.(*tasksqlite.Repository)
	session, err := repo.GetTaskSession(deleteCtx, identity.sessionID)
	require.NoError(t, err)
	require.NoError(t, repo.DeleteTaskSession(deleteCtx, session), "the session row must be deletable after the stop")
	_, err = repo.GetTaskSession(deleteCtx, identity.sessionID)
	require.ErrorIs(t, err, models.ErrTaskSessionNotFound)
}

// upgradeShapedDockerDeletion builds a detached Docker row with no teardown
// attempt or producer evidence; state is the exact container's engine state,
// or "gone" when the container no longer exists. A local Docker backend also
// gets a seeded per-instance session dir, whose path is returned.
func upgradeShapedDockerDeletion(
	t *testing.T, name executor.Name, peerProducer, state string,
) (*Manager, context.Context, *models.ExecutorRunning, *remoteDockerRecoveryFixture, *[]string, string) {
	t.Helper()
	ctx := t.Context()
	engineState := state
	if state == "gone" {
		engineState = "running"
	}
	fixture := newRemoteDockerRecoveryFixture(t, engineState, remoteDockerRecoveryInstance{producer: peerProducer, allowTerminalStop: true})
	fixture.control.mu.Lock()
	fixture.control.forgetOnDelete = true
	fixture.control.mu.Unlock()
	fixture.engine.mu.Lock()
	fixture.engine.allowRemoval = true
	fixture.engine.removed = state == "gone"
	fixture.engine.mu.Unlock()
	record := fixture.record("saved", "")
	var backend ExecutorBackend = fixture.executor
	sessionRoot := ""
	if name == executor.NameDocker {
		home := t.TempDir()
		sessionRoot = InstanceSessionRoot(home, record.AgentExecutionID)
		require.NoError(t, os.MkdirAll(sessionRoot, 0o755))
		backend = &DockerExecutor{
			docker: fixture.remoteSession.dockerClient, endpoints: fixture.remoteSession.endpoints,
			initialized: true, logger: newTestLogger(), kandevHomeDir: home,
		}
	}
	manager, _ := newRuntimeSelectionManager(t, backend)
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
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
	return manager, WithSessionDeletionIdentity(ctx, session), record, fixture, dead, sessionRoot
}
