package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/events"
	eventbus "github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/task/models"
)

// effectApplier is a BackgroundWorkEffectApplier over an in-memory effect
// table: an effect applies once, then is completed.
type effectApplier struct {
	committingBackgroundWorkObserver
	mu        sync.Mutex
	pending   []models.PendingBackgroundWorkObservation
	completed map[models.BackgroundWorkObservationRef]bool
	applied   []models.BackgroundWorkObservationRef
	refuse    error
	origins   map[string][]streams.WorkloadRunObservation
}

func (a *effectApplier) ApplyBackgroundWorkObservation(
	_ context.Context, obs streams.WorkloadRunObservation, _, _ string, ref models.BackgroundWorkObservationRef,
) (streams.WorkloadRunObservation, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse != nil {
		return streams.WorkloadRunObservation{}, false, a.refuse
	}
	if a.completed[ref] {
		return streams.WorkloadRunObservation{}, false, nil
	}
	a.completed[ref] = true
	a.applied = append(a.applied, ref)
	obs.Revision = int64(len(a.applied))
	return obs, true, nil
}

func (a *effectApplier) ListPendingBackgroundWorkObservations(
	_ context.Context, after models.BackgroundWorkObservationRef, _ int,
) ([]models.PendingBackgroundWorkObservation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var pending []models.PendingBackgroundWorkObservation
	for _, item := range a.pending {
		beyond := item.Ref.StreamID > after.StreamID ||
			(item.Ref.StreamID == after.StreamID && item.Ref.Sequence > after.Sequence)
		if beyond && !a.completed[item.Ref] {
			pending = append(pending, item)
		}
	}
	return pending, nil
}

func (a *effectApplier) CompleteBackgroundWorkObservation(_ context.Context, ref models.BackgroundWorkObservationRef) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.completed[ref] = true
	return nil
}

func (a *effectApplier) FillBackgroundWorkOrigins(_ context.Context, sessionID string) ([]streams.WorkloadRunObservation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	filled := a.origins[sessionID]
	delete(a.origins, sessionID)
	return filled, nil
}

func (a *effectApplier) ListSessionsWithUnresolvedBackgroundWorkOrigins(_ context.Context, limit int) ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	sessions := make([]string, 0, len(a.origins))
	for sessionID := range a.origins {
		sessions = append(sessions, sessionID)
	}
	slices.Sort(sessions)
	if limit > 0 && len(sessions) > limit {
		sessions = sessions[:limit]
	}
	return sessions, nil
}

func newEffectService(t *testing.T, applier *effectApplier, sessionID string) (*Service, *[]streams.WorkloadRunObservation) {
	t.Helper()
	log := testLogger()
	bus := eventbus.NewMemoryEventBus(log)
	var mu sync.Mutex
	published := []streams.WorkloadRunObservation{}
	_, err := bus.Subscribe(events.BuildBackgroundWorkUpdatedSubject(sessionID), func(_ context.Context, event *eventbus.Event) error {
		if payload, ok := event.Data.(*streams.WorkloadRunObservation); ok {
			mu.Lock()
			published = append(published, *payload)
			mu.Unlock()
		}
		return nil
	})
	require.NoError(t, err)
	return &Service{logger: log, eventBus: bus, backgroundWorkObserver: applier}, &published
}

// The live callback applies exactly the effect it names and publishes the
// committed row; a second applicator of the same effect publishes nothing.
func TestBackgroundWorkEffectLivePathAppliesNamedEffectOnce(t *testing.T) {
	const sessionID = "session-effect"
	applier := &effectApplier{completed: map[models.BackgroundWorkObservationRef]bool{}}
	svc, published := newEffectService(t, applier, sessionID)
	obs := streams.WorkloadRunObservation{WorkID: "omp:a", State: streams.RunStateRunning, InspectionOnly: true, Revision: 1}
	payload := &lifecycle.AgentStreamEventPayload{TaskID: "task", SessionID: sessionID, Data: &lifecycle.AgentStreamEventData{
		Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs,
		BackgroundWorkEffectStreamID: "stream-1", BackgroundWorkEffectSequence: 4,
	}}
	svc.handleBackgroundWorkUpdatedEvent(context.Background(), payload)
	svc.handleBackgroundWorkUpdatedEvent(context.Background(), payload)

	require.Equal(t, []models.BackgroundWorkObservationRef{{StreamID: "stream-1", Sequence: 4}}, applier.applied)
	require.Len(t, *published, 1)
	require.Empty(t, applier.observed, "an effect-carrying callback must not take the generic recorder")
}

