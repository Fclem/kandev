package lifecycle

import (
	"context"
	"errors"
	"maps"

	"github.com/kandev/kandev/internal/task/models"
)

func trackedStandaloneDisposalRuntime(rt ExecutorBackend, execution *AgentExecution, attempt *executionTeardownAttempt) *StandaloneExecutor {
	if attempt == nil || execution.Owner.Kind == ExecutionOwnerRun || execution.SessionID == "" || execution.standaloneInstanceID == "" {
		return nil
	}
	runtime, _ := rt.(*StandaloneExecutor)
	return runtime
}

func (m *Manager) disposeTrackedStandaloneExecution(
	ctx context.Context, runtime *StandaloneExecutor, execution *AgentExecution, attempt *executionTeardownAttempt,
) error {
	execution.inventoryWriteMu.Lock()
	row, phase, err := m.stageTrackedStandaloneDisposal(ctx, execution, attempt)
	if err == nil {
		execution.teardownAttempt.Store(phase)
	}
	execution.inventoryWriteMu.Unlock()
	if err != nil {
		m.armExecutionTeardownWaiter(execution)
		return err
	}
	if phase.Disposed {
		return nil
	}
	disposed, err := m.disposePersistedStandaloneRow(ctx, runtime, row, phase, phase.Reason, phase.Force)
	if !disposed {
		m.armExecutionTeardownWaiter(execution)
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	next := *phase
	next.Disposed = true
	execution.teardownAttempt.Store(&next)
	return nil
}

// The process stop and the control disposal use the same attempt ID but
// different endpoints. A restart may resolve absence only for the latter.
func (m *Manager) stageTrackedStandaloneDisposal(
	ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt,
) (*models.ExecutorRunning, *executionTeardownAttempt, error) {
	row, current, err := m.readTrackedStandaloneDisposal(ctx, execution, attempt)
	if err != nil {
		return nil, nil, err
	}
	if !current.ControlDisposal {
		if err := m.checkpointTrackedStandaloneDisposal(ctx, execution, row, current); err != nil {
			return nil, nil, err
		}
		row, current, err = m.readTrackedStandaloneDisposal(ctx, execution, attempt)
		if err != nil {
			return nil, nil, err
		}
	}
	if !current.ControlDisposal {
		return nil, nil, ErrExecutionTeardownClosing
	}
	_, err = m.detachedStandaloneIdentity(ctx, row, current)
	return row, current, err
}

func (m *Manager) readTrackedStandaloneDisposal(
	ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt,
) (*models.ExecutorRunning, *executionTeardownAttempt, error) {
	row, _, err := m.readRetainedInventory(ctx, execution.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if row == nil || row.AgentExecutionID != execution.ID || row.Runtime != execution.RuntimeName || row.TaskID != execution.TaskID ||
		execution.standaloneInstanceID != row.AgentExecutionID || getMetadataString(row.Metadata, metadataAgentctlProducerID) != attempt.Request.ProducerID {
		return nil, nil, models.ErrExecutionRotated
	}
	current, err := loadExecutionTeardown(row)
	if err != nil {
		return nil, nil, err
	}
	if current == nil || !current.Confirmed || current.Request != attempt.Request {
		return nil, nil, models.ErrExecutionRotated
	}
	return row, current, nil
}

func (m *Manager) checkpointTrackedStandaloneDisposal(
	ctx context.Context, execution *AgentExecution, row *models.ExecutorRunning, current *executionTeardownAttempt,
) error {
	store, ok := m.runningWriter.(interface {
		executorRunningMetadataCASWriter
		GetTaskSession(context.Context, string) (*models.TaskSession, error)
	})
	if !ok {
		return ErrExecutionTeardownClosing
	}
	session, err := store.GetTaskSession(ctx, row.SessionID)
	if err != nil {
		return err
	}
	if session == nil || session.TaskID != row.TaskID || session.QueueIncarnationID == "" ||
		(execution.DeliveryIncarnationID != "" && execution.DeliveryIncarnationID != session.QueueIncarnationID) {
		return models.ErrExecutionRotated
	}
	phase := *current
	phase.ControlDisposal, phase.ControlIncarnationID = true, session.QueueIncarnationID
	claimed := *row
	claimed.Metadata = maps.Clone(row.Metadata)
	claimed.Metadata[executionTeardownMetadataKey] = &phase
	return store.CheckpointExecutorRunningMetadataIfCurrent(ctx, &claimed, phase.ControlIncarnationID)
}
