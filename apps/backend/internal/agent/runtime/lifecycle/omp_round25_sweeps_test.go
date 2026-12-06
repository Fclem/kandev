package lifecycle

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

const round25EarlyRead = "predecessor-forwarded-read"

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound25TwoAbandonedSweeps(t *testing.T) {
	for _, ownTool := range []bool{false, true} {
		name := "successor-without-tools"
		if ownTool {
			name = "successor-with-own-tool"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("KANDEV_ACP_NOTIF_QUEUE", "1024")
			repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
			seedProjectionResumeOwner(t, repo)
			store := openRetentionLifecycleJournal(t, filepath.Join(t.TempDir(), "delivery.bbolt"))
			owner := newRound23Execution("predecessor")
			owner.agentctl = round21JournalClient(t, store)
			owner.ACPSessionID = round23NativeID
			admitRound23Submission(t, repo, store, "predecessor")
			admitRound23Submission(t, repo, store, round23Successor)

			var delivered []streams.AgentEvent
			sm := NewStreamManager(newTestLogger(), StreamCallbacks{OnAgentEvent: func(_ *AgentExecution, event streams.AgentEvent) {
				delivered = append(delivered, event)
			}}, nil, nil)
			t.Cleanup(sm.Wait)
			sm.setAgentDeliveryRepository(repo)
			epoch := owner.CounterEpoch()
			var frames []streams.AgentEvent
			synctest.Test(t, func(t *testing.T) { frames = round25WireSweeps(t, epoch, ownTool) })
			require.Equal(t, round25EarlyRead, frames[0].ToolCallID)
			projectRound23Frame(t, sm, owner, repo, store, frames[0])
			projectRound23Frame(t, sm, owner, repo, store, streams.AgentEvent{
				Type: streams.EventTypeComplete, DeliverySubmissionID: "predecessor", PromptGeneration: 1,
				PromptCounterEpoch: epoch, Data: map[string]any{"stop_reason": string(sdk.StopReasonCancelled)},
			})
			completeRound23PredecessorSettlement(t, repo, 2)
			delivered = nil
			owner.promptGeneration, owner.promptTurnID = 2, "successor-turn"
			owner.promptTurnIDs[2] = owner.promptTurnID
			owner.setDeliverySubmissionID(round23Successor)
			for _, frame := range frames[1:] {
				projectRound23Frame(t, sm, owner, repo, store, frame)
			}
			assertRound25ProjectedSweeps(t, delivered, ownTool)
		})
	}
}

func round25WireSweeps(t *testing.T, epoch string, ownTool bool) []streams.AgentEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const sdkCapacity = 1024
	harness, peer := newRound23Wire(t, ctx, sdkCapacity)
	first := startRound23WirePrompt(harness, ctx, "predecessor", epoch, 1)
	firstID := <-peer.prompts
	require.NoError(t, peer.update(sdk.StartReadToolCall(round25EarlyRead, "read", "README.md")))
	synctest.Wait()
	fillRound24WireBacklog(t, harness, peer, sdkCapacity)
	require.Error(t, harness.Cancel(ctx))
	require.Error(t, <-first)

	second := startRound23WirePrompt(harness, ctx, round23Successor, epoch, 2)
	synctest.Wait()
	var selected []streams.AgentEvent
	// Admit the two start/cancel markers without forwarding A's SDK tail.
	for range 16 {
		if event := <-harness.Updates(); event.ToolCallID != "" {
			selected = append(selected, event)
		}
	}
	<-peer.prompts
	if ownTool {
		require.NoError(t, peer.reply(firstID, sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}))
		require.NoError(t, peer.update(sdk.StartReadToolCall(round24SuccessorRead, "read", "README.md")))
	}
	require.Error(t, harness.Cancel(ctx))
	require.Error(t, <-second)
	synctest.Wait()
	// Joining via a third normal prompt drains both sweeps and the SDK backlog.
	third := startRound23WirePrompt(harness, ctx, "drain", epoch, 3)
	frames := make(chan []streams.AgentEvent, 1)
	go func() {
		for event := range harness.Updates() {
			if event.ToolCallID != "" {
				selected = append(selected, event)
			}
		}
		frames <- selected
	}()
	thirdID := <-peer.prompts
	require.NoError(t, peer.reply(thirdID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}))
	require.NoError(t, <-third)
	require.NoError(t, harness.Close())
	return <-frames
}

func assertRound25ProjectedSweeps(t *testing.T, events []streams.AgentEvent, ownTool bool) {
	t.Helper()
	want := map[string]string{round25EarlyRead: "predecessor-turn", round24PredecessorRead: "predecessor-turn"}
	if ownTool {
		want[round24SuccessorRead] = "successor-turn"
	}
	got := make(map[string]string)
	for _, event := range events {
		if event.ToolStatus != ompCancelledToolStatus {
			continue
		}
		require.NotContains(t, got, event.ToolCallID, "duplicate cancellation")
		got[event.ToolCallID] = event.TurnID
		require.Equal(t, event.ToolCallID != round24SuccessorRead, event.StaleOMPPrompt, event.ToolCallID)
	}
	require.Equal(t, want, got)
}
