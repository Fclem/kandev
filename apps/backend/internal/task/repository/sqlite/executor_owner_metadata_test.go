package sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/task/models"
)

func TestCheckpointExecutorRunningMetadataRejectsRotatedOwner(t *testing.T) {
	const producerKey = "agentctl_producer_id"
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			repo, _, observed := seedRemoteRecoveryOwnerCASIn(t, newRetentionTestRepo(t, engine))
			session, err := repo.GetTaskSession(ctx, observed.SessionID)
			require.NoError(t, err)
			checkpoint := *observed
			checkpoint.Metadata = map[string]interface{}{producerKey: "authenticated-producer"}
			require.ErrorIs(t, repo.CheckpointExecutorRunningMetadataIfCurrent(ctx, &checkpoint, "old-incarnation"), models.ErrExecutionRotated)
			require.NoError(t, repo.CheckpointExecutorRunningMetadataIfCurrent(ctx, &checkpoint, session.QueueIncarnationID))
			current, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, checkpoint.Metadata, current.Metadata)
			require.Equal(t, observed.Status, current.Status)
			require.Equal(t, observed.ResumeToken, current.ResumeToken)

			current.ContainerID = "replacement-container"
			current.Metadata[producerKey] = "replacement-producer"
			require.NoError(t, repo.UpsertExecutorRunning(ctx, current))
			require.ErrorIs(t, repo.CheckpointExecutorRunningMetadataIfCurrent(ctx, &checkpoint, session.QueueIncarnationID), models.ErrExecutionRotated)
			current, err = repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, "replacement-container", current.ContainerID)
			require.Equal(t, "replacement-producer", current.Metadata[producerKey])
			require.ErrorIs(t, repo.CompleteDockerTeardownForIncarnationIfCurrent(ctx, &checkpoint, session.QueueIncarnationID), models.ErrExecutionRotated)
			require.ErrorIs(t, repo.CompleteDockerTeardownForIncarnationIfCurrent(ctx, current, "old-incarnation"), models.ErrExecutionRotated)
			require.NoError(t, repo.CompleteDockerTeardownForIncarnationIfCurrent(ctx, current, session.QueueIncarnationID))
			completed, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, models.ExecutorRunningStatusStopped, completed.Status)
			require.Equal(t, current.ResumeToken, completed.ResumeToken)
			require.Equal(t, current.ContainerID, completed.ContainerID)
		})
	}
}

func TestDockerIdleSuspensionCompletionIsAtomicAndOwnerQualified(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			repo, _, observed := seedRemoteRecoveryOwnerCASIn(t, newRetentionTestRepo(t, engine))
			session, err := repo.GetTaskSession(ctx, observed.SessionID)
			require.NoError(t, err)
			observed.Metadata = map[string]interface{}{
				"agentctl_producer_id": "retained-producer",
				"guarded_teardown":     "unfinished-claim",
			}
			require.NoError(t, repo.UpsertExecutorRunning(ctx, observed))
			observed, err = repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			cleared := *observed
			cleared.Metadata = map[string]interface{}{"agentctl_producer_id": "retained-producer"}
			incarnation := session.QueueIncarnationID
			require.ErrorIs(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, &cleared, incarnation), models.ErrExecutionRotated)
			for _, transition := range [][2]string{
				{models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress},
				{models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionAgentStopped},
			} {
				require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, observed.SessionID, observed.AgentExecutionID,
					time.Time{}, transition[0], transition[1]))
			}
			require.ErrorIs(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, &cleared, incarnation), models.ErrExecutionRotated)
			current, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, "unfinished-claim", current.Metadata["guarded_teardown"])
			require.Equal(t, models.ExecutorIdleSuspensionAgentStopped, current.IdleSuspensionState)
			cleared = *current
			cleared.Metadata = map[string]interface{}{"agentctl_producer_id": "retained-producer"}
			require.ErrorIs(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, &cleared, "rotated-incarnation"), models.ErrExecutionRotated)
			require.NoError(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, &cleared, incarnation))
			completed, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, models.ExecutorRunningStatusStopped, completed.Status)
			require.Equal(t, models.ExecutorIdleSuspensionSuspended, completed.IdleSuspensionState)
			require.Equal(t, cleared.Metadata, completed.Metadata)
			require.Equal(t, observed.ResumeToken, completed.ResumeToken)
			producer, err := repo.GetBackgroundWorkProducer(ctx, observed.SessionID, "retained-producer")
			require.NoError(t, err)
			require.Nil(t, producer)
		})
	}
}

