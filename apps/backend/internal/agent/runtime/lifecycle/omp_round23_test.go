package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/kandev/kandev/pkg/agent"
)

const (
	round23NativeID  = "native-conversation"
	round23Answer    = "the successor's sole answer"
	round23Successor = "successor"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.7
func TestReviewRound23SuccessorLosesOwnReply(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	seedProjectionResumeOwner(t, repo)
	execution := newRound23Execution(round23Successor)
	var emitted []streams.AgentEvent
	synctest.Test(t, func(t *testing.T) { emitted = round23SuccessorWireOutput(t, execution.CounterEpoch()) })
	store := openRetentionLifecycleJournal(t, filepath.Join(t.TempDir(), "delivery.bbolt"))
	client := round21JournalClient(t, store)
	execution.agentctl = client
	admitRound23Submission(t, repo, store, round23Successor)
	var deliveredText []string
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{OnAgentEvent: func(_ *AgentExecution, event streams.AgentEvent) {
		if event.Type == streams.EventTypeMessageChunk {
			deliveredText = append(deliveredText, event.Text)
		}
	}}, nil, nil)
	t.Cleanup(sm.Wait)
	sm.setAgentDeliveryRepository(repo)
	require.Len(t, emitted, 3, "ambiguous prefix, proven answer, exact terminal")
	for _, frame := range emitted {
		projectRound23Frame(t, sm, execution, repo, store, frame)
	}
	messages, err := repo.ListMessages(ctx, execution.SessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, round23Answer, messages[0].Content)
	require.Equal(t, []string{round23Answer}, deliveredText)
	settled, err := repo.GetAgentDeliverySubmission(ctx, round23Successor)
	require.NoError(t, err)
	require.Equal(t, models.DeliverySubmissionCompleted, settled.State)
	require.Eventually(t, func() bool {
		stream, err := store.GetStream(ctx, "stream")
		return err == nil && stream.Acknowledged == 3
	}, 2*time.Second, time.Millisecond)
}

func TestReviewRound23PromptEndSweepKeepsOriginalOwner(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	seedProjectionResumeOwner(t, repo)
	store := openRetentionLifecycleJournal(t, filepath.Join(t.TempDir(), "delivery.bbolt"))
	client := round21JournalClient(t, store)
	var cards []streams.AgentEvent
	sm := NewStreamManager(newTestLogger(), StreamCallbacks{OnAgentEvent: func(_ *AgentExecution, event streams.AgentEvent) {
		if event.Type == streams.EventTypeToolUpdate {
			cards = append(cards, event)
		}
	}}, nil, nil)
	t.Cleanup(sm.Wait)
	sm.setAgentDeliveryRepository(repo)

	prior := newRound23Execution("predecessor")
	prior.agentctl = client
	admitRound23Submission(t, repo, store, "predecessor")
	projectRound23Frame(t, sm, prior, repo, store, streams.AgentEvent{
		Type: streams.EventTypeComplete, DeliverySubmissionID: "predecessor", PromptGeneration: 1,
		PromptCounterEpoch: prior.CounterEpoch(), Data: map[string]any{"stop_reason": string(sdk.StopReasonEndTurn)},
	})
	completeRound23PredecessorSettlement(t, repo, 1)
	settled, err := repo.GetAgentDeliverySubmission(ctx, "predecessor")
	require.NoError(t, err)
	require.Equal(t, models.DeliverySubmissionCompleted, settled.State)
	require.Equal(t, "predecessor-turn", settled.TerminalTurnID)

	next := newRound23Execution(round23Successor)
	next.agentctl = client
	admitRound23Submission(t, repo, store, round23Successor)
	next.setActiveTool(activeTopLevelTool{ToolCallID: "read", Status: "in_progress"})
	projectRound23Frame(t, sm, next, repo, store, streams.AgentEvent{
		Type: streams.EventTypeToolUpdate, DeliverySubmissionID: "predecessor", PromptGeneration: 1,
		PromptCounterEpoch: prior.CounterEpoch(), ToolCallID: "read", ToolStatus: ompCancelledToolStatus,
	})
	require.Len(t, cards, 1)
	require.True(t, cards[0].StaleOMPPrompt)
	require.Equal(t, "predecessor-turn", cards[0].TurnID)
	require.Equal(t, round23Successor, next.deliverySubmissionIDSnapshot())
	require.NotNil(t, next.activeToolSnapshot())
	require.Eventually(t, func() bool {
		stream, err := store.GetStream(ctx, "stream")
		return err == nil && stream.Acknowledged == 2
	}, 2*time.Second, time.Millisecond)
}

