package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

const (
	round46TaskCall    = "task-call"
	round46Registered  = "registered"
	round46Provisional = "provisional"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.4
func TestReview46RegisteredTaskAliasConsumesEarlierTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		a.capabilities.LoadSession = true
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		round46TaskTerminalFirst(t, wire)
		synctest.Wait()
		running := round46OnlyOffer(t, a)
		require.Equal(t, streams.RunStateRunning, running.State, "a different alias must not consume the held terminal")
		a.InspectionCommitted(running.WorkID, running.Revision)

		round46TaskUpdate(t, wire, sdk.ToolCallStatusInProgress, "running", round46Registered, nil)
		synctest.Wait()
		settled := round46OnlyOffer(t, a)
		require.Equal(t, running.WorkID, settled.WorkID)
		require.Equal(t, streams.RunStateCompleted, settled.State)
		require.NotNil(t, settled.ExitCode)
		require.Equal(t, 17, *settled.ExitCode)
		require.NotNil(t, settled.FinishedAt)
		require.Empty(t, settled.Output, "task inspection has no output capability")

		conflict := ompAsyncOutput("failed", round46Registered, "task", "later failure", map[string]any{"exitCode": 91})
		wire.update(t, ompToolUpdate(round46TaskCall, sdk.ToolCallStatusFailed, conflict))
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, prompt))
		require.Equal(t, settled, round46OnlyOffer(t, a))

		restore := startRound24Restore(t.Context(), a, "native-1")
		loadID := wire.read(t, sdk.AgentMethodSessionLoad)
		wire.update(t, ompToolUpdate(round46TaskCall, sdk.ToolCallStatusFailed, conflict))
		wire.replyResult(t, loadID, sdk.LoadSessionResponse{})
		require.NoError(t, awaitOMPWireResult(t, restore))
		require.Equal(t, settled, round46OnlyOffer(t, a), "load replay cannot replace the first result")

		a.ReapInspection()
		reaped := round46OnlyOffer(t, a)
		require.Greater(t, reaped.Revision, settled.Revision)
		settled.Revision = reaped.Revision
		settled.ScopeRetirement = true
		require.Equal(t, settled, reaped, "reap must reproject the exact completed outcome")
	})
}

func TestReview46UnqualifiedTaskAliasCannotConsumeEarlierTerminal(t *testing.T) {
	for _, name := range []string{"reused call", "retired native scope"} {
		t.Run(name, func(t *testing.T) {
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

				if name == "reused call" {
					round46StartTask(t, wire, map[string]any{"agent": "explore", "task": "read again"})
				} else {
					round28Bind(t, a, wire, "native-2")
				}
				round46TaskUpdate(t, wire, sdk.ToolCallStatusInProgress, "running", round46Registered, nil)
				round46TaskUpdate(t, wire, sdk.ToolCallStatusFailed, "failed", round46Registered, nil)
				synctest.Wait()
				if name == "retired native scope" {
					require.Equal(t, streams.RunStateUnknown, round46OnlyOffer(t, a).State)
				} else {
					require.Equal(t, running, round46OnlyOffer(t, a))
				}
				a.ReapInspection()
				reaped := round46OnlyOffer(t, a)
				require.Equal(t, running.WorkID, reaped.WorkID)
				require.Equal(t, streams.RunStateEnded, reaped.State)
				require.Nil(t, reaped.ExitCode)
			})
		})
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.3
func TestReview46DuplicateFailedDetachedTaskDoesNotForwardAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		round46StartTask(t, wire, map[string]any{"agent": "explore", "task": "read"})
		failed := ompToolUpdate(round46TaskCall, sdk.ToolCallStatusFailed,
			ompAsyncOutput("failed", round46Registered, "task", "detached child failed", map[string]any{
				"results": []any{}, "exitCode": 17,
			}))
		wire.update(t, failed)
		synctest.Wait()
		require.Equal(t, 2, toolUpdatesFor(drainEvents(a), round46TaskCall))
		require.Empty(t, a.InspectionOffers())

		wire.update(t, failed)
		synctest.Wait()
		assert.Zero(t, toolUpdatesFor(drainEvents(a), round46TaskCall), "an exact detached failure repeat is not an inline result")
		require.Empty(t, a.InspectionOffers())

		round46TaskUpdate(t, wire, sdk.ToolCallStatusInProgress, "running", round46Registered, nil)
		round46TaskUpdate(t, wire, sdk.ToolCallStatusCompleted, "completed", round46Registered, map[string]any{"exitCode": 91})
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, prompt))
		settled := round46OnlyOffer(t, a)
		require.Equal(t, streams.RunStateFailed, settled.State)
		require.NotNil(t, settled.ExitCode)
		require.Equal(t, 17, *settled.ExitCode)
		require.Zero(t, toolUpdatesFor(drainEvents(a), round46TaskCall))
	})
}

