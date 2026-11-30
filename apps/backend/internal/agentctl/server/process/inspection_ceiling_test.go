package process

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
)

// With a finite stream limit the empty journal's inspection room is smaller
// than the event limit. A slot sized only against the event limit could never
// pass occupancy admission, however many records were acknowledged. One
// ceiling at zero occupancy must govern trimming, so the slot is appended and
// replays as the first item.
func TestInspectionSlotFitsEmptyJournalOccupancyCeiling(t *testing.T) {
	manager, store := newInspectionTestManager(t, journal.Config{MaxStreamBytes: 16 << 20})
	manager.inspection.headroomOK.Store(true)
	budget := store.InspectionBudget(deliveryWriterBatchBytes)
	if budget <= 0 || budget >= store.MaxEventBytes() {
		t.Fatalf("budget %d must be positive and below the event limit %d", budget, store.MaxEventBytes())
	}
	obs := inspectionObservation("omp:big", 1)
	obs.Title = strings.Repeat("t", 1<<20)

	if !manager.appendInspection(context.Background(), obs, false) {
		t.Fatal("appendInspection held a slot that fits only after trimming to the empty-journal room")
	}
	events, _, err := store.Replay(context.Background(), "stream-1", 0, 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("first-item replay = %d events, err %v; want the appended slot", len(events), err)
	}
	var appended adapter.AgentEvent
	if err := json.Unmarshal(events[0].Payload, &appended); err != nil {
		t.Fatal(err)
	}
	work := appended.BackgroundWork
	if work == nil || !strings.HasSuffix(work.Title, inspectionTitleMarker) || !work.OutputTruncated {
		t.Fatalf("appended observation = %+v, want a marked title cut with OutputTruncated", work)
	}
}

// Each limit is measured against its own size: the raw inner payload against
// the event limit, the encoded outer record against occupancy and the
// single-item replay page. A command whose payload fits the event limit is
// appended uncut even though its base64 record is larger than that limit.
func TestInspectionSlotAppendsCommandThatFitsEachLimitUncut(t *testing.T) {
	manager, store := newInspectionTestManager(t, journal.Config{})
	manager.inspection.headroomOK.Store(true)
	obs := inspectionObservation("omp:fits", 1)
	obs.Title = strings.Repeat("t", 1_740_800)
	if !manager.appendInspection(context.Background(), obs, false) {
		t.Fatal("appendInspection refused a command that fits every limit")
	}
	events, _, err := store.Replay(context.Background(), "stream-1", 0, 1)
	if err != nil || len(events) != 1 {
		t.Fatalf("first-item replay = %d events, err %v", len(events), err)
	}
	var appended adapter.AgentEvent
	if err := json.Unmarshal(events[0].Payload, &appended); err != nil {
		t.Fatal(err)
	}
	if appended.BackgroundWork == nil || appended.BackgroundWork.Title != obs.Title || appended.BackgroundWork.OutputTruncated {
		t.Fatalf("appended title length = %d (truncated flag %v), want the uncut %d-byte command",
			len(appended.BackgroundWork.Title), appended.BackgroundWork.OutputTruncated, len(obs.Title))
	}
}
