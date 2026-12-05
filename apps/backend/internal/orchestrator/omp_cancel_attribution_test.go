package orchestrator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

func TestOMPPredecessorMarkersReconcileWithoutSuccessorActivity(t *testing.T) {
	ctx := t.Context()
	repo := setupTestRepo(t)
	seedSession(t, repo, "task", "session", "")
	svc := createTestService(repo, newMockStepGetter(), newMockTaskRepo())
	svc.turnService = &repoTurnService{repo: repo}
	require.NotEmpty(t, svc.getActiveTurnID("session"))
	manager := &mockAgentManager{currentPromptExecutionID: "execution"}
	manager.currentPromptGeneration.Store(2)
	svc.agentManager = manager
	messages := &mockMessageCreator{}
	svc.messageCreator = messages
	evidence := &promptAttemptEvidence{executionID: "execution", promptGeneration: 2, evidenceKnown: true}
	svc.dynamicAttemptEvidence.Store("session", evidence)
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	svc.clarificationWatchdogs.Store(svc.clarificationWatchdogKey("session", "pending"), &clarificationWatchdogEntry{cancel: cancel})

	publish := func(event *lifecycle.AgentStreamEventData) {
		svc.handleAgentStreamEvent(ctx, &lifecycle.AgentStreamEventPayload{
			TaskID: "task", SessionID: "session", ExecutionID: "execution", AgentType: "omp-acp", Data: event,
		})
	}
	publish(&lifecycle.AgentStreamEventData{Type: streams.EventTypeToolUpdate, PromptGeneration: 1,
		ToolCallID: "predecessor-card", ToolStatus: "cancelled"})
	publish(&lifecycle.AgentStreamEventData{Type: streams.EventTypeTurnStarted, PromptGeneration: 1})
	require.NoError(t, watchCtx.Err(), "predecessor markers cannot disarm the successor watchdog")
	require.True(t, evidence.evidenceKnown)
	require.False(t, evidence.effect)
	require.Equal(t, 1, messages.toolUpdateWrites)
	require.Equal(t, "predecessor-card", messages.lastToolUpdateID)
	require.Empty(t, messages.lastToolUpdateType, "a missing predecessor card cannot be created on the successor turn")

	publish(&lifecycle.AgentStreamEventData{Type: streams.EventTypeToolUpdate, PromptGeneration: 2,
		ToolCallID: "successor-card", ToolStatus: "cancelled"})
	require.ErrorIs(t, watchCtx.Err(), context.Canceled, "current prompt tool activity still disarms the watchdog")
	require.True(t, evidence.effect)
}
