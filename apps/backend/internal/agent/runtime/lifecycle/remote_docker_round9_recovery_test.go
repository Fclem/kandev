package lifecycle

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound9ControlInventoryReceiptWhenInstanceForwardIsUnavailable(t *testing.T) {
	for _, scenario := range []string{"exact", "tracked restart", "wrong attempt", "wrong child", "rotated incarnation", "rotated producer"} {
		t.Run(scenario, func(t *testing.T) { testControlInventoryDockerReceipt(t, scenario) })
	}
}

func testControlInventoryDockerReceipt(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
	attempt.Request.ChildGeneration = 3
	receipt := types.TeardownResult{TeardownRequest: attempt.Request, Reaped: true, State: types.TeardownRetainedState}
	switch scenario {
	case "wrong attempt":
		receipt.AttemptID = "other-attempt"
	case "wrong child":
		receipt.ChildGeneration++
	case "rotated incarnation":
		config.queueIncarnation = "replacement-incarnation"
	case "rotated producer":
		config.producer = "replacement-producer"
	}
	config.controlInventory = types.TeardownInventory{ChildGeneration: 3, TeardownAttempts: []types.TeardownResult{receipt}}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	delete(fixture.remoteSession.endpoints.(remoteDockerRecoveryEndpoints), 41001)
	fixture.engine.allowRemoval, fixture.engine.removalReply = true, http.StatusConflict
	row := fixture.record("", "")
	row.Status = models.ExecutorRunningStatusRunning
	row.Metadata[metadataAgentctlProducerID] = attempt.Request.ProducerID
	if scenario != "tracked restart" {
		attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
	}
	row.Metadata[executionTeardownMetadataKey] = attempt
	seedLaunchProducerSession(t, repo, row)
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, id, producer string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, id, producer, BackgroundWorkDisposalIncarnation(ctx, id))
	})
	if scenario == "tracked restart" {
		require.NoError(t, manager.Start(ctx))
	} else {
		queueRound9DockerStop(t, repo, manager, row.SessionID)
	}
	err := manager.StopAgentWithReason(ctx, row.AgentExecutionID, StopReasonSessionDeleted, true)
	require.ErrorIs(t, err, ErrExecutionTeardownClosing)
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, attempt.Request, saved.Request)
	require.False(t, saved.Disposed, "receipt is not Engine absence")
	require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, attempt.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer, "receipt alone must not fence the producer")
	if scenario != "exact" && scenario != "tracked restart" {
		require.False(t, saved.Confirmed)
		require.Zero(t, fixture.engine.mutationCalls())
		return
	}
	require.True(t, saved.Confirmed, "authenticated control inventory must confirm the exact reap without an instance forward")
	require.Positive(t, fixture.engine.mutationCalls())
	fixture.engine.mu.Lock()
	fixture.engine.removalReply = 0
	fixture.engine.mu.Unlock()
	require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, StopReasonSessionDeleted, true))
	current, saved = readRound9DockerAttempt(t, repo, row.SessionID)
	require.True(t, saved.Disposed)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	assertNoPendingDockerLegacyStop(t, fixture)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound9PendingOrdinaryRemoteStopStagesUnreportableExactOwner(t *testing.T) {
	for _, scenario := range []string{"initial", "expired after restart", "later exact inventory", "reported mismatch", "expired mismatch", "rotated target"} {
		t.Run(scenario, func(t *testing.T) { testUnreportableOrdinaryDockerStop(t, scenario) })
	}
}

