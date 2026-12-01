package lifecycle

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/repository/repoerrors"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

const displacedDockerProducer = "displaced-producer"

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound9StoppedReplacementDoesNotStrandOldProducer(t *testing.T) {
	for _, scenario := range []string{"exact", "wrong incarnation", "rotated target", "generation rotates at write"} {
		t.Run(scenario, func(t *testing.T) { testStoppedDockerProducerReplacement(t, scenario) })
	}
}

func testStoppedDockerProducerReplacement(t *testing.T, scenario string) {
	t.Helper()
	ctx := t.Context()
	repo, _ := runOwnerTestRepository(t)
	config := producerProofForScenario(t, repo, scenario)
	config.agentStatus, config.association.AgentStatus = agentProcessStatusStopped, agentProcessStatusStopped
	fixture := newRemoteDockerRecoveryFixture(t, "running", config)
	row := fixture.record("", "")
	row.Status, row.ExecutionProfileID = models.ExecutorRunningStatusRunning, "saved-profile"
	row.Metadata[metadataAgentctlProducerID] = displacedDockerProducer
	seedLaunchProducerSession(t, repo, row)
	require.NoError(t, repo.UpdateTaskSessionState(ctx, row.SessionID, models.TaskSessionStateWaitingForInput, ""))
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: row.SessionID, IncarnationID: "incarnation", Generation: 1, NativeSessionID: "native", CreationReason: "native_started",
	}))
	old, successor, stream := seedRound9DockerEffects(t, repo, row, config.delivery.StreamID, config.producer)
	config.delivery.Stream = &stream
	manager := configureRemoteDockerProducerRecovery(t, repo, fixture, row)
	manager.SetAgentDeliveryRepository(repo)
	manager.SetBackgroundWorkProducerFenced(func(sessionID, producerID string) {
		_, _, err := repo.SettleBackgroundWorkProducerEffects(ctx, sessionID, producerID,
			func(_ *models.BackgroundWorkload, obs streams.WorkloadRunObservation, taskID, sessionID string,
				facts models.InspectionWriteContext,
			) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
				if !facts.Fenced {
					t.Error("settlement did not see the replacement's committed fence")
				}
				return &models.BackgroundWorkload{ID: obs.WorkID, SessionID: sessionID, TaskID: taskID,
					Kind: string(obs.Kind), State: string(streams.RunStateEnded)}, nil, true
			})
		if err != nil {
			t.Error(err)
		}
	})
	if scenario == "generation rotates at write" {
		manager.SetExecutorRunningWriter(&rotateDockerCheckpointGeneration{Repository: repo, t: t})
	}
	require.NoError(t, manager.Start(ctx))
	require.True(t, fixture.statusWasChecked())
	saved, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	fence, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkOwnerSettledEffectKey(displacedDockerProducer, old.StreamID))
	if scenario == "exact" {
		require.Equal(t, config.producer, saved.Metadata[metadataAgentctlProducerID])
		require.NoError(t, err, "replacement must fence the displaced producer even without a later attach")
		require.NotNil(t, fence, "replacement must fence the displaced producer even without a later attach")
		require.Equal(t, models.ExecutorRunningStatusStopped, saved.Status)
		require.NoError(t, manager.recoveryGuard.CheckLaunchAllowed(row.SessionID))
		assertRound9DisplacedEffect(t, repo, old, models.DeliveryEffectCompleted)
	} else {
		want := displacedDockerProducer
		require.ErrorIs(t, err, repoerrors.ErrAgentDeliveryEffectNotFound)
		if scenario == "rotated target" {
			want = "reassigned-host-producer"
		}
		require.Equal(t, want, saved.Metadata[metadataAgentctlProducerID])
		require.Nil(t, fence, "refused replacement must not leave a death fence")
		assertRound9DisplacedEffect(t, repo, old, models.DeliveryEffectPending)
	}
	b, err := repo.GetBackgroundWorkProducer(ctx, row.SessionID, config.producer)
	require.NoError(t, err)
	require.NotNil(t, b)
	require.Nil(t, b.SettledAt)
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(successor.StreamID, successor.Sequence))
	require.NoError(t, err)
	require.Equal(t, models.DeliveryEffectPending, effect.State)
	_, attached := manager.GetExecutionBySessionID(row.SessionID)
	require.False(t, attached)
	require.Zero(t, fixture.engine.mutationCalls())
}

func assertRound9DisplacedEffect(t *testing.T, repo *tasksqlite.Repository, event *models.AgentDeliveryEvent, state string) {
	t.Helper()
	ctx := t.Context()
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence))
	require.NoError(t, err)
	require.Equal(t, state, effect.State)
	if state == models.DeliveryEffectCompleted {
		work, err := repo.GetBackgroundWorkload(ctx, event.SessionID, "omp:"+displacedDockerProducer)
		require.NoError(t, err)
		require.Equal(t, string(streams.RunStateEnded), work.State)
	}
}

func seedRound9DockerEffects(t *testing.T, repo *tasksqlite.Repository, row *models.ExecutorRunning,
	streamID, successor string,
) (*models.AgentDeliveryEvent, *models.AgentDeliveryEvent, journal.Stream) {
	t.Helper()
	ctx := t.Context()
	j, err := journal.Open(journal.Config{Path: filepath.Join(t.TempDir(), "acked.bbolt")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = j.Close() })
	events := make([]*models.AgentDeliveryEvent, 0, 2)
	for i, producer := range []string{displacedDockerProducer, successor} {
		obs := streams.WorkloadRunObservation{WorkID: "omp:" + producer, RunID: "omp:" + producer,
			Kind: streams.WorkloadKindShell, State: streams.RunStateRunning, InspectionOnly: true,
			ProducerID: producer, NativeSessionID: "native", RequiresCurrentNativeSession: true, AttachEpoch: 1, Revision: 1}
		payload, err := json.Marshal(streams.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs})
		require.NoError(t, err)
		event := &models.AgentDeliveryEvent{SessionID: row.SessionID, IncarnationID: "incarnation", HarnessGeneration: 1,
			StreamID: streamID, Sequence: int64(i + 1), EventType: streams.EventTypeBackgroundWorkUpdated, Payload: payload}
		_, err = j.Append(ctx, journal.Event{SessionID: event.SessionID, IncarnationID: event.IncarnationID,
			HarnessGeneration: 1, StreamID: streamID, Type: event.EventType, Payload: payload})
		require.NoError(t, err)
		received, err := repo.ReceiveAgentDeliveryEvent(ctx, event, 0)
		require.NoError(t, err)
		require.True(t, received)
		pending, err := repo.ProjectInspectionDeliveryEvent(ctx, event, nil, models.InspectionAdmission{ProducerID: producer, InstanceID: row.AgentExecutionID})
		require.NoError(t, err)
		require.True(t, pending)
		events = append(events, event)
	}
	require.NoError(t, j.Acknowledge(ctx, streamID, 2))
	stream, err := j.GetStream(ctx, streamID)
	require.NoError(t, err)
	return events[0], events[1], stream
}
