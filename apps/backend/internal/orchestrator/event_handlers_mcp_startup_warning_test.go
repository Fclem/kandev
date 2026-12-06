package orchestrator

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/stretchr/testify/require"
)

func TestRejectedMCPStartupWarningDoesNotCancelClarificationWatchdog(t *testing.T) {
	const sessionID = "session-mcp-startup-cancellation-owner"
	svc := createTestService(setupTestRepo(t), newMockStepGetter(), newMockTaskRepo())
	operation, owner := svc.claimCancellation(sessionID, cancellationKindSilent)
	require.True(t, owner)
	svc.setCancellationIdentity(sessionID, operation, cancellationIdentity{
		executionID: "recovery-execution", promptGeneration: 1,
	})
	watchCtx, cancelWatchdog := context.WithCancel(context.Background())
	defer cancelWatchdog()
	entry := &clarificationWatchdogEntry{cancel: cancelWatchdog}
	entry.beginRecoveryCancellation()
	key := svc.clarificationWatchdogKey(sessionID, "pending-mcp-startup")
	svc.clarificationWatchdogs.Store(key, entry)
	t.Cleanup(func() {
		svc.cancelAllClarificationWatchdogs()
		svc.finishCancellation(sessionID, operation, nil)
	})

	svc.handleAgentStreamEvent(context.Background(), &lifecycle.AgentStreamEventPayload{
		TaskID: "task-mcp-startup-cancellation-owner", SessionID: sessionID,
		ExecutionID: "different-execution",
		Data:        &lifecycle.AgentStreamEventData{Type: streams.EventTypeMCPStartupWarning},
	})

	select {
	case <-watchCtx.Done():
		t.Fatal("rejected startup warning cancelled clarification recovery watchdog")
	default:
	}
	stored, ok := svc.clarificationWatchdogs.Load(key)
	require.True(t, ok, "rejected startup warning removed the live recovery watchdog")
	require.Same(t, entry, stored)
}

func TestRound32BindingTodosDoNotCancelClarificationWatchdog(t *testing.T) {
	ctx := t.Context()
	fixture := newResumeTodoFixture(t)
	svc, sessionID := fixture.svc, fixture.workerID
	const executionID = "exec"
	const promptGeneration = 1
	owner := &mockAgentManager{currentPromptExecutionID: executionID}
	owner.currentPromptGeneration.Store(promptGeneration)
	svc.agentManager = owner
	active, err := fixture.taskService.StartTurn(ctx, sessionID)
	require.NoError(t, err)
	svc.activeTurns.Store(sessionID, active.ID)
	watchCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	key := svc.clarificationWatchdogKey(sessionID, "pending")
	svc.clarificationWatchdogs.Store(key, &clarificationWatchdogEntry{cancel: cancel})

	var data lifecycle.AgentStreamEventData
	require.NoError(t, json.Unmarshal([]byte(`{"type":"plan","acp_session_id":"native-B","omp_setup_attempt_id":"attempt-B"}`), &data))
	payload := &lifecycle.AgentStreamEventPayload{
		TaskID: fixture.taskID, SessionID: sessionID, ExecutionID: executionID, AgentType: "omp-acp", Data: &data,
	}
	svc.handleAgentStreamEvent(ctx, payload)
	require.NoError(t, watchCtx.Err(), "a setup snapshot does not prove that the agent resumed")
	messages, err := fixture.repo.ListMessages(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	cleared := messages[1]
	requireTodoEntries(t, cleared, nil)
	require.NotEqual(t, active.ID, cleared.TurnID, "a late setup snapshot must not attach to the live prompt")
	require.Equal(t, 1, openTurnCount(t, fixture.repo, sessionID))
	require.Len(t, fixture.eventBus.events, 1)
	require.Empty(t, fixture.eventBus.events[0].event.Data.(lifecycle.SessionTodosEventPayload).Entries)

	payload.Data = &lifecycle.AgentStreamEventData{Type: streams.EventTypePlan, PromptGeneration: promptGeneration}
	svc.handleAgentStreamEvent(ctx, payload)
	require.ErrorIs(t, watchCtx.Err(), context.Canceled, "normal prompt content still cancels the watchdog")
}
