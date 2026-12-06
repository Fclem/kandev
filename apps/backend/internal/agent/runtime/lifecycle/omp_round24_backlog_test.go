package lifecycle

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

const (
	round24PredecessorRead = "predecessor-read"
	round24SuccessorRead   = "successor-read"
	round24Bash            = "predecessor-bash"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound24WireBacklogSurvivesJournalProjection(t *testing.T) {
	ctx := t.Context()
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
	projectRound23Frame(t, sm, owner, repo, store, streams.AgentEvent{
		Type: streams.EventTypeComplete, DeliverySubmissionID: "predecessor", PromptGeneration: 1,
		PromptCounterEpoch: epoch, Data: map[string]any{"stop_reason": string(sdk.StopReasonCancelled)},
	})
	completeRound23PredecessorSettlement(t, repo, 1)
	delivered = nil
	owner.promptGeneration, owner.promptTurnID = 2, "successor-turn"
	owner.promptTurnIDs[2] = owner.promptTurnID
	owner.setDeliverySubmissionID(round23Successor)
	owner.setActiveTool(activeTopLevelTool{ToolCallID: round24SuccessorRead, Status: "in_progress"})

	var frames []streams.AgentEvent
	var work []streams.WorkloadRunObservation
	synctest.Test(t, func(t *testing.T) { frames, work = round24WireBacklog(t, epoch) })
	for _, frame := range frames {
		projectRound23Frame(t, sm, owner, repo, store, frame)
		if frame.ToolCallID == round24PredecessorRead {
			require.Equal(t, round23Successor, owner.deliverySubmissionIDSnapshot())
			require.Equal(t, round24SuccessorRead, owner.activeToolSnapshot().ToolCallID)
		}
	}
	assertRound24ProjectedCards(t, delivered)
	require.Len(t, work, 1)
	require.Equal(t, round24Bash, work[0].SourceCallID)
	require.Equal(t, "predecessor", work[0].LaunchSubmissionID)
	projectRound23Frame(t, sm, owner, repo, store, streams.AgentEvent{
		Type: streams.EventTypeBackgroundWorkUpdated, SessionID: round23NativeID, BackgroundWork: &work[0],
	})
	cursor, err := repo.GetAgentDeliveryCursor(ctx, "stream")
	require.NoError(t, err)
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey("stream", cursor.ProjectedSequence))
	require.NoError(t, err)
	require.NotNil(t, effect)
	require.Equal(t, models.DeliveryEffectPending, effect.State)
	require.Equal(t, "predecessor-turn", effect.TurnID, "journal projection must retain A's origin through B's completion")
}

func assertRound24ProjectedCards(t *testing.T, events []streams.AgentEvent) {
	t.Helper()
	var cancelled []streams.AgentEvent
	var currentCard bool
	for _, event := range events {
		switch {
		case event.ToolCallID == round24PredecessorRead:
			cancelled = append(cancelled, event)
		case event.ToolCallID == round24SuccessorRead && event.Type == streams.EventTypeToolCall:
			currentCard = !event.StaleOMPPrompt && event.TurnID == "successor-turn"
		}
	}
	require.Len(t, cancelled, 1, "A's stale start must not reach B; its cancellation reconciles only A")
	require.Equal(t, ompCancelledToolStatus, cancelled[0].ToolStatus)
	require.True(t, cancelled[0].StaleOMPPrompt)
	require.Equal(t, "predecessor-turn", cancelled[0].TurnID)
	require.True(t, currentCard, "B's own tool call must reach its live turn")
}

func round24WireBacklog(t *testing.T, epoch string) ([]streams.AgentEvent, []streams.WorkloadRunObservation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const sdkCapacity = 1024
	harness, peer := newRound23Wire(t, ctx, sdkCapacity)
	first := startRound23WirePrompt(harness, ctx, "predecessor", epoch, 1)
	firstID := <-peer.prompts
	synctest.Wait()
	fillRound24WireBacklog(t, harness, peer, sdkCapacity)
	require.Error(t, harness.Cancel(ctx))
	require.Error(t, <-first)

	second := startRound23WirePrompt(harness, ctx, round23Successor, epoch, 2)
	synctest.Wait()
	frames := make(chan []streams.AgentEvent, 1)
	go func() {
		var selected []streams.AgentEvent
		for event := range harness.Updates() {
			if event.ToolCallID != "" || event.Type == streams.EventTypeComplete || event.Text == round23Answer {
				selected = append(selected, event)
			}
		}
		frames <- selected
	}()
	secondID := <-peer.prompts
	require.NoError(t, peer.reply(firstID, sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}))
	require.NoError(t, peer.update(sdk.StartReadToolCall(round24SuccessorRead, "read", "README.md")))
	require.NoError(t, peer.text(round23Answer))
	require.NoError(t, peer.reply(secondID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}))
	require.NoError(t, <-second)
	work := harness.(adapter.InspectionSource).InspectionOffers()
	require.NoError(t, harness.Close())
	return <-frames, work
}

func fillRound24WireBacklog(t *testing.T, harness adapter.AgentAdapter, peer round23Peer, sdkCapacity int) {
	t.Helper()
	out := harness.Updates()
	for range cap(out) - len(out) + 1 {
		require.NoError(t, peer.text("parked"))
	}
	synctest.Wait()
	// Fill the 4096-entry adapter FIFO in SDK-sized batches, park the
	// callback entering it, then fill the SDK FIFO up through A's tools.
	const adapterCapacity = 4096
	for range adapterCapacity / sdkCapacity {
		for range sdkCapacity {
			require.NoError(t, peer.text("parked"))
		}
		synctest.Wait()
	}
	require.NoError(t, peer.text("parked"))
	synctest.Wait()
	for range sdkCapacity - 3 {
		require.NoError(t, peer.text("parked"))
	}
	require.NoError(t, peer.update(sdk.StartReadToolCall(round24PredecessorRead, "read", "README.md")))
	require.NoError(t, peer.update(sdk.StartToolCall(round24Bash, "bash", sdk.WithStartKind(sdk.ToolKindExecute),
		sdk.WithStartRawInput(map[string]any{"command": "sleep 3", "async": true}))))
	require.NoError(t, peer.update(sdk.UpdateToolCall(round24Bash, sdk.WithUpdateStatus(sdk.ToolCallStatusCompleted),
		sdk.WithUpdateRawOutput(map[string]any{"details": map[string]any{"async": map[string]any{
			"state": "running", "jobId": "bg_1", "type": "bash",
		}}}))))
	synctest.Wait()
}
