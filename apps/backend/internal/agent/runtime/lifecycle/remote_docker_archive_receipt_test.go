package lifecycle

import (
	"context"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/kandev/kandev/internal/testutil"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound19TrackedRemoteDockerArchiveDoesNotFenceRotatedAttempt(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			archive := newTrackedRemoteDockerArchive(t, engine)
			rotateDetachedDockerAttemptAtReadback(t, archive.fixture, archive.repo, archive.row.SessionID)
			require.ErrorIs(t, archive.stop(t.Context()), models.ErrExecutionRotated)
			require.True(t, archive.fixture.containerRemoved(), "rotation follows the exact Engine removal")
			current, successor := readRound9DockerAttempt(t, archive.repo, archive.row.SessionID)
			require.Equal(t, "successor-attempt", successor.Request.AttemptID)
			require.False(t, successor.Disposed)
			require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
			require.Nil(t, archive.fence(t))
			require.Zero(t, archive.notifications)
		})
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound19TrackedRemoteDockerArchiveCommitsBeforeCleanup(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			archive := newTrackedRemoteDockerArchive(t, engine)
			require.NoError(t, archive.stop(t.Context()))
			require.True(t, archive.fixture.containerRemoved())
			archive.requireCompleted(t)
		})
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound19TrackedRemoteDockerArchiveReceiptRollsBackOnFenceRefusal(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			archive := newTrackedRemoteDockerArchive(t, engine)
			ctx := t.Context()
			prior, attempt := readRound9DockerAttempt(t, archive.repo, archive.row.SessionID)
			require.NoError(t, archive.repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, prior.SessionID, "other-producer", attempt.ControlIncarnationID))
			_, err := archive.database.ExecContext(ctx, `CREATE UNIQUE INDEX refuse_archive_fence
				ON task_session_background_producers ((1)) WHERE settled_at IS NOT NULL`)
			require.NoError(t, err)
			require.ErrorContains(t, archive.stop(ctx), "refuse_archive_fence")
			require.True(t, archive.fixture.containerRemoved())
			current, retained := readRound9DockerAttempt(t, archive.repo, prior.SessionID)
			require.Equal(t, attempt, retained)
			require.Equal(t, prior.Status, current.Status)
			require.True(t, prior.UpdatedAt.Equal(current.UpdatedAt))
			require.Nil(t, archive.fence(t))
			require.Zero(t, archive.notifications)
			mutations := archive.fixture.engine.mutationCalls()

			_, err = archive.database.ExecContext(ctx, `DROP INDEX refuse_archive_fence`)
			require.NoError(t, err)
			require.NoError(t, archive.stop(ctx))
			require.Equal(t, mutations, archive.fixture.engine.mutationCalls(), "retry uses exact NotFound evidence")
			archive.requireCompleted(t)
		})
	}
}

type trackedRemoteDockerArchive struct {
	manager       *Manager
	fixture       *remoteDockerRecoveryFixture
	repo          *tasksqlite.Repository
	database      *sqlx.DB
	row           *models.ExecutorRunning
	producer      string
	notifications int
}

func newTrackedRemoteDockerArchive(t *testing.T, engine string) *trackedRemoteDockerArchive {
	t.Helper()
	ctx := t.Context()
	repo, database := newRemoteDockerArchiveRepo(t, engine)
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	fixture.engine.allowRemoval = true
	attempt := newPendingDockerStop("archive-producer", StopReasonTaskArchived, true)
	attempt.Confirmed = true
	attempt.ControlIncarnationID = "incarnation"
	row := round10RetainedRow(fixture, attempt)
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	manager, _ := newRuntimeSelectionManager(t, fixture.executor)
	manager.closeStopCh() // Retry explicitly with the same tracked owner.
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	execution := &AgentExecution{
		ID: row.AgentExecutionID, TaskID: row.TaskID, SessionID: row.SessionID, RuntimeName: row.Runtime,
		ContainerID: row.ContainerID, DeliveryIncarnationID: attempt.ControlIncarnationID,
		metadata: row.Metadata,
	}
	execution.teardownAttempt.Store(attempt)
	require.NoError(t, manager.executionStore.Add(execution))

	archive := &trackedRemoteDockerArchive{manager: manager, fixture: fixture, repo: repo, database: database, row: row, producer: attempt.Request.ProducerID}
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, id, producer string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, id, producer, BackgroundWorkDisposalIncarnation(ctx, id))
	})
	manager.SetBackgroundWorkProducerFenced(func(id, producer string) {
		committed, receipt := readRound9DockerAttempt(t, repo, id)
		require.Equal(t, models.ExecutorRunningStatusStopped, committed.Status)
		require.Equal(t, attempt.Request, receipt.Request)
		require.True(t, receipt.Disposed)
		require.Equal(t, archive.producer, producer)
		archive.requireSettledFence(t)
		archive.notifications++
	})
	return archive
}

func newRemoteDockerArchiveRepo(t *testing.T, engine string) (*tasksqlite.Repository, *sqlx.DB) {
	t.Helper()
	if engine == "SQLite" {
		return runOwnerTestRepository(t)
	}
	database := testutil.OpenIsolatedPostgres(t, testutil.PostgresDSNFromEnv(t))
	repo, err := tasksqlite.NewWithDB(database, database, nil)
	require.NoError(t, err)
	return repo, database
}

func (a *trackedRemoteDockerArchive) stop(ctx context.Context) error {
	return a.manager.StopAgentWithReason(ctx, a.row.AgentExecutionID, StopReasonTaskArchived, true)
}

func (a *trackedRemoteDockerArchive) fence(t *testing.T) *models.BackgroundWorkProducer {
	t.Helper()
	fence, err := a.repo.GetBackgroundWorkProducer(t.Context(), a.row.SessionID, a.producer)
	require.NoError(t, err)
	return fence
}

func (a *trackedRemoteDockerArchive) requireSettledFence(t *testing.T) {
	t.Helper()
	fence := a.fence(t)
	require.NotNil(t, fence)
	require.NotNil(t, fence.SettledAt)
}

func (a *trackedRemoteDockerArchive) requireCompleted(t *testing.T) {
	t.Helper()
	a.requireSettledFence(t)
	require.Equal(t, 1, a.notifications)
	_, err := a.repo.GetExecutorRunningBySessionID(t.Context(), a.row.SessionID)
	require.ErrorIs(t, err, models.ErrExecutorRunningNotFound, "archive need not retain the committed receipt")
}
