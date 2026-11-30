package lifecycle

import (
	"context"
	"errors"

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
