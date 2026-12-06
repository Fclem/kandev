package process

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	systemmetrics "github.com/kandev/kandev/internal/system/metrics"
)

const round21ProviderError = "test-provider-error"

func TestRound21LivePredecessorCancellationCannotClaimNewExecutionCounter(t *testing.T) {
	m, store := pressureTestManager(t)
	m.cfg.AgentType = "omp-acp"
	recorder := &fakeTurnOutcomeRecorder{}
	m.SetTurnOutcomeRecorder("instance", recorder)
	ctx := t.Context()
	for _, id := range []string{"predecessor", "successor"} {
		_, err := store.PutSubmission(ctx, journal.Submission{ID: id, Hash: id, SessionID: "session", IncarnationID: "session",
			HarnessGeneration: 1, StreamID: "session", State: journal.SubmissionDispatching})
		require.NoError(t, err)
	}
	m.TrackPromptCounterEpoch(1, "old-epoch")
	m.TrackDeliverySubmission("predecessor", 1)
	m.TrackPromptCounterEpoch(1, "new-epoch")
	m.TrackDeliverySubmission("successor", 1) // Reattached execution reused the counter.
	require.Empty(t, m.deliverySubmissionIDForEvent(adapter.AgentEvent{
		Type: streams.EventTypeComplete, PromptGeneration: 1, PromptCounterEpoch: "old-epoch",
	}), "a foreign counter epoch cannot infer the successor's identity")
	predecessor := adapter.AgentEvent{Type: streams.EventTypeComplete, PromptGeneration: 1,
		DeliverySubmissionID: "predecessor", DeferredPromptCancellation: true}
	predecessor.DeliverySubmissionID = m.deliverySubmissionIDForEvent(predecessor)
	persisted, err := m.persistDeliveryEvent(predecessor)
	require.NoError(t, err)
	m.recordTerminalOutcome(&persisted)
	require.Empty(t, recorder.calls, "A's retained journal terminal cannot replace the control slot for B")
	successor := adapter.AgentEvent{Type: streams.EventTypeComplete, PromptGeneration: 1}
	successor.DeliverySubmissionID = m.deliverySubmissionIDForEvent(successor)
	persisted, err = m.persistDeliveryEvent(successor)
	require.NoError(t, err)
	m.recordTerminalOutcome(&persisted)
	require.Len(t, recorder.calls, 1)
	require.Equal(t, "successor", recorder.calls[0].event.DeliverySubmissionID)
	row, err := store.GetSubmission(ctx, "successor")
	require.NoError(t, err)
	require.True(t, row.TerminalEventRetained, "A's terminal cannot consume B's counter mapping")
}

func TestRound21ExplicitSettlementDoesNotPoisonWriterWhenNormalCompletionRaces(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason sdk.StopReason
		state  journal.SubmissionState
	}{
		{"normal", sdk.StopReasonEndTurn, journal.SubmissionCompleted},
		{"error", round21ProviderError, journal.SubmissionCompleted},
		{"cancel", sdk.StopReasonCancelled, journal.SubmissionCancelled},
	} {
		t.Run(tc.name+"/explicit-first", func(t *testing.T) { testRound21TerminalRace(t, tc.reason, journal.SubmissionCancelled, true) })
		t.Run(tc.name+"/ordered-first", func(t *testing.T) { testRound21TerminalRace(t, tc.reason, tc.state, false) })
	}
}

func testRound21TerminalRace(t *testing.T, reason sdk.StopReason, want journal.SubmissionState, explicitFirst bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, peer, _, unpark := newOMPCancelDelivery(t, ctx)
	store, err := m.DeliveryJournal()
	require.NoError(t, err)
	first := dispatchOMPCancelTestPrompt(t, ctx, m, "first", 1)
	reply := awaitOMPDelivery(t, ctx, peer.prompts)
	if reason == sdk.StopReasonCancelled || (reason == sdk.StopReasonEndTurn && !explicitFirst) {
		cancelled := make(chan error, 1)
		go func() { cancelled <- m.adapter.Cancel(ctx) }()
		awaitOMPDelivery(t, ctx, peer.cancelled)
		reply <- reason
		require.NoError(t, awaitOMPDelivery(t, ctx, cancelled))
	} else {
		reply <- reason
	}
	require.NoError(t, awaitOMPDelivery(t, ctx, first))
	if explicitFirst {
		require.NoError(t, m.CancelDeliverySubmission(ctx, "first"))
		assertRound21TerminalWinner(t, ctx, store, want, sdk.StopReasonCancelled)
	}
	unpark()
	if !explicitFirst {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			row, err := store.GetSubmission(ctx, "first")
			require.NoError(c, err)
			assert.True(c, row.TerminalEventRetained)
		}, time.Second, time.Millisecond)
		require.NoError(t, m.CancelDeliverySubmission(ctx, "first"))
		assertRound21TerminalWinner(t, ctx, store, want, reason)
	}
	before, err := store.GetStream(ctx, ompTestStream)
	require.NoError(t, err)
	// Close drains ACP output through the real forwarder, including the losing contender.
	require.NoError(t, m.adapter.Close())
	m.wg.Wait()
	require.NoError(t, m.CancelDeliverySubmission(ctx, "first"))
	events, after, err := store.Replay(ctx, ompTestStream, before.Acknowledged, 256)
	require.NoError(t, err)
	for _, event := range events {
		require.False(t, event.Terminal && event.SubmissionID == "first", "a loser allocated a new sequence")
	}
	require.Equal(t, before.Acknowledged, after.Acknowledged)
	_, err = m.AdmitDeliverySubmission(ctx, journal.Submission{ID: "second", Hash: "second", SessionID: m.cfg.SessionID,
		IncarnationID: m.DeliveryIncarnationID(), HarnessGeneration: 1, StreamID: ompTestStream})
	require.NoError(t, err, "discarding the loser cannot block the next dispatch")
	_, err = m.DispatchDeliverySubmission(ctx, "second", func(context.Context) error { return nil })
	require.NoError(t, err)
	require.Empty(t, m.DeliveryHealth().Failure)
}

