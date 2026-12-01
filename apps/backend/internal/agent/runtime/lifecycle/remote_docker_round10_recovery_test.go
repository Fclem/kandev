package lifecycle

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound10RemoteDockerRetainedEvidenceSurvivesUnavailablePeer(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "closing despite forwarded 503"
		if mismatch {
			name = "producer mismatch"
		}
		t.Run(name, func(t *testing.T) { testRound10RetainedEvidence(t, mismatch) })
	}
}

func testRound10RetainedEvidence(t *testing.T, mismatch bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := round10ExpiredRetainedStop(config.producer)
	if mismatch {
		config.producer = "different-producer"
	} else {
		config.closing, config.unreported = attempt, true
		config.controlInventory.ChildGeneration = attempt.Request.ChildGeneration
		config.controlInventory.TeardownAttempts = []types.TeardownResult{{
			TeardownRequest: attempt.Request, State: types.TeardownClosing,
		}}
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	row := round10RetainedRow(fixture, attempt)
	attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(ctx))
	err := manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false)
	require.ErrorIs(t, err, ErrExecutionTeardownClosing)
	if mismatch {
		require.ErrorIs(t, err, errTeardownPeerChanged)
	} else {
		require.NotEmpty(t, fixture.instance.snapshot(), "the instance forward returned 503")
	}
	assertRound10Unresolved(t, repo, fixture, row, attempt)
	require.NoError(t, manager.Stop())

	// The next backend sees authenticated 404 and empty inventory, not the
	// positive response that the first backend used to refuse fallback.
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	config = remoteDockerProducerProof()
	config.missing = true
	fresh := newRemoteDockerRecoveryFixture(t, "running", config)
	fresh.engine.allowRemoval = true
	restarted := round10DockerManager(t, repo, fresh, current)
	require.NoError(t, restarted.Start(ctx))
	require.ErrorIs(t, restarted.StopAgentWithReason(ctx, row.AgentExecutionID, "", false), ErrExecutionTeardownClosing)
	assertRound10Unresolved(t, repo, fresh, row, attempt)
	_, after := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, saved.StopReport, after.StopReport)
	require.Equal(t, saved.RetainedState, after.RetainedState)
	if mismatch {
		require.Equal(t, retainedStopRejected, after.StopReport)
	} else {
		require.Equal(t, types.TeardownClosing, after.RetainedState)
	}
	require.NoError(t, restarted.Stop())
	resolveRound10RetainedReceipt(t, repo, current, attempt.Request)
}