func completeRound23PredecessorSettlement(t *testing.T, repo *tasksqlite.Repository, sequence int64) {
	t.Helper()
	ctx, now := t.Context(), time.Now().UTC()
	recorded, err := repo.RecordAgentDeliveryWorkflowOutcome(ctx, "task", &models.AgentDeliveryEffect{
		EffectKey: "workflow.on_turn_complete:predecessor-turn", EffectType: "workflow.on_turn_complete",
		State: models.DeliveryEffectCompleted, TaskID: "task", SessionID: "session", TurnID: "predecessor-turn",
		StreamID: "stream", Sequence: sequence, IncarnationID: "incarnation", HarnessGeneration: 2,
		SubmissionID: "predecessor", Outcome: models.DeliveryWorkflowOutcomeNotRequired, CreatedAt: now, CompletedAt: &now,
	})
	require.NoError(t, err)
	require.True(t, recorded)
	settled, err := repo.CompleteAgentDeliveryTerminalSettlement(ctx, fmt.Sprintf("agent_delivery.terminal:stream:%d", sequence), now)
	require.NoError(t, err)
	require.True(t, settled)
}

func newRound23Execution(id string) *AgentExecution {
	turnID := id + "-turn"
	e := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", AgentID: ompAgentID,
		DeliveryMode: DurableDeliveryV1, DeliveryStreamID: "stream", DeliveryIncarnationID: "incarnation", DeliveryHarnessGeneration: 2,
		promptGeneration: 1, promptTurnID: turnID, promptTurnIDs: map[uint64]string{1: turnID},
	}
	e.setDeliverySubmissionID(id)
	return e
}

func admitRound23Submission(t *testing.T, repo *tasksqlite.Repository, store *journal.Journal, id string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, repo.CreateTurn(ctx, &models.Turn{
		ID: id + "-turn", TaskSessionID: "session", TaskID: "task", StartedAt: time.Now().UTC(),
	}))
	_, err := repo.PrepareAgentDeliverySubmission(ctx, &models.AgentDeliverySubmission{
		ID: id, SessionID: "session", IncarnationID: "incarnation",
		HarnessGeneration: 2, OwnerGeneration: 2, State: models.DeliverySubmissionDispatching,
		PayloadHash: id, Payload: []byte(id),
	})
	require.NoError(t, err)
	_, err = store.PutSubmission(ctx, journal.Submission{ID: id, Hash: id, SessionID: "session",
		IncarnationID: "incarnation", HarnessGeneration: 2, StreamID: "stream", State: journal.SubmissionDispatching})
	require.NoError(t, err)
}

func projectRound23Frame(t *testing.T, sm *StreamManager, execution *AgentExecution, repo *tasksqlite.Repository,
	store *journal.Journal, frame streams.AgentEvent,
) {
	t.Helper()
	event := round23RecordFrame(t, store, frame)
	prepared, err := sm.prepareAgentEvent(t.Context(), execution, execution.agentctl, repo, event)
	require.NoError(t, err)
	require.NoError(t, sm.processPreparedAgentEvent(t.Context(), execution, execution.agentctl, repo, prepared, 0))
}

