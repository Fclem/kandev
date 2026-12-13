package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3
func TestRound44OMPTerminalFirstDoesNotForwardLaterJobFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		const call = "terminal-first"
		const job = "bg_1"
		wire.update(t, ompToolCall(call, map[string]any{"command": "sleep 3", "async": true}))
		wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", job, "bash", "early terminal output", nil)))
		synctest.Wait()
		require.Equal(t, 2, toolUpdatesFor(drainEvents(a), call), "the initial terminal frame must reach the card")
		require.Empty(t, a.InspectionOffers(), "terminal evidence alone cannot create a workload")

		wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusInProgress,
			ompAsyncOutput("running", job, "bash", "binding progress", nil)))
		wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", job, "bash", "late duplicate output", nil)))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, prompt))

		offers := a.InspectionOffers()
		require.Len(t, offers, 1)
		require.Equal(t, streams.RunStateCompleted, offers[0].State)
		require.Equal(t, "early terminal output", offers[0].Output)
		require.Zero(t, toolUpdatesFor(drainEvents(a), call), "job frames must not become foreground tool activity")
	})
}
