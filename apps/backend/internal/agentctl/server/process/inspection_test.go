package process

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	systemmetrics "github.com/kandev/kandev/internal/system/metrics"
)

// fakeInspectionSource is a capability-complete InspectionSource whose slots
// stay pending until committed at the same revision.
type fakeInspectionSource struct {
	mu      sync.Mutex
	slots   []streams.WorkloadRunObservation
	host    adapter.InspectionHost
	wake    chan struct{}
	reaped  bool
	commits []string
}

func newFakeInspectionSource(slots ...streams.WorkloadRunObservation) *fakeInspectionSource {
	return &fakeInspectionSource{slots: slots, wake: make(chan struct{}, 1)}
}

func (s *fakeInspectionSource) SetInspectionHost(host adapter.InspectionHost) { s.host = host }

func (s *fakeInspectionSource) InspectionOffers() []streams.WorkloadRunObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]streams.WorkloadRunObservation(nil), s.slots...)
}

func (s *fakeInspectionSource) InspectionCommitted(workID string, revision int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, slot := range s.slots {
		if slot.WorkID == workID && slot.Revision == revision {
			s.slots = append(s.slots[:i], s.slots[i+1:]...)
			s.commits = append(s.commits, workID)
			return
		}
	}
}

func (s *fakeInspectionSource) InspectionWake() <-chan struct{} { return s.wake }
func (s *fakeInspectionSource) FreezeInspection()               {}
func (s *fakeInspectionSource) ReapInspection() {
	s.mu.Lock()
	s.reaped = true
	s.mu.Unlock()
}

func newInspectionTestManager(t *testing.T, cfg journal.Config) (*Manager, *journal.Journal) {
	t.Helper()
	cfg.Path = filepath.Join(t.TempDir(), "delivery.bbolt")
	store, err := journal.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager := &Manager{cfg: &config.InstanceConfig{
		DurableJournalPath: cfg.Path, SessionID: "session-1", DeliveryStreamID: "stream-1",
		DeliveryIncarnationID: "incarnation-1", DeliveryHarnessGeneration: 1,
	}, logger: newTestLogger(t), deliveryJournal: store, lifetimeCtx: ctx}
	t.Cleanup(func() {
		cancel()
		_ = manager.closeDeliveryJournal()
	})
	return manager, store
}

func inspectionObservation(workID string, revision int64) streams.WorkloadRunObservation {
	return streams.WorkloadRunObservation{
		WorkID: workID, RunID: workID, Kind: streams.WorkloadKindShell, Title: "sleep 3",
		State: streams.RunStateRunning, Revision: revision, InspectionOnly: true,
		RequiresCurrentNativeSession: true, NativeSessionID: "native-1",
	}
}

func TestInspectionWriterAppendsSlotsWithoutSubmissionOwner(t *testing.T) {
	manager, store := newInspectionTestManager(t, journal.Config{})
	// A prompt dispatch is active: an inspection event still has no owner.
	manager.deliveryActiveMu.Lock()
	manager.deliveryActiveID = "submission-active"
	manager.deliveryActiveMu.Unlock()
	source := newFakeInspectionSource(inspectionObservation("omp:a", 1))
	manager.registerInspectionSource(source)

	deadline := time.Now().Add(5 * time.Second)
	var events []journal.Event
	for time.Now().Before(deadline) {
		events, _, _ = store.Replay(context.Background(), "stream-1", 0, 10)
		if len(events) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(events) != 1 || events[0].SubmissionID != "" || events[0].Type != streams.EventTypeBackgroundWorkUpdated {
		t.Fatalf("journal = %+v, want one unowned inspection event", events)
	}
	var appended adapter.AgentEvent
	if err := json.Unmarshal(events[0].Payload, &appended); err != nil {
		t.Fatal(err)
	}
	if appended.BackgroundWork == nil || appended.BackgroundWork.ProducerID != manager.ProcessManagerID() ||
		!appended.BackgroundWork.InspectionOnly {
		t.Fatalf("appended observation = %+v", appended.BackgroundWork)
	}
	waitForInspectionCommits(t, source, 1)
}

func waitForInspectionCommits(t *testing.T, source *fakeInspectionSource, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		source.mu.Lock()
		got := len(source.commits)
		source.mu.Unlock()
		if got >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("slots committed < %d", want)
}

func TestAppendArbiterForegroundWaitsForOneInspectionAppend(t *testing.T) {
	var arbiter appendArbiter
	release, ok := arbiter.tryInspection()
	if !ok {
		t.Fatal("an idle arbiter refused an inspection append")
	}
	foregroundDone := make(chan struct{})
	go func() {
		defer close(foregroundDone)
		arbiter.foreground()()
	}()
	// A waiting foreground append blocks further inspection admission.
	deadline := time.Now().Add(time.Second)
	for arbiter.waiting.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, again := arbiter.tryInspection(); again {
		t.Fatal("an inspection append was admitted while foreground waited")
	}
	release()
	select {
	case <-foregroundDone:
	case <-time.After(time.Second):
		t.Fatal("foreground did not proceed after the in-flight inspection append")
	}
}

func TestFitInspectionEventDropsOutputThenCutsTitle(t *testing.T) {
	obs := inspectionObservation("omp:a", 2)
	obs.State = streams.RunStateCompleted
	obs.Output = strings.Repeat("x", 8<<10)
	event := adapter.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs}
	fitted, _, ok := fitInspectionEvent(event, inspectionLimits{payload: 4 << 10, record: 4 << 10})
	if !ok || fitted.BackgroundWork.Output != "" || !fitted.BackgroundWork.OutputTruncated ||
		fitted.BackgroundWork.Title != "sleep 3" {
		t.Fatalf("fitted = %+v, want output dropped and flagged", fitted.BackgroundWork)
	}

	long := inspectionObservation("omp:b", 1)
	long.Title = strings.Repeat("é", 4<<10)
	fitted, size, ok := fitInspectionEvent(adapter.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &long},
		inspectionLimits{payload: 4 << 10, record: 4 << 10})
	title := fitted.BackgroundWork.Title
	if !ok || size.record > 4<<10 || !strings.HasSuffix(title, inspectionTitleMarker) || !utf8.ValidString(title) {
		t.Fatalf("fitted title = %q (size %d, ok %v), want a UTF-8-safe cut with a marker", title, size.record, ok)
	}
}

