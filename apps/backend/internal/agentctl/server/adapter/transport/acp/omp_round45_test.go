package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3 AC-AGENTS-BACKGROUND-WORK-012.4
func TestRound45OMPTerminalDuplicateBeforeBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		const call = "terminal-first"
		const job = "bg_1"
		const firstOutput = "first terminal output"
		wire.update(t, ompToolCall(call, map[string]any{"command": "sleep 3", "async": true}))
		wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", job, "bash", firstOutput, nil)))
		synctest.Wait()
		require.Equal(t, 2, toolUpdatesFor(drainEvents(a), call), "the initial terminal frame must reach the card")
		require.Empty(t, a.InspectionOffers(), "terminal evidence alone cannot create a workload")

		wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusFailed,
			ompAsyncOutput("failed", job, "bash", "later failure output", nil)))
		synctest.Wait()
		assert.Zero(t, toolUpdatesFor(drainEvents(a), call), "the duplicate terminal must not reach the closed card")
		require.Empty(t, a.InspectionOffers(), "the duplicate terminal cannot create a workload either")

		wire.update(t, ompToolUpdate(call, sdk.ToolCallStatusInProgress,
			ompAsyncOutput("running", job, "bash", "binding progress", nil)))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, prompt))

		offers := a.InspectionOffers()
		require.Len(t, offers, 1)
		assert.Equal(t, streams.RunStateCompleted, offers[0].State)
		assert.Equal(t, firstOutput, offers[0].Output)
		assert.Zero(t, toolUpdatesFor(drainEvents(a), call), "late binding must not reach the closed card")
	})
}
