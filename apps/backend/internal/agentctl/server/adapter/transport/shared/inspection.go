package shared

import (
	"context"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// InspectionHost supplies the process manager's identity to an adapter that
// produces inspection-only workload observations.
type InspectionHost interface {
	// AttachEpoch is the producer's attach epoch current at frame ingress.
	AttachEpoch() uint64
}

// InspectionSource is implemented by adapters whose inspection-only
// observations bypass the foreground update path. The process manager offers
// each pending slot to its append arbiter and commits it by revision.
type InspectionSource interface {
	SetInspectionHost(host InspectionHost)
	// InspectionOffers copies every pending slot; the slots stay owned by
	// the adapter until InspectionCommitted names the same revision.
	InspectionOffers() []streams.WorkloadRunObservation
	InspectionCommitted(workID string, revision int64)
	// InspectionWake signals that a slot was placed or replaced.
	InspectionWake() <-chan struct{}
	// FreezeInspection stops accepting frames and keeps pending slots.
	FreezeInspection()
	// ReapInspection places final projections for every binding of the
	// process incarnation. Only a verified process exit may call it.
	ReapInspection()
}

// NativeRestoreClaimer owns native-session classification before restore side
// effects. Pass the claimed context to load/resume and release after it returns.
type NativeRestoreClaimer interface {
	ClaimNativeRestore(ctx context.Context, sessionID string) (claimed context.Context, release func(), err error)
	ClaimNativeResume(ctx context.Context, sessionID string) (claimed context.Context, release func(), err error)
}
