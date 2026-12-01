package lifecycle

import (
	"context"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	agentctltypes "github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
)

// SetBackgroundWorkProducerInstanceResolved wires exact runtime evidence
// before recovery and lifecycle workers start. producerID is the producer
// captured on the resolved owner, or empty when the owner carried none.
func (m *Manager) SetBackgroundWorkProducerInstanceResolved(notify func(sessionID, incarnationID, instanceID, producerID string, absent bool)) {
	m.backgroundWorkProducerInstanceResolved = notify
}

func (m *Manager) notifyBackgroundWorkProducerInstanceResolved(sessionID, incarnationID, instanceID string, metadata map[string]interface{}, absent bool) {
	if notify := m.backgroundWorkProducerInstanceResolved; notify != nil {
		notify(sessionID, incarnationID, instanceID, getMetadataString(metadata, metadataAgentctlProducerID), absent)
	}
}

// SetBackgroundWorkProducerFenced schedules settlement after a producer fence
// commits with a replacement runtime owner.
func (m *Manager) SetBackgroundWorkProducerFenced(notify func(sessionID, producerID string)) {
	m.backgroundWorkProducerFenced = notify
}

// SetBackgroundWorkProducerDisposed installs the durable exact-producer
// fence writer used before acknowledging disposal receipts.
func (m *Manager) SetBackgroundWorkProducerDisposed(notify func(context.Context, string, string) error) {
	m.backgroundWorkProducerDisposed = notify
	if m.executorRegistry == nil {
		return
	}
	callback := func(ctx context.Context, sessionID string, result agentctltypes.TeardownResult) error {
		if notify == nil {
			return nil
		}
		return notify(ctx, sessionID, result.ProducerID)
	}
	for _, runtime := range m.executorRegistry.List() {
		backend, err := m.executorRegistry.GetBackend(runtime)
		if err != nil {
			continue
		}
		switch b := backend.(type) {
		case *DockerExecutor:
			b.producerDisposed = callback
		case *StandaloneExecutor:
			b.producerDisposed = callback
		case *KubernetesExecutor:
			b.producerDisposed = callback
		}
	}
}

// ProbeBackgroundWorkProducer probes one exact background-work producer
// through the agentctl instance that reported it, never the session's current
// execution. The instance is alive for the producer when it reports the same
// process-manager ID, and the producer is dead when the instance reports
// another one. An untracked instance or a failed probe is inconclusive.
func (m *Manager) ProbeBackgroundWorkProducer(
	ctx context.Context, instanceID, producerID string,
) (alive, dead bool, err error) {
	execution, ok := m.executionStore.Get(instanceID)
	if !ok || producerID == "" || execution.teardownAttempt.Load() != nil {
		return false, false, nil
	}
	client, release := execution.AcquireAgentCtlClient()
	if client == nil {
		return false, false, nil
	}
	defer release()
	status, err := client.GetDeliveryStatus(ctx, execution.DeliveryStreamID)
	if err != nil || status == nil || status.ProcessManagerID == "" {
		return false, false, err
	}
	if err := validateAuthenticatedDeliveryDescriptor(execution, status); err != nil {
		return false, false, err
	}
	if status.ProcessManagerID == producerID {
		return true, false, nil
	}
	return false, true, nil
}

// ProbeRetainedBackgroundWorkProducer reads a detached Docker owner's authenticated
// inventory without starting a child, attaching a stream, or reading bbolt.
func (m *Manager) ProbeRetainedBackgroundWorkProducer(
	parent context.Context, producer *models.BackgroundWorkProducer,
) (alive, dead bool, err error) {
	if !completeBackgroundWorkProducerReference(producer) || m.executorRegistry == nil {
		return false, false, nil
	}
	ctx, cancel := m.remoteAttemptContext(parent)
	defer cancel()
	row, _, err := m.readRetainedInventory(ctx, producer.SessionID)
	if err != nil || !m.detachedDockerProducerOwner(row, producer) {
		return false, false, err
	}
	identity, err := m.retainedDockerProducerIdentity(ctx, row, producer.StreamID)
	if err != nil || identity.incarnationID == "" {
		return false, false, err
	}
	verdict, err := m.readRetainedDockerProducer(ctx, row, identity, producer.ProducerID)
	if err != nil || verdict == models.ProcessLivenessUnknown {
		return false, false, err
	}
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil || !m.detachedDockerProducerOwner(current, producer) || current.ID != row.ID ||
		!current.UpdatedAt.Equal(row.UpdatedAt) || !sameDockerRecoveryTarget(row, current) {
		return false, false, err
	}
	return verdict == models.ProcessLivenessAlive, verdict == models.ProcessLivenessDead, nil
}

func completeBackgroundWorkProducerReference(producer *models.BackgroundWorkProducer) bool {
	return producer != nil && producer.SessionID != "" && producer.ProducerID != "" &&
		producer.InstanceID != "" && producer.StreamID != ""
}