// Inside the physical margin inspection appends wait in their slots; the
// off-lock recheck admits them once headroom returns, with no ACK.
func TestInspectionAppendWaitsForPhysicalHeadroom(t *testing.T) {
	var available atomic.Uint64
	manager, store := newInspectionTestManager(t, journal.Config{
		DiskCapacityReader: func(context.Context, string) (systemmetrics.DiskCapacity, error) {
			return systemmetrics.DiskCapacity{TotalBytes: 1 << 40, AvailableBytes: available.Load()}, nil
		},
		DiskCapacityCacheTTL: time.Nanosecond,
	})
	available.Store(uint64(journal.InspectionHeadroomMargin))
	manager.recheckInspectionHeadroom()
	if manager.appendInspection(t.Context(), inspectionObservation("omp:a", 1), false) {
		t.Fatal("an inspection append was admitted inside the physical margin")
	}
	if events, _, _ := store.Replay(context.Background(), "stream-1", 0, 10); len(events) != 0 {
		t.Fatalf("journal = %+v, want nothing appended", events)
	}
	available.Store(1 << 39)
	manager.recheckInspectionHeadroom()
	if !manager.appendInspection(t.Context(), inspectionObservation("omp:a", 1), false) {
		t.Fatal("headroom returned but the append was still held")
	}
}

// An ACK that lands after the writer's pass refused a slot but before the
// writer parks still re-offers that slot: the wake stays pending, so the
// writer's next wait returns at once instead of sleeping until the recheck.
func TestInspectionACKBetweenRefusalAndParkingReoffersSlot(t *testing.T) {
	manager, store := newInspectionTestManager(t, journal.Config{})
	state := &manager.inspection
	state.startOnce.Do(func() {
		// Drive the writer's passes by hand instead of starting its loop.
		state.wake = make(chan struct{}, 1)
		state.headroomOK.Store(true)
	})
	source := newFakeInspectionSource(inspectionObservation("omp:a", 1))
	manager.registerInspectionSource(source)
	checkpoint := fillInspectionJournal(t, manager, store)

	manager.flushInspection()
	if events, _, err := store.Replay(t.Context(), checkpoint.StreamID, checkpoint.Sequence, 10); err != nil || len(events) != 0 {
		t.Fatalf("journal = %+v, %v; want the slot refused while occupancy is full", events, err)
	}
	select {
	case <-state.wake: // The pass consumed its wake; the writer is about to park.
	default:
	}

	if err := store.Acknowledge(t.Context(), checkpoint.StreamID, checkpoint.Sequence); err != nil {
		t.Fatal(err)
	}
	manager.DeliveryAcknowledged(checkpoint.StreamID, checkpoint.Sequence)

	select {
	case <-state.wake:
	default:
		t.Fatal("the ACK left no pending wake; the writer would park until the recheck")
	}
	manager.flushInspection()
	if events, _, err := store.Replay(t.Context(), checkpoint.StreamID, checkpoint.Sequence, 10); err != nil || len(events) != 1 {
		t.Fatalf("journal = %+v, %v; want the held slot appended after the ACK", events, err)
	}
}

// Model an already retained inspection prefix above the ordinary offer cap.
func fillInspectionJournal(t *testing.T, manager *Manager, store *journal.Journal) journal.Event {
	t.Helper()
	obs := inspectionObservation("omp:retained", 1)
	obs.Output = strings.Repeat("x", 1<<20)
	event := adapter.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs}
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	record, err := manager.deliveryJournalRecord(event, payload)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := store.AppendInspectionBatch(t.Context(), []journal.Event{record, record, record}, journal.InspectionBudgetUnlimited)
	if err != nil {
		t.Fatal(err)
	}
	return committed[len(committed)-1]
}
