package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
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

func (m *Manager) finishStartupRetainedRestart(ctx context.Context, instance *ExecutorInstance, row *models.ExecutorRunning) {
	err := m.recoverRetainedRestart(ctx, row, instance)
	m.discardRemoteRecoveryInstance(instance)
	if err != nil {
		m.armRetainedRestartRecovery(row)
		return
	}
	m.recoveryGuard.Release(row.SessionID)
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
			if restartOwnsRemoteRecovery(row) && !remoteRecoveryOwnerUnsupported(row) {
				m.queueRemoteRecovery(row, nil)
			}
			pending = append(pending, row)
		}
	}
	return pending, nil
}

func restartOwnsRemoteRecovery(row *models.ExecutorRunning) bool {
	return hasRetainedRestart(row) && (row.Runtime == agentruntime.RuntimeKubernetes || row.Runtime == agentruntime.RuntimeRemoteDocker)
}

func (m *Manager) startupRemoteRetainedRestarts(ctx context.Context, pending []*models.ExecutorRunning) []*models.ExecutorRunning {
	var candidates []*models.ExecutorRunning
	for _, row := range pending {
		if !restartOwnsRemoteRecovery(row) || remoteRecoveryOwnerUnsupported(row) {
			continue
		}
		saved, err := loadRetainedRestart(row.Metadata)
		if err != nil || saved == nil {
			continue
		}
		current, _, err := m.readRetainedRestartOwner(ctx, row, saved)
		if err == nil {
			candidates = append(candidates, m.revealRemoteRecoveryCredentials(ctx, current))
		}
	}
	return candidates
}

func matchesRestartRecoveryInventory(row *models.ExecutorRunning, candidate *agentctl.InstanceInfo) bool {
	attempt, err := loadRetainedRestart(row.Metadata)
	return err == nil && attempt != nil && candidate != nil && candidate.Port > 0 && candidate.Port <= 65535 && candidate.GuardedDispose &&
		candidate.ProducerID == attempt.Request.ProducerID && candidate.ChildGeneration == attempt.Request.ChildGeneration &&
		candidate.QueueIncarnationID == attempt.IncarnationID
}

// A cold continuation may seal or read an exact claim, but must never send a
// stop. A verified reap completes the saved row without disposing the helper.
func (m *Manager) recoverRetainedRestart(ctx context.Context, expected *models.ExecutorRunning, instance *ExecutorInstance) error {
	if instance == nil || instance.Client == nil {
		return ErrExecutionTeardownClosing
	}
	if !matchesRestartRecoveryInstance(expected, instance) {
		return models.ErrExecutionRotated
	}
	saved, err := loadRetainedRestart(expected.Metadata)
	if err != nil || saved == nil {
		return errors.Join(models.ErrExecutionRotated, err)
	}
	row, attempt, err := m.readRetainedRestartOwner(ctx, expected, saved)
	if err != nil {
		return err
	}
	checkOwner := func() error {
		current, stored, err := m.readRetainedRestartOwner(ctx, expected, attempt)
		if err == nil {
			row, attempt = current, stored
		}
		return err
	}
	result, err := readOrSealRestartStop(ctx, instance.Client, attempt, checkOwner)
	if err != nil {
		return err
	}
	if result.State == types.TeardownSealed {
		return m.checkpointRecoveredRestart(ctx, row, attempt, nil, false)
	}
	if !attempt.Admitted {
		admitted := *attempt
		admitted.Admitted = true
		if err := m.checkpointRecoveredRestart(ctx, row, attempt, &admitted, false); err != nil {
			return err
		}
		if err := checkOwner(); err != nil {
			return err
		}
	}
	if err := m.reconcileRetainedRestartReap(ctx, instance, attempt, result, checkOwner); err != nil {
		return err
	}
	if err := checkOwner(); err != nil {
		return err
	}
	return m.checkpointRecoveredRestart(ctx, row, attempt, nil, true)
}

// The row revision also tracks unrelated writes, including resume evidence.
// Only a displaced exact claim is terminal for the retry owner.
func (m *Manager) checkpointRecoveredRestart(ctx context.Context, row *models.ExecutorRunning, prior, next *retainedRestartStop, stopped bool) error {
	if next == nil && !stopped && prior.Admitted {
		return errTeardownPeerChanged
	}
	err := m.checkpointRetainedRestart(ctx, row, prior, next, stopped)
	if !errors.Is(err, models.ErrExecutionRotated) {
		return err
	}
	if _, _, ownerErr := m.readRetainedRestartOwner(ctx, row, prior); ownerErr != nil {
		return ownerErr
	}
	return ErrExecutionTeardownClosing
}

func (m *Manager) reconcileRetainedRestartReap(ctx context.Context, instance *ExecutorInstance, attempt *retainedRestartStop, result types.TeardownResult, checkOwner func() error) error {
	if !result.Reaped || result.JournalIOStalled {
		return ErrExecutionTeardownClosing
	}
	execution := restartReplayExecution(instance, attempt)
	if !result.FlushComplete {
		if err := m.replayRetainedRestart(ctx, execution, instance, attempt, checkOwner); err != nil {
			return err
		}
		// Appending the exact source's remaining slots and recording its ACK
		// is still the agentctl attempt's responsibility.
		return ErrExecutionTeardownClosing
	}
	return verifyRestartReap(ctx, execution, instance.Client, result)
}

func matchesRestartRecoveryInstance(row *models.ExecutorRunning, instance *ExecutorInstance) bool {
	return row != nil && instance.InstanceID == row.AgentExecutionID && instance.TaskID == row.TaskID &&
		instance.SessionID == row.SessionID && instance.RuntimeName == row.Runtime && instance.ContainerID == row.ContainerID
}