func testUnreportableOrdinaryDockerStop(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.missing = scenario != "reported mismatch"
	config.wrongOwner = !config.missing
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval = true
	row := fixture.record("", "")
	row.Status = models.ExecutorRunningStatusRunning
	row.Metadata[metadataAgentctlProducerID] = config.producer
	seedLaunchProducerSession(t, repo, row)
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, id, producer string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, id, producer, BackgroundWorkDisposalIncarnation(ctx, id))
	})
	queueRound9DockerStop(t, repo, manager, row.SessionID)
	stop := func(m *Manager) error { return m.StopAgentWithReason(ctx, row.AgentExecutionID, "", false) }
	require.ErrorIs(t, stop(manager), ErrExecutionTeardownClosing)
	current, saved := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Zero(t, fixture.engine.mutationCalls())
	if scenario == "reported mismatch" {
		require.Nil(t, saved)
		return
	}
	require.NotNil(t, saved, "stage the authenticated unreportable owner on the first ordinary Stop")
	require.Equal(t, types.TeardownRetained, saved.Request.Intent)
	require.Equal(t, retainedStopUnavailable, saved.StopReport)
	require.Equal(t, capturePendingDockerTeardownOwner(current, "incarnation"), saved.PendingDockerOwner)
	require.False(t, saved.Confirmed || saved.Disposed)
	require.ErrorIs(t, stop(manager), ErrExecutionTeardownClosing)
	_, retried := readRound9DockerAttempt(t, repo, row.SessionID)
	require.Equal(t, saved.Request, retried.Request)
	require.True(t, saved.HardDeadline.Equal(retried.HardDeadline))
	if scenario == "initial" {
		assertNoPendingDockerLegacyStop(t, fixture)
		return
	}
	require.NoError(t, manager.Stop())
	current, saved = readRound9DockerAttempt(t, repo, row.SessionID)
	saved.HardDeadline = time.Now().Add(-time.Minute).UTC()
	current.Metadata[executionTeardownMetadataKey] = saved
	if scenario == "rotated target" {
		current.Metadata[MetadataKeySSHHost] = "replacement-host"
	}
	if scenario == "later exact inventory" {
		config.missing, config.allowTerminalStop = false, true
	}
	if scenario == "expired mismatch" {
		config.missing, config.wrongOwner = false, true
	}
	fresh := newRemoteDockerRecoveryFixture(t, "running", config)
	fresh.engine.allowRemoval = true
	restarted := configureRemoteDockerProducerRecovery(t, repo, fresh, current)
	restarted.SetBackgroundWorkProducerDisposed(func(ctx context.Context, id, producer string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, id, producer, BackgroundWorkDisposalIncarnation(ctx, id))
	})
	restarted.SetBackgroundWorkProducerInstanceResolved(func(string, string, string, string, bool) {
		if scenario == "rotated target" || scenario == "expired mismatch" {
			t.Error("unqualified owner woke producer classification")
		}
	})
	require.NoError(t, restarted.Start(ctx))
	if scenario == "rotated target" || scenario == "expired mismatch" {
		require.Error(t, stop(restarted))
		require.Zero(t, fresh.engine.mutationCalls())
		_, persisted := readRound9DockerAttempt(t, repo, row.SessionID)
		require.False(t, persisted.Disposed)
		return
	}
	require.NoError(t, stop(restarted))
	current, persisted := readRound9DockerAttempt(t, repo, row.SessionID)
	if scenario == "later exact inventory" {
		require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
		require.Nil(t, persisted, "a verified retained stop releases the attempt without disposal")
		require.Zero(t, fresh.engine.mutationCalls())
		return
	}
	require.Nil(t, persisted, "verified Engine exit completes only the retained stop")
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, saved.Request.ProducerID)
	require.NoError(t, err)
	require.Nil(t, producer, "Engine exit is not exact absence")
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Positive(t, fresh.engine.mutationCalls())
	assertNoPendingDockerLegacyStop(t, fresh)
}

func queueRound9DockerStop(t *testing.T, repo *tasksqlite.Repository, manager *Manager, sessionID string) {
	t.Helper()
	row, err := repo.GetExecutorRunningBySessionID(t.Context(), sessionID)
	require.NoError(t, err)
	snapshot := task08RemoteSnapshot(row)
	snapshot.SessionIncarnationID = "incarnation"
	manager.queueRemoteRecovery(row, snapshot)
}

func readRound9DockerAttempt(t *testing.T, repo *tasksqlite.Repository, sessionID string) (*models.ExecutorRunning, *executionTeardownAttempt) {
	t.Helper()
	row, err := repo.GetExecutorRunningBySessionID(t.Context(), sessionID)
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	return row, attempt
}
