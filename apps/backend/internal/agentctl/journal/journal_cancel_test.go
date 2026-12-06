package journal

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCancelSubmissionRollsBackWhenTerminalCannotBeRetained(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "journal.bbolt")
	store, err := Open(Config{Path: path, MaxStreamBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	submission := Submission{ID: "submission", SessionID: "session", IncarnationID: "incarnation", HarnessGeneration: 1, StreamID: "stream", Hash: "hash", State: SubmissionInterruptedUnknown}
	if _, err := store.PutSubmission(ctx, submission); err != nil {
		t.Fatal(err)
	}
	event := Event{SessionID: submission.SessionID, IncarnationID: submission.IncarnationID, HarnessGeneration: 1, StreamID: submission.StreamID, SubmissionID: submission.ID, Type: "complete", Terminal: true, Payload: []byte(`{"data":{"stop_reason":"cancelled"}}`)}
	if err := store.CancelSubmission(ctx, submission.ID, event); !errors.Is(err, ErrStreamFull) {
		t.Fatalf("cancel error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(Config{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	got, err := store.GetSubmission(ctx, submission.ID)
	if err != nil || got.State != SubmissionInterruptedUnknown || got.TerminalEventRetained {
		t.Fatalf("rollback after reopen = %+v, %v", got, err)
	}
	if err := store.CancelSubmission(ctx, submission.ID, event); err != nil {
		t.Fatal(err)
	}
	if err := store.CancelSubmission(ctx, submission.ID, event); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetSubmission(ctx, submission.ID)
	if err != nil || got.State != SubmissionCancelled || got.TerminalSequence != 1 {
		t.Fatalf("retry = %+v, %v", got, err)
	}
}

func TestRound21TerminalArbitrationPreservesExactOwnerAndSequence(t *testing.T) {
	ctx := t.Context()
	store, err := Open(Config{Path: filepath.Join(t.TempDir(), "terminal.bbolt")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	submission := Submission{ID: "prompt", SessionID: "session", IncarnationID: "incarnation",
		HarnessGeneration: 1, StreamID: "stream", Hash: "hash", State: SubmissionFailed}
	_, err = store.PutSubmission(ctx, submission)
	require.NoError(t, err)
	terminal := Event{SessionID: submission.SessionID, IncarnationID: submission.IncarnationID,
		HarnessGeneration: 1, StreamID: submission.StreamID, SubmissionID: submission.ID,
		Type: "complete", Terminal: true, Payload: []byte(`{"data":{"stop_reason":"cancelled"}}`)}
	require.NoError(t, store.CancelSubmission(ctx, submission.ID, terminal))
	winner, err := store.GetSubmission(ctx, submission.ID)
	require.NoError(t, err)
	require.True(t, winner.TerminalEventRetained, "an unretained failure is not cancellation proof")
	require.NoError(t, store.Acknowledge(ctx, terminal.StreamID, winner.TerminalSequence))

	errorContender := terminal
	errorContender.Type = "error"
	loser, err := store.Append(ctx, errorContender)
	require.NoError(t, err)
	require.Empty(t, loser.Type)
	errorContender.Sequence = winner.TerminalSequence + 1
	_, err = store.Append(ctx, errorContender)
	require.ErrorIs(t, err, ErrSequenceConflict)
	errorContender.IncarnationID = "foreign"
	_, err = store.Append(ctx, errorContender)
	require.ErrorIs(t, err, ErrOwnerMismatch)
	stream, err := store.GetStream(ctx, terminal.StreamID)
	require.NoError(t, err)
	require.Equal(t, winner.TerminalSequence, stream.HighWater)
}