func (m *Manager) detachedDockerProducerOwner(row *models.ExecutorRunning, producer *models.BackgroundWorkProducer) bool {
	if row == nil || row.AgentExecutionID != producer.InstanceID || remoteRecoveryOwnerUnsupported(row) || legacyDockerCleanupClaimed(row) {
		return false
	}
	if _, tracked := m.executionStore.GetBySessionID(row.SessionID); tracked || m.pendingRemoteRecoveryForSession(row.SessionID) != nil {
		return false
	}
	if !m.probeDetachedDockerStatus(row) {
		return false
	}
	if captured := getMetadataString(row.Metadata, metadataAgentctlProducerID); captured != "" && captured != producer.ProducerID {
		return false
	}
	attempt, err := loadExecutionTeardown(row)
	return err == nil && (attempt == nil ||
		(row.Status == models.ExecutorRunningStatusStopped && confirmedRetainedProducer(attempt, producer.ProducerID)))
}

func (m *Manager) probeDetachedDockerStatus(row *models.ExecutorRunning) bool {
	switch row.Runtime {
	case agentruntime.RuntimeDocker:
		return row.Status == models.ExecutorRunningStatusStopped ||
			(row.Status == models.ExecutorRunningStatusRunning && m.recoveryComplete.Load())
	case agentruntime.RuntimeRemoteDocker:
		return row.Status == models.ExecutorRunningStatusStopped
	default:
		return false
	}
}

func confirmedRetainedProducer(attempt *executionTeardownAttempt, producer string) bool {
	return attempt.Confirmed && !attempt.Disposed && !attempt.AgentStopFailed &&
		attempt.Request.Intent == agentctltypes.TeardownRetained && attempt.Request.ProducerID == producer
}

func (m *Manager) retainedDockerProducerIdentity(
	ctx context.Context, row *models.ExecutorRunning, streamID string,
) (sessionDeletionIdentity, error) {
	store, ok := m.runningWriter.(interface {
		GetAgentDeliveryCursor(context.Context, string) (*models.AgentDeliveryCursor, error)
		GetTaskSession(context.Context, string) (*models.TaskSession, error)
	})
	if !ok {
		return sessionDeletionIdentity{}, nil
	}
	cursor, err := store.GetAgentDeliveryCursor(ctx, streamID)
	if err != nil || cursor == nil || cursor.SessionID != row.SessionID || cursor.IncarnationID == "" {
		return sessionDeletionIdentity{}, err
	}
	session, err := store.GetTaskSession(ctx, row.SessionID)
	if err != nil || session == nil || session.TaskID != row.TaskID || session.QueueIncarnationID != cursor.IncarnationID {
		return sessionDeletionIdentity{}, err
	}
	return sessionDeletionIdentity{sessionID: row.SessionID, taskID: row.TaskID, incarnationID: cursor.IncarnationID}, nil
}

func (m *Manager) readRetainedDockerProducer(
	ctx context.Context, row *models.ExecutorRunning, identity sessionDeletionIdentity, producerID string,
) (models.ProcessLiveness, error) {
	backend, err := m.executorRegistry.GetBackend(row.Runtime)
	if err != nil {
		return models.ProcessLivenessUnknown, err
	}
	opener, ok := backend.(upgradedDockerPeerOpener)
	if !ok {
		return models.ProcessLivenessUnknown, nil
	}
	record := *row
	record.TransientAuthToken = m.revealRuntimeSecret(ctx, row.Metadata, MetadataKeyAuthTokenSecret)
	req, containerID, ok := remoteDockerRecoveryRequest(&record)
	if !ok {
		return models.ProcessLivenessUnknown, nil
	}
	access, closeAccess, err := opener.openUpgradedDockerPeer(ctx, req, containerID)
	if err != nil {
		return models.ProcessLivenessUnknown, err
	}
	defer closeAccess()
	switch verifyLiveRemoteDockerContainer(ctx, access.client, containerID) {
	case RecoveryOutcomeRecordedResourceAbsent, RecoveryOutcomeNoMatchingInstance:
		if getMetadataString(row.Metadata, metadataAgentctlProducerID) == producerID {
			return models.ProcessLivenessDead, nil
		}
		return models.ProcessLivenessUnknown, nil
	case "":
	default:
		return models.ProcessLivenessUnknown, nil
	}
	// This probe cannot consume the one-shot bootstrap nonce.
	if req.AuthToken == "" {
		return models.ProcessLivenessUnknown, nil
	}
	control, err := access.control()
	if err != nil {
		return models.ProcessLivenessUnknown, err
	}
	defer control.Close()
	info, err := control.GetInstance(ctx, remoteDockerAgentctlInstanceID(req))
	if err != nil || !matchesRetainedProducerInventory(info, row, req, identity.incarnationID, producerID) ||
		(row.Status == models.ExecutorRunningStatusRunning && dockerProducerTeardownActive(info)) {
		return models.ProcessLivenessUnknown, nil
	}
	return models.ProcessLivenessAlive, nil
}

func matchesRetainedProducerInventory(info *agentctl.InstanceInfo, row *models.ExecutorRunning, req *ExecutorCreateRequest, incarnation, producer string) bool {
	return sameRemoteDockerInstance(info, row, req) &&
		info.GuardedDispose && info.ProducerID == producer && info.QueueIncarnationID == incarnation
}

func dockerProducerTeardownActive(info *agentctl.InstanceInfo) bool {
	if info.JournalHeldPath != "" || info.Status == instanceStatusStopping ||
		info.Status == string(agentctltypes.TeardownClosing) || info.Status == string(agentctltypes.TeardownAbandoned) {
		return true
	}
	for _, attempt := range info.TeardownAttempts {
		if attempt.State == agentctltypes.TeardownRunning || attempt.State == agentctltypes.TeardownClosing {
			return true
		}
	}
	return false
}
