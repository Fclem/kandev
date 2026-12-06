package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	"go.uber.org/zap"
)

func includeRestartingStandalone(standalone, pending []*models.ExecutorRunning) []*models.ExecutorRunning {
	known := make(map[string]int, len(standalone))
	for i, row := range standalone {
		known[row.SessionID] = i
	}
	for _, row := range pending {
		if row.Runtime != executor.NameStandalone {
			continue
		}
		if i, found := known[row.SessionID]; found {
			standalone[i] = row
		} else {
			standalone = append(standalone, row)
		}
	}
	return standalone
}

func (m *Manager) finishStartupRetainedRestart(ctx context.Context, instance *ExecutorInstance) bool {
	if instance == nil || instance.Metadata[retainedRestartMetadataKey] == nil {
		return false
	}
	sealed, err := m.recoverRetainedRestart(ctx, instance)
	if err != nil {
		m.armRetainedRestartRecovery(instance)
		return true
	}
	if sealed && instance.RuntimeName == executor.NameStandalone {
		instance.DeliveryStatus, instance.DeliveryRecoveryError = instance.Client.GetDeliveryStatus(ctx, "")
		return false
	}
	m.discardRemoteRecoveryInstance(instance)
	m.recoveryGuard.Release(instance.SessionID)
	return true
}

func (m *Manager) guardRetainedRestarts(ctx context.Context) ([]*models.ExecutorRunning, error) {
	lister, ok := m.runningWriter.(executorRunningInventoryLister)
	if !ok {
		return nil, nil
	}
	rows, err := lister.ListExecutorsRunning(ctx)
	if err != nil {
		return nil, err
	}
	var pending []*models.ExecutorRunning
	for _, row := range rows {
		if hasRetainedRestart(row) {
			m.recoveryGuard.RetainAsRemotePending(row.SessionID)
			pending = append(pending, row)
		}
	}
	return pending, nil
}

func matchesRestartRecoveryInventory(row *models.ExecutorRunning, candidate *agentctl.InstanceInfo) bool {
	attempt, err := loadRetainedRestart(row.Metadata)
	return err == nil && attempt != nil && candidate != nil && candidate.Port > 0 && candidate.GuardedDispose &&
		candidate.ProducerID == attempt.Request.ProducerID && candidate.ChildGeneration == attempt.Request.ChildGeneration &&
		candidate.QueueIncarnationID == attempt.IncarnationID
}

// A cold continuation may seal or read an exact claim, but must never send a
// stop. A verified reap completes the saved row without disposing the helper.
func (m *Manager) recoverRetainedRestart(ctx context.Context, instance *ExecutorInstance) (bool, error) {
	row, attempt, err := m.readRetainedRestartRecoveryOwner(ctx, instance)
	if err != nil {
		return false, err
	}
	result, err := readOrSealRestartStop(ctx, instance.Client, attempt)
	if err != nil {
		return false, err
	}
	if result.State == types.TeardownSealed {
		return true, m.checkpointRetainedRestart(ctx, row, attempt, nil, false)
	}
	if !attempt.Admitted {
		admitted := *attempt
		admitted.Admitted = true
		if err := m.checkpointRetainedRestart(ctx, row, attempt, &admitted, false); err != nil {
			return false, err
		}
		row, attempt, err = m.readRetainedRestartRecoveryOwner(ctx, instance)
		if err != nil {
			return false, err
		}
	}
	if !result.Reaped || result.JournalIOStalled {
		return false, ErrExecutionTeardownClosing
	}
	execution := restartReplayExecution(instance, attempt)
	if !result.FlushComplete {
		if err := m.replayRetainedRestart(ctx, execution, instance); err != nil {
			return false, err
		}
		// Appending the exact source's remaining slots and recording its ACK
		// is still the agentctl attempt's responsibility.
		return false, ErrExecutionTeardownClosing
	}
	if err := verifyRestartReap(ctx, execution, instance.Client, result); err != nil {
		return false, err
	}
	return false, m.checkpointRetainedRestart(ctx, row, attempt, nil, true)
}