func TestDockerIdleSuspensionCompletionUsesObservedPhase(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			repo, _, observed := seedRemoteRecoveryOwnerCASIn(t, newRetentionTestRepo(t, engine))
			session, err := repo.GetTaskSession(ctx, observed.SessionID)
			require.NoError(t, err)
			require.NoError(t, repo.CompareAndSetExecutorRunningIdleSuspension(ctx, observed.SessionID, observed.AgentExecutionID,
				observed.UpdatedAt, models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
			row, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			wrongPhase := *row
			wrongPhase.IdleSuspensionState = models.ExecutorIdleSuspensionAgentStopped
			require.ErrorIs(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, &wrongPhase, session.QueueIncarnationID), models.ErrExecutionRotated)
			require.NoError(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, row, session.QueueIncarnationID))
			suspended, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, models.ExecutorIdleSuspensionSuspended, suspended.IdleSuspensionState)
			suspended.Metadata = map[string]interface{}{"agentctl_producer_id": "retained-producer"}
			require.NoError(t, repo.CompleteDockerIdleSuspensionIfCurrent(ctx, suspended, session.QueueIncarnationID))
			reconciled, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			require.Equal(t, models.ExecutorIdleSuspensionSuspended, reconciled.IdleSuspensionState)
			require.Equal(t, models.ExecutorRunningStatusStopped, reconciled.Status)
			require.Equal(t, suspended.Metadata, reconciled.Metadata)
		})
	}
}

func TestRecoveredDockerProducerCheckpointRejectsStaleDelivery(t *testing.T) {
	const dockerProducerMetadataKey = "agentctl_producer_id"
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			repo, _, observed := seedRemoteRecoveryOwnerCASIn(t, newRetentionTestRepo(t, engine))
			observed.Metadata = map[string]interface{}{dockerProducerMetadataKey: "displaced-producer"}
			require.NoError(t, repo.UpsertExecutorRunning(ctx, observed))
			observed, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
			require.NoError(t, err)
			session, err := repo.GetTaskSession(ctx, observed.SessionID)
			require.NoError(t, err)
			proof := &models.HarnessSessionGeneration{
				SessionID: session.ID, IncarnationID: session.QueueIncarnationID,
				Generation: 20, NativeSessionID: "native-20", CreationReason: "native_started",
			}
			require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, proof))
			checkpoint := *observed
			checkpoint.Metadata = map[string]interface{}{dockerProducerMetadataKey: "new-producer"}
			received, err := repo.ReceiveAgentDeliveryEvent(ctx, &models.AgentDeliveryEvent{
				SessionID: session.ID, IncarnationID: session.QueueIncarnationID, HarnessGeneration: 19,
				StreamID: "obsolete-stream", Sequence: 1, EventType: "ignored", Payload: []byte(`{}`),
			}, 0)
			require.NoError(t, err)
			require.True(t, received)
			require.ErrorIs(t, repo.CheckpointRecoveredDockerProducerIfCurrent(ctx, &checkpoint, proof, "obsolete-stream"), models.ErrExecutionRotated)
			next := *proof
			next.Generation++
			next.NativeSessionID = "native-21"
			require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &next))
			require.ErrorIs(t, repo.CheckpointRecoveredDockerProducerIfCurrent(ctx, &checkpoint, proof, "current-stream"), models.ErrExecutionRotated)
			require.ErrorIs(t, repo.CheckpointRecoveredDockerProducerIfCurrent(ctx, &checkpoint, &next, "unbound-stream"), models.ErrExecutionRotated)
			prior, err := repo.GetBackgroundWorkProducer(ctx, session.ID, "displaced-producer")
			require.NoError(t, err)
			require.Nil(t, prior, "refused CAS must not leave the displaced producer fenced")
			active, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
			require.NoError(t, err)
			require.Equal(t, "displaced-producer", active.Metadata[dockerProducerMetadataKey])
			assertDockerProducerFenceWriteRollsBack(t, repo, &checkpoint, &next)
			require.NoError(t, repo.CheckpointRecoveredDockerProducerIfCurrent(ctx, &checkpoint, &next, session.QueueIncarnationID+":g21"))
			prior, err = repo.GetBackgroundWorkProducer(ctx, session.ID, "displaced-producer")
			require.NoError(t, err)
			require.NotNil(t, prior)
			require.NotNil(t, prior.SettledAt)
			active, err = repo.GetExecutorRunningBySessionID(ctx, session.ID)
			require.NoError(t, err)
			require.Equal(t, "new-producer", active.Metadata[dockerProducerMetadataKey])
		})
	}
}

