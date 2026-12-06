package acp

import (
	"encoding/json"
	"strconv"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.1, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview28ReturningToHandleWithOpenPromptCannotBindRetiredLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		first := startOMPPrompt(a, 1)
		firstID := wire.read(t, sdk.AgentMethodSessionPrompt)
		round28Bind(t, a, wire, "native-2")

		back := startRound24Restore(t.Context(), a, "native-1")
		synctest.Wait()
		select {
		case req := <-wire.in:
			require.Equal(t, sdk.AgentMethodSessionLoad, req.Method)
			wire.replyResult(t, req.ID, sdk.LoadSessionResponse{})
			assert.ErrorIs(t, awaitOMPWireResult(t, back), errRestoreAfterUnobservedPrompt)
			wire.launch(t, "late-new-looking-A")
			synctest.Wait()
			assert.Empty(t, a.InspectionOffers(), "retired A launched work into rebound A")
			wire.reply(t, firstID)
			_ = awaitOMPWireResult(t, first)
			return
		default:
			require.ErrorIs(t, awaitOMPWireResult(t, back), errRestoreAfterUnobservedPrompt)
			wire.launch(t, "late-new-looking-A")
			synctest.Wait()
			require.Empty(t, a.InspectionOffers())
		}
		wire.reply(t, firstID)
		_ = awaitOMPWireResult(t, first)
		require.ErrorIs(t, awaitOMPWireResult(t, startRound24Restore(t.Context(), a, "native-1")), errRestoreAfterUnobservedPrompt)
	})
}

func round28Bind(t *testing.T, a *Adapter, wire ompPromptWire, id string) {
	t.Helper()
	restore := startRound24Restore(t.Context(), a, id)
	wire.replyResult(t, wire.read(t, sdk.AgentMethodSessionLoad), sdk.LoadSessionResponse{})
	require.NoError(t, awaitOMPWireResult(t, restore))
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview28DuplicateReplyCannotLendWatermark(t *testing.T) {
	t.Setenv("KANDEV_ACP_NOTIF_QUEUE", strconv.Itoa(acpNotifQueueMin))
	for _, first := range []string{"wrong-version", "invalid-result", "empty-result", "wrong-version-numeric-alias"} {
		for _, cancel := range []bool{false, true} {
			name := first + "/prompt"
			if cancel {
				name = first + "/cancel"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { testRound28DuplicateReply(t, first, cancel) })
			})
		}
	}
}

func testRound28DuplicateReply(t *testing.T, first string, cancel bool) {
	t.Helper()
	a, wire := newOMPPromptWire(t)
	prompt := startOMPPrompt(a, 1)
	id := wire.read(t, sdk.AgentMethodSessionPrompt)
	parkOMPPromptForwarding(t, a, wire)
	fillRound28ReplyBacklog(t, a, wire)
	var cancelled <-chan error
	stop := sdk.StopReasonEndTurn
	if cancel {
		cancelled = startOMPWireCancel(a)
		wire.read(t, sdk.AgentMethodSessionCancel)
		stop = sdk.StopReasonCancelled
	}
	round28WriteDuplicate(t, wire, id, first, stop)
	synctest.Wait()
	drained := drainOMPWireEvents(a)
	if cancel {
		assert.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
		assert.ErrorIs(t, awaitOMPWireResult(t, prompt), errPromptAbandonedAfterCancel)
	} else {
		assert.Error(t, awaitOMPWireResult(t, prompt), "invalid first reply completed using the duplicate's proof")
	}
	_, release, err := a.ClaimNativeRestore(t.Context(), "native-1")
	if release != nil {
		release()
	}
	assert.ErrorIs(t, err, errRestoreAfterUnobservedPrompt)

	// A duplicate of a consumed invalid response is not a qualified late
	// response. It may not establish origin for the successor's answer.
	successor := startOMPPrompt(a, 2)
	successorID := wire.read(t, sdk.AgentMethodSessionPrompt)
	sendRound23Text(t, wire, "unproven successor output")
	wire.reply(t, successorID)
	assert.ErrorIs(t, awaitOMPWireResult(t, successor), errOMPUnprovenOutput)
	require.NoError(t, a.Close())
	for _, event := range <-drained {
		assert.NotEqual(t, streams.EventTypeComplete, event.Type)
	}
}

