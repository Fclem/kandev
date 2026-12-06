package process

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReview29ForeignRestoreStrandsPromptAdmittedDuringRestore(t *testing.T) {
	t.Run("prompt already on wire", func(t *testing.T) { testReview29ForeignRestore(t, true) })
	t.Run("prompt reaches wire during load", func(t *testing.T) { testReview29ForeignRestore(t, false) })
}

func testReview29ForeignRestore(t *testing.T, promptFirst bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, peer, nativeID, unpark := newOMPCancelDelivery(t, ctx)
	unpark()
	store, err := m.DeliveryJournal()
	require.NoError(t, err)

	var first <-chan error
	var reply chan sdk.StopReason
	startPrompt := func() {
		first = dispatchOMPCancelTestPrompt(t, ctx, m, "first", 1)
		reply = awaitOMPDelivery(t, ctx, peer.prompts)
	}
	if promptFirst {
		startPrompt()
	}
	const foreign = "foreign-restore"
	load := func() (<-chan error, ompDeliveryLoad) {
		done := make(chan error, 1)
		go func() { done <- m.adapter.LoadSession(ctx, foreign, nil) }()
		onWire := awaitOMPDelivery(t, ctx, peer.loads)
		require.Equal(t, sdk.SessionId(foreign), onWire.sessionID)
		return done, onWire
	}
	restore, pending := load()
	if !promptFirst {
		startPrompt()
	}
	require.NoError(t, peer.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: foreign, Update: sdk.SessionUpdate{
		AvailableCommandsUpdate: &sdk.SessionAvailableCommandsUpdate{
			AvailableCommands: []sdk.AvailableCommand{{Name: "uncommitted"}},
		},
	}}))
	close(pending.reply)
	loadErr := awaitOMPDelivery(t, ctx, restore)
	assert.ErrorContains(t, loadErr, "cannot bind a different native session while a prompt owns the current session")
	assert.Equal(t, nativeID, m.adapter.GetSessionID())
	dispatching, err := store.GetSubmission(ctx, "first")
	require.NoError(t, err)
	require.Equal(t, journal.SubmissionDispatching, dispatching.State)
	require.False(t, dispatching.TerminalEventRetained)

	reply <- sdk.StopReasonEndTurn
	require.NoError(t, awaitOMPDelivery(t, ctx, first))
	if loadErr != nil {
		restore, pending = load()
		close(pending.reply)
		require.NoError(t, awaitOMPDelivery(t, ctx, restore))
	}
	require.Equal(t, foreign, m.adapter.GetSessionID())
	second := dispatchOMPCancelTestPrompt(t, ctx, m, "second", 2)
	awaitOMPDelivery(t, ctx, peer.prompts) <- sdk.StopReasonEndTurn
	require.NoError(t, awaitOMPDelivery(t, ctx, second))
	require.NoError(t, m.adapter.Close())
	m.wg.Wait()

	assertReview29DurableCompletion(t, ctx, store, "first", nativeID, 1)
	assertReview29DurableCompletion(t, ctx, store, "second", foreign, 2)
}

func assertReview29DurableCompletion(t *testing.T, ctx context.Context, store *journal.Journal, id, nativeID string, generation uint64) {
	t.Helper()
	submission, err := store.GetSubmission(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, journal.SubmissionCompleted, submission.State)
	assert.True(t, submission.TerminalEventRetained, "RPC success must retain %s's terminal", id)
	events, _, err := store.Replay(ctx, ompTestStream, 0, 256)
	require.NoError(t, err)
	count := 0
	for _, record := range events {
		assert.NotEqual(t, streams.EventTypeAvailableCommands, record.Type, "refused restore must not publish replay UI")
		if !record.Terminal || record.SubmissionID != id {
			continue
		}
		count++
		var event streams.AgentEvent
		require.NoError(t, json.Unmarshal(record.Payload, &event))
		assert.Equal(t, submission.TerminalSequence, record.Sequence)
		assert.Equal(t, streams.EventTypeComplete, event.Type)
		assert.Equal(t, nativeID, event.SessionID)
		assert.Equal(t, generation, event.PromptGeneration)
		assert.Equal(t, string(sdk.StopReasonEndTurn), event.Data["stop_reason"])
	}
	assert.Equal(t, 1, count, id)
}