func resolveRound10RetainedReceipt(t *testing.T, repo *tasksqlite.Repository, row *models.ExecutorRunning, request types.TeardownRequest) {
	t.Helper()
	config := remoteDockerProducerProof()
	config.controlInventory = types.TeardownInventory{
		ChildGeneration:  request.ChildGeneration,
		TeardownAttempts: []types.TeardownResult{{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true}},
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	delete(fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints), 41001)
	manager := round10DockerManager(t, repo, fixture, row)
	require.NoError(t, manager.Start(t.Context()))
	require.NoError(t, manager.StopAgentWithReason(t.Context(), row.AgentExecutionID, "", false))
	checkRound10TrackedStop(t, repo, fixture, manager, row, "retained")
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound10StartupRestoresTrackedRemoteDockerRetain(t *testing.T) {
	for _, name := range []string{"running", "exited", "rotated target", "rotated incarnation"} {
		t.Run(name, func(t *testing.T) { testRound10TrackedRetain(t, name) })
	}
}

func testRound10TrackedRetain(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, database := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.missing = true
	state := "exited"
	if scenario == "running" {
		state = "running"
	}
	fixture := newRemoteDockerRecoveryFixture(t, state, config)
	fixture.engine.allowRemoval = true
	attempt := round10ExpiredRetainedStop(config.producer)
	if scenario == "exited" {
		// The prior backend authorized fallback and stopped this exact
		// container, but crashed before committing the retained disposition.
		attempt.Confirmed, attempt.AgentStopFailed = true, true
	}
	row := round10RetainedRow(fixture, attempt)
	seedLaunchProducerSession(t, repo, row)
	manager := round10DockerManager(t, repo, fixture, row)
	if scenario == "rotated target" || scenario == "rotated incarnation" {
		rotated := make(chan error, 1)
		var rotate sync.Once
		fixture.engine.beforeInspect = func() {
			rotate.Do(func() {
				if scenario == "rotated incarnation" {
					_, err := database.ExecContext(ctx, `UPDATE task_sessions SET queue_incarnation_id = 'successor' WHERE id = 'session-1'`)
					rotated <- err
					return
				}
				current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
				if err == nil {
					current.Metadata[MetadataKeySSHHost] = "successor-host"
					err = repo.UpsertExecutorRunning(ctx, current)
				}
				rotated <- err
			})
		}
		require.NoError(t, manager.Start(ctx))
		select {
		case err := <-rotated:
			require.NoError(t, err)
		default:
			t.Fatal("startup did not reach the exact Engine inspect barrier")
		}
		_, tracked := manager.executionStore.Get(row.AgentExecutionID)
		require.False(t, tracked, "rotated ownership cannot restore a teardown waiter")
		assertRound10Unresolved(t, repo, fixture, row, attempt)
		return
	}
	allowCommit := make(chan struct{})
	release := sync.OnceFunc(func() { close(allowCommit) })
	t.Cleanup(release)
	completion := &round10RetainedCompletion{Repository: repo, allowCommit: allowCommit, completed: make(chan error, 1)}
	manager.SetExecutorRunningWriter(completion)
	require.NoError(t, manager.Start(ctx))
	execution, tracked := manager.executionStore.Get(row.AgentExecutionID)
	require.True(t, tracked, "startup must restore the exact tracked retain waiter")
	require.True(t, execution.teardownWaiter.Load())
	require.Equal(t, attempt.Request, execution.teardownAttempt.Load().Request)
	require.True(t, attempt.HardDeadline.Equal(execution.teardownAttempt.Load().HardDeadline))
	require.ErrorIs(t, manager.ensureDurableExecutionSelectionCompatible(ctx, row.SessionID, "", "remote_docker", true),
		ErrExecutionTeardownClosing, "Resume must stay fenced before the exact stopped row commits")
	release()
	select {
	case err := <-completion.completed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup waiter did not complete the exact retained stop")
	}
	checkRound10TrackedStop(t, repo, fixture, manager, row, state)
}

func checkRound10TrackedStop(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture,
	manager *Manager, row *models.ExecutorRunning, state string,
) {
	t.Helper()
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Nil(t, saved)
	require.NoError(t, manager.ensureDurableExecutionSelectionCompatible(t.Context(), row.SessionID, "", "remote_docker", true))
	if state == "running" {
		require.Equal(t, 1, fixture.engine.mutationCalls(), "only the exact Engine stop is allowed")
	} else {
		require.Zero(t, fixture.engine.mutationCalls(), "exited is a stop-only proof, not a reason to stop or remove again")
	}
	require.False(t, fixture.containerRemoved())
	producer, err := repo.GetBackgroundWorkProducer(t.Context(), row.SessionID, getMetadataString(row.Metadata, metadataAgentctlProducerID))
	require.NoError(t, err)
	require.Nil(t, producer, "Engine exit is not producer disposal")
	assertNoPendingDockerLegacyStop(t, fixture)
}

func round10ExpiredRetainedStop(producer string) *executionTeardownAttempt {
	attempt := newPendingDockerStop(producer, "", false)
	attempt.CaptureChild, attempt.Request.ChildGeneration = false, 1
	attempt.ControlIncarnationID = "incarnation"
	attempt.HardDeadline = time.Now().Add(-time.Minute).UTC()
	attempt.StopReport = retainedStopUnavailable
	return attempt
}

func round10RetainedRow(fixture *remoteDockerRecoveryFixture, attempt *executionTeardownAttempt) *models.ExecutorRunning {
	row := fixture.record("", "")
	row.Status = models.ExecutorRunningStatusRunning
	row.Metadata[metadataAgentctlProducerID] = attempt.Request.ProducerID
	row.Metadata[executionTeardownMetadataKey] = attempt
	return row
}

func round10DockerManager(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture, row *models.ExecutorRunning) *Manager {
	t.Helper()
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, id, producer string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, id, producer, BackgroundWorkDisposalIncarnation(ctx, id))
	})
	return manager
}

func assertRound10Unresolved(t *testing.T, repo *tasksqlite.Repository, fixture *remoteDockerRecoveryFixture,
	row *models.ExecutorRunning, attempt *executionTeardownAttempt,
) {
	t.Helper()
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.NotNil(t, saved)
	require.Equal(t, attempt.Request, saved.Request)
	require.True(t, attempt.HardDeadline.Equal(saved.HardDeadline))
	require.False(t, saved.Disposed || saved.Confirmed)
	require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
	producer, err := repo.GetBackgroundWorkProducer(t.Context(), row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer)
	require.Zero(t, fixture.engine.mutationCalls())
	assertNoPendingDockerLegacyStop(t, fixture)
}

type round10RetainedCompletion struct {
	*tasksqlite.Repository
	allowCommit <-chan struct{}
	completed   chan error
}

func (r *round10RetainedCompletion) CompleteDockerTeardownForIncarnationIfCurrent(ctx context.Context, row *models.ExecutorRunning, incarnation string) error {
	select {
	case <-r.allowCommit:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := r.Repository.CompleteDockerTeardownForIncarnationIfCurrent(ctx, row, incarnation)
	r.completed <- err
	return err
}
