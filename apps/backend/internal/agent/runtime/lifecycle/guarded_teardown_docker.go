package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

func (m *Manager) retryDisconnectedDockerTeardown(
	ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt,
) (bool, error) {
	// The runtime claim is held across the exact-owner probe and the retry.
	row, _, err := m.readRetainedInventory(ctx, executionInventorySessionID(execution))
	if err != nil {
		return false, err
	}
	if row == nil || row.AgentExecutionID != execution.ID || row.Runtime != execution.RuntimeName {
		return false, models.ErrExecutionRotated
	}
	recovered, err := m.recoverDisconnectedDockerTeardown(ctx, row)
	if err != nil {
		return false, err
	}
	defer m.discardRemoteRecoveryInstance(recovered)
	if recovered.ContainerID != execution.ContainerID {
		return false, models.ErrExecutionRotated
	}
	current, err := validateDockerTeardownRecovery(row, recovered)
	if err != nil {
		return false, errors.Join(models.ErrExecutionRotated, err)
	}
	if !sameDockerTeardownAttempt(current, attempt) {
		return false, models.ErrExecutionRotated
	}
	if attempt.PendingDockerOwner != nil {
		if _, err := m.pendingDockerTeardownRow(ctx, attempt); err != nil {
			return false, err
		}
	}
	switch {
	case recovered.recoveredContainerAbsent:
		return m.completeExecutionTeardown(ctx, execution, nil, attempt, types.TeardownResult{
			State: types.TeardownRetainedState, Reaped: true,
		}, nil)
	case recovered.recoveredControlOffline:
		return m.completeExecutionTeardown(ctx, execution, nil, attempt, types.TeardownResult{}, errDockerTeardownControlOffline)
	case recovered.Client != nil:
		return m.retryTeardownWithRecoveredClient(ctx, execution, attempt, recovered.Client)
	default:
		return false, ErrExecutionTeardownClosing
	}
}

func (m *Manager) recoverDisconnectedDockerTeardown(ctx context.Context, row *models.ExecutorRunning) (*ExecutorInstance, error) {
	backend, err := m.executorRegistry.GetBackend(row.Runtime)
	if err != nil {
		return nil, err
	}
	row.TransientAuthToken = m.revealRuntimeSecret(ctx, row.Metadata, MetadataKeyAuthTokenSecret)
	row.TransientBootstrapNonce = m.revealRuntimeSecret(ctx, row.Metadata, MetadataKeyBootstrapNonceSecret)
	var recovered *ExecutorInstance
	switch runtime := backend.(type) {
	case *DockerExecutor:
		recovered = runtime.recoverDockerTeardown(ctx, row)
	case *RemoteDockerExecutor:
		recovered, _ = runtime.recoverRemoteDockerRecord(ctx, row)
	}
	if recovered == nil {
		return nil, ErrExecutionTeardownClosing
	}
	return recovered, nil
}

func sameDockerTeardownAttempt(current, expected *executionTeardownAttempt) bool {
	return current.Request == expected.Request && current.HardDeadline.Equal(expected.HardDeadline) &&
		current.StopReport == expected.StopReport && current.CaptureChild == expected.CaptureChild
}

func (m *Manager) retryTeardownWithRecoveredClient(
	ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt, client *agentctl.Client,
) (bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
	defer cancel()
	staged := attempt
	fresh := false
	if attempt.CaptureChild {
		captured, err := m.captureRetainedStopChild(ctx, callCtx, execution, client, attempt)
		if err != nil {
			return m.finishResolvedExecutionTeardown(ctx, execution, client, attempt, types.TeardownResult{}, err, false)
		}
		staged, fresh = captured, true
	}
	result, err := m.resolveExecutionTeardown(callCtx, client, staged, fresh)
	return m.finishResolvedExecutionTeardown(ctx, execution, client, staged, result, err, false)
}

func (m *Manager) claimDetachedDockerTeardown(
	ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning,
) (*AgentExecution, error) {
	if row.Status != models.ExecutorRunningStatusStopped || m.executorRegistry == nil {
		return nil, ErrExecutionTeardownClosing
	}
	backend, err := m.executorRegistry.GetBackend(row.Runtime)
	if err != nil {
		return nil, err
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return nil, err
	}
	record := m.revealRemoteRecoveryCredentials(ctx, row)
	stage := attempt == nil
	if stage {
		producer := getMetadataString(row.Metadata, metadataAgentctlProducerID)
		if producer == "" {
			if producer, err = m.resolveUpgradedDockerOwner(ctx, identity, backend, row, record); err != nil || producer == "" {
				return nil, err
			}
			record.Metadata[metadataAgentctlProducerID] = producer
		}
		record.Metadata[executionTeardownMetadataKey] = &executionTeardownAttempt{
			Request: types.TeardownRequest{AttemptID: uuid.NewString(), ProducerID: producer, Intent: types.TeardownTerminal},
			Reason:  StopReasonSessionDeleted, Force: true, HardDeadline: time.Now().Add(types.TeardownHardLimit),
		}
	}
	recovered, err := backend.RecoverInstances(ctx, []*models.ExecutorRunning{record})
	instance := exactRecoveredRemoteInstance(recovered, record)
	for _, candidate := range recovered {
		if candidate != instance {
			m.discardRemoteRecoveryInstance(candidate)
		}
	}
	if err != nil || instance == nil {
		m.discardRemoteRecoveryInstance(instance)
		return nil, errors.Join(ErrExecutionTeardownClosing, err)
	}
	execution, err := m.registerDetachedDockerTeardown(ctx, identity, row, record, instance, stage)
	if err != nil {
		m.discardRemoteRecoveryInstance(instance)
	}
	return execution, err
}

func (m *Manager) registerDetachedDockerTeardown(
	ctx context.Context, identity sessionDeletionIdentity, row, record *models.ExecutorRunning, instance *ExecutorInstance, stage bool,
) (*AgentExecution, error) {
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.ID != row.ID || !current.UpdatedAt.Equal(row.UpdatedAt) {
		return nil, models.ErrExecutionRotated
	}
	if instance.recoveredContainerAbsent {
		return nil, m.commitDockerTeardownAbsence(ctx, record, instance)
	}
	if stage {
		store, ok := m.runningWriter.(persistedTeardownCompletionStore)
		if !ok {
			return nil, errors.New("cannot persist detached Docker teardown")
		}
		if err := store.CompleteExecutorRunningTeardownIfCurrent(ctx, record); err != nil {
			return nil, err
		}
	}
	execution, err := buildDockerTeardownContinuation(record, instance)
	if err != nil {
		return nil, err
	}
	if err := m.executionStore.Add(execution); err != nil {
		return nil, err
	}
	m.armExecutionTeardownWaiter(execution)
	return execution, nil
}
