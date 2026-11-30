package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

type inspectionDeliveryRepository struct {
	recordingAgentDeliveryRepository
	pending   bool
	refuse    error
	admission models.InspectionAdmission
	onProject func()
}

func (r *inspectionDeliveryRepository) ProjectInspectionDeliveryEvent(
	_ context.Context, _ *models.AgentDeliveryEvent, _ *models.AgentDeliveryEffect, admission models.InspectionAdmission,
) (bool, error) {
	r.admission = admission
	if r.onProject != nil {
		r.onProject()
	}
	return r.pending, r.refuse
}

func inspectionAgentEvent() agentctl.AgentEvent {
	return agentctl.AgentEvent{
		Type:             streams.EventTypeBackgroundWorkUpdated,
		DeliveryStreamID: "stream-1", DeliverySequence: 3,
		BackgroundWork: &streams.WorkloadRunObservation{
			WorkID: "omp:a", State: streams.RunStateRunning, Revision: 1, InspectionOnly: true,
			RequiresCurrentNativeSession: true, NativeSessionID: "native-1",
		},
	}
}

type orderRecorder struct {
	mu    sync.Mutex
	order []string
}

func (o *orderRecorder) add(step string) {
	o.mu.Lock()
	o.order = append(o.order, step)
	o.mu.Unlock()
}

func (o *orderRecorder) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return fmt.Sprint(o.order)
}

// An inspection event's inbox projection with its observation effect commits
// before the lifecycle callback, and the callback names the pending effect;
// the ACK follows. A rejected observation gets no callback but is still
// acknowledged.
func TestInspectionDeliveryProjectsBeforeCallback(t *testing.T) {
	for _, pending := range []bool{true, false} {
		t.Run(fmt.Sprint("pending=", pending), func(t *testing.T) {
			order := &orderRecorder{}
			repository := &inspectionDeliveryRepository{pending: pending, onProject: func() { order.add("project") }}
			repository.cursor = &models.AgentDeliveryCursor{StreamID: "stream-1", ReceivedSequence: 3}
			repository.onProject = func() {
				order.add("project")
				repository.cursor.ProjectedSequence = 3
			}
			var data *AgentStreamEventData
			sm := NewStreamManager(newTestLogger(), StreamCallbacks{
				OnAgentEvent: func(_ *AgentExecution, event agentctl.AgentEvent) {
					order.add("callback")
					data = buildAgentStreamEventData(event)
				},
			}, nil, nil)
			sm.setAgentDeliveryRepository(repository)
			event := inspectionAgentEvent()
			acknowledger := &recordingAgentDeliveryAcknowledger{onAcknowledge: func() { order.add("ack") }}
			execution, client, acked := deliveryProjectionFixture(t, event, acknowledger)
			execution.ACPSessionID = "native-1"
			defer sm.Wait()
			if err := sm.processPreparedAgentEvent(context.Background(), execution, client, repository,
				preparedAgentEvent{event: event, durableEvent: durableAgentEvent(execution, event)}, 0); err != nil {
				t.Fatal(err)
			}
			select {
			case <-acked:
			case <-time.After(3 * time.Second):
				t.Fatal("delivery was not acknowledged")
			}
			want := "[project ack]"
			if pending {
				want = "[project callback ack]"
			}
			if got := order.String(); got != want {
				t.Fatalf("order = %s, want %s", got, want)
			}
			if repository.admission.LiveNativeSessionID != "native-1" || repository.admission.StaleOwner {
				t.Fatalf("admission = %+v, want the live native session", repository.admission)
			}
			if pending && (data.BackgroundWorkEffectStreamID != "stream-1" || data.BackgroundWorkEffectSequence != 3) {
				t.Fatalf("callback effect = %s/%d, want stream-1/3", data.BackgroundWorkEffectStreamID, data.BackgroundWorkEffectSequence)
			}
		})
	}
}