// The sweep applies pending effects from retained payloads in stream order,
// completes undecodable ones as no-ops, and fills settled origins.
func TestBackgroundWorkSweepAppliesPendingEffectsAndOrigins(t *testing.T) {
	const sessionID = "session-sweep"
	payload, err := json.Marshal(streams.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated,
		BackgroundWork: &streams.WorkloadRunObservation{WorkID: "omp:a", State: streams.RunStateCompleted, InspectionOnly: true}})
	require.NoError(t, err)
	first := models.BackgroundWorkObservationRef{StreamID: "stream-1", Sequence: 1}
	broken := models.BackgroundWorkObservationRef{StreamID: "stream-1", Sequence: 2}
	applier := &effectApplier{
		completed: map[models.BackgroundWorkObservationRef]bool{},
		pending: []models.PendingBackgroundWorkObservation{
			{Ref: first, SessionID: sessionID, TaskID: "task", Payload: payload},
			{Ref: broken, SessionID: sessionID, TaskID: "task", Payload: []byte("{")},
		},
		origins: map[string][]streams.WorkloadRunObservation{sessionID: {{WorkID: "omp:b", OriginTurnID: "turn-1"}}},
	}
	svc, published := newEffectService(t, applier, sessionID)

	require.NoError(t, svc.sweepBackgroundWorkObservations(context.Background()))
	require.Equal(t, []models.BackgroundWorkObservationRef{first}, applier.applied)
	require.True(t, applier.completed[broken], "an undecodable payload completes as a no-op")
	require.Len(t, *published, 2, "the applied row and the origin fill are published")
}

// One sweep pass fills every session with a resolvable origin, not only the
// first page.
func TestBackgroundWorkSweepFillsOriginsBeyondOnePage(t *testing.T) {
	applier := &effectApplier{completed: map[models.BackgroundWorkObservationRef]bool{}, origins: map[string][]streams.WorkloadRunObservation{}}
	for i := range backgroundWorkOriginSessionPage + 1 {
		applier.origins[fmt.Sprintf("session-%03d", i)] = []streams.WorkloadRunObservation{{WorkID: "omp:a", OriginTurnID: "turn"}}
	}
	svc, _ := newEffectService(t, applier, "session-000")
	require.NoError(t, svc.sweepBackgroundWorkObservations(context.Background()))
	require.Empty(t, applier.origins, "sessions past the first page were left unresolved")
}

// A trigger during a pass causes another pass, and a failed pass retries on
// its own after the backoff.
func TestBackgroundWorkSweeperRepassesAndRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var passes atomic.Int32
	release := make(chan struct{})
	var sweeper backgroundWorkSweeper
	sweeper.start(ctx, func(context.Context) error {
		if passes.Add(1) == 1 {
			<-release
		}
		if passes.Load() == 2 {
			return errors.New("store refused")
		}
		return nil
	})
	require.Eventually(t, func() bool { return passes.Load() == 1 }, time.Second, time.Millisecond)
	sweeper.trigger()
	close(release)
	require.Eventually(t, func() bool { return passes.Load() == 2 }, time.Second, time.Millisecond,
		"a trigger during a pass must cause another pass")
	require.Eventually(t, func() bool { return passes.Load() == 3 }, 3*time.Second, 10*time.Millisecond,
		"a failed pass must retry after the backoff")
}
