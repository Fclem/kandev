package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/task/models"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestLocalDockerRestartCleansExactAbsentSessionRoot(t *testing.T) {
	for _, scenario := range []string{"exact", "tracked without pending owner", "rotated target", "rotated incarnation", "retained workspace", "stop-only exit"} {
		t.Run(scenario, func(t *testing.T) { testLocalDockerRestartCleanup(t, scenario) })
	}
}

func testLocalDockerRestartCleanup(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, db := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	attempt.ControlIncarnationID, attempt.Confirmed = "incarnation", true
	if scenario == "stop-only exit" {
		attempt = round10ExpiredRetainedStop(config.producer)
		attempt.Confirmed, attempt.AgentStopFailed = true, true
	}
	row := round10RetainedRow(fixture, attempt)
	row.Runtime = executor.NameDocker
	if scenario != "tracked without pending owner" {
		attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	}
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	home := t.TempDir()
	root := InstanceSessionRoot(home, row.AgentExecutionID)
	artifact := filepath.Join(root, "journal", "fixture")
	require.NoError(t, os.MkdirAll(filepath.Dir(artifact), 0o700))
	require.NoError(t, os.WriteFile(artifact, []byte("captured state"), 0o600))
	engine := fixture.remoteSession.dockerClient
	if scenario == "stop-only exit" {
		require.NoError(t, engine.StopContainer(ctx, row.ContainerID, dockerStopContainerTimeout))
	} else {
		require.NoError(t, engine.RemoveContainer(ctx, row.ContainerID, true))
	}
	require.FileExists(t, artifact)

	var once sync.Once
	fixture.engine.beforeInspect = func() {
		once.Do(func() {
			switch scenario {
			case "rotated target":
				_, err := db.ExecContext(ctx, `UPDATE executors_running SET container_id = ? WHERE session_id = ?`, "successor-container", row.SessionID)
				if err != nil {
					t.Error(err)
				}
			case "rotated incarnation":
				_, err := db.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = ? WHERE id = ?`, "successor", row.SessionID)
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	runtime := &DockerExecutor{docker: engine, endpoints: fixture.remoteSession.endpoints, initialized: true, logger: newTestLogger(), kandevHomeDir: home}
	manager, _ := newRuntimeSelectionManager(t, runtime)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	if scenario == "retained workspace" {
		manager.SetExecutorRunningWriter(round9RetainedBindSource{Repository: repo})
	}
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		_, err := os.Stat(root)
		assertAbsentBeforeFence(t, err)
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, "incarnation")
	})
	require.NoError(t, manager.Start(ctx))
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Equal(t, 1, fixture.engine.mutationCalls(), "startup must only inspect the Engine")
	switch scenario {
	case "exact", "tracked without pending owner":
		require.NoDirExists(t, root)
		require.True(t, saved.Disposed)
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.NotNil(t, producer)
	case "stop-only exit":
		require.FileExists(t, artifact)
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.Nil(t, saved)
		require.Nil(t, producer)
	default:
		require.FileExists(t, artifact)
		require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
		require.False(t, saved.Disposed)
		require.Nil(t, producer)
	}
}

func assertAbsentBeforeFence(t *testing.T, err error) {
	t.Helper()
	if !os.IsNotExist(err) {
		t.Errorf("session root must be absent before producer fencing; stat error = %v", err)
	}
}
