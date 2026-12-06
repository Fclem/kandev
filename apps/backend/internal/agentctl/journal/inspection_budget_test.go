package journal

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	systemmetrics "github.com/kandev/kandev/internal/system/metrics"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func openBudgetJournal(t *testing.T, cfg Config) *Journal {
	t.Helper()
	cfg.Path = filepath.Join(t.TempDir(), "delivery.bbolt")
	j, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j
}

// With no logical limit the budget is unbounded here; the caller applies its
// fixed cap. With a finite limit it is the guard gap minus the largest
// foreground batch and any terminal shortfall, at most half the limit, and a
// configuration that cannot hold the bound disables inspection appends.
func TestInspectionBudget(t *testing.T) {
	unlimited := openBudgetJournal(t, Config{})
	if got := unlimited.InspectionBudget(64 << 10); got != InspectionBudgetUnlimited {
		t.Fatalf("budget without a logical limit = %d, want unlimited", got)
	}

	roomy := openBudgetJournal(t, Config{MaxStreamBytes: 256 << 20, MaxEventBytes: 1 << 20, ReserveBytes: 8 << 20})
	got := roomy.InspectionBudget(64 << 10)
	if got <= 0 || got > (256<<20)/2 {
		t.Fatalf("budget with room = %d, want a positive cap at most half the limit", got)
	}
	tighter := openBudgetJournal(t, Config{MaxStreamBytes: 256 << 20, MaxJournalBytes: 64 << 20, MaxEventBytes: 1 << 20, ReserveBytes: 8 << 20})
	if tighterBudget := tighter.InspectionBudget(64 << 10); tighterBudget >= got {
		t.Fatalf("a smaller journal limit did not shrink the budget: %d >= %d", tighterBudget, got)
	}

	cramped := openBudgetJournal(t, Config{MaxStreamBytes: 4 << 20, MaxEventBytes: 2 << 20, ReserveBytes: 64 << 10})
	if got := cramped.InspectionBudget(64 << 10); got != 0 {
		t.Fatalf("budget for a configuration that cannot hold a terminal = %d, want disabled", got)
	}
}

func TestSampleInspectionHeadroomRequiresMarginAboveGuard(t *testing.T) {
	available := uint64(0)
	reader := func(context.Context, string) (systemmetrics.DiskCapacity, error) {
		return systemmetrics.DiskCapacity{TotalBytes: 1 << 40, AvailableBytes: available}, nil
	}
	j := openBudgetJournal(t, Config{DiskCapacityReader: reader, DiskReserveBytes: 32 << 20, MaxEventBytes: 1 << 20})
	guard := j.physicalGuardBytes()

	available = uint64(guard + InspectionHeadroomMargin/2)
	if ok, err := j.SampleInspectionHeadroom(context.Background()); err != nil || ok {
		t.Fatalf("headroom inside the margin = %v, %v; want held", ok, err)
	}
	available = uint64(guard + InspectionHeadroomMargin + 1)
	if ok, err := j.SampleInspectionHeadroom(context.Background()); err != nil || !ok {
		t.Fatalf("headroom past the margin = %v, %v; want admitted", ok, err)
	}

	failing := openBudgetJournal(t, Config{DiskCapacityReader: func(context.Context, string) (systemmetrics.DiskCapacity, error) {
		return systemmetrics.DiskCapacity{}, errors.New("statfs failed")
	}})
	if ok, err := failing.SampleInspectionHeadroom(context.Background()); err != nil || !ok {
		t.Fatalf("unknown capacity = %v, %v; want admitted, as the physical guard is off", ok, err)
	}
}

// An inspection event's encoded record must also fit a single-item replay
// page, or a cursor parked behind it could never advance.
func TestInspectionReplayRecordBytesFitsReplayPage(t *testing.T) {
	j := openBudgetJournal(t, Config{MaxEventBytes: 1 << 20, MaxReplayBytes: 64 << 10})
	event := Event{SessionID: "session", StreamID: "stream-1", Type: inspectionWorkloadEventType}
	room, err := j.PrepareInspectionRecord(t.Context(), &event, InspectionBudgetUnlimited)
	require.NoError(t, err)
	if room.RecordBytes <= 0 || room.RecordBytes > replayPageBytes(Stream{StreamID: "stream-1"}, 64<<10) {
		t.Fatalf("inspection record ceiling = %d, want within one replay page", room.RecordBytes)
	}
	const prefix = `{"background_work":{"inspection_only":true,"title":"`
	const suffix = `"}}`
	payloadBytes := 3 * ((room.RecordBytes - room.EnvelopeBytes) / 4)
	event.Payload = []byte(prefix + strings.Repeat("x", int(payloadBytes)-len(prefix)-len(suffix)) + suffix)
	_, err = j.AppendInspectionBatch(t.Context(), []Event{event}, InspectionBudgetUnlimited)
	require.NoError(t, err)
	_, err = j.Append(t.Context(), Event{SessionID: event.SessionID, StreamID: event.StreamID, Type: "message", Payload: []byte(`{}`)})
	require.NoError(t, err)
	page, _, err := j.Replay(t.Context(), event.StreamID, 0, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, event.Payload, page[0].Payload)
}