func TestReview46ZeroRegistrationMixedTaskForwardsItsInlineResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		prompt := startOMPPrompt(a, 1)
		id := wire.read(t, sdk.AgentMethodSessionPrompt)
		round46StartTask(t, wire,
			map[string]any{"agent": "detached", "task": "read"},
			map[string]any{"agent": "blocking", "task": "summarize"},
		)
		round46TaskUpdate(t, wire, sdk.ToolCallStatusFailed, "failed", round46Registered, map[string]any{"results": []any{}})
		synctest.Wait()
		require.Equal(t, 2, toolUpdatesFor(drainEvents(a), round46TaskCall))

		const text = "blocking child result"
		inline := ompToolUpdate(round46TaskCall, sdk.ToolCallStatusCompleted,
			ompAsyncOutput("failed", round46Registered, "task", text, map[string]any{"results": []any{
				map[string]any{"id": "inline-child", "agent": "blocking", "exitCode": 0, "output": text, "durationMs": 1},
			}}))
		inline.Update.ToolCallUpdate.Content = []sdk.ToolCallContent{{Content: &sdk.ToolCallContentContent{
			Type: "content", Content: sdk.TextBlock(text),
		}}}
		wire.update(t, inline)
		synctest.Wait()
		events := drainEvents(a)
		require.Equal(t, 1, toolUpdatesFor(events, round46TaskCall), "the true inline result must reach the closed card")
		for _, event := range events {
			if event.ToolCallID == round46TaskCall {
				require.Len(t, event.ToolCallContents, 1)
				require.NotNil(t, event.ToolCallContents[0].Content)
				require.Equal(t, text, event.ToolCallContents[0].Content.Text)
			}
		}

		wire.update(t, inline)
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, prompt))
		assert.Zero(t, toolUpdatesFor(drainEvents(a), round46TaskCall), "the inline result itself is forwarded only once")
		require.Empty(t, a.InspectionOffers(), "zero registrations cannot create a workload")
	})
}

func round46TaskTerminalFirst(t *testing.T, wire ompPromptWire) {
	t.Helper()
	round46StartTask(t, wire, map[string]any{"agent": "explore", "task": "read"})
	round46TaskUpdate(t, wire, sdk.ToolCallStatusCompleted, "completed", round46Registered, map[string]any{"exitCode": 17})
	round46TaskUpdate(t, wire, sdk.ToolCallStatusInProgress, "running", round46Provisional, nil)
}

func round46StartTask(t *testing.T, wire ompPromptWire, tasks ...map[string]any) {
	t.Helper()
	call := ompToolCall(round46TaskCall, map[string]any{"tasks": tasks})
	call.Update.ToolCall.Title = "task"
	call.Update.ToolCall.Name = &call.Update.ToolCall.Title
	call.Update.ToolCall.Kind = sdk.ToolKindOther
	wire.update(t, call)
}

func round46TaskUpdate(t *testing.T, wire ompPromptWire, status sdk.ToolCallStatus, state, job string, details map[string]any) {
	t.Helper()
	wire.update(t, ompToolUpdate(round46TaskCall, status, ompAsyncOutput(state, job, "task", "", details)))
}

func round46OnlyOffer(t *testing.T, a *Adapter) streams.WorkloadRunObservation {
	t.Helper()
	offers := a.InspectionOffers()
	require.Len(t, offers, 1)
	return offers[0]
}