func matchesRetainedRestartRow(expected, current *models.ExecutorRunning) bool {
	if !sameRemoteRecoveryRecordOwner(expected, current) || expected.ContainerID != current.ContainerID ||
		(expected.ID != "" && expected.ID != current.ID) ||
		(expected.ExecutorID != "" && expected.ExecutorID != current.ExecutorID) {
		return false
	}
	if expected.ID != "" && expected.Runtime == agentruntime.RuntimeKubernetes {
		// The cold recovery connection targets the recorded Pod, not the
		// generic ContainerID field copied into its recovered instance.
		for _, key := range [...]string{MetadataKeyKubernetesNamespace, MetadataKeyKubernetesPodName, MetadataKeyKubernetesPodUID} {
			if getMetadataString(expected.Metadata, key) != getMetadataString(current.Metadata, key) {
				return false
			}
		}
	}
	return true
}

func (m *Manager) readRetainedRestartOwner(ctx context.Context, expected *models.ExecutorRunning, saved *retainedRestartStop) (*models.ExecutorRunning, *retainedRestartStop, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	row, _, err := m.readRetainedInventory(ctx, expected.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if !matchesRetainedRestartRow(expected, row) {
		return nil, nil, models.ErrExecutionRotated
	}
	stored, err := loadRetainedRestart(row.Metadata)
	if err != nil {
		return nil, nil, errors.Join(ErrExecutionTeardownClosing, err)
	}
	if !sameRetainedRestart(saved, stored) || (saved.Admitted && !stored.Admitted) || HasPersistedExecutionTeardown(row) {
		return nil, nil, models.ErrExecutionRotated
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
	if errors.Is(err, models.ErrTaskSessionNotFound) {
		return models.ErrExecutionRotated
	}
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

func (m *Manager) replayRetainedRestart(ctx context.Context, execution *AgentExecution, instance *ExecutorInstance, attempt *retainedRestartStop, checkOwner func() error) error {
	if execution.DeliveryMode != DurableDeliveryV1 {
		return nil
	}
	status, err := instance.Client.ProbeDeliveryStatus(ctx, execution.DeliveryStreamID)
	if err != nil {
		return err
	}
	if status.ProcessManagerID != attempt.Request.ProducerID {
		return errTeardownPeerChanged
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
	if err := m.streamManager.replayRecoveredDelivery(ctx, execution, true, checkOwner); err != nil {
		return err
	}
	peer := recoveredReplayClient{
		execution: execution, client: instance.Client,
		beforeAck: func(ctx context.Context) error {
			if err := verifyRestartReplayPeer(ctx, instance.Client, execution, attempt); err != nil {
				return err
			}
			return checkOwner()
		},
	}
	return m.deliveryJournalReleaser().acknowledge(ctx, peer, execution.DeliveryStreamID, execution.DeliveryReplayCursor)
}

func verifyRestartReplayPeer(ctx context.Context, client *agentctl.Client, execution *AgentExecution, attempt *retainedRestartStop) error {
	inventory, err := client.GetTeardownInventory(ctx)
	if err != nil {
		return err
	}
	if inventory.ProducerID != attempt.Request.ProducerID || inventory.ChildGeneration != attempt.Request.ChildGeneration {
		return errTeardownPeerChanged
	}
	status, err := client.ProbeDeliveryStatus(ctx, execution.DeliveryStreamID)
	if err != nil {
		return err
	}
	if validateAuthenticatedDeliveryDescriptor(execution, status) != nil ||
		status.ProcessManagerID != attempt.Request.ProducerID {
		return errTeardownPeerChanged
	}
	if err := validateRecoveredStream(status); err != nil {
		return err
	}
	if status.Stream == nil || status.Stream.HighWater < execution.DeliveryReplayCursor {
		return errors.New("retained restart journal no longer covers the replay prefix")
	}
	return nil
}

func (m *Manager) armRetainedRestartRecovery(row *models.ExecutorRunning) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-ticker.C:
			}
			ctx, cancel := context.WithTimeout(m.stopContext, types.TeardownDrainBudget)
			err := m.retryRetainedRestart(ctx, row)
			cancel()
			if err == nil {
				m.recoveryGuard.Release(row.SessionID)
				return
			}
			if errors.Is(err, errTeardownPeerChanged) || errors.Is(err, models.ErrExecutionRotated) {
				m.logger.Warn("exact retained restart recovery owner changed", zap.String("session_id", row.SessionID), zap.Error(err))
				return
			}
		}
	}()
}

func (m *Manager) retryRetainedRestart(ctx context.Context, expected *models.ExecutorRunning) error {
	saved, err := loadRetainedRestart(expected.Metadata)
	if err != nil || saved == nil {
		return errors.Join(models.ErrExecutionRotated, err)
	}
	row, _, err := m.readRetainedRestartOwner(ctx, expected, saved)
	if err != nil {
		return err
	}
	backend, err := m.executorRegistry.GetBackend(row.Runtime)
	if err != nil {
		return err
	}
	if standalone, ok := backend.(*StandaloneExecutor); ok {
		instance, err := standalone.recoverStandaloneRestart(ctx, row)
		if err != nil {
			return err
		}
		defer m.discardRemoteRecoveryInstance(instance)
		return m.recoverRetainedRestart(ctx, expected, instance)
	}
	instances, err := backend.RecoverInstances(ctx, []*models.ExecutorRunning{m.revealRemoteRecoveryCredentials(ctx, row)})
	defer m.discardRemoteRecoveryInstances(instances)
	if err != nil {
		return err
	}
	return m.recoverRetainedRestart(ctx, expected, exactRecoveredRemoteInstance(instances, row))
}
