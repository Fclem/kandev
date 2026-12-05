package lifecycle

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/retention"
)

// The target survives process and backend restarts with the attempt. A later
// row for the same textual execution cannot lend it a new container or host.
type pendingDockerTeardownOwner struct {
	RowID         string               `json:"row_id"`
	TaskID        string               `json:"task_id"`
	SessionID     string               `json:"session_id"`
	IncarnationID string               `json:"incarnation_id"`
	ExecutionID   string               `json:"execution_id"`
	ContainerID   string               `json:"container_id"`
	Runtime       agentruntime.Runtime `json:"runtime,omitempty"`
	InstanceID    string               `json:"instance_id"`
	Target        map[string]string    `json:"target"`
}

func capturePendingDockerTeardownOwner(row *models.ExecutorRunning, incarnation string) *pendingDockerTeardownOwner {
	containerID, ok := dockerRecoveryContainerRef(row)
	instanceID, err := recordedAgentctlInstanceID(row.Runtime, row.AgentExecutionID, row.Metadata)
	if !ok || containerID == "" || err != nil || incarnation == "" {
		return nil
	}
	owner := &pendingDockerTeardownOwner{RowID: row.ID, TaskID: row.TaskID, SessionID: row.SessionID,
		IncarnationID: incarnation, ExecutionID: row.AgentExecutionID, ContainerID: containerID,
		Runtime: row.Runtime, InstanceID: instanceID, Target: make(map[string]string, len(remoteDockerTargetKeys))}
	for _, key := range remoteDockerTargetKeys {
		owner.Target[key] = getMetadataString(row.Metadata, key)
	}
	return owner
}

func (o *pendingDockerTeardownOwner) matches(row *models.ExecutorRunning) bool {
	runtime := o.Runtime
	if runtime == "" {
		runtime = agentruntime.RuntimeRemoteDocker
	}
	if row == nil || row.ID != o.RowID || row.TaskID != o.TaskID || row.SessionID != o.SessionID || row.AgentExecutionID != o.ExecutionID ||
		row.Runtime != runtime {
		return false
	}
	containerID, ok := dockerRecoveryContainerRef(row)
	instanceID, err := recordedAgentctlInstanceID(row.Runtime, row.AgentExecutionID, row.Metadata)
	if !ok || containerID != o.ContainerID || err != nil || instanceID != o.InstanceID {
		return false
	}
	for _, key := range remoteDockerTargetKeys {
		if o.Target[key] != getMetadataString(row.Metadata, key) {
			return false
		}
	}
	return true
}

func (o *pendingDockerTeardownOwner) identity() sessionDeletionIdentity {
	return sessionDeletionIdentity{taskID: o.TaskID, sessionID: o.SessionID, incarnationID: o.IncarnationID}
}

func (m *Manager) stopPendingRemoteDocker(ctx context.Context, entry *remoteRecoveryRetry, reason string, force bool) (bool, error) {
	if err := m.validatePendingRemoteStopOwner(ctx, entry); err != nil {
		return false, err
	}
	identity := sessionDeletionIdentity{taskID: entry.record.TaskID, sessionID: entry.record.SessionID, incarnationID: entry.snapshot.SessionIncarnationID}
	if scoped, ok := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity); ok && scoped != identity {
		return false, models.ErrExecutionRotated
	}
	if err := m.checkSessionDeletionAdmission(ctx, identity.sessionID, entry.record.AgentExecutionID, true); err != nil {
		return false, err
	}
	row, err := m.deletionStopInventory(ctx, identity, entry.record.AgentExecutionID)
	if err != nil {
		return false, err
	}
	if !sameRemoteRecoveryRecordOwner(entry.record, row) || entry.record.ID != row.ID || !sameDockerRecoveryTarget(entry.record, row) {
		return false, models.ErrExecutionRotated
	}
	return m.stopPendingDockerRow(ctx, entry, identity, row, reason, force)
}

