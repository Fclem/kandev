package acp

import (
	"fmt"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

const review48JobID = "bg-a"

// @covers AC-AGENTS-BACKGROUND-WORK-012.3
func TestReview48QualifiedLateAliasRemainsJobOnlyAfterCallReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		round46StartTask(t, wire, map[string]any{"agent": "explore", "task": "first launch"})
		round46TaskUpdate(t, wire, sdk.ToolCallStatusCompleted, "running", round46Provisional, nil)
		round46TaskUpdate(t, wire, sdk.ToolCallStatusCompleted, "completed", round46Provisional, map[string]any{"exitCode": 17})
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, first))
		settled := round46OnlyOffer(t, a)
		require.Equal(t, streams.RunStateCompleted, settled.State)
		require.NotNil(t, settled.ExitCode)
		require.Equal(t, 17, *settled.ExitCode)
		require.Equal(t, 2, toolUpdatesFor(drainEvents(a), round46TaskCall))

		round46TaskUpdate(t, wire, sdk.ToolCallStatusInProgress, "running", round46Registered, nil)
		synctest.Wait()
		require.Equal(t, settled, round46OnlyOffer(t, a), "qualification is routing-only")
		require.Zero(t, toolUpdatesFor(drainEvents(a), round46TaskCall))

		second := startOMPPrompt(a, 2)
		id = wire.read(t, sdk.AgentMethodSessionPrompt)
		round46StartTask(t, wire, map[string]any{"agent": "explore", "task": "replacement launch"})
		synctest.Wait()
		require.Equal(t, 1, toolUpdatesFor(drainEvents(a), round46TaskCall), "B's launch reaches the foreground")
		round46TaskUpdate(t, wire, sdk.ToolCallStatusFailed, "failed", round46Registered, map[string]any{"exitCode": 91})
		synctest.Wait()
		require.Zero(t, toolUpdatesFor(drainEvents(a), round46TaskCall), "A's late alias must not become B's tool evidence")
		require.Equal(t, settled, round46OnlyOffer(t, a))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, second))

		a.ReapInspection()
		reaped := round46OnlyOffer(t, a)
		require.Greater(t, reaped.Revision, settled.Revision)
		settled.Revision = reaped.Revision
		settled.ScopeRetirement = true
		require.Equal(t, settled, reaped)
	})
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.4
func TestReview48OverflowDoesNotReholdConflictingTerminal(t *testing.T) {
	const target = "target"
	for name, earlier := range map[string]int{"exact lost evidence": 0, "lost evidence saturated": ompHeldTerminalCap} {
		t.Run(name, func(t *testing.T) {
			h := newOMPHarness(t)
			h.openPrompt()
			review48HoldOtherTerminals(h, 0, earlier)
			h.toolCall(target, nil)
			h.update(target, ompStatusDone, ompAsyncOutput("completed", review48JobID, "bash", "first", nil))
			review48HoldOtherTerminals(h, earlier, ompHeldTerminalCap)
			h.update(target, ompStatusError, ompAsyncOutput("failed", review48JobID, "bash", "conflict", nil))
			require.Empty(t, h.emitted, "a terminal alone cannot create a row")

			h.update(target, ompStatusDone, ompAsyncOutput("running", review48JobID, "bash", "", nil))
			requireOMPStates(t, h.emitted, streams.RunStateRunning)
			h.closePrompt()
			h.clock.advance(ompJobPromptGrace)
			h.drain()
			requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown)

			h.update(target, ompStatusDone, ompAsyncOutput("completed", review48JobID, "bash", "post-bind result", map[string]any{"exitCode": float64(23)}))
			requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown, streams.RunStateCompleted)
			settled := h.emitted[2]
			require.Equal(t, h.emitted[0].WorkID, settled.WorkID)
			require.Equal(t, "post-bind result", settled.Output)
			require.NotNil(t, settled.ExitCode)
			require.Equal(t, 23, *settled.ExitCode)
		})
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.4
func TestReview48OverflowDoesNotSettleTaskOnAliasAdoption(t *testing.T) {
	for name, earlier := range map[string]int{"exact lost evidence": 0, "lost evidence saturated": ompHeldTerminalCap} {
		t.Run(name, func(t *testing.T) {
			h := newOMPHarness(t)
			h.openPrompt()
			review48HoldOtherTerminals(h, 0, earlier)
			h.toolCall(round46TaskCall, nil)
			h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("completed", round46Registered, "task", "", map[string]any{"exitCode": float64(17)}))
			review48HoldOtherTerminals(h, earlier, ompHeldTerminalCap)
			h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("running", round46Provisional, "task", "", nil))
			h.update(round46TaskCall, ompStatusError, ompAsyncOutput("failed", round46Registered, "task", "", map[string]any{"exitCode": float64(91)}))
			requireOMPStates(t, h.emitted, streams.RunStateRunning)

			h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("completed", round46Registered, "task", "", map[string]any{"exitCode": float64(23)}))
			requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
			settled := h.emitted[1]
			require.Equal(t, h.emitted[0].WorkID, settled.WorkID)
			require.NotNil(t, settled.ExitCode)
			require.Equal(t, 23, *settled.ExitCode)
		})
	}
}

func review48HoldOtherTerminals(h *ompHarness, start, count int) {
	for i := start; i < start+count; i++ {
		callID := fmt.Sprintf("other-%d", i)
		h.toolCall(callID, nil)
		h.update(callID, ompStatusDone, ompAsyncOutput("completed", review48JobID, "bash", "", nil))
	}
}
