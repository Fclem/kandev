package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"

	agentruntime "github.com/kandev/kandev/internal/agent/runtime"
	"github.com/kandev/kandev/internal/task/models"
)

func (s *Service) lookupResetExecution(ctx context.Context, session *models.TaskSession, row *models.ExecutorRunning) (string, error) {
	executionID, err := s.agentManager.GetExecutionIDForSession(ctx, session.ID)
	if errors.Is(err, agentruntime.ErrNoExecutionForSession) {
		executionID, err = "", nil
	}
	if err != nil {
		return "", err
	}
	if executionID != "" && (row == nil || row.TaskID != session.TaskID || row.AgentExecutionID != executionID) {
		return "", models.ErrExecutionRotated
	}
	if executionID != "" && session.Metadata[models.SessionMetaKeyIdleContextReset] != nil {
		return "", fmt.Errorf("fresh context launch has not committed: %w", models.ErrExecutionRotated)
	}
	if executionID == "" && row != nil {
		err = agentruntime.CheckIdleContextReset(row, session.QueueIncarnationID)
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
	// Read the session revision before runtime lookup; a write during lookup
	// must not become the authorized reset target.
	current, err := s.repo.GetTaskSession(ctx, session.ID)
	if err != nil {
		return "", err
	}
	if current.TaskID != session.TaskID || current.QueueIncarnationID != session.QueueIncarnationID {
		return "", models.ErrExecutionRotated
	}
	executionID, err := s.lookupResetExecution(ctx, current, row)
	if err != nil || executionID != "" {
		return executionID, err
	}
	if err := s.resetIdleContext(ctx, current, row); err != nil {
		return "", err
	}
	clearInMemoryContextWindow(session)
	session.DownstreamACPSessionID = ""
	session.Metadata["acp_session_id"] = ""
	if acp, ok := session.Metadata["acp"].(map[string]any); ok {
		acp = maps.Clone(acp)
		delete(acp, "session_id")
		session.Metadata["acp"] = acp
	}
	return "", nil
}

// The caller holds the session lifecycle and cancel admission guards. The
// repository CAS also excludes concurrent writers outside those guards.
func (s *Service) resetIdleContext(ctx context.Context, session *models.TaskSession, row *models.ExecutorRunning) error {
	if row != nil && row.TaskID != session.TaskID {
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

func (s *Service) idleResetCanResume(ctx context.Context, session *models.TaskSession, row *models.ExecutorRunning, lookupErr error) bool {
	return s.executor != nil && idleTaskSessionState(session.State) &&
		(lookupErr == nil || errors.Is(lookupErr, models.ErrExecutorRunningNotFound)) &&
		s.executor.CheckIdleResetResume(ctx, session, row) == nil
}
