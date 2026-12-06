package journal

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"

	bolt "go.etcd.io/bbolt"
)

const (
	// InspectionBudgetUnlimited means no logical limit is set; the caller
	// applies its own fixed inspection cap.
	InspectionBudgetUnlimited int64 = -1
	// InspectionHeadroomMargin is the free disk space an inspection append
	// needs above the physical guard: four bbolt allocation steps at the
	// default 16 MiB.
	InspectionHeadroomMargin int64 = 64 << 20
	// inspectionRecordOverhead bounds the outer record fields around an
	// encoded payload.
	inspectionRecordOverhead int64 = 4 << 10
)

// InspectionBudget returns the occupancy cap for inspection-only events, so
// a foreground batch that starts just below the pressure guard still fits
// with inspection at its cap, and a maximal terminal with its submission
// record still commits. Zero disables inspection appends for a configuration
// that cannot hold that bound.
func (j *Journal) InspectionBudget(foregroundBatchBytes int64) int64 {
	if j == nil {
		return 0
	}
	budget := InspectionBudgetUnlimited
	for _, maxBytes := range []int64{j.config.MaxStreamBytes, j.config.MaxJournalBytes} {
		if maxBytes <= 0 {
			continue
		}
		limitBudget := j.inspectionBudgetFor(maxBytes, foregroundBatchBytes)
		if budget == InspectionBudgetUnlimited || limitBudget < budget {
			budget = limitBudget
		}
	}
	return budget
}

func (j *Journal) inspectionBudgetFor(maxBytes, foregroundBatchBytes int64) int64 {
	limit := logicalLimit(maxBytes, j.config.ReserveBytes)
	guard := min(percentOf(limit, 90), max(percentOf(limit, 60), limit-j.capacityHeadroom()))
	reserve := min(j.config.ReserveBytes, maxBytes/10)
	terminal := encodedRecordBytes(j.config.MaxEventBytes) + j.config.MaxSubmissionBytes
	shortfall := max(0, terminal-reserve)
	budget := limit - guard - (encodedRecordBytes(j.config.MaxEventBytes) + foregroundBatchBytes) - shortfall
	budget = min(budget, limit/2)
	return max(0, budget)
}

// encodedRecordBytes bounds a journal record carrying a payload of the given
// size: the payload is base64-encoded inside the outer record.
func encodedRecordBytes(payloadBytes int64) int64 {
	if payloadBytes <= 0 {
		return inspectionRecordOverhead
	}
	return 4*((payloadBytes+2)/3) + inspectionRecordOverhead
}

// InspectionRecordLimits describes a prepared record's exact JSON envelope
// and its hard ceilings, independent of temporary retained-byte pressure.
type InspectionRecordLimits struct {
	EnvelopeBytes int64
	RecordBytes   int64
}

// PrepareInspectionRecord stamps the time and next sequence used in the
// encoded envelope. If another writer advances the stream before append, the
// pinned sequence is rejected and the caller can reoffer the original slot.
func (j *Journal) PrepareInspectionRecord(ctx context.Context, event *Event, occupancyLimit int64) (InspectionRecordLimits, error) {
	stream, err := j.prepareInspectionSequence(ctx, event)
	if err != nil {
		return InspectionRecordLimits{}, err
	}
	empty := *event
	empty.Payload = []byte{}
	envelope, err := json.Marshal(empty)
	if err != nil {
		return InspectionRecordLimits{}, err
	}
	room := j.inspectionReplayRecordBytes(stream)
	for _, maximum := range [...]int64{j.config.MaxStreamBytes, j.config.MaxJournalBytes} {
		if maximum > 0 {
			room = min(room, logicalLimit(maximum, j.config.ReserveBytes))
		}
	}
	if occupancyLimit >= 0 {
		room = min(room, occupancyLimit)
	}
	return InspectionRecordLimits{EnvelopeBytes: int64(len(envelope)), RecordBytes: room}, nil
}

func (j *Journal) prepareInspectionSequence(ctx context.Context, event *Event) (Stream, error) {
	if err := prepareAppendEvent(event); err != nil {
		return Stream{}, err
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	db, err := j.dbLocked()
	if err != nil {
		return Stream{}, err
	}
	var stream Stream
	err = db.View(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := appendStream(tx, *event)
		if err != nil {
			return err
		}
		stream = current
		return assignAppendSequence(&stream, event)
	})
	return stream, err
}

func (j *Journal) inspectionReplayRecordBytes(stream Stream) int64 {
	// A retained record must still fit after mutable stream counters grow.
	// Preserve the actual owner strings and allow only the variable widths.
	stream.HighWater, stream.FirstRetained, stream.Acknowledged = math.MaxUint64, math.MaxUint64, math.MaxUint64
	stream.Bytes, stream.InspectionBytes = math.MaxInt64, math.MaxInt64
	stream.Sealed = false // "false" is one byte longer than "true".
	return replayPageBytes(stream, j.config.MaxReplayBytes) - replayRecordOverheadBytes
}

// physicalGuardBytes is the free disk space below which the physical guard
// trips for a maximal write without reusable-page credit.
func (j *Journal) physicalGuardBytes() int64 {
	writeHeadroom := requiredDiskBytes(j.config.DiskWriteHeadroomBytes, maxReusableWriteBytes(j.config.MaxEventBytes), 0)
	return requiredDiskBytes(j.config.DiskReserveBytes, writeHeadroom, 0)
}

// SampleInspectionHeadroom reports whether free disk space, with
// reusable-page credit, is at least the margin above the physical guard. It
// reads the disk without holding diskCapacityMu, so a slow read never delays
// a foreground append's admission. Unknown capacity admits the append, as
// the physical guard is off then.
func (j *Journal) SampleInspectionHeadroom(ctx context.Context) (bool, error) {
	if j == nil {
		return false, nil
	}
	sampleCtx, cancel := context.WithTimeout(ctx, j.config.DiskCapacityTimeout)
	capacity, err := j.config.DiskCapacityReader(sampleCtx, filepath.Dir(j.config.Path))
	cancel()
	if err != nil || capacity.TotalBytes == 0 {
		return true, ctx.Err()
	}
	available := int64(math.MaxInt64)
	if capacity.AvailableBytes < uint64(math.MaxInt64) {
		available = int64(min(capacity.AvailableBytes, capacity.TotalBytes))
	}
	j.mu.RLock()
	db, dbErr := j.dbLocked()
	reusable := int64(0)
	if dbErr == nil {
		reusable = min(j.reusableJournalBytes(db), maxReusableWriteBytes(j.config.MaxEventBytes))
	}
	j.mu.RUnlock()
	required := requiredDiskBytes(j.physicalGuardBytes(), InspectionHeadroomMargin, 0)
	return required != math.MaxInt64 && requiredDiskBytes(available, reusable, 0) >= required, nil
}