func (m *Manager) stopPendingDockerRow(ctx context.Context, entry *remoteRecoveryRetry, identity sessionDeletionIdentity,
	row *models.ExecutorRunning, reason string, force bool,
) (bool, error) {
	backend, err := m.executorRegistry.GetBackend(row.Runtime)
	if err != nil {
		return false, err
	}
	runtime, ok := backend.(*RemoteDockerExecutor)
	if !ok {
		return false, ErrExecutionTeardownClosing
	}
	record := m.revealRemoteRecoveryCredentials(ctx, row)
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return false, err
	}
	if err := validatePendingDockerClaim(entry.record, row, identity, attempt); err != nil {
		return false, err
	}
	stage := attempt == nil || attempt.PendingDockerOwner == nil
	if attempt == nil {
		producer := getMetadataString(record.Metadata, metadataAgentctlProducerID)
		if producer == "" {
			producer, err = m.selectPendingDockerProducer(ctx, entry, identity, row, record, runtime, reason, force)
			if err != nil || producer == "" {
				return err == nil, err
			}
			record.Metadata[metadataAgentctlProducerID] = producer
		}
		attempt = newPendingDockerStop(producer, reason, force)
	}
	if stage {
		attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, identity.incarnationID)
		if attempt.PendingDockerOwner == nil {
			return false, models.ErrExecutionRotated
		}
		record.Metadata[executionTeardownMetadataKey] = attempt
	}
	return m.continuePendingDockerStop(ctx, entry, row, record, runtime, attempt, stage)
}

func validatePendingDockerClaim(initial, current *models.ExecutorRunning, identity sessionDeletionIdentity, attempt *executionTeardownAttempt) error {
	if attempt == nil || attempt.PendingDockerOwner == nil {
		if getMetadataString(initial.Metadata, metadataAgentctlProducerID) != getMetadataString(current.Metadata, metadataAgentctlProducerID) {
			return models.ErrExecutionRotated
		}
		return nil
	}
	if attempt.PendingDockerOwner.IncarnationID != identity.incarnationID || !attempt.PendingDockerOwner.matches(current) {
		return models.ErrExecutionRotated
	}
	return nil
}

func pendingDockerTeardownMatchesRow(attempt *executionTeardownAttempt, row *models.ExecutorRunning) bool {
	return attempt.PendingDockerOwner == nil || (attempt.PendingDockerOwner.matches(row) &&
		getMetadataString(row.Metadata, metadataAgentctlProducerID) == attempt.Request.ProducerID)
}

func dockerTeardownClaimMatchesRow(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	incarnation := dockerTeardownIncarnation(attempt)
	containerID, validTarget := dockerRecoveryContainerRef(row)
	return validTarget && containerID != "" && incarnation != "" &&
		(attempt.ControlIncarnationID == "" || attempt.ControlIncarnationID == incarnation) &&
		pendingDockerTeardownMatchesRow(attempt, row) &&
		getMetadataString(row.Metadata, metadataAgentctlProducerID) == attempt.Request.ProducerID
}

func newPendingDockerStop(producer, reason string, force bool) *executionTeardownAttempt {
	intent := types.TeardownTerminal
	if !force && !shouldTeardownDockerContainer(reason) {
		intent = types.TeardownRetained
	}
	return &executionTeardownAttempt{
		Request: types.TeardownRequest{AttemptID: uuid.NewString(), ProducerID: producer, Intent: intent},
		Reason:  reason, Force: force, CaptureChild: intent == types.TeardownRetained,
		HardDeadline: time.Now().Add(types.TeardownHardLimit),
	}
}

