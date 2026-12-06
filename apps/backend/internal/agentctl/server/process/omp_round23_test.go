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

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound23PromptEndSweepKeepsOriginalOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, peer, nativeID, unpark := newOMPCancelDelivery(t, ctx)
	store, err := m.DeliveryJournal()
	require.NoError(t, err)
	first := dispatchOMPCancelTestPrompt(t, ctx, m, round22First, round22Generation)
	firstReply := awaitOMPDelivery(t, ctx, peer.prompts)
	require.NoError(t, peer.conn.SessionUpdate(ctx, sdk.SessionNotification{
		SessionId: sdk.SessionId(nativeID), Update: sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
			ToolCallId: round22ReadTool, Title: "read", Kind: sdk.ToolKindRead, Status: sdk.ToolCallStatusPending,
		}},
	}))
	firstReply <- sdk.StopReasonEndTurn
	require.NoError(t, awaitOMPDelivery(t, ctx, first))
	settled, err := store.GetSubmission(ctx, round22First)
	require.NoError(t, err)
	require.Equal(t, journal.SubmissionCompleted, settled.State)

	second := dispatchOMPCancelTestPrompt(t, ctx, m, round22Second, round22Generation)
	secondReply := awaitOMPDelivery(t, ctx, peer.prompts)
	unpark()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		events, stream, err := store.Replay(ctx, ompTestStream, 0, 256)
		require.NoError(c, err)
		for _, record := range events {
			var event streams.AgentEvent
			require.NoError(c, json.Unmarshal(record.Payload, &event))
			if event.ToolCallID == round22ReadTool && event.ToolStatus == "cancelled" {
				require.Equal(c, round22First, record.SubmissionID)
				require.Equal(c, "epoch-"+round22First, event.PromptCounterEpoch)
				require.EqualValues(c, round22Generation, event.PromptGeneration)
				require.NoError(c, store.Acknowledge(ctx, ompTestStream, stream.HighWater))
				return
			}
		}
		require.Fail(c, "predecessor cleanup has not reached the journal")
	}, 2*time.Second, time.Millisecond)
	require.Equal(t, round22Second, m.activeDeliverySubmissionID())
	secondReply <- sdk.StopReasonEndTurn
	require.NoError(t, awaitOMPDelivery(t, ctx, second))
	require.NoError(t, m.adapter.Close())
	m.wg.Wait()
}
