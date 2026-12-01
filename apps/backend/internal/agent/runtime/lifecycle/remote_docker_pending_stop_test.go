package lifecycle

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

func TestPendingRemoteDockerDeletionWithMissingControlInstance(t *testing.T) {
	for _, scenario := range []string{"initial 404", "expired 404", "expired mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			repo, _ := runOwnerTestRepository(t)
			config := remoteDockerProducerProof()
			config.missing = scenario != "expired mismatch"
			config.wrongOwner = !config.missing
			fixture := newRemoteDockerRecoveryFixture(t, "running", config)
			fixture.engine.allowRemoval = true
			row := fixture.record("", "")
			row.Status = models.ExecutorRunningStatusRunning
			row.Metadata[metadataAgentctlProducerID] = config.producer
			seedLaunchProducerSession(t, repo, row)
			if scenario != "initial 404" {
				attempt := newPendingDockerStop(config.producer, StopReasonSessionDeleted, true)
				attempt.HardDeadline = time.Now().Add(-time.Minute).UTC()
				attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, "incarnation")
				row.Metadata[executionTeardownMetadataKey] = attempt
			}
			manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
			checkMissingControlDockerDeletion(t, repo, manager, fixture, row, scenario)
		})
	}
}

func checkMissingControlDockerDeletion(t *testing.T, repo *tasksqlite.Repository, manager *Manager,
	fixture *remoteDockerRecoveryFixture, row *models.ExecutorRunning, scenario string,
) {
	t.Helper()
	ctx := t.Context()
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		fixture.engine.mu.Lock()
		seen, removed := fixture.engine.seen, fixture.engine.removed
		last := seen[len(seen)-1]
		fixture.engine.mu.Unlock()
		require.True(t, removed, "fence before exact Engine absence")
		require.Equal(t, http.MethodGet, last.method)
		require.Contains(t, last.path, "/containers/"+row.ContainerID+"/json")
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, BackgroundWorkDisposalIncarnation(ctx, sessionID))
	})
	current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	snapshot := task08RemoteSnapshot(current)
	snapshot.SessionIncarnationID = "incarnation"
	manager.queueRemoteRecovery(current, snapshot)
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	err = manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, StopReasonSessionDeleted, true)
	current, readErr := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, readErr)
	attempt, readErr := loadExecutionTeardown(current)
	require.NoError(t, readErr)
	require.NotNil(t, attempt, "authenticated 404 must persist the exact terminal attempt")
	if scenario == "expired 404" {
		require.NoError(t, err)
		require.True(t, attempt.Disposed)
	} else {
		require.ErrorIs(t, err, ErrExecutionTeardownClosing)
		require.False(t, attempt.Disposed)
		require.Zero(t, fixture.engine.mutationCalls())
	}
	if saved, ok := row.Metadata[executionTeardownMetadataKey].(*executionTeardownAttempt); ok {
		require.True(t, saved.HardDeadline.Equal(attempt.HardDeadline))
	}
	assertNoPendingDockerLegacyStop(t, fixture)
}

func TestPendingRemoteDockerDeletionReadsReceiptAfterTunnelLoss(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.allowTerminalStop, config.loseGuardedStopReply = true, true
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
	row, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	snapshot := task08RemoteSnapshot(row)
	snapshot.SessionIncarnationID = "incarnation"
	manager.queueRemoteRecovery(row, snapshot)
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	stop := func() error {
		return manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, StopReasonSessionDeleted, true)
	}
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing)
	require.Zero(t, fixture.engine.mutationCalls())
	fixture.instance.mu.Lock()
	receipt := fixture.instance.guardedReceipt
	fixture.instance.mu.Unlock()
	require.NotNil(t, receipt)
	require.Equal(t, types.TeardownRetainedState, receipt.State)

	movePendingDockerReceipt(t, fixture, config, receipt)
	fixture.executor.releaseSession(row.AgentExecutionID)
	require.NoError(t, stop(), "recover the accepted stop from a fresh endpoint")
	current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	completed, err := loadExecutionTeardown(current)
	require.NoError(t, err)
	require.True(t, completed.Disposed)
	require.Equal(t, receipt.TeardownRequest, completed.Request)
	fixture.engine.mu.Lock()
	defer fixture.engine.mu.Unlock()
	for _, read := range fixture.engine.seen {
		require.NotContains(t, read.path, "/kill", "the guarded receipt proves the native child was reaped")
	}
}

