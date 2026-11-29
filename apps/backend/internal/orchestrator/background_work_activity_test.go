package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/task/models"
)

// A workload observation never proves that the foreground consumed a
// clarification answer, so it must not cancel the clarification fallback.
// The session_mode positive control shows the same setup does cancel.
// @covers AC-AGENTS-BACKGROUND-WORK-012.3
func TestBackgroundWorkUpdatedLeavesClarificationWatchdogArmed(t *testing.T) {
	repo := setupTestRepo(t)
	seedTaskAndSession(t, repo, "t1", "s1", models.TaskSessionStateRunning)
	svc := createTestServiceWithScheduler(
		repo,
		newMockStepGetter(),
		newMockTaskRepo(),
		&mockAgentManager{isAgentRunning: true},
	)
	observer := &mockBackgroundWorkObserver{}
	svc.backgroundWorkObserver = observer
	svc.clarificationWatchdogTimeout = time.Minute
	t.Cleanup(func() { svc.cancelAllClarificationWatchdogs() })

	answered := bus.NewEvent("clarification.primary_answered", "test", map[string]any{
		"session_id":  "s1",
		"task_id":     "t1",
		"pending_id":  "p1",
		"question":    "Which approach?",
		"answer_text": "User selected: Option A",
	})
	if err := svc.handleClarificationPrimaryAnswered(context.Background(), answered); err != nil {
		t.Fatalf("handleClarificationPrimaryAnswered: %v", err)
	}

	terminal := streams.WorkloadRunObservation{
		WorkID: "omp:job", Kind: streams.WorkloadKindShell, Title: "sleep 3",
		State: streams.RunStateCompleted, Revision: 2, InspectionOnly: true,
	}
	svc.handleAgentStreamEvent(context.Background(), &lifecycle.AgentStreamEventPayload{
		TaskID:    "t1",
		SessionID: "s1",
		Data: &lifecycle.AgentStreamEventData{
			Type:           streams.EventTypeBackgroundWorkUpdated,
			BackgroundWork: &terminal,
		},
	})

	if got := observer.allObservations(); len(got) != 1 || got[0].State != streams.RunStateCompleted {
		t.Fatalf("recorded observations = %+v, want the completed workload", got)
	}
	if got := countClarificationWatchdogs(svc); got != 1 {
		t.Fatalf("watchdogs after workload observation = %d, want 1", got)
	}

	svc.handleAgentStreamEvent(context.Background(), &lifecycle.AgentStreamEventPayload{
		TaskID:    "t1",
		SessionID: "s1",
		Data:      &lifecycle.AgentStreamEventData{Type: "session_mode"},
	})
	if got := countClarificationWatchdogs(svc); got != 0 {
		t.Fatalf("watchdogs after foreground activity = %d, want 0", got)
	}
}