func fillRound28ReplyBacklog(t *testing.T, a *Adapter, wire ompPromptWire) {
	t.Helper()
	sdkCapacity := acpNotifQueueCapacity(a.cfg.NotificationQueueCapacity)
	// Feed batches so the SDK can move each one into the adapter FIFO.
	for i := range cap(a.notifQueue) {
		wire.update(t, ompPromptMessage())
		if (i+1)%sdkCapacity == 0 {
			synctest.Wait()
		}
	}
	synctest.Wait()
	require.Len(t, a.notifQueue, cap(a.notifQueue))
	wire.update(t, ompPromptMessage()) // SDK handler blocks on the full adapter FIFO.
	synctest.Wait()
	for range sdkCapacity - 1 {
		wire.update(t, ompPromptMessage())
	}
	// Leave exactly one SDK queue slot for the notification between replies.
}

func round28WriteDuplicate(t *testing.T, wire ompPromptWire, id json.RawMessage, first string, stop sdk.StopReason) {
	t.Helper()
	var result any = sdk.PromptResponse{StopReason: stop}
	version, firstID := "2.0", id
	switch first {
	case "wrong-version":
		version = "1.0"
	case "wrong-version-numeric-alias":
		version, firstID = "1.0", json.RawMessage(string(id)+".0")
	case "invalid-result":
		result = map[string]any{"stopReason": 42}
	case "empty-result":
		result = map[string]any{}
	}
	require.NoError(t, wire.out.Encode(map[string]any{"jsonrpc": version, "id": firstID, "result": result}))
	wire.update(t, ompPromptMessage()) // A different notification watermark for the duplicate.
	wire.replyWithStopReason(t, id, stop)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview28RetiredHandleCannotConsumeSuccessorCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		first := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		wire.update(t, ompToolCall("shared", map[string]any{"command": "old command"}))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, first))
		round28Bind(t, a, wire, "native-2")
		drainEvents(a)

		next := startOMPPrompt(a, 2)
		id = wire.read(t, sdk.AgentMethodSessionPrompt)
		start := ompToolCall("shared", map[string]any{"command": "successor command"})
		start.SessionId = "native-2"
		wire.update(t, start)
		wire.update(t, ompToolUpdate("shared", sdk.ToolCallStatusFailed, nil))
		real := ompToolUpdate("shared", sdk.ToolCallStatusCompleted, nil)
		real.SessionId = "native-2"
		wire.update(t, real)
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, next))
		var tools []AgentEvent
		for _, event := range drainEvents(a) {
			if event.ToolCallID == "shared" {
				tools = append(tools, event)
			}
		}
		assert.Len(t, tools, 2, "retired A must not publish a terminal for B's raw ID")
		require.NotEmpty(t, tools)
		last := tools[len(tools)-1]
		assert.Equal(t, "native-2", last.SessionID)
		require.NotNil(t, last.NormalizedPayload, "B's own terminal must still normalize its original card")
	})
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview28ReboundRetiredTaskRekeyStaysOffForeground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		first := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		round28Task(t, wire, "retired", "provisional-old")
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, first))
		round28Bind(t, a, wire, "native-2")
		round28Bind(t, a, wire, "native-1")
		retired := round27OffersByCall(a)["retired"]
		require.True(t, retired.ScopeRetirement)
		drainEvents(a)

		next := startOMPPrompt(a, 2)
		id = wire.read(t, sdk.AgentMethodSessionPrompt)
		wire.update(t, ompToolUpdate("retired", sdk.ToolCallStatusInProgress, ompAsyncOutput("running", "provisional-old", "task", "", nil)))
		wire.update(t, ompToolUpdate("retired", sdk.ToolCallStatusCompleted, ompAsyncOutput("completed", "registered-old", "task", "", nil)))
		round28Task(t, wire, "current", "provisional-new")
		wire.update(t, ompToolUpdate("current", sdk.ToolCallStatusCompleted, ompAsyncOutput("completed", "registered-new", "task", "", nil)))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, next))
		events := drainEvents(a)
		assert.Zero(t, toolUpdatesFor(events, "retired"), "both known and unknown retired aliases are inspection-only")
		assert.Equal(t, 3, toolUpdatesFor(events, "current"))
		offers := round27OffersByCall(a)
		assert.Len(t, offers, 2)
		assert.Equal(t, retired, offers["retired"], "retired job must not be rekeyed or settled")
		assert.Equal(t, streams.RunStateCompleted, offers["current"].State)
	})
}

func round28Task(t *testing.T, wire ompPromptWire, call, provisional string) {
	t.Helper()
	wire.update(t, ompToolCall(call, map[string]any{"tasks": []any{map[string]any{"agent": "explore", "task": "read"}}}))
	wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusInProgress, ompAsyncOutput("running", provisional, "task", "", nil)))
}
