package orchestrator

import (
	"context"
	"errors"
	"fmt"

	agentruntime "github.com/kandev/kandev/internal/agent/runtime"
	"github.com/kandev/kandev/internal/task/models"
)

func (s *Service) lookupResetExecution(ctx context.Context, sessionID string, row *models.ExecutorRunning) (string, error) {
	executionID, err := s.agentManager.GetExecutionIDForSession(ctx, sessionID)
	if errors.Is(err, agentruntime.ErrNoExecutionForSession) {
		executionID, err = "", nil
	}
	if err == nil && executionID == "" && row != nil {
		err = agentruntime.CheckIdleContextReset(row)
	}
	return executionID, err
}

// Capture the row before consulting the runtime, so absence of a tracked
// execution cannot authorize clearing a successor's persisted conversation.
func (s *Service) resolveWorkflowResetExecution(ctx context.Context, session *models.TaskSession) (string, error) {
	row, err := s.repo.GetExecutorRunningBySessionID(ctx, session.ID)
	if err != nil && !errors.Is(err, models.ErrExecutorRunningNotFound) {
		return "", err
	}
	executionID, err := s.lookupResetExecution(ctx, session.ID, row)
	if err != nil || executionID != "" || row == nil {
		return executionID, err
	}
	current, err := s.repo.GetTaskSession(ctx, session.ID)
	if err != nil {
		return "", err
	}
	if current.TaskID != session.TaskID || current.QueueIncarnationID != session.QueueIncarnationID {
		return "", models.ErrExecutionRotated
	}
	if err := s.resetIdleContext(ctx, current, row); err != nil {
		return "", err
	}
	clearInMemoryContextWindow(session)
	return "", nil
}

// The caller holds the session lifecycle and cancel admission guards. The
// repository CAS also excludes concurrent writers outside those guards.
func (s *Service) resetIdleContext(ctx context.Context, session *models.TaskSession, row *models.ExecutorRunning) error {
	if row == nil || row.TaskID != session.TaskID {
		return models.ErrExecutionRotated
	}
	active, err := s.hasActiveResetTurn(ctx, session.ID)
	if err != nil {
		return err
	}
	if active || s.currentCancellation(session.ID) != nil {
		return errContextResetCancellationConflict
	}
	guard := s.contextWindowGuard(session.ID)
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if err := s.repo.ResetIdleContextIfCurrent(ctx, session, row); err != nil {
		return fmt.Errorf("clear idle context: %w", err)
	}
	guard.generation++
	return nil
}
