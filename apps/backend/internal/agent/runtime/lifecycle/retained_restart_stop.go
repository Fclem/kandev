package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
)

// The runtime and reset leases are already held. The outgoing startup
// generation, stream and ACK admission remain live through the retained reap.
func (m *Manager) stopAgentProcessForRestart(ctx context.Context, execution *AgentExecution, client *agentctl.Client) error {
	callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
	defer cancel()

	attempt := execution.restartStop
	fresh := attempt == nil
	if fresh {
		var err error
		attempt, err = captureRestartStop(callCtx, execution, client)
		if err != nil {
			return err
		}
		if err := callCtx.Err(); err != nil {
			return err
		}
		execution.restartStop = attempt
	}
	if attempt == nil {
		if err := client.Stop(callCtx); err != nil {
			m.logger.Warn("failed to stop legacy agent subprocess during restart",
				zap.String("execution_id", execution.ID), zap.Error(err))
		}
		return nil
	}

	result, err := m.resolveExecutionTeardown(callCtx, client, attempt, fresh)
	if (fresh && errors.Is(err, agentctl.ErrTeardownTargetMismatch)) || result.State == types.TeardownSealed {
		// Neither an identity refusal nor a seal admits a stop.
		execution.restartStop = nil
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	if err == nil {
		err = verifyRestartReap(callCtx, execution, client, result)
	}
	if err != nil {
		// Keep the exact request so a retry reads or seals it rather than
		// starting a new stop while the old request could still take effect.
		execution.failContextReset(true, err.Error())
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	execution.restartStop = nil
	return nil
}

func captureRestartStop(ctx context.Context, execution *AgentExecution, client *agentctl.Client) (*executionTeardownAttempt, error) {
	producers := [...]string{execution.inspectionProducerSnapshot(), execution.metadataString(metadataAgentctlProducerID), client.ProcessManagerID()}
	generation := client.ProcessGeneration()
	inventory, err := client.GetTeardownInventory(ctx)
	if err != nil {
		if producers == [3]string{} && restartLegacyPeer(ctx, client, err) {
			return nil, nil
		}
		return nil, fmt.Errorf("authenticate retained restart target: %w", err)
	}
	for _, expected := range producers {
		if expected != "" && expected != inventory.ProducerID {
			return nil, errTeardownPeerChanged
		}
	}
	if generation != 0 && inventory.ChildGeneration != generation {
		return nil, agentctl.ErrTeardownTargetMismatch
	}
	return &executionTeardownAttempt{Request: types.TeardownRequest{
		ProducerID: inventory.ProducerID, ChildGeneration: inventory.ChildGeneration,
		AttemptID: uuid.NewString(), Intent: types.TeardownRetained,
	}}, nil
}

func restartLegacyPeer(ctx context.Context, client *agentctl.Client, inventoryErr error) bool {
	var response *agentctl.TeardownHTTPError
	if !errors.As(inventoryErr, &response) || response.Status != http.StatusNotFound {
		return false
	}
	// An unavailable guarded route alone does not identify a live older helper.
	status, err := client.GetStatus(ctx)
	return err == nil && status.AgentStatus != ""
}

func verifyRestartReap(ctx context.Context, execution *AgentExecution, client *agentctl.Client, result types.TeardownResult) error {
	if result.State != types.TeardownRetainedState || !result.Reaped || result.JournalIOStalled {
		return errors.New("retained restart has no completed native reap")
	}
	if result.CleanupError != "" {
		return fmt.Errorf("retained restart cleanup: %s", result.CleanupError)
	}
	if result.FlushTarget == 0 {
		return nil
	}
	// Retained state alone can follow a disconnect or a drain deadline, neither
	// of which acknowledges the flush. Read back the exact journal's watermark.
	status, err := client.GetDeliveryStatus(ctx, result.StreamID)
	if err != nil {
		return err
	}
	if err := validateAuthenticatedDeliveryDescriptor(execution, status); err != nil {
		return err
	}
	if err := validateRecoveredStream(status); err != nil {
		return err
	}
	if status.ProcessManagerID != result.ProducerID || status.StreamID != result.StreamID || status.Stream == nil || status.Stream.Acknowledged < result.FlushTarget {
		return errors.New("retained restart flush was not acknowledged by its journal")
	}
	return nil
}
