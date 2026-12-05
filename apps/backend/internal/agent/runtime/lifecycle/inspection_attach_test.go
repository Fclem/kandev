package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

type producerStoreFake struct {
	recordingAgentDeliveryRepository
	refusals   int
	boundaries []models.BackgroundWorkAttachBoundary
	losses     []uint64
	authorize  bool
	commit     func(context.Context) (bool, error)
}

func (f *producerStoreFake) CommitBackgroundWorkAttachBoundary(ctx context.Context, boundary models.BackgroundWorkAttachBoundary) (bool, error) {
	if f.commit != nil {
		return f.commit(ctx)
	}
	if f.refusals > 0 {
		f.refusals--
		return false, errors.New("database is locked")
	}
	f.boundaries = append(f.boundaries, boundary)
	return true, nil
}

func (f *producerStoreFake) BeginBackgroundWorkProducerTransportLoss(
	_ context.Context, _, _ string, generation uint64,
) ([]*models.BackgroundWorkload, error) {
	f.losses = append(f.losses, generation)
	return nil, nil
}

func (f *producerStoreFake) AuthorizeInspectionObservation(
	context.Context, string, streams.WorkloadRunObservation, models.InspectionAdmission,
) (bool, error) {
	return f.authorize, nil
}

// A refused boundary write is retried under the same attachment, so the
// attach's own epoch is the one committed; a reconnect then runs the
// transport-loss transition for the producer that attach reported, with a
// later generation.
func TestInspectionAttachBoundaryRetriesThenReconnectTransitions(t *testing.T) {
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	sm.inspectionReconnectGeneration.Store(6)
	store := &producerStoreFake{refusals: 1}
	execution := &AgentExecution{ID: "execution-1", SessionID: "session-1", DeliveryStreamID: "stream-1"}
	stage := agentctl.UpdateStreamStageSnapshot{AttachEpoch: 4, ProducerID: "producer-a"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	generation, err := sm.beginInspectionReconnect(ctx, execution, store, 0)
	if err != nil || generation != 7 {
		t.Fatalf("first inspection claim = %d, %v", generation, err)
	}
	if committed, err := sm.commitInspectionAttachBoundary(ctx, execution, store, stage, 7); err != nil || !committed {
		t.Fatalf("attach boundary committed=%t: %v", committed, err)
	}
	if len(store.boundaries) != 1 || store.boundaries[0].Epoch != 4 || store.boundaries[0].Generation != 7 ||
		store.boundaries[0].ProducerID != "producer-a" || store.boundaries[0].InstanceID != "execution-1" {
		t.Fatalf("boundaries = %+v, want one commit of epoch 4 under generation 7", store.boundaries)
	}

	generation, err = sm.beginInspectionReconnect(ctx, execution, store, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.losses) != 1 || store.losses[0] != generation || generation <= 7 {
		t.Fatalf("transport-loss generations = %v (reconnect %d), want one later than the attach", store.losses, generation)
	}
}

func TestInspectionAttachStopsRefusedBoundaryWhenPeerDisconnects(t *testing.T) {
	attempted := make(chan struct{}, 1)
	canceled := make(chan struct{})
	peerClosed := make(chan struct{})
	upgrader := websocket.Upgrader{}
	client := ackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			http.NotFound(w, r)
			return
		}
		headers := http.Header{streams.InspectionAttachHeader: {"1"}}
		conn, err := upgrader.Upgrade(w, r, headers)
		if err != nil {
			t.Error(err)
			return
		}
		if err := conn.WriteJSON(streams.InspectionAttach{Epoch: 4, ProducerID: "producer-a"}); err != nil {
			t.Error(err)
			_ = conn.Close()
			return
		}
		<-attempted
		_ = conn.Close()
		close(peerClosed)
	})
	defer client.Close()
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	store := &producerStoreFake{commit: func(ctx context.Context) (bool, error) {
		attempted <- struct{}{}
		<-ctx.Done()
		close(canceled)
		return false, ctx.Err()
	}}
	sm.setAgentDeliveryRepository(store)
	execution := &AgentExecution{ID: "execution-1", SessionID: "session-1", DeliveryStreamID: "stream-1", agentctl: client}
	finished := make(chan struct{})
	go func() {
		sm.connectUpdatesStream(execution, nil)
		close(finished)
	}()
	t.Cleanup(func() {
		sm.Wait()
		<-finished
	})
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	select {
	case <-peerClosed:
	case <-timer.C:
		t.Fatal("peer did not reach the held boundary")
	}
	select {
	case <-canceled:
	case <-timer.C:
		t.Fatal("peer disconnected but boundary write is still held")
	}
}

// Only authorized unsequenced observations reach the workload writer.
func TestLegacyInspectionEventNeedsAuthorization(t *testing.T) {
	for _, authorize := range []bool{true, false} {
		called := false
		sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
		sm.recordLegacyInspection = func(_ context.Context, obs streams.WorkloadRunObservation, _, _ string) (streams.WorkloadRunObservation, error) {
			called = true
			return obs, nil
		}
		execution := &AgentExecution{ID: "execution-1", SessionID: "session-1", ACPSessionID: "native-1"}
		event := inspectionAgentEvent()
		event.DeliveryStreamID, event.DeliverySequence = "", 0
		if err := sm.processPreparedAgentEvent(context.Background(), execution, nil,
			&producerStoreFake{authorize: authorize}, preparedAgentEvent{event: event}, 0); err != nil {
			t.Fatal(err)
		}
		if called != authorize {
			t.Fatalf("authorize=%v: callback called = %v", authorize, called)
		}
	}
}

func TestInspectionAttachCannotReceiveSuccessorEpoch(t *testing.T) {
	store := &inspectionDeliveryRepository{}
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
	t.Cleanup(sm.Wait)
	execution := &AgentExecution{
		ID: "execution", SessionID: "session", ACPSessionID: "native-1",
		DeliveryStreamID: "stream-1", DeliveryMode: DurableDeliveryV1, DeliveryIncarnationID: "owner", DeliveryHarnessGeneration: 1,
	}
	processor := newStreamEventProcessor(sm, t.Context(), execution, nil, store, 0, nil)
	t.Cleanup(func() { _ = processor.close() })
	processor.inspectionAttach = streams.InspectionAttach{ProducerID: "producer-a", Epoch: 4}
	event := inspectionAgentEvent()
	event.DeliveryIncarnationID, event.DeliveryHarnessGeneration = "owner", 1
	event.BackgroundWork.ProducerID, event.BackgroundWork.AttachEpoch = "producer-a", 5

	err := processor.handleEvent(&streamEventBatch{}, event)
	if !errors.Is(err, errInspectionAttachEpochAdvanced) || len(store.received) != 0 {
		t.Fatalf("older attach handled successor epoch: error=%v receipts=%d", err, len(store.received))
	}
}