func assertRound21TerminalWinner(t *testing.T, ctx context.Context, store *journal.Journal, want journal.SubmissionState, reason sdk.StopReason) {
	t.Helper()
	row, err := store.GetSubmission(ctx, "first")
	require.NoError(t, err)
	require.True(t, row.TerminalEventRetained, "success requires a retained terminal")
	require.Equal(t, want, row.State)
	events, cursor, err := store.Replay(ctx, ompTestStream, 0, 256)
	require.NoError(t, err)
	var sequences []uint64
	for _, event := range events {
		if !event.Terminal || event.SubmissionID != row.ID {
			continue
		}
		sequences = append(sequences, event.Sequence)
		var payload streams.AgentEvent
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		if reason == round21ProviderError {
			require.Equal(t, streams.EventTypeError, payload.Type)
		} else {
			require.Equal(t, string(reason), payload.Data["stop_reason"])
		}
	}
	require.Equal(t, []uint64{row.TerminalSequence}, sequences)
	require.NoError(t, store.Acknowledge(ctx, ompTestStream, cursor.HighWater))
}

type round21CancelProbeKey struct{}

func TestRound21ExplicitSettlementParticipatesInInspectionAppendArbitration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, journalBefore := pressureTestManager(t)
	require.NoError(t, journalBefore.Close())
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	path := filepath.Join(t.TempDir(), "round21.bbolt")
	store, err := journal.Open(journal.Config{Path: path, DiskCapacityCacheTTL: time.Nanosecond,
		DiskCapacityReader: func(ctx context.Context, _ string) (systemmetrics.DiskCapacity, error) {
			if ctx.Value(round21CancelProbeKey{}) != nil {
				close(entered)
				<-release
			}
			return systemmetrics.DiskCapacity{TotalBytes: 1 << 40, AvailableBytes: 1 << 40}, nil
		},
	})
	require.NoError(t, err)
	m.deliveryJournal = store
	m.cfg.DurableJournalPath = path
	t.Cleanup(unblock)
	_, err = store.PutSubmission(ctx, journal.Submission{ID: "first", Hash: "first", SessionID: "session", IncarnationID: "session",
		HarnessGeneration: 1, StreamID: "session", State: journal.SubmissionInterruptedUnknown})
	require.NoError(t, err)
	cancelled := make(chan error, 1)
	go func() {
		cancelled <- m.CancelDeliverySubmission(context.WithValue(ctx, round21CancelProbeKey{}, true), "first")
	}()
	awaitOMPDelivery(t, ctx, entered)
	m.inspection.headroomOK.Store(true)
	obs := inspectionObservation("omp:competing", 1)
	inspection := make(chan bool, 1)
	go func() { inspection <- m.appendInspection(ctx, obs, false) }()
	require.False(t, awaitOMPDelivery(t, ctx, inspection), "inspection entered while cancellation owned an actual append attempt")
	unblock()
	require.NoError(t, awaitOMPDelivery(t, ctx, cancelled))
	require.True(t, m.appendInspection(ctx, obs, false), "inspection proceeds after the foreground attempt")
	assertRound21SettlementWhileWriterWaits(t, ctx)
}

func assertRound21SettlementWhileWriterWaits(t *testing.T, ctx context.Context) {
	t.Helper()
	m, store := pressureTestManager(t)
	cancelled := make(chan error, 1)
	pending := make(chan error, 1)
	_, err := store.PutSubmission(ctx, journal.Submission{ID: "second", Hash: "second", SessionID: "session", IncarnationID: "session",
		HarnessGeneration: 1, StreamID: "session", State: journal.SubmissionInterruptedUnknown})
	require.NoError(t, err)
	_, err = store.Append(ctx, journal.Event{SessionID: "session", IncarnationID: "session", HarnessGeneration: 1,
		StreamID: "session", Type: streams.EventTypeMessageChunk, Payload: make([]byte, 2000)})
	require.NoError(t, err)
	go func() {
		_, err := m.persistDeliveryEventContext(ctx, adapter.AgentEvent{Type: streams.EventTypeMessageChunk, Text: strings.Repeat("x", 800)})
		pending <- err
	}()
	require.Eventually(t, func() bool { return m.DeliveryHealth().ProducerPaused }, time.Second, time.Millisecond)
	go func() { cancelled <- m.CancelDeliverySubmission(ctx, "second") }()
	require.NoError(t, awaitOMPDelivery(t, ctx, cancelled), "terminal reserve must work before nonterminal ACK")
	_, cursor, err := store.Replay(ctx, "session", 0, 256)
	require.NoError(t, err)
	require.NoError(t, store.Acknowledge(ctx, "session", cursor.HighWater))
	require.NoError(t, awaitOMPDelivery(t, ctx, pending))
}