// A refused projection is the typed retryable error, with no callback and
// no acknowledgement.
func TestInspectionDeliveryRefusalIsRetryable(t *testing.T) {
	repository := &inspectionDeliveryRepository{refuse: errors.New("database is locked")}
	called := false
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{
		OnAgentEvent: func(*AgentExecution, agentctl.AgentEvent) { called = true },
	}, nil, nil)
	event := inspectionAgentEvent()
	execution, client, _ := deliveryProjectionFixture(t, event, &recordingAgentDeliveryAcknowledger{})
	defer sm.Wait()
	err := sm.processPreparedAgentEvent(context.Background(), execution, client, repository,
		preparedAgentEvent{event: event, durableEvent: durableAgentEvent(execution, event)}, 0)
	if !errors.Is(err, ErrInspectionProjectionRetryable) {
		t.Fatalf("error = %v, want the retryable inspection error", err)
	}
	sm.ackMu.Lock()
	workers := len(sm.ackWorkers)
	sm.ackMu.Unlock()
	if called || workers != 0 {
		t.Fatalf("callback = %v, ack workers = %d; want neither", called, workers)
	}
}

// The sweeper applies an effect from its retained payload, so the same-epoch
// launch origin must reach the store at admission, before any callback runs.
// A launch stamped in another counter epoch supplies none, since that epoch's
// generation numbers belong to a rebuilt execution object.
func TestInspectionAdmissionCarriesSameEpochLaunchOrigin(t *testing.T) {
	for _, test := range []struct {
		name      string
		sameEpoch bool
		want      string
	}{
		{name: "same epoch", sameEpoch: true, want: "turn-launch"},
		{name: "other epoch", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &inspectionDeliveryRepository{pending: true}
			repository.cursor = &models.AgentDeliveryCursor{StreamID: "stream-1", ReceivedSequence: 3}
			repository.onProject = func() { repository.cursor.ProjectedSequence = 3 }
			// No lifecycle callback runs, as when the sweeper wins: the stored
			// admission is then the only source of the fallback origin.
			sm := NewStreamManager(newTestLogger(), StreamCallbacks{}, nil, nil)
			sm.setAgentDeliveryRepository(repository)
			event := inspectionAgentEvent()
			execution, client, acked := deliveryProjectionFixture(t, event, &recordingAgentDeliveryAcknowledger{})
			execution.ACPSessionID = "native-1"
			execution.promptLifecycleMu.Lock()
			execution.promptGeneration = 8
			execution.promptTurnIDs = map[uint64]string{7: "turn-launch", 8: "turn-later-prompt"}
			execution.promptLifecycleMu.Unlock()
			event.BackgroundWork.LaunchSubmissionID = "submission-unsettled"
			event.BackgroundWork.LaunchPromptGeneration = 7
			event.BackgroundWork.LaunchCounterEpoch = "epoch-of-a-rebuilt-object"
			if test.sameEpoch {
				event.BackgroundWork.LaunchCounterEpoch = execution.CounterEpoch()
			}
			defer sm.Wait()
			if err := sm.processPreparedAgentEvent(context.Background(), execution, client, repository,
				preparedAgentEvent{event: event, durableEvent: durableAgentEvent(execution, event)}, 0); err != nil {
				t.Fatal(err)
			}
			select {
			case <-acked:
			case <-time.After(3 * time.Second):
				t.Fatal("delivery was not acknowledged")
			}
			if got := repository.admission.LiveOriginTurnID; got != test.want {
				t.Fatalf("admission origin = %q, want %q", got, test.want)
			}
		})
	}
}

func TestInspectionRetryDelayBacksOffToThirtySeconds(t *testing.T) {
	if got := inspectionRetryDelay(1); got != inspectionRetryBaseDelay {
		t.Fatalf("first retry = %v", got)
	}
	if got := inspectionRetryDelay(3); got != 4*inspectionRetryBaseDelay {
		t.Fatalf("third retry = %v", got)
	}
	if got := inspectionRetryDelay(40); got != 30*time.Second {
		t.Fatalf("late retry = %v, want the 30 s cap", got)
	}
}