func (m *Manager) continuePendingDockerStop(ctx context.Context, entry *remoteRecoveryRetry, row, record *models.ExecutorRunning,
	runtime *RemoteDockerExecutor, attempt *executionTeardownAttempt, stage bool,
) (bool, error) {
	instance, _ := runtime.recoverRemoteDockerRecord(ctx, record)
	if instance == nil {
		return false, ErrExecutionTeardownClosing
	}
	keep := false
	defer func() {
		if !keep {
			m.discardRemoteRecoveryInstance(instance)
		}
	}()
	owner := attempt.PendingDockerOwner
	current, err := m.deletionStopInventory(ctx, owner.identity(), owner.ExecutionID)
	if err != nil {
		return false, err
	}
	if !owner.matches(current) || !current.UpdatedAt.Equal(row.UpdatedAt) {
		return false, models.ErrExecutionRotated
	}
	if err := m.checkpointPendingDockerRecovery(ctx, row, record, instance, attempt, stage); err != nil {
		return false, err
	}
	if instance.recoveredContainerAbsent {
		if stage {
			// The initial claim CAS deliberately advanced the observed row.
			staged, err := m.pendingDockerTeardownRow(ctx, attempt)
			if err != nil {
				return false, err
			}
			instance.recoveredDockerVersion = staged.UpdatedAt
		}
		return true, m.completeRecoveredPendingDockerAbsence(ctx, attempt, instance)
	}
	execution, err := buildDockerTeardownContinuation(record, instance)
	if err != nil {
		return false, err
	}
	if err := m.registerRemoteDockerTeardown(entry, execution, attempt); err != nil {
		return false, err
	}
	keep = true
	if _, scoped := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity); scoped {
		return false, m.StopAgentWithReason(ctx, execution.ID, StopReasonSessionDeleted, true)
	}
	return false, m.StopAgentWithReason(ctx, execution.ID, attempt.Reason, attempt.Force)
}

func (m *Manager) checkpointPendingDockerRecovery(ctx context.Context, row, record *models.ExecutorRunning,
	instance *ExecutorInstance, attempt *executionTeardownAttempt, stage bool,
) error {
	if isRemoteDockerRetain(record, attempt) && !instance.recoveredContainerAbsent {
		if instance.recoveredDockerRejected && !HasPersistedExecutionTeardown(row) {
			return ErrExecutionTeardownClosing
		}
		_, err := m.checkpointRecoveredRemoteDockerRetain(ctx, record, instance, attempt, stage)
		return err
	}
	if dockerTeardownClaimMatchesRow(record, attempt) && !instance.recoveredContainerAbsent {
		_, err := m.checkpointDockerControl(ctx, record, instance, attempt, stage)
		return err
	}
	if stage {
		return m.checkpointPendingDockerTeardown(ctx, record, attempt.PendingDockerOwner.IncarnationID)
	}
	return nil
}

func (m *Manager) registerRemoteDockerTeardown(entry *remoteRecoveryRetry, execution *AgentExecution, attempt *executionTeardownAttempt) error {
	if err := m.registerRecoveredRemoteExecution(entry, execution); err != nil {
		return err
	}
	// A fenced continuation is not evidence that the producer is live.
	if dockerTeardownIncarnation(attempt) != "" {
		m.removeRemoteRecovery(entry, true)
	} else {
		m.completeRemoteRecovery(entry)
	}
	m.armExecutionTeardownWaiter(execution)
	return nil
}

func (m *Manager) checkpointPendingDockerTeardown(ctx context.Context, row *models.ExecutorRunning, incarnation string) error {
	store, ok := m.runningWriter.(executorRunningMetadataCASWriter)
	if !ok {
		return errors.New("pending Docker teardown needs exact runtime metadata persistence")
	}
	return store.CheckpointExecutorRunningMetadataIfCurrent(ctx, row, incarnation)
}

func (m *Manager) persistPendingDockerTeardown(ctx context.Context, prior, next *executionTeardownAttempt) error {
	row, err := m.pendingDockerTeardownRow(ctx, prior)
	if err != nil {
		return err
	}
	row.Metadata[executionTeardownMetadataKey] = next
	return m.checkpointPendingDockerTeardown(ctx, row, prior.PendingDockerOwner.IncarnationID)
}

func (m *Manager) pendingDockerTeardownRow(ctx context.Context, attempt *executionTeardownAttempt) (*models.ExecutorRunning, error) {
	owner := attempt.PendingDockerOwner
	row, err := m.deletionStopInventory(ctx, owner.identity(), owner.ExecutionID)
	if err != nil {
		return nil, err
	}
	if !pendingDockerTeardownMatchesRow(attempt, row) {
		return nil, models.ErrExecutionRotated
	}
	stored, err := loadExecutionTeardown(row)
	if err != nil {
		return nil, err
	}
	if !samePendingDockerAttempt(row, stored, attempt) {
		return nil, models.ErrExecutionRotated
	}
	return row, nil
}

