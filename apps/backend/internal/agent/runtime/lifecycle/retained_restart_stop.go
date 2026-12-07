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

	attempt := execution.restartStop.Load()
	fresh := attempt == nil
	if fresh {
		var err error
		attempt, err = m.captureRestartStop(callCtx, execution, client)
		if err != nil {
			return err
		}
		if attempt == nil {
			return m.stopLegacyChildForRestart(callCtx, execution, client)
		}
		if err := m.persistRetainedRestart(callCtx, execution, attempt); err != nil {
			return err
		}
	}
	return m.finishRetainedRestartStop(callCtx, execution, client, attempt, fresh)
}

func (m *Manager) finishRetainedRestartStop(ctx context.Context, execution *AgentExecution, client *agentctl.Client, attempt *retainedRestartStop, fresh bool) error {
	var result types.TeardownResult
	var err error
	if fresh {
		result, err = client.StopGuarded(ctx, attempt.Request)
	} else {
		expected := restartExecutionInventory(execution)
		checkOwner := func() error {
			_, _, err := m.readRetainedRestartOwner(ctx, expected, attempt)
			return err
		}
		if err = checkOwner(); err == nil {
			result, err = readOrSealRestartStop(ctx, client, attempt, checkOwner)
		}
	}
	if result.State == types.TeardownSealed && err == nil {
		if retireErr := m.persistRetainedRestart(ctx, execution, nil); retireErr != nil {
			return errors.Join(ErrExecutionTeardownClosing, retireErr)
		}
		return ErrContextResetNotAdmitted
	}
	if fresh && restartStopRefusedBeforeClaim(err) {
		// The attempted target was not stopped, but a conflict does not
		// establish that the outgoing child still owns this connection.
		return errors.Join(ErrExecutionTeardownClosing, err, m.persistRetainedRestart(ctx, execution, nil))
	}
	if err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	if !attempt.Admitted {
		admitted := *attempt
		admitted.Admitted = true
		if err := m.persistRetainedRestart(ctx, execution, &admitted); err != nil {
			return errors.Join(ErrExecutionTeardownClosing, err)
		}
	}
	if err := verifyRestartReap(ctx, execution, client, result); err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	return m.persistRetainedRestart(ctx, execution, nil)
}

func restartStopRefusedBeforeClaim(err error) bool {
	// A mismatched success body is uncertain. Only the server's explicit
	// conflict proves that its guarded handler refused the request.
	var response *agentctl.TeardownHTTPError
	return errors.Is(err, agentctl.ErrTeardownTargetMismatch) &&
		errors.As(err, &response) && response.Status == http.StatusConflict
}

func (m *Manager) captureRestartStop(ctx context.Context, execution *AgentExecution, client *agentctl.Client) (*retainedRestartStop, error) {
	producers := [...]string{execution.inspectionProducerSnapshot(), execution.metadataString(metadataAgentctlProducerID), client.ProcessManagerID()}
	generation := client.ProcessGeneration()
	inventory, err := client.GetTeardownInventory(ctx)
	if err != nil {
		if restartLegacyPeer(ctx, execution, client, producers, err) {
			return nil, nil
		}
		return nil, fmt.Errorf("authenticate retained restart target: %w", err)
	}
	if !matchesRestartProducer(producers, inventory.ProducerID) {
		return nil, errTeardownPeerChanged
	}
	if generation != 0 && inventory.ChildGeneration != generation {
		return nil, agentctl.ErrTeardownTargetMismatch
	}
	if !inventory.RestartSubprocess {
		return nil, fmt.Errorf("%w: agentctl does not advertise retained subprocess restart", ErrContextResetNotAdmitted)
	}
	incarnation, err := m.restartQueueIncarnation(ctx, execution)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	attempt := &retainedRestartStop{
		Request: types.TeardownRequest{
			ProducerID: inventory.ProducerID, ChildGeneration: inventory.ChildGeneration,
			AttemptID: uuid.NewString(), Intent: types.TeardownRetained, RestartSubprocess: true,
		},
		IncarnationID: incarnation, Deadline: deadline,
		NativeSessionID: execution.ACPSessionID,
	}
	if execution.DeliveryMode == DurableDeliveryV1 {
		attempt.StreamID, attempt.HarnessGeneration = execution.DeliveryStreamID, execution.DeliveryHarnessGeneration
	}
	return attempt, nil
}

