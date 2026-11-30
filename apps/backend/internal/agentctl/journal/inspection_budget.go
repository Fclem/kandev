package journal

import (
	"context"
	"math"
	"path/filepath"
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

// InspectionReplayRecordBytes is the ceiling for one inspection event's
// encoded outer record, so a single-item replay page with stream metadata of
// up to inspectionRecordOverhead bytes still carries it. The inner payload
// is bounded separately by MaxEventBytes.
func (j *Journal) InspectionReplayRecordBytes() int64 {
	if j == nil {
		return 0
	}
	return max(0, j.config.MaxReplayBytes-inspectionRecordOverhead-replayEnvelopeAllowanceBytes)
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