func TestForegroundCapacityExcludesInspectionBytes(t *testing.T) {
	cfg := Config{MaxStreamBytes: 4096, MaxJournalBytes: 8192, ReserveBytes: 512}
	j := openBudgetJournal(t, cfg)
	ctx := t.Context()
	inspection := appendInspectionAccountingFixture(t, j, "previous")
	_, err := j.Append(ctx, Event{SessionID: "session", StreamID: "active", Type: inspectionWorkloadEventType,
		Payload: []byte(`{"background_work":{"output":"ordinary workload"}}`)})
	require.NoError(t, err)
	_, err = j.Append(ctx, Event{SessionID: "session", StreamID: "active", Type: "message", Payload: make([]byte, 1320)})
	require.NoError(t, err)
	want, err := j.Capacity(ctx, "active")
	require.NoError(t, err)
	require.Greater(t, want.JournalBytes, percentOf(want.JournalLimit, 60), "raw global pressure would guard")
	require.False(t, want.Guarded, "inspection on a different stream is excluded from global pressure")

	removeInspectionCounters(t, j, inspection.StreamID)
	require.NoError(t, j.Close())
	cfg.Path = j.config.Path
	assertInspectionReopen(t, cfg, inspection, want)
}

func appendInspectionAccountingFixture(t *testing.T, j *Journal, streamID string) Event {
	t.Helper()
	payload := []byte(`{"background_work":{"work_id":"omp:retained","inspection_only":true,"output":"` + strings.Repeat("x", 2200) + `"}}`)
	events, err := j.AppendInspectionBatch(t.Context(), []Event{{
		SessionID: "session", StreamID: streamID, Type: inspectionWorkloadEventType, Payload: payload,
	}}, InspectionBudgetUnlimited)
	require.NoError(t, err)
	return events[0]
}

func removeInspectionCounters(t *testing.T, j *Journal, streamID string) {
	t.Helper()
	require.NoError(t, j.db.Update(func(tx *bolt.Tx) error {
		require.NoError(t, tx.Bucket(bucketMeta).Delete(keyInspectionBytes))
		bucket := tx.Bucket(bucketStreamMeta)
		stream, err := decodeStream(bucket.Get([]byte(streamID)))
		require.NoError(t, err)
		stream.InspectionBytes = 0 // Same stream JSON as a journal written before inspection accounting.
		raw, err := json.Marshal(stream)
		require.NoError(t, err)
		return bucket.Put([]byte(streamID), raw)
	}))
}

func assertInspectionReopen(t *testing.T, cfg Config, inspection Event, want Capacity) {
	t.Helper()
	ctx := t.Context()
	for _, readOnly := range []bool{true, false} {
		cfg.ReadOnly = readOnly
		j, err := Open(cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = j.Close() })
		reopened, err := j.Capacity(ctx, "active")
		require.NoError(t, err)
		require.Equal(t, want.JournalBytes, reopened.JournalBytes)
		require.False(t, reopened.Guarded, "legacy inspection records must be recognized in either open mode")
		if !readOnly {
			// A stream guard must not subtract inspection records from a different stream.
			_, err = j.Append(ctx, Event{SessionID: "session", StreamID: "active", Type: "message", Payload: make([]byte, 200)})
			require.NoError(t, err)
			overflow, err := j.Capacity(ctx, "active")
			require.NoError(t, err)
			require.True(t, overflow.Guarded)
			require.NoError(t, j.Acknowledge(ctx, inspection.StreamID, inspection.Sequence))
			acked, err := j.Capacity(ctx, "active")
			require.NoError(t, err)
			require.True(t, acked.Guarded)
			require.Equal(t, acked.StreamBytes, acked.JournalBytes)
		}
		require.NoError(t, j.Close())
	}
}
