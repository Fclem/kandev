package sqlite

import (
	"testing"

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

func TestRecoveredDockerProducerCheckpointRejectsStaleDelivery(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			ctx := t.Context()
			repo, _, observed := seedRemoteRecoveryOwnerCASIn(t, newRetentionTestRepo(t, engine))
			session, err := repo.GetTaskSession(ctx, observed.SessionID)
			require.NoError(t, err)
			proof := &models.HarnessSessionGeneration{
				SessionID: session.ID, IncarnationID: session.QueueIncarnationID,
				Generation: 20, NativeSessionID: "native-20", CreationReason: "native_started",
			}
			require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, proof))
			checkpoint := *observed
			checkpoint.Metadata = map[string]interface{}{"agentctl_producer_id": "new-producer"}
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
			require.NoError(t, repo.CheckpointRecoveredDockerProducerIfCurrent(ctx, &checkpoint, &next, session.QueueIncarnationID+":g21"))
		})
	}
}
