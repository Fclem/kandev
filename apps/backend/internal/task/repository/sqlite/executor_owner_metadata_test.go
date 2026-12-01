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
		})
	}
}
