package lifecycle

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound22PredecessorOrdinaryToolUpdateCannotReassignLiveSubmission(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	seedProjectionResumeOwner(t, repo)
	store := openRetentionLifecycleJournal(t, filepath.Join(t.TempDir(), "delivery.bbolt"))
	client := round21JournalClient(t, store)
	execution := &AgentExecution{ID: "execution", TaskID: "task", SessionID: "session", AgentID: ompAgentID,
		DeliveryMode: DurableDeliveryV1, DeliveryStreamID: "stream", DeliveryIncarnationID: "incarnation", DeliveryHarnessGeneration: 2,
		promptGeneration: 1, promptTurnID: "successor-turn", promptTurnIDs: map[uint64]string{1: "successor-turn"}, agentctl: client}
	require.NoError(t, repo.CreateTurn(ctx, &models.Turn{ID: execution.promptTurnID,
		TaskID: execution.TaskID, TaskSessionID: execution.SessionID, StartedAt: time.Now().UTC()}))
	execution.setDeliverySubmissionID("successor")
	oldEpoch := (&AgentExecution{}).CounterEpoch()
	for _, id := range []string{"predecessor", "successor"} {
		_, err := repo.PrepareAgentDeliverySubmission(ctx, &models.AgentDeliverySubmission{ID: id, SessionID: "session",
			IncarnationID: "incarnation", HarnessGeneration: 2, OwnerGeneration: 2, State: models.DeliverySubmissionDispatching,
			PayloadHash: id, Payload: []byte(id)})
		require.NoError(t, err)
		_, err = store.PutSubmission(ctx, journal.Submission{ID: id, Hash: id, SessionID: "session", IncarnationID: "incarnation",
			HarnessGeneration: 2, StreamID: "stream", State: journal.SubmissionDispatching})
		require.NoError(t, err)
	}
	var callbacks []agentctl.AgentEvent
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{OnAgentEvent: func(_ *AgentExecution, event agentctl.AgentEvent) {
		callbacks = append(callbacks, event)
	}}, nil, nil)
	t.Cleanup(sm.Wait)
	sm.setAgentDeliveryRepository(repo)
	apply := func(id, epoch, kind, value string) agentctl.AgentEvent {
		event := agentctl.AgentEvent{Type: kind, PromptGeneration: 1, PromptCounterEpoch: epoch, DeliverySubmissionID: id,
			DeliveryStreamID: "stream", DeliveryIncarnationID: "incarnation", DeliveryHarnessGeneration: 2}
		switch kind {
		case streams.EventTypeToolUpdate:
			event.ToolCallID, event.ToolStatus = "reused-tool", value
		case streams.EventTypeMessageChunk:
			event.Text = value
		case streams.EventTypeComplete:
			event.Data = map[string]any{"stop_reason": value}
		}
		payload, err := json.Marshal(event)
		require.NoError(t, err)
		record, err := store.Append(ctx, journal.Event{SessionID: "session", IncarnationID: "incarnation", HarnessGeneration: 2,
			StreamID: "stream", SubmissionID: id, Type: kind, Terminal: kind == streams.EventTypeComplete, Payload: payload})
		require.NoError(t, err)
		event.DeliverySequence = record.Sequence
		require.NoError(t, sm.processAgentEvent(ctx, execution, client, repo, event, 0))
		return event
	}
	for _, phase := range []string{"before", "after"} {
		apply("predecessor", oldEpoch, streams.EventTypeToolUpdate, "in_progress")
		apply("predecessor", oldEpoch, streams.EventTypeMessageChunk, "old output "+phase)
		require.Equal(t, "successor", execution.deliverySubmissionIDSnapshot(), phase+" successor turn start")
		if phase == "before" {
			apply("successor", execution.CounterEpoch(), streams.EventTypeTurnStarted, "")
		}
	}
	apply("predecessor", oldEpoch, streams.EventTypeComplete, "cancelled")
	apply("successor", execution.CounterEpoch(), streams.EventTypeMessageChunk, "live output")
	terminal := apply("successor", execution.CounterEpoch(), streams.EventTypeComplete, "end_turn")
	require.NoError(t, sm.processAgentEvent(ctx, execution, client, repo, terminal, 0))
	require.Len(t, callbacks, 3, "only the live start, chunk and terminal reach foreground callbacks")
	require.Equal(t, "live output", callbacks[1].Text)
	require.Equal(t, "successor-turn", callbacks[1].TurnID)
	require.Equal(t, streams.EventTypeComplete, callbacks[2].Type)
	require.Equal(t, "successor", callbacks[2].DeliverySubmissionID)
	old, err := repo.GetAgentDeliverySubmission(ctx, "predecessor")
	require.NoError(t, err)
	require.Equal(t, models.DeliverySubmissionCancelled, old.State)
	live, err := repo.GetAgentDeliverySubmission(ctx, "successor")
	require.NoError(t, err)
	require.Equal(t, models.DeliverySubmissionCompleted, live.State)
	cursor, err := repo.GetAgentDeliveryCursor(ctx, "stream")
	require.NoError(t, err)
	require.EqualValues(t, terminal.DeliverySequence, cursor.ProjectedSequence)
	require.Eventually(t, func() bool {
		stream, err := store.GetStream(ctx, "stream")
		return err == nil && stream.Acknowledged == terminal.DeliverySequence
	}, 2*time.Second, time.Millisecond, "the cumulative ACK includes suppressed predecessor output")
}
