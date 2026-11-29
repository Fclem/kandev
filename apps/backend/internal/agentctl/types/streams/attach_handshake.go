package streams

// InspectionAttachHeader advertises a handshake frame sent before replay.
// Older peers omit it and start their event stream immediately.
const InspectionAttachHeader = "X-Kandev-Inspection-Attach"

// InspectionAttach identifies the authoritative attachment of one producer.
type InspectionAttach struct {
	ProducerID string `json:"producer_id"`
	Epoch      uint64 `json:"epoch"`
}
