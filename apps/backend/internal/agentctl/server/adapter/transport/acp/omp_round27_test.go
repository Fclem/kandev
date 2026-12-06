package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.1, AC-AGENTS-BACKGROUND-WORK-012.4, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReviewRound27ReboundNativeHandleTracksFreshJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		first := startOMPPrompt(a, 1)
		firstID := wire.read(t, sdk.AgentMethodSessionPrompt)
		wire.launch(t, "old-open")
		wire.launch(t, "old-ended")
		round27JobUpdate(t, wire, "old-ended", "job-old-ended", "completed", "original output")
		wire.reply(t, firstID)
		require.NoError(t, awaitOMPWireResult(t, first))
		original := round27OffersByCall(a)
		require.Len(t, original, 2)

		other := startRound24Restore(t.Context(), a, "native-2")
		wire.replyResult(t, wire.read(t, sdk.AgentMethodSessionLoad), sdk.LoadSessionResponse{})
		require.NoError(t, awaitOMPWireResult(t, other))
		retired := round27OffersByCall(a)
		require.Len(t, retired, 2)
		require.Equal(t, streams.RunStateUnknown, retired["old-open"].State)
		require.True(t, retired["old-open"].ScopeRetirement)
		require.Equal(t, "native-2", retired["old-open"].NativeSessionID)
		require.Equal(t, original["old-open"].WorkID, retired["old-open"].WorkID)
		require.Greater(t, retired["old-open"].Revision, original["old-open"].Revision)
		require.Equal(t, "original output", retired["old-ended"].Output)

		round27RebindWithReplay(t, a, wire)
		fresh := startOMPPrompt(a, 2)
		freshID := wire.read(t, sdk.AgentMethodSessionPrompt)
		round27JobUpdate(t, wire, "old-open", "job-old-open", "completed", "delayed output")
		wire.update(t, ompToolCall("old-open", map[string]any{"command": "new use of old call ID", "async": true}))
		round27JobUpdate(t, wire, "old-open", "different-job", "running", "")
		wire.launch(t, "replayed-call")
		wire.launch(t, "inactive-call")
		wire.launch(t, "fresh-call")
		wire.reply(t, freshID)
		require.NoError(t, awaitOMPWireResult(t, fresh))
		running := round27OffersByCall(a)
		require.Contains(t, running, "fresh-call", "the rebound handle must admit a unique new job")
		require.Len(t, running, 3, "old and replayed raw call IDs must not create new workloads")
		require.Equal(t, retired["old-open"], running["old-open"], "late terminal must not settle the retired job")
		require.Equal(t, retired["old-ended"], running["old-ended"])
		require.Equal(t, streams.RunStateRunning, running["fresh-call"].State)
		require.NotEqual(t, original["old-open"].WorkID, running["fresh-call"].WorkID)
		require.Equal(t, "native-1", running["fresh-call"].NativeSessionID)
		require.Equal(t, "submission-successor", running["fresh-call"].LaunchSubmissionID)
		require.EqualValues(t, 2, running["fresh-call"].LaunchPromptGeneration)

		round27ResumeAndSettle(t, a, wire, running["fresh-call"])
		a.ReapInspection()
		reaped := round27OffersByCall(a)
		require.Len(t, reaped, 3)
		require.Equal(t, streams.RunStateEnded, reaped["old-open"].State)
		require.Equal(t, streams.RunStateCompleted, reaped["old-ended"].State)
		require.Equal(t, "original output", reaped["old-ended"].Output)
		require.Equal(t, "fresh output", reaped["fresh-call"].Output)
		require.Equal(t, original["old-ended"].FinishedAt, reaped["old-ended"].FinishedAt)
		for call, previous := range running {
			require.True(t, reaped[call].ScopeRetirement)
			require.Equal(t, previous.WorkID, reaped[call].WorkID)
			require.Greater(t, reaped[call].Revision, previous.Revision)
		}
	})
}

func round27RebindWithReplay(t *testing.T, a *Adapter, wire ompPromptWire) {
	t.Helper()
	// This tool was not seen in the original binding, but it arrived while
	// A was retired. It cannot prove a new origin if its raw ID is reused.
	round27JobUpdate(t, wire, "inactive-call", "old-inactive-job", "running", "")
	rebound := startRound24Restore(t.Context(), a, "native-1")
	loadID := wire.read(t, sdk.AgentMethodSessionLoad)
	wire.update(t, ompToolUpdate("replayed-call", sdk.ToolCallStatusCompleted, nil))
	wire.replyResult(t, loadID, sdk.LoadSessionResponse{})
	require.NoError(t, awaitOMPWireResult(t, rebound))
}

