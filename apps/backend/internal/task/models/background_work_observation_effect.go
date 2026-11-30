package models

import (
	"fmt"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// DeliveryBackgroundWorkObservationEffectType is the durable effect recorded
// with an inspection-only background-work inbox event. Only a pending effect
// is runnable; a rejected event's effect is recorded already completed.
const DeliveryBackgroundWorkObservationEffectType = "background_work.observation"

// BackgroundWorkObservationEffectKey keys the observation effect by stream
// and sequence, so a replay inserts exactly one.
func BackgroundWorkObservationEffectKey(streamID string, sequence int64) string {
	return fmt.Sprintf("%s:%s:%d", DeliveryBackgroundWorkObservationEffectType, streamID, sequence)
}

// InspectionAdmission carries what only the projecting route knows about an
// inspection event.
type InspectionAdmission struct {
	// LiveNativeSessionID is the live execution's current native session.
	// Empty on routes without a live execution; the projector then validates
	// against the delivery owner's persisted native session.
	LiveNativeSessionID string
	// StaleOwner marks an event from a stream owner that no longer owns the
	// session's delivery.
	StaleOwner bool
	// LiveAttach is true only for an observation stamped by the same
	// producer and epoch as its committed WebSocket attachment.
	// The zero value is historical; replay cannot establish freshness.
	LiveAttach bool
	// ProducerID and InstanceID identify the authenticated peer that
	// supplied the attached stream or HTTP recovery descriptor.
	ProducerID string
	InstanceID string
	// LiveOriginTurnID is the launch origin resolved from the receiving
	// execution's own counter epoch at admission. An authorized effect
	// persists it, so whichever applicator wins (live callback or sweeper)
	// fills an unset origin with it; a settled launch submission still wins.
	LiveOriginTurnID string
}

// BackgroundWorkObservationRef names one observation effect for an
// applicator, which completes it in its own write transaction.
type BackgroundWorkObservationRef struct {
	StreamID string
	Sequence int64
}

// PendingBackgroundWorkObservation is a runnable observation effect with the
// retained inbox payload it applies.
type PendingBackgroundWorkObservation struct {
	Ref       BackgroundWorkObservationRef
	SessionID string
	TaskID    string
	Payload   []byte
}

// Observation effect arrival, recorded in the effect's outcome column: an
// event received live under a committed attach boundary, or historically
// (HTTP replay, without a live execution, or received-prefix recovery).
const (
	BackgroundWorkObservationArrivalLive       = "live"
	BackgroundWorkObservationArrivalHistorical = "historical"
)

// DeliveryBackgroundWorkOwnerSettledEffectType is the durable death fence of
// one producer on one of its delivery streams, recorded at sequence 0.
const DeliveryBackgroundWorkOwnerSettledEffectType = "background_work.owner_settled"

// BackgroundWorkOwnerSettledEffectKey keys a producer's death fence on a
// delivery stream.
func BackgroundWorkOwnerSettledEffectKey(producerID, streamID string) string {
	return fmt.Sprintf("%s:%s:%s", DeliveryBackgroundWorkOwnerSettledEffectType, producerID, streamID)
}

// InspectionWriteFacts are the observation facts an applicator needs to
// judge freshness against the producer's persisted owner evidence.
type InspectionWriteFacts struct {
	ProducerID  string
	AttachEpoch uint64
	Nonterminal bool
	// Historical marks an observation received outside a live attach.
	Historical bool

	QueueIncarnationID string
}

// InspectionWriteContext is what the applicator's transaction decided about
// an observation before the reducer runs.
type InspectionWriteContext struct {
	// Stale: a nonterminal observation below the producer's freshness
	// boundary, or historical. It may only leave the row unknown.
	Stale bool
	// Fenced: the producer's death is verified; a nonterminal observation is
	// stored as ended with an unknown outcome.
	Fenced bool
}

// SettledInspectionReducer applies one fenced observation during a settlement page.
type SettledInspectionReducer func(
	existing *BackgroundWorkload, obs streams.WorkloadRunObservation, taskID, sessionID string, judgement InspectionWriteContext,
) (*BackgroundWorkload, *BackgroundRun, bool)

// BackgroundWorkProducer is a producer's persisted owner evidence and
// freshness boundary.
type BackgroundWorkProducer struct {
	SessionID  string `db:"session_id"`
	ProducerID string `db:"producer_id"`
	// InstanceID is the agentctl instance that reported the producer: the
	// lifecycle execution ID.
	InstanceID string `db:"instance_id"`
	StreamID   string `db:"stream_id"`
	// LastEpoch is the last attach epoch the backend knew (K).
	LastEpoch uint64 `db:"last_epoch"`
	// FreshEpoch is the installed boundary; observations stamped below it
	// are stale.
	FreshEpoch uint64 `db:"fresh_epoch"`
	// BoundaryPending: after backend start or transport loss, until the next
	// attach commits its boundary.
	BoundaryPending int `db:"boundary_pending"`
	// TransitionGeneration orders attach commits and transport-loss
	// transitions; an older one is a no-op.
	TransitionGeneration uint64     `db:"transition_generation"`
	SettledAt            *time.Time `db:"settled_at"`
	UpdatedAt            time.Time  `db:"updated_at"`
}

// BackgroundWorkAttachBoundary is the committed freshness boundary of one
// attach for one producer.
type BackgroundWorkAttachBoundary struct {
	SessionID  string
	ProducerID string
	InstanceID string
	StreamID   string
	Epoch      uint64
	Generation uint64
}

// BackgroundWorkProducerRef names one producer of one session.
type BackgroundWorkProducerRef struct {
	SessionID  string `db:"session_id"`
	ProducerID string `db:"producer_id"`
}
