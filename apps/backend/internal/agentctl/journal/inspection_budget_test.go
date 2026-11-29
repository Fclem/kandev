package journal

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	systemmetrics "github.com/kandev/kandev/internal/system/metrics"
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

// An inspection event must also fit a single-item replay page, or a cursor
// parked behind it could never advance.
func TestMaxInspectionEventBytesFitsReplayPage(t *testing.T) {
	j := openBudgetJournal(t, Config{MaxEventBytes: 1 << 20, MaxReplayBytes: 64 << 10})
	got := j.MaxInspectionEventBytes()
	if got <= 0 || got > replayPageBytes(Stream{StreamID: "stream-1"}, 64<<10) {
		t.Fatalf("inspection event ceiling = %d, want within one replay page", got)
	}
	roomy := openBudgetJournal(t, Config{MaxEventBytes: 64 << 10})
	if got := roomy.MaxInspectionEventBytes(); got != 64<<10 {
		t.Fatalf("inspection event ceiling = %d, want the event limit when the page is larger", got)
	}
}

// Retained inspection bytes never count toward foreground pressure, while
// the reported totals still include them.
func TestForegroundCapacityExcludesInspectionBytes(t *testing.T) {
	j := openBudgetJournal(t, Config{MaxStreamBytes: 4096, MaxJournalBytes: 16384, ReserveBytes: 512})
	ctx := context.Background()
	for range 30 {
		if _, err := j.Append(ctx, Event{SessionID: "session", StreamID: "stream", Type: "message", Payload: make([]byte, 200)}); err != nil {
			break
		}
	}
	total, err := j.Capacity(ctx, "stream")
	if err != nil || !total.Guarded {
		t.Fatalf("capacity = %+v, %v; want guarded on total bytes", total, err)
	}
	foreground, err := j.ForegroundCapacity(ctx, "stream", total.StreamBytes)
	if err != nil {
		t.Fatal(err)
	}
	if foreground.Guarded || foreground.Pressure || !foreground.Recovered || foreground.StreamBytes != total.StreamBytes {
		t.Fatalf("foreground capacity = %+v, want no pressure from inspection bytes and the same totals", foreground)
	}
}
