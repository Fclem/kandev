package models

import "fmt"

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