func round23RecordFrame(t *testing.T, store *journal.Journal, frame streams.AgentEvent) streams.AgentEvent {
	t.Helper()
	payload, err := json.Marshal(frame)
	require.NoError(t, err)
	record, err := store.Append(t.Context(), journal.Event{SessionID: "session", IncarnationID: "incarnation", HarnessGeneration: 2,
		StreamID: "stream", SubmissionID: frame.DeliverySubmissionID, Type: frame.Type,
		Terminal: frame.Type == streams.EventTypeComplete, Payload: payload})
	require.NoError(t, err)
	page, _, err := store.Replay(t.Context(), record.StreamID, record.Sequence-1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	frame = streams.AgentEvent{}
	require.NoError(t, json.Unmarshal(page[0].Payload, &frame))
	frame.DeliveryStreamID, frame.DeliveryIncarnationID = record.StreamID, record.IncarnationID
	frame.DeliverySequence, frame.DeliveryHarnessGeneration = record.Sequence, record.HarnessGeneration
	return frame
}

func round23SuccessorWireOutput(t *testing.T, epoch string) []streams.AgentEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	harness, peer := newRound23Wire(t, ctx, 0)
	first := startRound23WirePrompt(harness, ctx, "predecessor", "prior-epoch", 1)
	firstID := <-peer.prompts
	require.Error(t, harness.Cancel(ctx), "the script leaves A's waiter unacknowledged")
	require.Error(t, <-first)
	second := startRound23WirePrompt(harness, ctx, round23Successor, epoch, 1)
	secondID := <-peer.prompts
	require.NoError(t, peer.text("unproven prefix"))
	require.NoError(t, peer.reply(firstID, sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}))
	require.NoError(t, peer.text(round23Answer))
	require.NoError(t, peer.reply(secondID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}))
	require.NoError(t, <-second)
	require.NoError(t, harness.Close())
	var frames []streams.AgentEvent
	for event := range harness.Updates() {
		if event.Type == streams.EventTypeMessageChunk || event.Type == streams.EventTypeComplete {
			frames = append(frames, event)
		}
	}
	return frames
}

func newRound23Wire(t *testing.T, ctx context.Context, capacity int) (adapter.AgentAdapter, round23Peer) {
	t.Helper()
	harness, err := adapter.NewAdapter(agent.ProtocolACP, &adapter.Config{
		AgentID: ompAgentID, WorkDir: t.TempDir(), AgentBackgroundWorkEnabled: true,
		NotificationQueueCapacity: capacity,
	}, newTestLogger())
	require.NoError(t, err)
	peerIn, harnessOut := io.Pipe()
	harnessIn, peerOut := io.Pipe()
	t.Cleanup(func() {
		_ = harnessOut.Close()
		_ = peerOut.Close()
		_ = harness.Close()
	})
	peer := round23Peer{out: json.NewEncoder(peerOut), prompts: make(chan json.RawMessage, 2)}
	go peer.serve(peerIn)
	require.NoError(t, harness.Connect(harnessOut, harnessIn))
	require.NoError(t, harness.Initialize(ctx))
	nativeID, err := harness.NewSession(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, round23NativeID, nativeID)
	return harness, peer
}

func startRound23WirePrompt(harness adapter.AgentAdapter, ctx context.Context, id, epoch string, generation uint64) <-chan error {
	done := make(chan error, 1)
	go func() {
		owned := streams.WithPromptSubmissionID(ctx, id)
		done <- harness.Prompt(streams.WithPromptCounterEpoch(owned, epoch), id, nil, generation)
	}()
	return done
}

type round23Peer struct {
	out     *json.Encoder
	prompts chan json.RawMessage
}

func (p round23Peer) serve(in io.Reader) {
	decoder := json.NewDecoder(in)
	for {
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if decoder.Decode(&request) != nil {
			return
		}
		var result any
		switch request.Method {
		case sdk.AgentMethodInitialize:
			result = sdk.InitializeResponse{ProtocolVersion: sdk.ProtocolVersionNumber}
		case sdk.AgentMethodSessionNew:
			result = sdk.NewSessionResponse{SessionId: round23NativeID}
		case sdk.AgentMethodSessionPrompt:
			p.prompts <- request.ID
			continue
		default:
			continue // Cancellation notifications intentionally do not settle A.
		}
		if p.reply(request.ID, result) != nil {
			return
		}
	}
}

func (p round23Peer) reply(id json.RawMessage, result any) error {
	return p.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (p round23Peer) text(text string) error {
	return p.update(sdk.SessionUpdate{AgentMessageChunk: &sdk.SessionUpdateAgentMessageChunk{Content: sdk.TextBlock(text)}})
}

func (p round23Peer) update(update sdk.SessionUpdate) error {
	return p.out.Encode(map[string]any{"jsonrpc": "2.0", "method": sdk.ClientMethodSessionUpdate, "params": sdk.SessionNotification{
		SessionId: round23NativeID, Update: update,
	}})
}
