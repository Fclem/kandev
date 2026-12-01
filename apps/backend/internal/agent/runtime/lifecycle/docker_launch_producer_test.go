package lifecycle

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestFreshLocalDockerLaunchPersistsProducerBeforeFirstStream(t *testing.T) {
	testFreshDockerLaunchProducer(t, executor.NameDocker)
}

// FreshRemoteDockerAbsenceForTest runs the launch and recovery half of the
// external-package test, then returns a fresh repository on the same SQL file.
func FreshRemoteDockerAbsenceForTest(t *testing.T) (*tasksqlite.Repository, *models.ExecutorRunning) {
	t.Helper()
	return testFreshDockerLaunchProducer(t, executor.NameRemoteDocker)
}

func testFreshDockerLaunchProducer(t *testing.T, runtime executor.Name) (*tasksqlite.Repository, *models.ExecutorRunning) {
	t.Helper()
	ctx := t.Context()
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{producer: "created-helper"})
	fixture.engine.mu.Lock()
	fixture.engine.allowCreate = true
	fixture.engine.mu.Unlock()
	transport := fixture.remoteSession
	cm := newCMTest(t)
	cm.dockerClient, cm.endpointResolver = transport.dockerClient, transport.endpoints
	transport.containerMgr = cm
	fixture.executor.reconnect, fixture.executor.launch = fixture.executor.reconnectToContainer, fixture.executor.launchFresh
	var backend ExecutorBackend = fixture.executor
	if runtime == executor.NameDocker {
		backend = &DockerExecutor{
			docker: transport.dockerClient, containerMgr: cm, endpoints: transport.endpoints,
			initialized: true, logger: newTestLogger(),
		}
	}
	record := fixture.record("", "")
	record.Runtime = runtime
	req := &ExecutorCreateRequest{
		InstanceID: record.AgentExecutionID, TaskID: record.TaskID, SessionID: record.SessionID,
		AgentConfig: newConfigStubAgent(), Metadata: map[string]interface{}{
			MetadataKeySSHHost: "build-box", MetadataKeySSHHostFingerprint: "SHA256:pinned",
			MetadataKeySetupScript: "true", metadataAgentctlProducerID: "previous-helper",
		},
	}
	instance, err := backend.CreateInstance(ctx, req)
	require.NoError(t, err)
	t.Cleanup(instance.Client.Close)
	require.Equal(t, 1, fixture.createInstanceCalls())

	dbPath := filepath.Join(t.TempDir(), "runtime.db")
	repo, database := openRetentionLifecycleRepository(t, dbPath)
	seedLaunchProducerSession(t, repo, record)
	manager, _ := task08ManagerWithBackend(t, backend)
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(newInMemorySecretStore())
	execution := instance.ToAgentExecution(req)
	require.NoError(t, manager.persistRuntimeSecrets(ctx, instance, execution))
	require.NoError(t, manager.persistExecutorRunningResult(ctx, execution))
	current, err := repo.GetExecutorRunningBySessionID(ctx, record.SessionID)
	require.NoError(t, err)
	require.Equal(t, "created-helper", current.Metadata[metadataAgentctlProducerID], "capture create evidence before any stream handshake")
	require.Equal(t, record.ContainerID, current.ContainerID)
	producer, err := repo.GetBackgroundWorkProducer(ctx, record.SessionID, "created-helper")
	require.NoError(t, err)
	require.Nil(t, producer)
	if runtime != executor.NameRemoteDocker {
		return repo, current
	}
	assertFreshRemoteDockerAbsence(t, manager, repo, fixture, current)
	require.NoError(t, database.Close())
	reopened, _ := openRetentionLifecycleRepository(t, dbPath)
	return reopened, current
}

func seedLaunchProducerSession(t *testing.T, repo *tasksqlite.Repository, record *models.ExecutorRunning) {
	t.Helper()
	ctx := t.Context()
	workspaceID, environmentID := "workspace-"+record.TaskID, "environment-"+record.TaskID
	require.NoError(t, repo.CreateWorkspace(ctx, &models.Workspace{ID: workspaceID, Name: "Docker"}))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: record.TaskID, WorkspaceID: workspaceID, Title: "Docker owner"}))
	require.NoError(t, repo.CreateTaskEnvironment(ctx, &models.TaskEnvironment{
		ID: environmentID, TaskID: record.TaskID, ExecutorType: string(record.Runtime),
		ExecutorID: "executor-" + record.TaskID, Status: models.TaskEnvironmentStatusReady,
	}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{
		ID: record.SessionID, TaskID: record.TaskID, QueueIncarnationID: "incarnation", TaskEnvironmentID: environmentID,
	}))
}

func assertFreshRemoteDockerAbsence(t *testing.T, manager *Manager, repo *tasksqlite.Repository,
	fixture *remoteDockerRecoveryFixture, record *models.ExecutorRunning,
) {
	t.Helper()
	ctx := t.Context()
	fixture.engine.mu.Lock()
	fixture.engine.removed = true
	fixture.engine.mu.Unlock()
	restarted, _ := task08ManagerWithBackend(t, fixture.executor)
	t.Cleanup(func() { require.NoError(t, restarted.Stop()) })
	restarted.SetExecutorRunningWriter(repo)
	restarted.SetSecretStore(manager.secretStore)
	restarted.SetPassthroughLookup(alwaysNotPassthrough)
	restarted.SetRecoveryDeadline(time.Second)
	snapshot := task08RemoteSnapshot(record)
	snapshot.SessionIncarnationID = "incarnation"
	restarted.workspaceInfoProvider = &task08RemoteSnapshotProvider{snapshots: map[string]*RemoteRecoverySnapshot{record.SessionID: snapshot}}
	require.NoError(t, restarted.Start(ctx))
	producer, err := repo.GetBackgroundWorkProducer(ctx, record.SessionID, getMetadataString(record.Metadata, metadataAgentctlProducerID))
	require.NoError(t, err)
	require.NotNil(t, producer)
	require.NotNil(t, producer.SettledAt, "Engine NotFound must fence the helper even before an observation registers it")
	require.NoError(t, restarted.Stop())
}
