package process

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	systemmetrics "github.com/kandev/kandev/internal/system/metrics"
)

func TestInspectionTeardownKeepsJournalUntilTerminalACK(t *testing.T) {
	root := t.TempDir()
	manager := NewManager(&config.InstanceConfig{
		WorkDir: root, SessionID: "session-1", DurableJournalPath: filepath.Join(root, "delivery.bbolt"),
		DeliveryStreamID: "stream-1", DeliveryIncarnationID: "incarnation-1", DeliveryHarnessGeneration: 1,
	}, newTestLogger(t))
	t.Cleanup(func() {
		manager.CloseAdmission()
		_ = manager.closeDeliveryJournal()
	})
	store, err := manager.DeliveryJournal()
	if err != nil {
		t.Fatal(err)
	}
	manager.AttachStream("backend-socket")
	defer manager.DetachStream("backend-socket")

	// Production caps inspection occupancy even when the journal has no
	// logical limit. A terminal disposal may drain additional evidence.
	if !manager.reserveInspectionOccupancy(journal.InspectionBudgetUnlimited, inspectionOccupancyNoLimit) {
		t.Fatal("could not fill inspection occupancy")
	}
	terminal := inspectionObservation("omp:held-terminal", 4)
	terminal.State = streams.RunStateCompleted
	terminal.ScopeRetirement = true
	manager.registerInspectionSource(newFakeInspectionSource(terminal))

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	wake := manager.DeliveryWakeups()
	done := make(chan error, 1)
	go func() { done <- manager.StopForTeardown(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("teardown released the journal without delivering the held terminal: %v", err)
	case <-wake:
	case <-ctx.Done():
		t.Fatalf("teardown did not offer the held terminal: %v", ctx.Err())
	}
	rows, descriptor, err := store.Replay(ctx, "stream-1", 0, 10)
	if err != nil || len(rows) != 1 || descriptor.Acknowledged != 0 {
		t.Fatalf("want the unacknowledged retirement on the open journal, got %+v, %+v: %v", rows, descriptor, err)
	}
	var event adapter.AgentEvent
	if err := json.Unmarshal(rows[0].Payload, &event); err != nil || event.BackgroundWork == nil ||
		event.BackgroundWork.WorkID != terminal.WorkID || event.BackgroundWork.State != streams.RunStateCompleted {
		t.Fatalf("teardown lost the terminal outcome: %+v: %v", event.BackgroundWork, err)
	}
	if err := store.Acknowledge(ctx, "stream-1", rows[0].Sequence); err != nil {
		t.Fatalf("acknowledge terminal during teardown: %v", err)
	}
	manager.DeliveryAcknowledged("stream-1", rows[0].Sequence)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatalf("teardown did not finish after ACK: %v", ctx.Err())
	}
	if _, err := manager.DeliveryJournal(); !errors.Is(err, journal.ErrJournalClosed) {
		t.Fatalf("acknowledged teardown did not close the journal: %v", err)
	}
}

func TestGuardedRetainedStopReportsStalledAppendWithoutReleasingOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	manager, appended, unblock := managerWithStalledAppend(t, ctx)
	defer unblock()
	request := types.TeardownRequest{
		AttemptID: "retained-stop", ProducerID: manager.ProcessManagerID(),
		Intent: types.TeardownRetained, ChildGeneration: manager.ProcessGeneration(),
	}
	if result, err := manager.GuardedStop(ctx, request); err != nil || !result.Reaped {
		t.Fatalf("retained stop did not verify native reap: %+v, %v", result, err)
	}
	attempt, err := manager.claimGuardedStop(ctx, request, false)
	if err != nil {
		t.Fatalf("retry lost the admitted stop: %v", err)
	}
	now := time.Now()
	if got := manager.teardownInventoryAt(now.Add(types.TeardownDrainBudget)); got.JournalIOStalled || got.TeardownAttempts[0].State != types.TeardownClosing {
		t.Fatalf("drain deadline should leave an owned closing attempt: %+v", got)
	}
	hardLimit := now.Add(types.TeardownHardLimit)
	if got := manager.teardownInventoryAt(hardLimit); !got.JournalIOStalled || got.TeardownAttempts[0].State != types.TeardownRetainedState {
		t.Fatalf("hard limit must expose retained storage busy without touching the journal: %+v", got)
	}
	if _, err := manager.startWithGeneration(ctx, nil, nil, nil, nil, nil); !errors.Is(err, ErrManagerStopping) {
		t.Fatalf("replacement start while the append still owns the journal: %v", err)
	}
	unblock()
	select {
	case <-attempt.done:
	case <-ctx.Done():
		t.Fatal("attempt did not finish after append released its claim")
	}
	if err := <-appended; err != nil {
		t.Fatalf("in-flight append failed: %v", err)
	}
	if got := manager.teardownInventoryAt(hardLimit); got.JournalIOStalled || got.TeardownAttempts[0].State != types.TeardownRetainedState {
		t.Fatalf("append completion should release only the storage gate: %+v", got)
	}
	if _, err := manager.DeliveryJournal(); err != nil {
		t.Fatalf("retained stop released the journal: %v", err)
	}
}

func managerWithStalledAppend(t *testing.T, ctx context.Context) (*Manager, <-chan error, func()) {
	t.Helper()
	root := t.TempDir()
	cfg := &config.InstanceConfig{
		WorkDir: root, SessionID: "session-1", DeliveryStreamID: "stream-1",
		DeliveryIncarnationID: "incarnation-1", DeliveryHarnessGeneration: 1,
	}
	manager := NewManager(cfg, newTestLogger(t))
	entered, releaseAppend := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseAppend) })
	path := filepath.Join(root, "delivery.bbolt")
	store, err := journal.Open(journal.Config{
		Path: path,
		DiskCapacityReader: func(context.Context, string) (systemmetrics.DiskCapacity, error) {
			close(entered)
			<-releaseAppend
			return systemmetrics.DiskCapacity{AvailableBytes: 1 << 40, TotalBytes: 1 << 40}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.DurableJournalPath, manager.deliveryJournal = path, store
	t.Cleanup(func() {
		unblock()
		manager.CloseAdmission()
		_ = manager.closeDeliveryJournal()
	})
	appended := make(chan error, 1)
	go func() {
		release := manager.acquireForegroundAppend()
		defer release()
		_, err := manager.persistDeliveryBatchRaw(ctx, []adapter.AgentEvent{{Type: streams.EventTypeMessageChunk, Text: "in flight"}})
		appended <- err
	}()
	select {
	case <-entered:
	case err := <-appended:
		t.Fatalf("append did not reach the stall: %v", err)
	case <-ctx.Done():
		t.Fatal("append did not reach the stall before its deadline")
	}
	return manager, appended, unblock
}