func (m *Manager) readRetainedRestartRecoveryOwner(ctx context.Context, instance *ExecutorInstance) (*models.ExecutorRunning, *retainedRestartStop, error) {
	if instance == nil || instance.Client == nil {
		return nil, nil, ErrExecutionTeardownClosing
	}
	original, err := loadRetainedRestart(instance.Metadata)
	if err != nil || original == nil {
		return nil, nil, errors.Join(ErrExecutionTeardownClosing, err)
	}
	row, _, err := m.readRetainedInventory(ctx, instance.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if row == nil || row.AgentExecutionID != instance.InstanceID || row.TaskID != instance.TaskID ||
		row.Runtime != instance.RuntimeName || row.ContainerID != instance.ContainerID {
		return nil, nil, models.ErrExecutionRotated
	}
	stored, err := loadRetainedRestart(row.Metadata)
	if err != nil || !sameRetainedRestart(original, stored) || HasPersistedExecutionTeardown(row) {
		return nil, nil, errors.Join(models.ErrExecutionRotated, err)
	}
	if err := m.checkRestartQueueOwner(ctx, row, stored); err != nil {
		return nil, nil, err
	}
	return row, stored, nil
}

func (m *Manager) checkRestartQueueOwner(ctx context.Context, row *models.ExecutorRunning, attempt *retainedRestartStop) error {
	reader, ok := m.runningWriter.(interface {
		GetTaskSession(context.Context, string) (*models.TaskSession, error)
	})
	if !ok {
		return ErrExecutionTeardownClosing
	}
	session, err := reader.GetTaskSession(ctx, row.SessionID)
	if err != nil {
		return err
	}
	if session == nil || session.TaskID != row.TaskID || session.QueueIncarnationID != attempt.IncarnationID {
		return models.ErrExecutionRotated
	}
	return nil
}

func restartReplayExecution(instance *ExecutorInstance, attempt *retainedRestartStop) *AgentExecution {
	execution := &AgentExecution{
		ID: instance.InstanceID, TaskID: instance.TaskID, SessionID: instance.SessionID,
		agentctl: instance.Client, ACPSessionID: attempt.NativeSessionID,
		DeliveryIncarnationID: attempt.IncarnationID,
		DeliveryStreamID:      attempt.StreamID, DeliveryHarnessGeneration: attempt.HarnessGeneration,
	}
	if attempt.StreamID != "" {
		execution.DeliveryMode = DurableDeliveryV1
	}
	return execution
}

func (m *Manager) replayRetainedRestart(ctx context.Context, execution *AgentExecution, instance *ExecutorInstance) error {
	if execution.DeliveryMode != DurableDeliveryV1 {
		return nil
	}
	status, err := instance.Client.ProbeDeliveryStatus(ctx, execution.DeliveryStreamID)
	if err != nil {
		return err
	}
	attempt, err := loadRetainedRestart(instance.Metadata)
	if err != nil || attempt == nil || status.ProcessManagerID != attempt.Request.ProducerID {
		return errors.Join(errTeardownPeerChanged, err)
	}
	if err := validateRecoveredStream(status); err != nil {
		return err
	}
	delivery := m.streamManager.deliveryRepository()
	if delivery == nil {
		return errors.New("retained restart has no durable delivery repository")
	}
	cursor, err := authenticatedDeliveryReplayCursor(ctx, execution, delivery, status)
	if err != nil || status.Stream == nil || status.Stream.Acknowledged == status.Stream.HighWater {
		return err
	}
	execution.DeliveryReplayCursor, execution.DeliveryDescriptor = cursor, status
	checkOwner := func() error {
		_, _, err := m.readRetainedRestartRecoveryOwner(ctx, instance)
		return err
	}
	if err := m.streamManager.replayRecoveredDelivery(ctx, execution, true, checkOwner); err != nil {
		return err
	}
	if err := checkOwner(); err != nil {
		return err
	}
	return instance.Client.AcknowledgeDelivery(ctx, execution.DeliveryStreamID, execution.DeliveryReplayCursor)
}

func (m *Manager) armRetainedRestartRecovery(instance *ExecutorInstance) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.discardRemoteRecoveryInstance(instance)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-ticker.C:
			}
			ctx, cancel := context.WithTimeout(m.stopContext, types.TeardownDrainBudget)
			_, err := m.recoverRetainedRestart(ctx, instance)
			cancel()
			if err == nil {
				m.recoveryGuard.Release(instance.SessionID)
				return
			}
			if errors.Is(err, errTeardownPeerChanged) || errors.Is(err, models.ErrExecutionRotated) {
				m.logger.Warn("exact retained restart recovery owner changed", zap.String("session_id", instance.SessionID), zap.Error(err))
				return
			}
		}
	}()
}