func movePendingDockerReceipt(t *testing.T, fixture *remoteDockerRecoveryFixture, config remoteDockerRecoveryInstance, receipt *types.TeardownResult) {
	t.Helper()
	fixture.instance.server.Close()
	config.loseGuardedStopReply = false
	fresh := newRemoteDockerRecoveryHTTP(t, false, config)
	fresh.guardedReceipt = receipt
	old := fixture.remoteSession
	fixture.remoteSession = &remoteDockerSession{
		dockerClient: old.dockerClient,
		endpoints: remoteDockerRecoveryEndpoints{
			AgentCtlPort: fixture.control.port(t), 41001: fresh.port(t),
		},
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestPendingRemoteDockerDeletionWaitsForGuardedReceiptAndEngineAbsence(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.allowTerminalStop, config.loseGuardedStopReply = true, true
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval, fixture.engine.removalReply = true, http.StatusConflict
	row := fixture.record("", "")
	row.Status = models.ExecutorRunningStatusRunning
	row.Metadata[metadataAgentctlProducerID] = config.producer
	seedLaunchProducerSession(t, repo, row)
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	manager.SetBackgroundWorkProducerDisposed(func(ctx context.Context, sessionID, producerID string) error {
		return repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, sessionID, producerID, BackgroundWorkDisposalIncarnation(ctx, sessionID))
	})
	row, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	snapshot := task08RemoteSnapshot(row)
	snapshot.SessionIncarnationID = "incarnation"
	manager.queueRemoteRecovery(row, snapshot)
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	stop := func() error {
		return manager.StopAgentWithReason(WithSessionDeletionIdentity(ctx, session), row.AgentExecutionID, StopReasonSessionDeleted, true)
	}

	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing, "a lost stop response cannot complete a forced deletion")
	require.Zero(t, fixture.engine.mutationCalls())
	require.ErrorIs(t, stop(), ErrExecutionTeardownClosing, "removal-in-progress is not verified absence")
	current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(current)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	require.True(t, attempt.Confirmed)
	require.False(t, attempt.Disposed)
	fixture.instance.mu.Lock()
	receipt := fixture.instance.guardedReceipt
	fixture.instance.mu.Unlock()
	require.NotNil(t, receipt)
	require.Equal(t, attempt.Request, receipt.TeardownRequest)
	producer, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, config.producer)
	require.NoError(t, err)
	require.Nil(t, producer, "receipt without Engine absence must not install a fence")

	fixture.engine.mu.Lock()
	fixture.engine.removalReply, fixture.engine.removed = 0, true
	fixture.engine.mu.Unlock()
	require.NoError(t, stop())
	current, err = repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	disposed, err := hasPersistedDeletionDisposal(current, session.QueueIncarnationID)
	require.NoError(t, err)
	require.True(t, disposed)
	producer, err = repo.GetBackgroundWorkProducer(ctx, row.SessionID, config.producer)
	require.NoError(t, err)
	require.NotNil(t, producer)
	require.NotNil(t, producer.SettledAt)
	assertNoPendingDockerLegacyStop(t, fixture)
}

func TestPendingRemoteDockerOrdinaryStopRetainsHelper(t *testing.T) {
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.allowTerminalStop = true
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	row := fixture.record("", "")
	row.Status = models.ExecutorRunningStatusRunning
	row.Metadata[metadataAgentctlProducerID] = config.producer
	seedLaunchProducerSession(t, repo, row)
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	snapshot := task08RemoteSnapshot(row)
	snapshot.SessionIncarnationID = "incarnation"
	manager.queueRemoteRecovery(row, snapshot)

	require.NoError(t, manager.StopAgentWithReason(ctx, row.AgentExecutionID, "", false))
	current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Equal(t, config.producer, current.Metadata[metadataAgentctlProducerID])
	require.False(t, HasPersistedExecutionTeardown(current))
	require.Zero(t, fixture.engine.mutationCalls())
	require.NoError(t, manager.recoveryGuard.CheckLaunchAllowed(row.SessionID))
	assertNoPendingDockerLegacyStop(t, fixture)
}

func TestPendingRemoteDockerDeletionDoesNotActOnRotatedTarget(t *testing.T) {
	for _, absent := range []bool{false, true} {
		name := "present"
		if absent {
			name = "absent"
		}
		t.Run(name, func(t *testing.T) { testPendingDockerRotation(t, absent) })
	}
}

func testPendingDockerRotation(t *testing.T, absent bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := remoteDockerProducerProof()
	config.allowTerminalStop = true
	row := &models.ExecutorRunning{}
	var once sync.Once
	rotate := func() {
		once.Do(func() {
			current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
			if err != nil {
				t.Error(err)
				return
			}
			current.Metadata[MetadataKeySSHHost] = "replacement-host"
			current.Metadata[metadataAgentctlProducerID] = "replacement-producer"
			if err := repo.UpsertExecutorRunning(ctx, current); err != nil {
				t.Error(err)
			}
		})
	}
	if !absent {
		config.beforeInventoryReply = rotate
	}
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	fixture.engine.allowRemoval, fixture.engine.removed = true, absent
	if absent {
		fixture.engine.beforeInspect = rotate
	}
	row = fixture.record("", "")
	row.Status = models.ExecutorRunningStatusRunning
	row.Metadata[metadataAgentctlProducerID] = config.producer
	seedLaunchProducerSession(t, repo, row)
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	manager.SetBackgroundWorkProducerDisposed(func(_ context.Context, _, producer string) error {
		t.Errorf("unexpected fence for %s", producer)
		return nil
	})
	snapshot := task08RemoteSnapshot(row)
	snapshot.SessionIncarnationID = "incarnation"
	manager.queueRemoteRecovery(row, snapshot)
	session, err := repo.GetTaskSession(ctx, row.SessionID)
	require.NoError(t, err)
	deleteCtx := WithSessionDeletionIdentity(ctx, session)
	require.ErrorIs(t, manager.StopAgentWithReason(deleteCtx, row.AgentExecutionID, StopReasonSessionDeleted, true), models.ErrExecutionRotated)
	current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	require.Equal(t, "replacement-host", current.Metadata[MetadataKeySSHHost])
	require.Equal(t, models.ExecutorRunningStatusRunning, current.Status)
	require.False(t, HasPersistedExecutionTeardown(current))
	require.Zero(t, fixture.engine.mutationCalls())
	for _, request := range fixture.instance.snapshot() {
		require.NotEqual(t, http.MethodPost, request.method)
	}
}

func assertNoPendingDockerLegacyStop(t *testing.T, fixture *remoteDockerRecoveryFixture) {
	t.Helper()
	for _, request := range fixture.instance.snapshot() {
		require.NotEqual(t, "/api/v1/stop", request.path)
		require.NotEqual(t, "/api/v1/status", request.path)
	}
}
