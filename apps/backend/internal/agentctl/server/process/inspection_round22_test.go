package process

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.5, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound22InspectionRecordOverheadCannotTripForegroundGuard(t *testing.T) {
	const ceiling = 512 << 10
	const reserve = 32 << 10
	for _, global := range []bool{false, true} {
		name := "stream"
		cfg := journal.Config{MaxStreamBytes: ceiling, ReserveBytes: reserve, MaxEventBytes: 32 << 10}
		if global {
			name = "journal"
			cfg.MaxStreamBytes, cfg.MaxJournalBytes = 0, ceiling
		}
		t.Run(name, func(t *testing.T) {
			assertRound22InspectionPressure(t, cfg, (ceiling-reserve)*60/100, global)
		})
	}
}

func assertRound22InspectionPressure(t *testing.T, cfg journal.Config, guard int64, global bool) {
	t.Helper()
	ctx := t.Context()
	m, store := newInspectionTestManager(t, cfg)
	m.inspection.headroomOK.Store(true)
	streamID := m.DeliveryStreamID()
	other := streamID
	if global {
		other = "previous-stream"
	}
	seedRound22Foreground(t, m, store, other, guard)
	before := m.DeliveryHealth().Capacity
	require.False(t, before.Guarded, "foreground is just below the logical guard")
	require.Positive(t, store.InspectionBudget(deliveryWriterBatchBytes))
	require.True(t, m.appendInspection(ctx, inspectionObservation("omp:overhead", 1), false))
	after := m.DeliveryHealth().Capacity
	require.Greater(t, after.JournalBytes, guard, "the encoded inspection envelope crosses the raw byte threshold")
	require.False(t, after.Guarded, "inspection record overhead is not foreground occupancy")

	cfg.Path = m.cfg.DurableJournalPath
	require.NoError(t, store.Close())
	reopened, err := journal.Open(cfg)
	require.NoError(t, err)
	m.deliveryJournal = reopened
	require.False(t, m.DeliveryHealth().Capacity.Guarded, "reopening does not reclassify retained inspection bytes")
	stream, err := reopened.GetStream(ctx, streamID)
	require.NoError(t, err)
	require.Equal(t, after.JournalBytes-before.JournalBytes, stream.InspectionBytes)
	require.NoError(t, reopened.Acknowledge(ctx, streamID, stream.HighWater))
	m.DeliveryAcknowledged(streamID, stream.HighWater)
	acked := m.DeliveryHealth().Capacity
	require.Zero(t, acked.StreamBytes)
	require.Equal(t, after.JournalBytes-stream.Bytes, acked.JournalBytes)
	ackedStream, err := reopened.GetStream(ctx, streamID)
	require.NoError(t, err)
	require.Zero(t, ackedStream.InspectionBytes)
	if !global {
		seedRound22Foreground(t, m, reopened, streamID, guard)
	}
	_, err = reopened.Append(ctx, round22ForegroundRecord(m, other))
	require.NoError(t, err)
	require.True(t, m.DeliveryHealth().Capacity.Guarded, "actual foreground overflow still trips the guard")
}

func round22ForegroundRecord(m *Manager, streamID string) journal.Event {
	return journal.Event{SessionID: m.cfg.SessionID, IncarnationID: m.DeliveryIncarnationID(), HarnessGeneration: 1,
		StreamID: streamID, Type: streams.EventTypeMessageChunk, CreatedAt: time.Unix(1, 0).UTC(), Payload: []byte{}}
}

func seedRound22Foreground(t *testing.T, m *Manager, store *journal.Journal, streamID string, guard int64) {
	t.Helper()
	ctx := t.Context()
	var sequence uint64
	stream, err := store.GetStream(ctx, streamID)
	if err == nil {
		sequence = stream.HighWater
	} else {
		require.ErrorIs(t, err, journal.ErrStreamNotFound)
	}
	var total int64
	for guard-total > 16 {
		sequence++
		event := round22ForegroundRecord(m, streamID)
		event.Sequence = sequence
		header, err := json.Marshal(event)
		require.NoError(t, err)
		available := guard - total - int64(len(header)) - 1
		if available < 0 {
			break
		}
		event.Payload = make([]byte, min(24<<10, available/4*3))
		_, err = store.Append(ctx, event)
		require.NoError(t, err)
		stream, err = store.GetStream(ctx, streamID)
		require.NoError(t, err)
		total = stream.Bytes
	}
	require.LessOrEqual(t, guard-total, int64(4), "the fixture must land within one base64 quantum of the guard")
}