func samePendingDockerAttempt(row *models.ExecutorRunning, stored, expected *executionTeardownAttempt) bool {
	return stored != nil && stored.PendingDockerOwner != nil && pendingDockerTeardownMatchesRow(stored, row) &&
		stored.PendingDockerOwner.IncarnationID == expected.PendingDockerOwner.IncarnationID &&
		sameDockerTeardownAttempt(stored, expected) && stored.Confirmed == expected.Confirmed &&
		stored.Disposed == expected.Disposed && stored.AgentStopFailed == expected.AgentStopFailed &&
		stored.Reason == expected.Reason && stored.Force == expected.Force
}

func (m *Manager) checkPendingDockerDispatch(ctx context.Context, attempt *executionTeardownAttempt) error {
	if attempt == nil || attempt.PendingDockerOwner == nil {
		return nil
	}
	_, err := m.pendingDockerTeardownRow(ctx, attempt)
	return err
}

func (m *Manager) completeRecoveredPendingDockerAbsence(ctx context.Context, attempt *executionTeardownAttempt, instance *ExecutorInstance) error {
	row, err := m.pendingDockerTeardownRow(ctx, attempt)
	if err != nil {
		return err
	}
	if !matchesDockerRecoveryVersion(row, instance) {
		return models.ErrExecutionRotated
	}
	next := *attempt
	return m.completeRecoveredTrackedDockerAbsence(
		context.WithValue(ctx, sessionDeletionContextKey{}, attempt.PendingDockerOwner.identity()), row, instance, &next,
	)
}

func (m *Manager) completeRecoveredTrackedDockerAbsence(ctx context.Context, row *models.ExecutorRunning,
	instance *ExecutorInstance, attempt *executionTeardownAttempt,
) error {
	identity, _ := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity)
	if identity.sessionID != row.SessionID || identity.taskID != row.TaskID || identity.incarnationID == "" ||
		(attempt.ControlIncarnationID != "" && attempt.ControlIncarnationID != identity.incarnationID) ||
		getMetadataString(row.Metadata, metadataAgentctlProducerID) != attempt.Request.ProducerID {
		return models.ErrExecutionRotated
	}
	validate := func(ctx context.Context) error { return m.validateObservedDockerRow(ctx, identity, row) }
	if err := m.cleanupRecoveredDockerAbsence(ctx, instance, validate); err != nil {
		return err
	}
	if err := validate(ctx); err != nil {
		return err
	}
	return m.commitExactDockerDisposal(ctx, identity, row, attempt)
}