func assertDockerProducerFenceWriteRollsBack(t *testing.T, repo *Repository,
	checkpoint *models.ExecutorRunning, generation *models.HarnessSessionGeneration,
) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, checkpoint.SessionID, "unrelated-dead", generation.IncarnationID))
	// Refuse a second producer's fence at the write, after the row CAS.
	_, err := repo.db.ExecContext(ctx, `CREATE UNIQUE INDEX reject_second_fence
		ON task_session_background_producers ((1)) WHERE settled_at IS NOT NULL`)
	require.NoError(t, err)
	err = repo.CheckpointRecoveredDockerProducerIfCurrent(ctx, checkpoint, generation, generation.IncarnationID+":g21")
	require.ErrorContains(t, err, "reject_second_fence")
	current, err := repo.GetExecutorRunningBySessionID(ctx, checkpoint.SessionID)
	require.NoError(t, err)
	require.Equal(t, "displaced-producer", current.Metadata["agentctl_producer_id"])
	require.True(t, current.UpdatedAt.Equal(checkpoint.UpdatedAt))
	displaced, err := repo.GetBackgroundWorkProducer(ctx, checkpoint.SessionID, "displaced-producer")
	require.NoError(t, err)
	require.Nil(t, displaced)
	_, err = repo.db.ExecContext(ctx, `DROP INDEX reject_second_fence`)
	require.NoError(t, err)
}

func TestDockerDisposalReceiptAndProducerFenceCommitTogether(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) { testDockerDisposalReceiptAndProducerFence(t, engine) })
	}
}

func testDockerDisposalReceiptAndProducerFence(t *testing.T, engine string) {
	t.Helper()
	ctx := t.Context()
	repo, _, observed := seedRemoteRecoveryOwnerCASIn(t, newRetentionTestRepo(t, engine))
	session, err := repo.GetTaskSession(ctx, observed.SessionID)
	require.NoError(t, err)
	const producer = "terminal-producer"
	const attemptKey = "guarded_teardown"
	observed.Metadata = map[string]any{dockerProducerMetadataKey: producer, attemptKey: "predecessor"}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, observed))
	stale, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
	require.NoError(t, err)
	observed.Metadata[attemptKey] = "successor"
	require.NoError(t, repo.UpsertExecutorRunning(ctx, observed))
	stale.Metadata[attemptKey] = "disposed predecessor"
	require.ErrorIs(t, repo.CompleteDockerDisposalForIncarnationIfCurrent(ctx, stale, session.QueueIncarnationID, producer), models.ErrExecutionRotated)
	durable, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
	require.NoError(t, err)
	require.Equal(t, "successor", durable.Metadata[attemptKey])
	fence, err := repo.GetBackgroundWorkProducer(ctx, session.ID, producer)
	require.NoError(t, err)
	require.Nil(t, fence)

	receipt := *durable
	receipt.Metadata = map[string]any{dockerProducerMetadataKey: producer, attemptKey: "disposed successor"}
	require.ErrorIs(t, repo.CompleteDockerDisposalForIncarnationIfCurrent(ctx, &receipt, "rotated-incarnation", producer), models.ErrExecutionRotated)
	require.NoError(t, repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, session.ID, "other-dead-producer", session.QueueIncarnationID))
	_, err = repo.db.ExecContext(ctx, `CREATE UNIQUE INDEX refuse_disposal_fence
		ON task_session_background_producers ((1)) WHERE settled_at IS NOT NULL`)
	require.NoError(t, err)
	require.ErrorContains(t, repo.CompleteDockerDisposalForIncarnationIfCurrent(ctx, &receipt, session.QueueIncarnationID, producer), "refuse_disposal_fence")
	current, err := repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
	require.NoError(t, err)
	require.Equal(t, durable.Metadata, current.Metadata)
	require.Equal(t, durable.Status, current.Status)
	require.True(t, current.UpdatedAt.Equal(durable.UpdatedAt))
	fence, err = repo.GetBackgroundWorkProducer(ctx, session.ID, producer)
	require.NoError(t, err)
	require.Nil(t, fence)

	_, err = repo.db.ExecContext(ctx, `DROP INDEX refuse_disposal_fence`)
	require.NoError(t, err)
	require.NoError(t, repo.CompleteDockerDisposalForIncarnationIfCurrent(ctx, &receipt, session.QueueIncarnationID, producer))
	current, err = repo.GetExecutorRunningBySessionID(ctx, observed.SessionID)
	require.NoError(t, err)
	require.Equal(t, receipt.Metadata, current.Metadata)
	require.Equal(t, models.ExecutorRunningStatusStopped, current.Status)
	require.Equal(t, durable.ContainerID, current.ContainerID)
	fence, err = repo.GetBackgroundWorkProducer(ctx, session.ID, producer)
	require.NoError(t, err)
	require.NotNil(t, fence)
	require.NotNil(t, fence.SettledAt)
}
