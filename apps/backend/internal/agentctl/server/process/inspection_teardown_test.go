package process

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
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