func round27ResumeAndSettle(t *testing.T, a *Adapter, wire ompPromptWire, running streams.WorkloadRunObservation) {
	t.Helper()
	a.mu.Lock()
	a.capabilities.SessionCapabilities.Resume = &sdk.SessionResumeCapabilities{}
	a.mu.Unlock()
	resumed := make(chan error, 1)
	go func() { resumed <- a.ResumeSession(t.Context(), "native-1", nil) }()
	wire.replyResult(t, wire.read(t, sdk.AgentMethodSessionResume), sdk.ResumeSessionResponse{})
	require.NoError(t, awaitOMPWireResult(t, resumed))
	require.Equal(t, running, round27OffersByCall(a)["fresh-call"], "same-handle resume must not retire the binding")

	prompt := startOMPPrompt(a, 3)
	promptID := wire.read(t, sdk.AgentMethodSessionPrompt)
	round27JobUpdate(t, wire, "fresh-call", "job-fresh-call", "completed", "fresh output")
	wire.reply(t, promptID)
	require.NoError(t, awaitOMPWireResult(t, prompt))
	settled := round27OffersByCall(a)["fresh-call"]
	require.Equal(t, running.WorkID, settled.WorkID)
	require.Greater(t, settled.Revision, running.Revision)
	require.Equal(t, streams.RunStateCompleted, settled.State)
	require.False(t, settled.ScopeRetirement)
	require.Equal(t, "fresh output", settled.Output)
	require.Equal(t, running.LaunchPromptGeneration, settled.LaunchPromptGeneration)
}

func round27JobUpdate(t *testing.T, wire ompPromptWire, call, job, state, output string) {
	t.Helper()
	wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusCompleted, ompAsyncOutput(state, job, "bash", output, nil)))
}

func round27OffersByCall(a *Adapter) map[string]streams.WorkloadRunObservation {
	byCall := make(map[string]streams.WorkloadRunObservation)
	for _, offer := range a.InspectionOffers() {
		byCall[offer.SourceCallID] = offer
	}
	return byCall
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReviewRound27MissingPromptStopReasonIsNotRestoreProof(t *testing.T) {
	for _, reply := range []string{"missing-stop-reason", "end-turn", "remote-error"} {
		t.Run(reply, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, wire := newOMPPromptWire(t)
				prompt := startOMPPrompt(a, 1)
				id := wire.read(t, sdk.AgentMethodSessionPrompt)
				switch reply {
				case "missing-stop-reason":
					wire.replyResult(t, id, map[string]any{})
				case "end-turn":
					wire.reply(t, id)
				case "remote-error":
					require.NoError(t, wire.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id,
						"error": &sdk.RequestError{Code: -32000, Message: "prompt refused"}}))
				}
				promptErr := awaitOMPWireResult(t, prompt)
				_, release, restoreErr := a.ClaimNativeRestore(t.Context(), "native-1")
				if release != nil {
					release()
				}
				var stops []any
				for _, event := range drainEvents(a) {
					if event.Type == streams.EventTypeComplete {
						stops = append(stops, event.Data["stop_reason"])
					}
				}
				switch reply {
				case "missing-stop-reason":
					require.ErrorIs(t, restoreErr, errRestoreAfterUnobservedPrompt)
					require.Error(t, promptErr)
					require.Empty(t, stops)
				case "end-turn":
					require.NoError(t, restoreErr)
					require.NoError(t, promptErr)
					require.Equal(t, []any{"end_turn"}, stops)
				case "remote-error":
					require.NoError(t, restoreErr)
					require.ErrorContains(t, promptErr, "prompt refused")
					require.Empty(t, stops)
				}
			})
		})
	}
}

func TestReviewRound27MalformedCancelReplyIsNotAcknowledged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		cancelled := startOMPWireCancel(a)
		wire.read(t, sdk.AgentMethodSessionCancel)
		wire.replyResult(t, id, map[string]any{})
		require.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
		require.ErrorIs(t, awaitOMPWireResult(t, prompt), errPromptAbandonedAfterCancel)

		wire.reply(t, id)
		synctest.Wait()
		_, release, err := a.ClaimNativeRestore(t.Context(), "native-1")
		if release != nil {
			release()
		}
		require.ErrorIs(t, err, errRestoreAfterUnobservedPrompt, "a late wire reply alone does not join the abandoned boundary")

		successor := startOMPPrompt(a, 2)
		wire.reply(t, wire.read(t, sdk.AgentMethodSessionPrompt))
		require.NoError(t, awaitOMPWireResult(t, successor))
		_, release, err = a.ClaimNativeRestore(t.Context(), "native-1")
		require.NoError(t, err)
		release()
	})
}
