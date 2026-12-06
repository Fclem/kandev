package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview29RetiredCallWithoutFirstRunningEvidenceMustNotPublishAsCurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		first := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		wire.update(t, ompToolCall("launch-only", map[string]any{"command": "sleep 3", "async": true}))
		round28Task(t, wire, "retired-task", "old-provisional")
		cancelled := startOMPWireCancel(a)
		wire.read(t, sdk.AgentMethodSessionCancel)
		wire.replyWithStopReason(t, id, sdk.StopReasonCancelled)
		require.NoError(t, awaitOMPWireResult(t, cancelled))
		require.ErrorIs(t, awaitOMPWireResult(t, first), streams.ErrPromptCancellationTerminalPending)
		round28Bind(t, a, wire, "native-2")
		round28Bind(t, a, wire, "native-1")
		retired := round27OffersByCall(a)["retired-task"]
		require.True(t, retired.ScopeRetirement)
		drainEvents(a)

		next := startOMPPrompt(a, 2)
		id = wire.read(t, sdk.AgentMethodSessionPrompt)
		wire.update(t, ompToolUpdate("launch-only", sdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", "unseen-job", "bash", "late output", nil)))
		wire.update(t, ompToolUpdate("retired-task", sdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", "old-registered", "task", "", nil)))
		wire.launch(t, "current-bash")
		wire.update(t, round24Read("current-read"))
		wire.update(t, ompToolUpdate("current-read", sdk.ToolCallStatusCompleted, nil))
		round28Task(t, wire, "current-task", "new-provisional")
		wire.update(t, ompToolUpdate("current-task", sdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", "new-registered", "task", "", nil)))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, next))

		events := drainEvents(a)
		assert.Zero(t, toolUpdatesFor(events, "launch-only"), "unbound terminal must not prove successor foreground activity")
		assert.Zero(t, toolUpdatesFor(events, "retired-task"))
		assert.Equal(t, 2, toolUpdatesFor(events, "current-bash"))
		assert.Equal(t, 2, toolUpdatesFor(events, "current-read"))
		assert.Equal(t, 3, toolUpdatesFor(events, "current-task"))
		offers := round27OffersByCall(a)
		assert.Len(t, offers, 3)
		assert.NotContains(t, offers, "launch-only")
		assert.Equal(t, retired, offers["retired-task"])
		assert.Equal(t, streams.RunStateRunning, offers["current-bash"].State)
		assert.Equal(t, streams.RunStateCompleted, offers["current-task"].State)
	})
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview29ForeignRestoreLosesReplayUIWhenCurrentPromptStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		restore := startRound24Restore(t.Context(), a, "native-2")
		loadID := wire.read(t, sdk.AgentMethodSessionLoad)
		prompt := startOMPPrompt(a, 1)
		promptID := wire.read(t, sdk.AgentMethodSessionPrompt)
		sendRound24ReplayUI(t, wire, "native-1", "live-a")
		sendRound24ReplayUI(t, wire, "native-2", "replay-b")
		wire.reply(t, promptID)
		require.NoError(t, awaitOMPWireResult(t, prompt))
		events := drainEvents(a)
		for _, event := range events {
			assert.NotEqual(t, "native-2", event.SessionID, "only the committed binding may publish B's replay UI")
		}
		wire.replyResult(t, loadID, sdk.LoadSessionResponse{})
		require.NoError(t, awaitOMPWireResult(t, restore))

		var plans, commands []string
		for _, event := range append(events, drainEvents(a)...) {
			for _, entry := range event.PlanEntries {
				plans = append(plans, event.SessionID+":"+entry.Description)
			}
			for _, command := range event.AvailableCommands {
				commands = append(commands, event.SessionID+":"+command.Name)
			}
		}
		assert.Equal(t, []string{"native-1:live-a", "native-2:replay-b"}, plans)
		assert.Equal(t, []string{"native-1:live-a", "native-2:replay-b"}, commands)
	})
}
