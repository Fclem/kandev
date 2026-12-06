package lifecycle

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

func TestRound21LivePredecessorCancellationCannotClaimNewExecutionCounter(t *testing.T) {
	for _, tc := range []struct {
		generation uint64
		reattach   bool
	}{{0, false}, {1, false}, {2, false}, {2, true}} {
		for _, predecessorFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("generation=%d/reattach=%t/predecessor-first=%t", tc.generation, tc.reattach, predecessorFirst), func(t *testing.T) {
				assertRound21StreamOwners(t, tc.generation, tc.reattach, predecessorFirst)
			})
		}
	}
}

func assertRound21StreamOwners(t *testing.T, generation uint64, reattach, predecessorFirst bool) {
	t.Helper()
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	seedProjectionResumeOwner(t, repo)
	execution := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", AgentID: ompAgentID,
		DeliveryMode: DurableDeliveryV1, DeliveryStreamID: "stream", DeliveryIncarnationID: "incarnation", DeliveryHarnessGeneration: 2,
		promptGeneration: 2, promptTurnID: "successor-turn", promptTurnIDs: map[uint64]string{1: "prior-turn", 2: "successor-turn"},
	}
	execution.setDeliverySubmissionID("successor")
	store := openRetentionLifecycleJournal(t, filepath.Join(t.TempDir(), "delivery.bbolt"))
	client := round21JournalClient(t, store)
	execution.agentctl = client
	for _, id := range []string{"predecessor", "successor"} {
		_, err := repo.PrepareAgentDeliverySubmission(ctx, &models.AgentDeliverySubmission{
			ID: id, SessionID: execution.SessionID, IncarnationID: execution.DeliveryIncarnationID,
			HarnessGeneration: 2, OwnerGeneration: 2, State: models.DeliverySubmissionDispatching,
			PayloadHash: id, Payload: []byte(id),
		})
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
	predecessorEpoch := execution.CounterEpoch()
	if reattach {
		predecessorEpoch = (&AgentExecution{}).CounterEpoch()
	}
	var sequence uint64
	apply := func(id string, gen uint64, eventType string) preparedAgentEvent {
		event := agentctl.AgentEvent{Type: eventType, PromptGeneration: gen, DeliverySubmissionID: id,
			DeliveryStreamID: "stream", DeliveryIncarnationID: "incarnation", DeliveryHarnessGeneration: 2}
		event.PromptCounterEpoch = execution.CounterEpoch()
		if id == "predecessor" {
			event.ToolStatus = "cancelled"
			event.Data = map[string]any{"stop_reason": "cancelled"}
			event.PromptCounterEpoch = predecessorEpoch
		}
		payload, err := json.Marshal(event)
		require.NoError(t, err)
		record, err := store.Append(ctx, journal.Event{SessionID: "session", IncarnationID: "incarnation", HarnessGeneration: 2,
			StreamID: "stream", SubmissionID: id, Type: eventType, Terminal: eventType == streams.EventTypeComplete, Payload: payload})
		require.NoError(t, err)
		sequence, event.DeliverySequence = record.Sequence, record.Sequence
		prepared, err := sm.prepareAgentEvent(ctx, execution, client, repo, event)
		require.NoError(t, err)
		require.Equal(t, "successor", execution.deliverySubmissionIDSnapshot(), eventType)
		require.NoError(t, sm.processPreparedAgentEvent(ctx, execution, client, repo, prepared, 0))
		return prepared
	}
	if !predecessorFirst {
		apply("successor", 2, streams.EventTypeTurnStarted)
	}
	start := apply("predecessor", generation, streams.EventTypeTurnStarted)
	require.True(t, start.skipCallback)
	card := apply("predecessor", generation, streams.EventTypeToolUpdate)
	require.True(t, card.event.StaleOMPPrompt)
	terminal := apply("predecessor", generation, streams.EventTypeComplete)
	assertRound21PredecessorProjection(t, repo, store, terminal, generation, sequence)
	if predecessorFirst {
		apply("successor", 2, streams.EventTypeTurnStarted)
	}
	current := apply("successor", 2, streams.EventTypeComplete)
	require.False(t, current.staleTerminal)
	require.Equal(t, "successor", callbacks[len(callbacks)-1].DeliverySubmissionID)
}

func assertRound21PredecessorProjection(t *testing.T, repo *tasksqlite.Repository, store *journal.Journal, terminal preparedAgentEvent, generation, sequence uint64) {
	t.Helper()
	ctx := t.Context()
	var projected agentctl.AgentEvent
	require.NoError(t, json.Unmarshal(terminal.durableEvent.Payload, &projected))
	wantTurn := ""
	if generation == 1 {
		wantTurn = "prior-turn"
	}
	require.Equal(t, wantTurn, projected.TurnID, "only A's proven turn may be projected")
	require.True(t, terminal.staleTerminal)
	cursor, err := repo.GetAgentDeliveryCursor(ctx, "stream")
	require.NoError(t, err)
	require.EqualValues(t, sequence, cursor.ProjectedSequence)
	winner, err := repo.GetAgentDeliverySubmission(ctx, "predecessor")
	require.NoError(t, err)
	require.Equal(t, models.DeliverySubmissionCancelled, winner.State)
	successor, err := repo.GetAgentDeliverySubmission(ctx, "successor")
	require.NoError(t, err)
	require.Equal(t, models.DeliverySubmissionDispatching, successor.State)
	require.Eventually(t, func() bool {
		stream, err := store.GetStream(ctx, "stream")
		return err == nil && stream.Acknowledged == sequence
	}, 2*time.Second, time.Millisecond, "projected predecessor terminal was not ACKed")
}

func round21JournalClient(t *testing.T, store *journal.Journal) *agentctl.Client {
	t.Helper()
	return ackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/delivery":
			status, err := store.RecoveryDescriptor(r.Context(), "session", "incarnation", 2, "stream")
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(status)
		case "/api/v1/agent/delivery/stream/ack":
			var request struct {
				StreamID string `json:"stream_id"`
				Sequence uint64 `json:"sequence"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := store.Acknowledge(r.Context(), request.StreamID, request.Sequence); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
}
