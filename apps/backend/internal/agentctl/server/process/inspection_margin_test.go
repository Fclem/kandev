package process

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/journal"
	systemmetrics "github.com/kandev/kandev/internal/system/metrics"
)

// The periodic sample saw ample space, then free disk fell inside the
// inspection margin before the append. Journal admission itself must refuse
// the inspection append, while a foreground-sized write still fits, and admit
// it again once space returns.
func TestInspectionAppendRevalidatesMarginInsideJournalAdmission(t *testing.T) {
	var available atomic.Uint64
	available.Store(1 << 39)
	manager, store := newInspectionTestManager(t, journal.Config{
		DiskCapacityReader: func(context.Context, string) (systemmetrics.DiskCapacity, error) {
			return systemmetrics.DiskCapacity{TotalBytes: 1 << 40, AvailableBytes: available.Load()}, nil
		},
		DiskCapacityCacheTTL: time.Nanosecond,
	})
	manager.recheckInspectionHeadroom()
	if !manager.inspection.headroomOK.Load() {
		t.Fatal("ample space did not publish inspection headroom")
	}

	available.Store(80 << 20)
	if ok, err := store.SampleInspectionHeadroom(t.Context()); err != nil || ok {
		t.Fatalf("SampleInspectionHeadroom = %v, %v; want the margin to fail at 80 MiB", ok, err)
	}
	if manager.appendInspection(t.Context(), inspectionObservation("omp:a", 1), false) {
		t.Fatal("an inspection append committed inside the margin on a stale hint")
	}
	if events, _, _ := store.Replay(context.Background(), "stream-1", 0, 10); len(events) != 0 {
		t.Fatalf("journal = %+v, want nothing appended", events)
	}
	if _, err := store.AppendBatch(t.Context(), []journal.Event{{
		StreamID: "stream-foreground", SessionID: "session-1", Type: "message_chunk", Payload: []byte(`{}`),
	}}); err != nil {
		t.Fatalf("foreground append at 80 MiB: %v", err)
	}

	available.Store(1 << 39)
	if !manager.appendInspection(t.Context(), inspectionObservation("omp:a", 1), false) {
		t.Fatal("space returned but the inspection append was still refused")
	}
}

// Admission re-samples the disk under the append claim and applies the
// physical guard's maximal-write formula plus the margin, matching
// SampleInspectionHeadroom: a warm one-second cache and a tiny write cost
// must not admit an inspection append the sampler refuses.
func TestInspectionAppendMarginUsesFreshSampleAndPhysicalGuard(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available uint64
		ttl       time.Duration
	}{
		{name: "warm cache", available: 80 << 20, ttl: time.Hour},
		{name: "fresh sample small write", available: 124 << 20, ttl: time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var available atomic.Uint64
			available.Store(1 << 39)
			manager, store := newInspectionTestManager(t, journal.Config{
				DiskCapacityReader: func(context.Context, string) (systemmetrics.DiskCapacity, error) {
					return systemmetrics.DiskCapacity{TotalBytes: 1 << 40, AvailableBytes: available.Load()}, nil
				},
				DiskCapacityCacheTTL: tc.ttl,
			})
			manager.inspection.headroomOK.Store(true)
			// A foreground append warms the journal's disk sample.
			if _, err := store.AppendBatch(t.Context(), []journal.Event{{
				StreamID: "stream-foreground", SessionID: "session-1", Type: "message_chunk", Payload: []byte(`{}`),
			}}); err != nil {
				t.Fatal(err)
			}
			available.Store(tc.available)
			if ok, err := store.SampleInspectionHeadroom(t.Context()); err != nil || ok {
				t.Fatalf("SampleInspectionHeadroom = %v, %v; want refused", ok, err)
			}
			if manager.appendInspection(t.Context(), inspectionObservation("omp:a", 1), false) {
				t.Fatal("journal admission committed an inspection append the margin refuses")
			}
		})
	}
}
