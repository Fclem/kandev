package process

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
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

// @covers AC-AGENTS-BACKGROUND-WORK-012.5, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound23InspectionRetainsTitleWhenExactRecordFits(t *testing.T) {
	for _, finite := range []string{"stream", "journal"} {
		t.Run(finite, func(t *testing.T) {
			cfg := journal.Config{MaxSubmissionBytes: 2 << 20}
			if finite == "stream" {
				cfg.MaxStreamBytes = 20 << 20
			} else {
				cfg.MaxJournalBytes = 20 << 20
			}
			m, store := newInspectionTestManager(t, cfg)
			budget := store.InspectionBudget(deliveryWriterBatchBytes)
			require.Positive(t, budget)
			obs := inspectionObservation("omp:exact", 1)
			obs.Title = ""
			event := adapter.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, SessionID: obs.NativeSessionID, BackgroundWork: &obs}
			payload, err := json.Marshal(event)
			require.NoError(t, err)
			record, err := m.deliveryJournalRecord(event, nil)
			require.NoError(t, err)
			record.Sequence = 1
			// A maximal timestamp width makes this valid for every actual nanosecond.
			record.CreatedAt = time.Unix(1, 123456789).UTC()
			record.Payload = []byte{}
			envelope, err := json.Marshal(record)
			require.NoError(t, err)
			titleBytes := 3*((int(budget)-len(envelope))/4) - len(payload)
			require.Positive(t, titleBytes)
			obs.Title = strings.Repeat("x", titleBytes)
			assertRound23InspectionTitle(t, m, store, obs, false)
			obs.Title += strings.Repeat("x", 18)
			assertRound23InspectionTitle(t, m, store, obs, true)
			assertRound23InspectionByteBoundary(t, m, store, obs)
		})
	}
}

func assertRound23InspectionTitle(t *testing.T, m *Manager, store *journal.Journal, obs streams.WorkloadRunObservation, truncated bool) {
	t.Helper()
	ctx := t.Context()
	before, err := store.GetStream(ctx, m.DeliveryStreamID())
	if err != nil {
		require.ErrorIs(t, err, journal.ErrStreamNotFound)
	}
	m.inspection.headroomOK.Store(true)
	require.True(t, m.appendInspection(ctx, obs, false))
	events, stream, err := store.Replay(ctx, m.DeliveryStreamID(), before.HighWater, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	var event adapter.AgentEvent
	require.NoError(t, json.Unmarshal(events[0].Payload, &event))
	require.Equal(t, truncated, event.BackgroundWork.OutputTruncated)
	if truncated {
		require.True(t, strings.HasSuffix(event.BackgroundWork.Title, inspectionTitleMarker))
	} else {
		require.Equal(t, obs.Title, event.BackgroundWork.Title)
	}
	require.NoError(t, store.Acknowledge(ctx, m.DeliveryStreamID(), stream.HighWater))
}

func assertRound23InspectionByteBoundary(t *testing.T, m *Manager, store *journal.Journal, obs streams.WorkloadRunObservation) {
	t.Helper()
	ctx := t.Context()
	obs.Title = strings.Repeat("exact-fit ", 100)
	for _, over := range []int{0, 1} {
		event := adapter.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, SessionID: obs.NativeSessionID, BackgroundWork: &obs}
		record, err := m.deliveryJournalRecord(event, nil)
		require.NoError(t, err)
		record.CreatedAt = time.Unix(1, 123456789).UTC()
		_, err = store.PrepareInspectionRecord(ctx, &record, journal.InspectionBudgetUnlimited)
		require.NoError(t, err)
		record.Payload, err = json.Marshal(event)
		require.NoError(t, err)
		encoded, err := json.Marshal(record)
		require.NoError(t, err)
		limit := int64(len(encoded) - over)
		room, err := store.PrepareInspectionRecord(ctx, &record, limit)
		require.NoError(t, err)
		size, fits := fitInspectionEvent(&event, inspectionSizeLimits(store, 0, room))
		require.True(t, fits)
		record.Payload = size.payload
		_, err = store.AppendInspectionBatch(ctx, []journal.Event{record}, limit)
		require.NoError(t, err)
		events, stream, err := store.Replay(ctx, record.StreamID, record.Sequence-1, 1)
		require.NoError(t, err)
		require.Len(t, events, 1)
		var replayed adapter.AgentEvent
		require.NoError(t, json.Unmarshal(events[0].Payload, &replayed))
		require.Equal(t, over != 0, replayed.BackgroundWork.OutputTruncated)
		if over == 0 {
			require.Equal(t, obs.Title, replayed.BackgroundWork.Title)
			require.Equal(t, limit, stream.InspectionBytes)
		} else {
			require.True(t, strings.HasSuffix(replayed.BackgroundWork.Title, inspectionTitleMarker))
		}
		require.NoError(t, store.Acknowledge(ctx, record.StreamID, record.Sequence))
	}
}

func TestReviewRound23TerminalInspectionUsesTeardownRoom(t *testing.T) {
	m, store := newInspectionTestManager(t, journal.Config{MaxJournalBytes: 128 << 10})
	require.Zero(t, store.InspectionBudget(deliveryWriterBatchBytes))
	m.inspection.headroomOK.Store(true)
	obs := inspectionObservation("omp:terminal", 2)
	obs.State, obs.Output = streams.RunStateCompleted, "terminal output"
	require.True(t, m.appendInspection(t.Context(), obs, true))
	events, _, err := store.Replay(t.Context(), m.DeliveryStreamID(), 0, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	var event adapter.AgentEvent
	require.NoError(t, json.Unmarshal(events[0].Payload, &event))
	require.Equal(t, obs.Output, event.BackgroundWork.Output)
	require.False(t, event.BackgroundWork.OutputTruncated)
}
