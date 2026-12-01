package lifecycle

import (
	"context"
	"errors"
	"maps"

	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
)

func (m *Manager) checkpointRecoveredDockerProducer(ctx context.Context, entry *remoteRecoveryRetry, row *models.ExecutorRunning, instance *ExecutorInstance) error {
	_, containerID, ok := remoteDockerRecoveryRequest(row)
	if !ok || row.ID != entry.record.ID || instance.ContainerID != containerID || !row.UpdatedAt.Equal(instance.recoveredDockerVersion) ||
		!sameDockerRecoveryTarget(entry.record, row) {
		return models.ErrExecutionRotated
	}
	producer := getMetadataString(instance.Metadata, metadataAgentctlProducerID)
	if producer == "" && getMetadataString(row.Metadata, metadataAgentctlProducerID) != "" {
		return errors.New("remote Docker recovery lost its authenticated producer")
	}
	if producer != "" && (instance.agentSessionAssociation == nil ||
		instance.agentSessionAssociation.IncarnationID != entry.snapshot.SessionIncarnationID ||
		instance.recoveredDockerIncarnation != entry.snapshot.SessionIncarnationID) {
		return errors.New("remote Docker control inventory and session association do not match the queue incarnation")
	}
	if getMetadataString(row.Metadata, metadataAgentctlProducerID) == producer {
		return nil
	}
	if err := m.validateCurrentRemoteRecoveryOwner(ctx, entry); err != nil {
		return err
	}
	return m.checkpointAuthenticatedRecoveryProducer(ctx, row, instance, producer)
}

func (m *Manager) checkpointAuthenticatedRecoveryProducer(ctx context.Context, row *models.ExecutorRunning, instance *ExecutorInstance, producer string) error {
	writer, ok := m.runningWriter.(interface {
		CheckpointRecoveredDockerProducerIfCurrent(context.Context, *models.ExecutorRunning, *models.HarnessSessionGeneration, string) error
	})
	if !ok || m.streamManager == nil || instance.DeliveryStatus == nil {
		return ErrDurableAdoptionEvidenceUnavailable
	}
	status := instance.DeliveryStatus
	execution := &AgentExecution{SessionID: row.SessionID}
	generation, _, err := restoreStoppedRemoteDeliveryCursor(ctx, execution, instance, m.streamManager.deliveryRepository(), status)
	if err != nil {
		return err
	}
	if instance.agentSessionAssociation.NativeSessionID != generation.NativeSessionID {
		return ErrDurableAdoptionIdentityMismatch
	}
	next := *row
	next.Metadata = capturedAgentctlProducer(maps.Clone(row.Metadata), true, producer)
	if err := writer.CheckpointRecoveredDockerProducerIfCurrent(ctx, &next, generation, status.StreamID); err != nil {
		return err
	}
	if displaced := getMetadataString(row.Metadata, metadataAgentctlProducerID); displaced != "" &&
		displaced != producer && m.backgroundWorkProducerFenced != nil {
		m.backgroundWorkProducerFenced(row.SessionID, displaced)
	}
	return nil
}

func (m *Manager) checkpointDockerInspectionProducer(ctx context.Context, execution *AgentExecution, producer string) error {
	if (execution.RuntimeName != agentruntime.RuntimeDocker && execution.RuntimeName != agentruntime.RuntimeRemoteDocker) ||
		execution.Owner.Kind == ExecutionOwnerRun {
		return nil
	}
	execution.inventoryWriteMu.Lock()
	defer execution.inventoryWriteMu.Unlock()
	if execution.metadataString(metadataAgentctlProducerID) == producer {
		return nil
	}
	tracked, current := m.executionStore.Get(execution.ID)
	if !current || tracked != execution || execution.teardownAttempt.Load() != nil {
		return models.ErrExecutionRotated
	}
	row, _, err := m.readRetainedInventory(ctx, execution.SessionID)
	if err != nil {
		return err
	}
	expected := models.ExecutorRunning{SessionID: execution.SessionID, TaskID: execution.TaskID,
		AgentExecutionID: execution.ID, Runtime: execution.RuntimeName, ContainerID: execution.ContainerID,
		Metadata: execution.MetadataSnapshot()}
	if !sameRemoteRecoveryRecordOwner(&expected, row) || !sameDockerRecoveryTarget(&expected, row) {
		return models.ErrExecutionRotated
	}
	if err := m.checkpointDockerProducer(ctx, row, execution.DeliveryIncarnationID, producer); err != nil {
		return err
	}
	execution.setMetadataValue(metadataAgentctlProducerID, producer)
	return nil
}

func (m *Manager) checkpointDockerProducer(ctx context.Context, row *models.ExecutorRunning, incarnation, producer string) error {
	writer, ok := m.runningWriter.(executorRunningMetadataCASWriter)
	if !ok {
		return errors.New("producer checkpoint requires exact Docker runtime inventory")
	}
	next := *row
	next.Metadata = capturedAgentctlProducer(maps.Clone(row.Metadata), producer != "", producer)
	return writer.CheckpointExecutorRunningMetadataIfCurrent(ctx, &next, incarnation)
}
