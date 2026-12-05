package journal

import (
	"context"
	"encoding/json"
	"errors"

	bolt "go.etcd.io/bbolt"
)

// CancelSubmission commits explicit cancellation and its replayable terminal together.
// A repeated request preserves the original terminal sequence.
func (j *Journal) CancelSubmission(ctx context.Context, id string, event Event) error {
	j.mu.RLock()
	defer j.mu.RUnlock()
	db, err := j.dbLocked()
	if err != nil {
		return err
	}
	events := []Event{event}
	if err := prepareAppendEvents(events, j.config.MaxEventBytes); err != nil {
		return err
	}
	event = events[0]
	alreadyTerminal, err := j.cancellationSettled(ctx, id, event)
	if err != nil || alreadyTerminal {
		return err
	}
	writeBytes, err := estimateEncodedEventBytes(events)
	if err != nil {
		return err
	}
	diskReservation, err := j.checkDiskCapacity(ctx, db, writeBytes, false)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			RecordJournalError(classifyJournalError(err))
		}
		return err
	}
	changed := false
	event.TerminalCancellation = true
	// appendEventTx revalidates the exact owner and winning terminal.
	err = j.updateLocked(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := j.appendEventTx(ctx, tx, &event); err != nil {
			return err
		}
		changed = event.Type != ""
		return nil
	})
	j.finishDiskCapacityReservation(diskReservation, err == nil && changed)
	if err == nil {
		j.refreshMetricsLocked()
	} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		RecordJournalError(classifyJournalError(err))
	}
	return err
}

func (j *Journal) cancellationSettled(ctx context.Context, id string, event Event) (bool, error) {
	var settled bool
	err := j.viewLocked(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		settled, err = cancellationSettledTx(tx, id, event)
		return err
	})
	return settled, err
}

func cancellationSettledTx(tx *bolt.Tx, id string, event Event) (bool, error) {
	raw := tx.Bucket(bucketSubmissions).Get([]byte(id))
	if raw == nil {
		return false, ErrSubmissionNotFound
	}
	var submission Submission
	if err := json.Unmarshal(raw, &submission); err != nil {
		return false, ErrJournalCorrupt
	}
	if !cancelEventMatchesSubmission(event, submission) {
		return false, ErrOwnerMismatch
	}
	if submission.TerminalEventRetained {
		if event.Sequence != 0 && event.Sequence != submission.TerminalSequence {
			return false, ErrSequenceConflict
		}
		return true, nil
	}
	if submission.Retired {
		return false, ErrSubmissionState
	}
	return submission.State == SubmissionFailed, nil
}

func cancelEventMatchesSubmission(event Event, submission Submission) bool {
	return event.SubmissionID == submission.ID && event.SessionID == submission.SessionID &&
		event.IncarnationID == submission.IncarnationID && event.HarnessGeneration == submission.HarnessGeneration &&
		event.StreamID == submission.StreamID && event.Terminal
}