func readOrSealRestartStop(ctx context.Context, client *agentctl.Client, pending *retainedRestartStop, checkOwner func() error) (types.TeardownResult, error) {
	request := pending.Request
	inventory, err := client.GetTeardownInventory(ctx)
	if err != nil {
		return types.TeardownResult{}, err
	}
	if inventory.ProducerID != request.ProducerID || inventory.ChildGeneration != request.ChildGeneration {
		return types.TeardownResult{}, errTeardownPeerChanged
	}
	if err := checkOwner(); err != nil {
		return types.TeardownResult{}, err
	}
	for _, result := range inventory.TeardownAttempts {
		if result.AttemptID != request.AttemptID {
			continue
		}
		if result.TeardownRequest != request || (pending.Admitted && result.State == types.TeardownSealed) {
			return types.TeardownResult{}, errTeardownPeerChanged
		}
		return result, nil
	}
	if pending.Admitted {
		return types.TeardownResult{}, errors.New("retained restart lost the admitted attempt receipt")
	}
	if !inventory.RestartSubprocess {
		return types.TeardownResult{}, errors.New("agentctl does not advertise retained subprocess restart")
	}
	return client.SealGuardedStop(ctx, request)
}

func (m *Manager) stopLegacyChildForRestart(ctx context.Context, execution *AgentExecution, client *agentctl.Client) error {
	if err := client.Stop(ctx); err != nil {
		m.logger.Warn("failed to stop legacy agent subprocess during restart",
			zap.String("execution_id", execution.ID), zap.Error(err))
	}
	return nil
}

func matchesRestartProducer(expected [3]string, actual string) bool {
	for _, producer := range expected {
		if producer != "" && producer != actual {
			return false
		}
	}
	return true
}

func restartLegacyPeer(ctx context.Context, execution *AgentExecution, client *agentctl.Client, producers [3]string, inventoryErr error) bool {
	var response *agentctl.TeardownHTTPError
	if !errors.As(inventoryErr, &response) || response.Status != http.StatusNotFound {
		return false
	}
	// A supporting peer never falls back, even if a proxy hides its route.
	status, err := client.GetStatus(ctx)
	if err != nil || status.GuardedStop || status.AgentStatus == "" {
		return false
	}
	if producers == [3]string{} && execution.DeliveryMode != DurableDeliveryV1 {
		return true // Pre-delivery helpers have no producer identity.
	}
	descriptor, err := client.ProbeDeliveryStatus(ctx, execution.DeliveryStreamID)
	if err != nil || descriptor.ProcessManagerID == "" || !matchesRestartProducer(producers, descriptor.ProcessManagerID) {
		return false
	}
	if descriptor.Durable || execution.DeliveryMode == DurableDeliveryV1 {
		return validateAuthenticatedDeliveryDescriptor(execution, descriptor) == nil && validateRecoveredStream(descriptor) == nil
	}
	return descriptor.SessionID == execution.SessionID && descriptor.IncarnationID == execution.DeliveryIncarnationID
}

func verifyRestartReap(ctx context.Context, execution *AgentExecution, client *agentctl.Client, result types.TeardownResult) error {
	if result.State != types.TeardownRetainedState || !result.Reaped || result.JournalIOStalled {
		return errors.New("retained restart has no completed native reap")
	}
	if result.CleanupError != "" {
		return fmt.Errorf("retained restart cleanup: %s", result.CleanupError)
	}
	if !result.FlushComplete {
		return errors.New("retained restart has no acknowledged flush proof")
	}
	if result.FlushTarget == 0 {
		return nil
	}
	// Retained state alone can follow a disconnect or a drain deadline, neither
	// of which acknowledges the flush. Read back the exact journal's watermark.
	status, err := client.ProbeDeliveryStatus(ctx, result.StreamID)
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
