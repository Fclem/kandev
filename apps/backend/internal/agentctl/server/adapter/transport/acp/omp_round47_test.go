package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.4, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview47LoadReplayFencesUnqualifiedNewTaskAlias(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		round46TaskTerminalFirst(t, wire)
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, prompt))
		running := round46OnlyOffer(t, a)
		require.Equal(t, streams.RunStateRunning, running.State)

		restore := startRound24Restore(t.Context(), a, "native-1")
		loadID := wire.read(t, sdk.AgentMethodSessionLoad)
		round46StartTask(t, wire, map[string]any{"agent": "explore", "task": "replayed launch"})
		wire.replyResult(t, loadID, sdk.LoadSessionResponse{})
		require.NoError(t, awaitOMPWireResult(t, restore))
		require.Equal(t, running, round46OnlyOffer(t, a), "replay cannot change the bound workload")

		round46TaskUpdate(t, wire, sdk.ToolCallStatusInProgress, "running", round46Registered, nil)
		synctest.Wait()
		require.Equal(t, running, round46OnlyOffer(t, a), "an unqualified alias cannot consume the held terminal")
		round46TaskUpdate(t, wire, sdk.ToolCallStatusCompleted, "completed", round46Registered, map[string]any{"exitCode": 17})
		synctest.Wait()
		require.Equal(t, running, round46OnlyOffer(t, a), "running evidence must not adopt the unqualified alias")

		round46TaskUpdate(t, wire, sdk.ToolCallStatusFailed, "failed", round46Provisional, map[string]any{"exitCode": 91})
		synctest.Wait()
		settled := round46OnlyOffer(t, a)
		require.Equal(t, running.WorkID, settled.WorkID)
		require.Equal(t, streams.RunStateFailed, settled.State)
		require.NotNil(t, settled.ExitCode)
		require.Equal(t, 91, *settled.ExitCode)
		require.NotNil(t, settled.FinishedAt)

		a.ReapInspection()
		reaped := round46OnlyOffer(t, a)
		require.Greater(t, reaped.Revision, settled.Revision)
		settled.Revision = reaped.Revision
		settled.ScopeRetirement = true
		require.Equal(t, settled, reaped, "reap must preserve the exact bound terminal")
	})
}