func (m *Manager) cleanupRecoveredDockerAbsence(ctx context.Context, instance *ExecutorInstance, validate func(context.Context) error) error {
	if instance.cleanupRecoveredDockerAbsence == nil {
		return nil
	}
	ctx, release, err := retention.AcquireMutation(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := m.checkRetainedWorkspaceResource(ctx, instance.TaskID, instance.InstanceID, instance.ContainerID); err != nil {
		return err
	}
	return instance.cleanupRecoveredDockerAbsence(ctx, validate)
}

func (m *Manager) commitExactDockerDisposal(ctx context.Context, identity sessionDeletionIdentity,
	row *models.ExecutorRunning, attempt *executionTeardownAttempt,
) error {
	store, ok := m.runningWriter.(interface {
		CompleteDockerDisposalForIncarnationIfCurrent(context.Context, *models.ExecutorRunning, string, string) error
	})
	if !ok {
		return errors.New("atomic runtime receipt and producer fence persistence required for Docker disposal")
	}
	next := *attempt
	next.Disposed, next.Confirmed = true, true
	observed := *row
	observed.Metadata = maps.Clone(row.Metadata)
	observed.Metadata[executionTeardownMetadataKey] = &next
	if err := store.CompleteDockerDisposalForIncarnationIfCurrent(ctx, &observed, identity.incarnationID, attempt.Request.ProducerID); err != nil {
		return err
	}
	*attempt = next
	if notify := m.backgroundWorkProducerFenced; notify != nil {
		notify(row.SessionID, attempt.Request.ProducerID)
	}
	return nil
}

func (m *Manager) finishRetainedStop(ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt) error {
	if attempt.PendingDockerOwner == nil {
		return m.finishRetainedExecutionTeardown(ctx, execution, attempt)
	}
	row, err := m.pendingDockerTeardownRow(ctx, attempt)
	if err != nil {
		return err
	}
	delete(row.Metadata, executionTeardownMetadataKey)
	return m.completePendingDockerRow(ctx, row, attempt.PendingDockerOwner.IncarnationID)
}

func (m *Manager) completePendingDockerRow(ctx context.Context, row *models.ExecutorRunning, incarnation string) error {
	store, ok := m.runningWriter.(interface {
		CompleteDockerTeardownForIncarnationIfCurrent(context.Context, *models.ExecutorRunning, string) error
	})
	if !ok {
		return errors.New("pending Docker teardown needs exact runtime completion persistence")
	}
	return store.CompleteDockerTeardownForIncarnationIfCurrent(ctx, row, incarnation)
}

func (m *Manager) selectPendingDockerProducer(ctx context.Context, entry *remoteRecoveryRetry, identity sessionDeletionIdentity,
	row, record *models.ExecutorRunning, runtime *RemoteDockerExecutor, reason string, force bool,
) (string, error) {
	req, containerID, ok := remoteDockerRecoveryRequest(record)
	if !ok {
		return "", models.ErrExecutionRotated
	}
	if force || shouldTeardownDockerContainer(reason) {
		return m.resolveUpgradedDockerOwner(ctx, identity, runtime, row, record)
	}
	access, closeAccess, err := runtime.openUpgradedDockerPeer(ctx, req, containerID)
	if err != nil {
		return "", err
	}
	peer, control, err := classifyUpgradedDockerPeer(ctx, access, record)
	if control != nil {
		control.Close()
	}
	closeAccess()
	if err != nil {
		return "", err
	}
	switch peer.kind {
	case upgradedDockerGuarded:
		return peer.producerID, nil
	case upgradedDockerAbsent, upgradedDockerExited:
		return "", m.finishLegacyPendingDockerStop(ctx, identity, row)
	case upgradedDockerLegacy:
		return "", m.stopLegacyPendingDockerChild(ctx, entry, identity, row, record, runtime)
	}
	return "", ErrExecutionTeardownClosing
}

func (m *Manager) stopLegacyPendingDockerChild(ctx context.Context, entry *remoteRecoveryRetry, identity sessionDeletionIdentity,
	row, record *models.ExecutorRunning, runtime *RemoteDockerExecutor,
) error {
	instance, _ := runtime.recoverRemoteDockerRecord(ctx, record)
	if instance == nil {
		return ErrExecutionTeardownClosing
	}
	defer m.discardRemoteRecoveryInstance(instance)
	if getMetadataString(instance.Metadata, metadataAgentctlProducerID) != "" {
		return models.ErrExecutionRotated
	}
	if err := m.proveRecoveredRemoteInstance(ctx, entry, instance); err != nil {
		return err
	}
	if instance.agentSessionAssociation.IncarnationID != identity.incarnationID {
		return models.ErrExecutionRotated
	}
	if err := m.validateObservedDockerRow(ctx, identity, row); err != nil {
		return err
	}
	if err := instance.Client.Stop(ctx); err != nil {
		return err
	}
	return m.finishLegacyPendingDockerStop(ctx, identity, row)
}

func (m *Manager) finishLegacyPendingDockerStop(ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning) error {
	if err := m.validateObservedDockerRow(ctx, identity, row); err != nil {
		return err
	}
	return m.completePendingDockerRow(ctx, row, identity.incarnationID)
}

func (m *Manager) validateObservedDockerRow(ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning) error {
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return err
	}
	if current == nil || current.ID != row.ID || !current.UpdatedAt.Equal(row.UpdatedAt) || !sameDockerRecoveryTarget(row, current) {
		return models.ErrExecutionRotated
	}
	return nil
}
