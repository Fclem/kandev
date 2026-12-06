package journal

import (
	"bytes"
	"encoding/json"

	bolt "go.etcd.io/bbolt"
)

// This normalized wire type is shared with the adapter, which depends on journal.
const inspectionWorkloadEventType = "background_work_updated"

var keyInspectionBytes = []byte("inspection_bytes")

func accountInspectionAppend(tx *bolt.Tx, event *Event, stream *Stream, size, limit int64) error {
	if event.Type != inspectionWorkloadEventType || !inspectionPayload(event.Payload) {
		return nil
	}
	if err := updateInspectionBytes(tx.Bucket(bucketMeta), size, limit); err != nil {
		return err
	}
	stream.InspectionBytes += size
	return nil
}

type inspectionAccounting struct {
	total   int64
	streams map[string]int64
}

// The outer record's type precedes its base64 payload. Only workload records
// need decoding; this also classifies records written before accounting existed.
func isInspectionRecord(raw []byte) bool {
	i := bytes.Index(raw, []byte(`"type":`))
	if i < 0 || !bytes.HasPrefix(raw[i:], []byte(`"type":"`+inspectionWorkloadEventType+`"`)) {
		return false
	}
	var event Event
	if err := json.Unmarshal(raw, &event); err != nil {
		return false
	}
	return inspectionPayload(event.Payload)
}

func inspectionPayload(payload []byte) bool {
	var event struct {
		BackgroundWork struct {
			InspectionOnly bool `json:"inspection_only"`
		} `json:"background_work"`
	}
	return json.Unmarshal(payload, &event) == nil && event.BackgroundWork.InspectionOnly
}

func storedInspectionBytes(meta *bolt.Bucket) (int64, error) {
	if raw := meta.Get(keyInspectionBytes); raw != nil {
		return decodeInt64(raw)
	}
	return 0, nil
}

func updateInspectionBytes(meta *bolt.Bucket, delta, limit int64) error {
	if delta == 0 {
		return nil
	}
	current, err := storedInspectionBytes(meta)
	if err != nil {
		return err
	}
	if limit >= 0 && (delta > limit || current > limit-delta) {
		return NewStorageError(StorageReasonJournalLimitReached, ErrJournalFull, storageLimitMeasurements(current, limit, delta))
	}
	if current+delta < 0 {
		return ErrJournalCorrupt
	}
	return meta.Put(keyInspectionBytes, encodeInt64(current+delta))
}

func (a *inspectionAccounting) add(streamID []byte, size int64) {
	if a.streams == nil {
		a.streams = make(map[string]int64)
	}
	a.total += size
	a.streams[string(streamID)] += size
}

func (a inspectionAccounting) reconcile(tx *bolt.Tx) error {
	meta := tx.Bucket(bucketMeta)
	if err := meta.Put(keyInspectionBytes, encodeInt64(a.total)); err != nil {
		return err
	}
	streams := tx.Bucket(bucketStreamMeta)
	var updates []Stream
	if err := streams.ForEach(func(id, raw []byte) error {
		stream, err := decodeStream(raw)
		if err != nil {
			return err
		}
		want := a.streams[string(id)]
		if want == stream.InspectionBytes {
			return nil
		}
		stream.InspectionBytes = want
		updates = append(updates, stream)
		return nil
	}); err != nil {
		return err
	}
	for _, stream := range updates {
		encoded, err := json.Marshal(stream)
		if err != nil {
			return err
		}
		if err := streams.Put([]byte(stream.StreamID), encoded); err != nil {
			return err
		}
	}
	return nil
}
