package journal

import (
	"context"
	"encoding/json"

	bolt "go.etcd.io/bbolt"
)

// CancelSubmission commits explicit cancellation and its replayable terminal together.
// A repeated request preserves the original terminal sequence.
func (j *Journal) CancelSubmission(ctx context.Context, id string, event Event) error {
	if id == "" || event.SubmissionID != id || !event.Terminal {
		return ErrOwnerMismatch
	}
	event.TerminalCancellation = true
	_, err := j.Append(ctx, event)
	return err
}

// discardSettledTerminal arbitrates exact contenders before they can consume
// capacity or a sequence. Submission terminal evidence survives event ACKs.
func discardSettledTerminal(tx *bolt.Tx, event *Event) error {
	if !event.Terminal || event.SubmissionID == "" {
		return nil
	}
	raw := tx.Bucket(bucketSubmissions).Get([]byte(event.SubmissionID))
	if raw == nil {
		return ErrSubmissionNotFound
	}
	var submission Submission
	if err := json.Unmarshal(raw, &submission); err != nil {
		return ErrJournalCorrupt
	}
	exact := cancelEventMatchesSubmission(*event, submission)
	if !submissionOwnsTerminal(submission, *event) || (event.TerminalCancellation && !exact) {
		return ErrOwnerMismatch
	}
	if submission.TerminalEventRetained {
		if !exact || (event.Sequence != 0 && event.Sequence != submission.TerminalSequence) {
			return ErrSequenceConflict
		}
		*event = Event{}
		return nil
	}
	if event.TerminalCancellation && submission.Retired {
		return ErrSubmissionState
	}
	return nil
}

func cancelEventMatchesSubmission(event Event, submission Submission) bool {
	return event.SubmissionID == submission.ID && event.SessionID == submission.SessionID &&
		event.IncarnationID == submission.IncarnationID && event.HarnessGeneration == submission.HarnessGeneration &&
		event.StreamID == submission.StreamID && event.Terminal
}
