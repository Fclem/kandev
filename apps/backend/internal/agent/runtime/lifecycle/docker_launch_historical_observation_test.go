package lifecycle_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	taskservice "github.com/kandev/kandev/internal/task/service"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestFreshRemoteDockerLaunchFencesFirstHistoricalObservationAcrossRestart(t *testing.T) {
	ctx := t.Context()
	repo, owner := lifecycle.FreshRemoteDockerAbsenceForTest(t)
	const nativeSession = "native"
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: owner.SessionID, IncarnationID: "incarnation", Generation: 1, NativeSessionID: nativeSession,
		CreationReason: "native_started",
	}))
	const workID, producer = "omp:first-historical", "created-helper"
	payload, err := json.Marshal(streams.AgentEvent{
		Type: streams.EventTypeBackgroundWorkUpdated,
		BackgroundWork: &streams.WorkloadRunObservation{
			WorkID: workID, RunID: workID, Kind: streams.WorkloadKindShell, State: streams.RunStateRunning,
			ProducerID: producer, NativeSessionID: nativeSession, InspectionOnly: true, Revision: 1,
			RequiresCurrentNativeSession: true, AttachEpoch: 1,
		},
	})
	require.NoError(t, err)
	event := &models.AgentDeliveryEvent{
		SessionID: owner.SessionID, IncarnationID: "incarnation", HarnessGeneration: 1, StreamID: "late-stream",
		Sequence: 1, EventType: streams.EventTypeBackgroundWorkUpdated, Payload: payload,
	}
	received, err := repo.ReceiveAgentDeliveryEvent(ctx, event, 0)
	require.NoError(t, err)
	require.True(t, received)
	pending, err := repo.ProjectInspectionDeliveryEvent(ctx, event, nil, models.InspectionAdmission{
		ProducerID: producer, InstanceID: owner.AgentExecutionID,
	})
	require.NoError(t, err)
	require.True(t, pending)
	assertHistoricalDockerEffectEnded(t, repo, event, workID)
}

func assertHistoricalDockerEffectEnded(t *testing.T, repo *tasksqlite.Repository, event *models.AgentDeliveryEvent, workID string) {
	t.Helper()
	ctx := t.Context()
	log, err := logger.NewLogger(logger.LoggingConfig{Level: "error", Format: "json"})
	require.NoError(t, err)
	service := taskservice.NewService(taskservice.Repos{BackgroundWork: repo}, nil, log, taskservice.RepositoryDiscoveryConfig{})
	pending, err := service.ListPendingBackgroundWorkObservations(ctx, models.BackgroundWorkObservationRef{}, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	item := pending[0]
	var eventPayload streams.AgentEvent
	require.NoError(t, json.Unmarshal(item.Payload, &eventPayload))
	require.NotNil(t, eventPayload.BackgroundWork)
	_, applied, err := service.ApplyBackgroundWorkObservation(ctx, *eventPayload.BackgroundWork, item.TaskID, item.SessionID, item.Ref)
	require.NoError(t, err)
	require.True(t, applied)
	work, err := repo.GetBackgroundWorkload(ctx, event.SessionID, workID)
	require.NoError(t, err)
	require.NotNil(t, work)
	require.Equal(t, string(streams.RunStateEnded), work.State)
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence))
	require.NoError(t, err)
	require.NotNil(t, effect)
	require.Equal(t, models.DeliveryEffectCompleted, effect.State)
}
