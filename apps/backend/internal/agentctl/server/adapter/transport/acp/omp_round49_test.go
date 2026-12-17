package acp

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.4
func TestReview49SaturationDoesNotDiscardFreshTaskTerminal(t *testing.T) {
	for _, count := range []int{512, 513} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			h := newOMPHarness(t)
			h.openPrompt()
			review48HoldOtherTerminals(h, 0, count)

			h.toolCall(round46TaskCall, nil)
			h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("running", round46Provisional, "task", "", nil))
			requireOMPStates(t, h.emitted, streams.RunStateRunning)
			h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("completed", round46Registered, "task", "", map[string]any{"exitCode": float64(23)}))
			requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
			require.Equal(t, h.emitted[0].WorkID, h.emitted[1].WorkID)
			require.NotNil(t, h.emitted[1].ExitCode)
			require.Equal(t, 23, *h.emitted[1].ExitCode)
		})
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.4
func TestReview49SaturationRetainsFreshTerminalFirst(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	review48HoldOtherTerminals(h, 0, 513)

	h.toolCall(round46TaskCall, nil)
	h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("completed", round46Registered, "task", "", map[string]any{"exitCode": float64(23)}))
	h.update(round46TaskCall, ompStatusError, ompAsyncOutput("failed", round46Registered, "task", "", map[string]any{"exitCode": float64(91)}))
	require.Empty(t, h.emitted, "terminal-first evidence alone cannot create a row")

	h.update(round46TaskCall, ompStatusDone, ompAsyncOutput("running", round46Provisional, "task", "", nil))
	requireOMPStates(t, h.emitted, streams.RunStateRunning)
	h.update(round46TaskCall, ompStatusError, ompAsyncOutput("failed", round46Registered, "task", "", map[string]any{"exitCode": float64(91)}))
	requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
	require.Equal(t, h.emitted[0].WorkID, h.emitted[1].WorkID)
	require.NotNil(t, h.emitted[1].ExitCode)
	require.Equal(t, 23, *h.emitted[1].ExitCode)
}
