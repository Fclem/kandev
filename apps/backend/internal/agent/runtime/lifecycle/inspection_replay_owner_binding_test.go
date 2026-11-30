package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

// Recovery replays a retained stream with no live execution, through the real
// HTTP replay route into SQLite. The owner's runtime row now carries a
// rotated resume token, yet the producer's observation on the native session
// committed for its harness generation is authorized, and an observation on
// the rotated handle is rejected.
func TestRecoveryReplayAuthorizesInspectionByDeliveryOwnerBinding(t *testing.T) {
	ctx := t.Context()
	f := newBootstrapPreflightFixture(t)
	require.NoError(t, f.repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: "session", IncarnationID: "incarnation", Generation: 1, NativeSessionID: "native-1", CreationReason: "native_started",
	}))
	require.NoError(t, f.repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "original", ResumeToken: "native-2",
		Status: models.ExecutorRunningStatusRunning,
	}))
	var retained []journal.Event
	for i, handle := range []string{"native-1", "native-2"} {
		event := inspectionAgentEvent()
		event.BackgroundWork.WorkID = "omp:" + handle
		event.BackgroundWork.NativeSessionID = handle
		event.BackgroundWork.ProducerID = "producer-a"
		payload, err := json.Marshal(event)
		require.NoError(t, err)
		retained = append(retained, journal.Event{
			SessionID: "session", IncarnationID: "incarnation", HarnessGeneration: 1, StreamID: "incarnation:g1",
			Sequence: uint64(i + 1), Type: streams.EventTypeBackgroundWorkUpdated, Payload: payload,
		})
	}
	f.descriptor.Stream.HighWater = 2
	client := ackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/delivery/stream" {
			http.NotFound(w, r)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"events": retained, "stream": f.descriptor.Stream}))
	})
	f.sm.setAgentDeliveryRepository(f.repo)
	execution := &AgentExecution{
		ID: "original", TaskID: "task", SessionID: "session", DeliveryMode: DurableDeliveryV1,
		DeliveryStreamID: "incarnation:g1", DeliveryIncarnationID: "incarnation", DeliveryHarnessGeneration: 1,
		DeliveryDescriptor: f.descriptor, agentctl: client,
	}
	require.NoError(t, f.sm.replayRecoveredDelivery(ctx, execution, true, nil))

	for sequence, want := range map[int64]string{1: models.DeliveryEffectPending, 2: models.DeliveryEffectCompleted} {
		effect, err := f.repo.GetAgentDeliveryEffect(context.Background(), models.BackgroundWorkObservationEffectKey("incarnation:g1", sequence))
		require.NoError(t, err)
		require.Equal(t, want, effect.State, "sequence %d", sequence)
	}
}
