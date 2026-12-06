package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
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
	publish(&lifecycle.AgentStreamEventData{Type: streams.EventTypeToolUpdate, PromptGeneration: 1,
		ToolCallID: "predecessor-card", ToolStatus: "in_progress"})
	publish(&lifecycle.AgentStreamEventData{Type: streams.EventTypeMessageChunk, PromptGeneration: 1, Text: "old output"})
	require.NoError(t, watchCtx.Err(), "predecessor markers cannot disarm the successor watchdog")
	require.True(t, evidence.evidenceKnown)
	require.False(t, evidence.effect)
	require.Zero(t, messages.toolUpdateWrites, "no predecessor turn proof cannot update a card")

	publish(&lifecycle.AgentStreamEventData{Type: streams.EventTypeToolUpdate, PromptGeneration: 2,
		ToolCallID: "successor-card", ToolStatus: "in_progress"})
	require.ErrorIs(t, watchCtx.Err(), context.Canceled, "current prompt tool activity still disarms the watchdog")
	require.True(t, evidence.effect)
}

func TestRound21LivePredecessorCancellationCannotClaimNewExecutionCounter(t *testing.T) {
	repo := setupTestRepo(t)
	seedSession(t, repo, "task", "session", "")
	svc := createTestService(repo, newMockStepGetter(), newMockTaskRepo())
	manager := &mockAgentManager{currentPromptExecutionID: "execution"}
	manager.currentPromptGeneration.Store(1)
	svc.agentManager = manager
	evidence := &promptAttemptEvidence{executionID: "execution", promptGeneration: 1, evidenceKnown: true}
	svc.dynamicAttemptEvidence.Store("session", evidence)
	watchCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.clarificationWatchdogs.Store(svc.clarificationWatchdogKey("session", "pending"), &clarificationWatchdogEntry{cancel: cancel})

	for _, kind := range []string{streams.EventTypeTurnStarted, streams.EventTypeToolUpdate, streams.EventTypeComplete} {
		payload := &lifecycle.AgentStreamEventPayload{TaskID: "task", SessionID: "session", ExecutionID: "execution", AgentType: "omp-acp"}
		payload.Data = &lifecycle.AgentStreamEventData{PromptGeneration: 1, StaleOMPPrompt: true}
		payload.Data.Type, payload.Data.ToolStatus = kind, "cancelled"
		payload.Data.Data = map[string]any{"stop_reason": "cancelled"}
		svc.handleAgentStreamEvent(t.Context(), payload)
		require.NoError(t, watchCtx.Err(), kind+" from A cannot disarm B")
		require.False(t, evidence.effect)
	}
	svc.handleAgentStreamEvent(t.Context(), &lifecycle.AgentStreamEventPayload{
		TaskID: "task", SessionID: "session", ExecutionID: "execution", AgentType: "omp-acp",
		Data: &lifecycle.AgentStreamEventData{Type: streams.EventTypeToolUpdate, PromptGeneration: 1, ToolCallID: "current", ToolStatus: "cancelled"},
	})
	require.ErrorIs(t, watchCtx.Err(), context.Canceled)
	require.True(t, evidence.effect)
}

func TestRound21StaleOMPCancellationReconcilesOnlyItsExistingCard(t *testing.T) {
	ctx := t.Context()
	repo := setupTestRepo(t)
	seedSession(t, repo, "task", "session", "")
	svc := createTestService(repo, newMockStepGetter(), newMockTaskRepo())
	creator := newServiceBackedMessageCreator(repo)
	svc.messageCreator = creator
	now := time.Now().UTC()
	for _, id := range []string{"prior", "live"} {
		require.NoError(t, repo.CreateTurn(ctx, &models.Turn{ID: id, TaskID: "task", TaskSessionID: "session", StartedAt: now}))
	}
	createCard := func(turn, card string) {
		require.NoError(t, repo.CreateMessage(ctx, &models.Message{
			ID: card, TaskID: "task", TaskSessionID: "session", TurnID: turn, AuthorType: "agent",
			Type: models.MessageTypeToolExecute, Content: card, CreatedAt: now,
			Metadata: map[string]any{"tool_call_id": card, "status": "in_progress"},
		}))
	}
	createCard("prior", "predecessor-card")
	createCard("live", "reused-id")
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	svc.clarificationWatchdogs.Store(svc.clarificationWatchdogKey("session", "pending"), &clarificationWatchdogEntry{cancel: cancel})
	evidence := &promptAttemptEvidence{executionID: "execution", promptGeneration: 1, evidenceKnown: true}
	svc.dynamicAttemptEvidence.Store("session", evidence)
	for _, card := range []string{"predecessor-card", "reused-id", "missing"} {
		svc.handleAgentStreamEvent(ctx, &lifecycle.AgentStreamEventPayload{
			TaskID: "task", SessionID: "session", ExecutionID: "execution", AgentType: "omp-acp",
			Data: &lifecycle.AgentStreamEventData{Type: streams.EventTypeToolUpdate, StaleOMPPrompt: true,
				TurnID: "prior", ToolCallID: card, ToolStatus: "cancelled"},
		})
	}
	require.NoError(t, watchCtx.Err(), "reconciling A's existing card must not disarm B's watchdog")
	require.False(t, evidence.effect)
	messages, err := repo.ListMessages(ctx, "session")
	require.NoError(t, err)
	statuses := make(map[string]any, len(messages))
	for _, card := range messages {
		statuses[card.ID] = card.Metadata["status"]
	}
	require.Equal(t, map[string]any{"predecessor-card": "cancelled", "reused-id": "in_progress"}, statuses)
}

func (m *serviceBackedMessageCreator) ReconcileToolCancellation(ctx context.Context, sessionID, turnID, toolCallID, parentToolCallID string) error {
	return m.svc.ReconcileToolCancellation(ctx, sessionID, turnID, toolCallID, parentToolCallID)
}
