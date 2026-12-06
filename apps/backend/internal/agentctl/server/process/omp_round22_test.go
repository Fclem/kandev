package process

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

const (
	round22First      = "round22-a"
	round22Second     = "round22-b"
	round22Generation = 1
	round22FirstChunk = "first chunk"
	round22LiveChunk  = "second chunk"
	round22ReadTool   = "first-tool"
	round22ShellTool  = "first-shell"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound22ACPBacklogKeepsOriginalCounterOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, peer, nativeID, unpark := newOMPCancelDelivery(t, ctx)
	store, err := m.DeliveryJournal()
	require.NoError(t, err)
	send := func(update sdk.SessionUpdate) {
		require.NoError(t, peer.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: sdk.SessionId(nativeID), Update: update}))
	}
	first := dispatchOMPCancelTestPrompt(t, ctx, m, round22First, round22Generation)
	firstReply := awaitOMPDelivery(t, ctx, peer.prompts)
	sendRound22FirstOutput(send)
	cancelled := make(chan error, 1)
	go func() { cancelled <- m.adapter.Cancel(ctx) }()
	awaitOMPDelivery(t, ctx, peer.cancelled)
	firstReply <- sdk.StopReasonCancelled
	require.NoError(t, awaitOMPDelivery(t, ctx, cancelled))
	require.NoError(t, awaitOMPDelivery(t, ctx, first))
	require.NoError(t, m.CancelDeliverySubmission(ctx, round22First))
	settled, err := store.GetSubmission(ctx, round22First)
	require.NoError(t, err)
	require.Equal(t, journal.SubmissionCancelled, settled.State)
	require.True(t, settled.TerminalEventRetained)
	offers := m.adapter.(adapter.InspectionSource).InspectionOffers()
	require.Len(t, offers, 1)
	require.Equal(t, round22First, offers[0].LaunchSubmissionID)
	require.Equal(t, "epoch-"+round22First, offers[0].LaunchCounterEpoch)
	require.EqualValues(t, round22Generation, offers[0].LaunchPromptGeneration)
	require.NoError(t, store.Acknowledge(ctx, ompTestStream, settled.TerminalSequence))

	second := dispatchOMPCancelTestPrompt(t, ctx, m, round22Second, round22Generation)
	secondReply := awaitOMPDelivery(t, ctx, peer.prompts)
	send(sdk.SessionUpdate{AgentMessageChunk: &sdk.SessionUpdateAgentMessageChunk{Content: sdk.TextBlock(round22LiveChunk)}})
	secondReply <- sdk.StopReasonEndTurn
	require.NoError(t, awaitOMPDelivery(t, ctx, second))
	unpark()
	require.NoError(t, m.adapter.Close())
	m.wg.Wait()

	events, _, err := store.Replay(ctx, ompTestStream, settled.TerminalSequence, 256)
	require.NoError(t, err)
	assertRound22ReplayOwners(t, events)
	require.Empty(t, m.DeliveryHealth().Failure)
}

func sendRound22FirstOutput(send func(sdk.SessionUpdate)) {
	send(sdk.SessionUpdate{AgentMessageChunk: &sdk.SessionUpdateAgentMessageChunk{Content: sdk.TextBlock(round22FirstChunk)}})
	send(sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
		ToolCallId: round22ReadTool, Title: "read", Kind: sdk.ToolKindRead, Status: sdk.ToolCallStatusPending,
	}})
	running := sdk.ToolCallStatusInProgress
	send(sdk.SessionUpdate{ToolCallUpdate: &sdk.SessionToolCallUpdate{ToolCallId: round22ReadTool, Status: &running}})
	send(sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
		ToolCallId: round22ShellTool, Title: "bash", Kind: sdk.ToolKindExecute, Status: sdk.ToolCallStatusPending,
		RawInput: map[string]any{"command": "printf one"},
	}})
	send(sdk.SessionUpdate{ToolCallUpdate: &sdk.SessionToolCallUpdate{
		ToolCallId: round22ShellTool, Status: &running, Meta: map[string]any{"terminal_output_delta": map[string]any{"data": "one"}},
	}})
	send(sdk.SessionUpdate{ToolCall: &sdk.SessionUpdateToolCall{
		ToolCallId: "first-job", Title: "bash", Kind: sdk.ToolKindExecute, Status: sdk.ToolCallStatusPending,
		RawInput: map[string]any{"command": "sleep 3", "async": true},
	}})
	completed := sdk.ToolCallStatusCompleted
	send(sdk.SessionUpdate{ToolCallUpdate: &sdk.SessionToolCallUpdate{
		ToolCallId: "first-job", Status: &completed, RawOutput: map[string]any{
			"details": map[string]any{"async": map[string]any{"type": "bash", "state": "running", "jobId": "bg_1"}},
		},
	}})
}

func assertRound22ReplayOwners(t *testing.T, events []journal.Event) {
	t.Helper()
	var firstChunk, firstUpdate, firstShell, secondChunk, secondTerminal bool
	for _, record := range events {
		var event streams.AgentEvent
		require.NoError(t, json.Unmarshal(record.Payload, &event))
		var owner string
		switch {
		case event.Text == round22FirstChunk:
			firstChunk, owner = true, round22First
		case event.Type == streams.EventTypeToolUpdate && event.ToolCallID == round22ReadTool && event.ToolStatus == "in_progress":
			firstUpdate, owner = true, round22First
		case event.Type == streams.EventTypeShellOutputUpdate && event.ToolCallID == round22ShellTool && event.ToolStatus == "in_progress":
			firstShell, owner = true, round22First
		case event.Text == round22LiveChunk:
			secondChunk, owner = true, round22Second
		case record.Terminal && record.SubmissionID == round22Second:
			secondTerminal, owner = true, round22Second
		default:
			continue
		}
		require.Equal(t, owner, record.SubmissionID, event.Type)
		require.Equal(t, owner, event.DeliverySubmissionID, event.Type)
		require.Equal(t, "epoch-"+owner, event.PromptCounterEpoch, event.Type)
		require.EqualValues(t, round22Generation, event.PromptGeneration, event.Type)
	}
	require.True(t, firstChunk && firstUpdate && firstShell && secondChunk && secondTerminal,
		"replay lost prompt output or terminal: chunk %t, tool %t, shell %t, live chunk %t, live terminal %t",
		firstChunk, firstUpdate, firstShell, secondChunk, secondTerminal)
}
