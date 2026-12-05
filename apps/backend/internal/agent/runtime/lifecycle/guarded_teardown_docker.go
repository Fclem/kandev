package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

func buildDockerTeardownContinuation(row *models.ExecutorRunning, instance *ExecutorInstance) (*AgentExecution, error) {
	current, err := validateDockerTeardownRecovery(row, instance)
	if err != nil {
		return nil, err
	}
	var execution *AgentExecution
	if instance.recoveredControlOffline {
		current.ControlOffline = true
		execution = &AgentExecution{
			ID: row.AgentExecutionID, TaskID: row.TaskID, SessionID: row.SessionID, RuntimeName: row.Runtime,
			ContainerID: instance.ContainerID, WorkspacePath: row.WorktreePath, Status: v1.AgentStatusRunning, metadata: row.Metadata,
		}
		execution.restoreIdleActivity(row.Metadata)
	} else {
		execution, err = buildExecutionTeardownContinuation(instance)
		if err != nil {
			return nil, err
		}
	}
	if instance.recoveredDockerIncarnation != "" {
		current.controlStopResult = instance.recoveredDockerStop
	}
	execution.teardownAttempt.Store(current)
	execution.AgentProfileID = row.ExecutionProfileID
	execution.DeliveryIncarnationID = dockerTeardownIncarnation(current)
	if execution.DeliveryIncarnationID == "" && instance.recoveredDockerStop != nil {
		execution.DeliveryIncarnationID = instance.recoveredDockerIncarnation
	}
	return execution, nil
}

func validateDockerTeardownRecovery(row *models.ExecutorRunning, instance *ExecutorInstance) (*executionTeardownAttempt, error) {
	_, containerID, validContainer := remoteDockerRecoveryRequest(row)
	if !validContainer || row.SessionID != instance.SessionID || row.TaskID != instance.TaskID ||
		row.AgentExecutionID != instance.InstanceID || row.Runtime != instance.RuntimeName || containerID != instance.ContainerID {
		return nil, models.ErrExecutionRotated
	}
	if err := validateAttachedRemoteAgentctlIdentity(row, instance); err != nil {
		return nil, err
	}
	current, err := loadExecutionTeardown(row)
	if err != nil {
		return nil, err
	}
	attached, err := loadExecutionTeardown(&models.ExecutorRunning{Metadata: instance.Metadata})
	if err != nil {
		return nil, err
	}
	if current == nil || attached == nil || current.Disposed || current.Request != attached.Request ||
		!current.HardDeadline.Equal(attached.HardDeadline) {
		return nil, models.ErrExecutionRotated
	}
	return current, nil
}

func (a *executionTeardownAttempt) dockerRetainPhase() bool {
	return a.Request.Intent == types.TeardownRetained || a.Request.Intent == types.TeardownDrainOnly
}

// The saved stop reason and force decision select Engine removal. The RPC
// phase only identifies which agentctl receipt can advance the attempt.
func (a *executionTeardownAttempt) retainsDockerContainer() bool {
	return a.dockerRetainPhase() && !a.Force && !shouldRunExecutorCleanup(a.Reason)
}

func qualifiedDockerDrainOnly(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	return attempt.Request.Intent == types.TeardownDrainOnly && !attempt.CaptureChild &&
		attempt.Request.ChildGeneration != 0 && dockerTeardownClaimMatchesRow(row, attempt)
}

func retainsStoppedRuntime(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	if exactDockerTeardownTarget(execution) {
		return attempt.retainsDockerContainer()
	}
	return attempt.Request.Intent == types.TeardownRetained
}

func authorizedDockerStopOnly(attempt *executionTeardownAttempt) bool {
	return attempt.Confirmed && attempt.AgentStopFailed && attempt.retainsDockerContainer()
}

func needsDockerFallbackRecheck(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return attempt != nil && attempt.Confirmed && !attempt.Disposed &&
		exactDockerTeardownTarget(execution) && dockerTeardownIncarnation(attempt) != "" && unreportedDockerFallback(attempt)
}

func keepsDockerTeardownReceipt(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return attempt != nil && (attempt.PendingDockerOwner != nil ||
		(attempt.Disposed && attempt.ControlIncarnationID != "" && tracksDockerDisposalRow(execution, attempt)))
}

func tracksDockerDisposalRow(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return execution.RuntimeName == agentruntime.RuntimeDocker ||
		(execution.RuntimeName == agentruntime.RuntimeRemoteDocker && execution.Owner.Kind != ExecutionOwnerRun &&
			attempt.PendingDockerOwner == nil && attempt.Request.Intent == types.TeardownTerminal &&
			attempt.Force && attempt.Reason == StopReasonSessionDeleted)
}

func executionTeardownCanForceContainer(execution *AgentExecution, attempt *executionTeardownAttempt, stopErr error) bool {
	if execution.RuntimeName == agentruntime.RuntimeRemoteDocker && attempt.Request.Intent == types.TeardownRetained &&
		!errors.Is(stopErr, errDockerTeardownControlOffline) {
		return false
	}
	return executionTeardownFallbackEligible(execution, attempt, stopErr)
}

func exactDockerTeardownTarget(execution *AgentExecution) bool {
	return execution.ContainerID != "" && (execution.RuntimeName == agentruntime.RuntimeDocker || execution.RuntimeName == agentruntime.RuntimeRemoteDocker)
}

func executionTeardownFallbackEligible(execution *AgentExecution, attempt *executionTeardownAttempt, stopErr error) bool {
	// A container ID is an exact destructive target, unlike a reusable
	// listener address or standalone instance ID.
	var rejected *agentctl.TeardownHTTPError
	if errors.As(stopErr, &rejected) && rejected.Status == http.StatusConflict {
		return false
	}
	if !exactDockerTeardownTarget(execution) || time.Now().Before(attempt.HardDeadline) ||
		attempt.StopReport == retainedStopRejected || teardownIdentityRejected(stopErr) ||
		errors.Is(stopErr, models.ErrExecutionRotated) {
		return false
	}
	if attempt.PendingDockerOwner != nil && stopErr != nil && !teardownAttemptUnreported(stopErr) {
		return false
	}
	if attempt.Request.Intent == types.TeardownDrainOnly {
		return dockerDrainFallbackAuthorized(attempt, stopErr)
	}
	return dockerStopFallbackAuthorized(execution, attempt, stopErr)
}

func dockerDrainFallbackAuthorized(attempt *executionTeardownAttempt, stopErr error) bool {
	return (attempt.Force || shouldRunExecutorCleanup(attempt.Reason)) &&
		attempt.StopReport != retainedStopRejected && attempt.RetainedState == "" &&
		!remoteDockerRetainRefused(stopErr) && teardownAttemptUnreported(stopErr)
}

func (m *Manager) restoreLocalDockerTeardown(ctx context.Context, instance *ExecutorInstance) error {
	row, _, err := m.readRetainedInventory(ctx, instance.SessionID)
	if err != nil {
		return err
	}
	if row == nil {
		return models.ErrExecutionRotated
	}
	if instance.recoveredDockerExited {
		attempt, err := loadExecutionTeardown(row)
		if err != nil {
			return err
		}
		if attempt == nil || attempt.retainsDockerContainer() {
			return m.completeRecoveredLocalDockerStop(ctx, row, instance)
		}
	}
	if instance.recoveredContainerAbsent {
		return m.commitDockerTeardownAbsence(ctx, row, instance)
	}
	execution, err := buildDockerTeardownContinuation(row, instance)
	if err != nil {
		return err
	}
	attempt, err := m.checkpointLocalDockerControl(ctx, row, instance, execution.teardownAttempt.Load(), false)
	if err != nil {
		return err
	}
	execution.teardownAttempt.Store(attempt)
	if err := m.executionStore.Add(execution); err != nil {
		return err
	}
	m.armExecutionTeardownWaiter(execution)
	return nil
}

func matchesLocalDockerRecoveryVersion(row *models.ExecutorRunning, instance *ExecutorInstance) bool {
	return row.ID == instance.recoveredDockerRowID && row.UpdatedAt.Equal(instance.recoveredDockerVersion)
}

func (m *Manager) validateLocalDockerControlRecovery(ctx context.Context, row *models.ExecutorRunning,
	instance *ExecutorInstance, attempt *executionTeardownAttempt,
) error {
	if !matchesLocalDockerRecoveryVersion(row, instance) || !dockerTeardownClaimMatchesRow(row, attempt) {
		return models.ErrExecutionRotated
	}
	identity := sessionDeletionIdentity{taskID: row.TaskID, sessionID: row.SessionID, incarnationID: dockerTeardownIncarnation(attempt)}
	return m.validateObservedDockerRow(ctx, identity, row)
}

func (m *Manager) completeRecoveredLocalDockerStop(ctx context.Context, row *models.ExecutorRunning, instance *ExecutorInstance) error {
	if !matchesLocalDockerRecoveryVersion(row, instance) {
		return models.ErrExecutionRotated
	}
	attempt, err := validateDockerTeardownRecovery(row, instance)
	if err != nil {
		return err
	}
	if !authorizedDockerStopOnly(attempt) || !dockerTeardownClaimMatchesRow(row, attempt) {
		return models.ErrExecutionRotated
	}
	if attempt.IdleSuspension != nil {
		return completeDockerIdleSuspension(ctx, m.runningWriter, row, attempt)
	}
	delete(row.Metadata, executionTeardownMetadataKey)
	return m.completePendingDockerRow(ctx, row, dockerTeardownIncarnation(attempt))
}

func (m *Manager) dockerStopTargetValidator(execution *AgentExecution, instance *ExecutorInstance, attempt *executionTeardownAttempt) func(context.Context) error {
	if attempt != nil && attempt.PendingDockerOwner != nil {
		return func(ctx context.Context) error { return m.checkPendingDockerDispatch(ctx, attempt) }
	}
	localGuard := execution.RuntimeName == agentruntime.RuntimeDocker && attempt != nil && attempt.ControlIncarnationID != ""
	remoteGuard := execution.RuntimeName == agentruntime.RuntimeRemoteDocker &&
		(shouldRunExecutorCleanup(instance.StopReason) || (attempt != nil && attempt.ControlIncarnationID != ""))
	if !localGuard && !remoteGuard {
		return nil
	}
	return func(ctx context.Context) error {
		return m.validateTrackedDockerStopTarget(ctx, execution, instance, attempt, localGuard)
	}
}

func (m *Manager) validateTrackedDockerStopTarget(ctx context.Context, execution *AgentExecution,
	instance *ExecutorInstance, attempt *executionTeardownAttempt, localGuard bool,
) error {
	if current, ok := m.executionStore.Get(execution.ID); !ok || current != execution {
		return models.ErrExecutionRotated
	}
	identity, scoped := remoteDockerStopIdentity(ctx, instance, attempt)
	if !scoped {
		return nil
	}
	row, err := m.deletionStopInventory(ctx, identity, execution.ID)
	if err != nil {
		return err
	}
	expected := &models.ExecutorRunning{Runtime: execution.RuntimeName, AgentExecutionID: instance.InstanceID,
		TaskID: instance.TaskID, SessionID: instance.SessionID, ContainerID: instance.ContainerID, Metadata: instance.Metadata}
	if !sameRemoteRecoveryRecordOwner(expected, row) || !sameDockerRecoveryTarget(expected, row) {
		return models.ErrExecutionRotated
	}
	if localGuard && !matchesTrackedDockerStop(row, attempt) {
		return models.ErrExecutionRotated
	}
	return nil
}

func matchesTrackedDockerStop(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	current, err := loadExecutionTeardown(row)
	if err != nil || current == nil || current.Disposed != attempt.Disposed {
		return false
	}
	if attempt.PendingDockerOwner != nil {
		return samePendingDockerAttempt(row, current, attempt)
	}
	return current.PendingDockerOwner == nil && dockerTeardownClaimMatchesRow(row, current) && sameDockerTeardownAttempt(current, attempt) &&
		current.Confirmed == attempt.Confirmed && current.AgentStopFailed == attempt.AgentStopFailed &&
		current.Reason == attempt.Reason && current.Force == attempt.Force
}

func (m *Manager) trackedDockerTeardownRow(ctx context.Context, execution *AgentExecution,
	attempt *executionTeardownAttempt,
) (*models.ExecutorRunning, error) {
	row, err := m.disconnectedDockerTeardownRow(ctx, execution)
	if err != nil {
		return nil, err
	}
	if !matchesTrackedDockerStop(row, attempt) {
		return nil, models.ErrExecutionRotated
	}
	return row, nil
}

func (m *Manager) persistTrackedDockerTeardown(ctx context.Context, execution *AgentExecution, prior, next *executionTeardownAttempt) error {
	row, err := m.trackedDockerTeardownRow(ctx, execution, prior)
	if err != nil {
		return err
	}
	row.Metadata[executionTeardownMetadataKey] = next
	return m.checkpointPendingDockerTeardown(ctx, row, dockerTeardownIncarnation(prior))
}

func (m *Manager) prepareTrackedDockerStop(ctx context.Context, execution *AgentExecution, instance *ExecutorInstance,
	attempt *executionTeardownAttempt,
) (*models.ExecutorRunning, error) {
	if !instance.verifyContainerTeardown || dockerTeardownIncarnation(attempt) == "" || !tracksDockerDisposalRow(execution, attempt) {
		return nil, nil
	}
	row, err := m.trackedDockerTeardownRow(ctx, execution, attempt)
	if err != nil {
		return nil, err
	}
	identity := sessionDeletionIdentity{taskID: row.TaskID, sessionID: row.SessionID, incarnationID: dockerTeardownIncarnation(attempt)}
	instance.validateTeardownTarget = func(ctx context.Context) error {
		if current, ok := m.executionStore.Get(execution.ID); !ok || current != execution {
			return models.ErrExecutionRotated
		}
		return m.validateObservedDockerRow(ctx, identity, row)
	}
	return row, nil
}

func (m *Manager) completeTrackedDockerAbsence(ctx context.Context, execution *AgentExecution, row *models.ExecutorRunning,
	instance *ExecutorInstance, attempt *executionTeardownAttempt,
) error {
	identity := sessionDeletionIdentity{taskID: row.TaskID, sessionID: row.SessionID, incarnationID: dockerTeardownIncarnation(attempt)}
	next := *attempt
	if err := m.completeRecoveredTrackedDockerAbsence(context.WithValue(ctx, sessionDeletionContextKey{}, identity), row, instance, &next); err != nil {
		return err
	}
	execution.teardownAttempt.Store(&next)
	return nil
}

func remoteDockerStopIdentity(ctx context.Context, instance *ExecutorInstance, attempt *executionTeardownAttempt) (sessionDeletionIdentity, bool) {
	if attempt != nil && attempt.ControlIncarnationID != "" {
		return sessionDeletionIdentity{taskID: instance.TaskID, sessionID: instance.SessionID, incarnationID: attempt.ControlIncarnationID}, true
	}
	identity, scoped := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity)
	return identity, scoped
}

func (m *Manager) remoteDockerTeardownDisconnected(execution *AgentExecution, client *agentctl.Client) bool {
	if execution.RuntimeName != agentruntime.RuntimeRemoteDocker || m.executorRegistry == nil {
		return false
	}
	backend, err := m.executorRegistry.GetBackend(execution.RuntimeName)
	if err != nil {
		return false
	}
	runtime, ok := backend.(*RemoteDockerExecutor)
	if !ok {
		return false
	}
	runtime.mu.Lock()
	session := runtime.sessions[execution.ID]
	runtime.mu.Unlock()
	if session == nil {
		return true
	}
	session.watchdogMu.Lock()
	defer session.watchdogMu.Unlock()
	return session.closed || session.agentctlClient != client
}

func retainedTeardownReport(prior retainedStopReport, result types.TeardownResult, err error, first bool) retainedStopReport {
	if result.State == "" && teardownAttemptUnreported(err) {
		if prior == retainedStopUnobserved && first {
			return retainedStopUnavailable
		}
		return prior
	}
	if result.State != "" || (err != nil && !errors.Is(err, context.Canceled)) {
		return retainedStopAnswered
	}
	return prior
}

func (m *Manager) checkpointResolvedRetainedDockerStop(ctx context.Context, execution *AgentExecution,
	attempt *executionTeardownAttempt, result types.TeardownResult, stopErr error, firstProbe bool,
) (*executionTeardownAttempt, error) {
	next := *attempt
	if tracksDockerRetainEvidence(execution, attempt) {
		observeRemoteDockerRetain(&next, result, stopErr)
	} else {
		next.StopReport = retainedTeardownReport(attempt.StopReport, result, stopErr, firstProbe)
	}
	if next == *attempt {
		return attempt, nil
	}
	if err := m.persistExecutionTeardown(ctx, execution, &next); err != nil {
		m.armExecutionTeardownWaiter(execution)
		return nil, err
	}
	return &next, nil
}

func tracksDockerRetainEvidence(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return exactDockerTeardownTarget(execution) &&
		(execution.RuntimeName == agentruntime.RuntimeRemoteDocker || dockerTeardownIncarnation(attempt) != "")
}

func dockerStopFallbackAuthorized(execution *AgentExecution, attempt *executionTeardownAttempt, stopErr error) bool {
	if retainedDockerActiveState(attempt.RetainedState) {
		return false
	}
	if attempt.Request.Intent == types.TeardownRetained {
		if execution.RuntimeName == agentruntime.RuntimeRemoteDocker && attempt.PendingDockerOwner == nil {
			return false
		}
	} else if execution.RuntimeName != agentruntime.RuntimeDocker || dockerTeardownIncarnation(attempt) == "" {
		return true
	}
	return attempt.StopReport == retainedStopUnavailable && attempt.RetainedState == "" && teardownAttemptUnreported(stopErr)
}

func (m *Manager) retryDisconnectedDockerTeardown(
	ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt,
) (bool, error) {
	// The runtime claim is held across the exact-owner probe and the retry.
	row, err := m.disconnectedDockerTeardownRow(ctx, execution)
	if err != nil {
		return false, err
	}
	recovered, err := m.recoverDisconnectedDockerTeardown(ctx, row)
	if err != nil {
		return false, err
	}
	defer m.discardRemoteRecoveryInstance(recovered)
	if err := m.validateDisconnectedDockerTeardown(ctx, row, recovered, attempt); err != nil {
		return false, err
	}
	if isRemoteDockerRetain(row, attempt) {
		return m.retryRecoveredRemoteDockerRetain(ctx, execution, row, recovered, attempt)
	}
	if recovered.recoveredDockerExited {
		return true, nil
	}
	if row.Runtime == agentruntime.RuntimeDocker && recovered.recoveredContainerAbsent && needsDockerFallbackRecheck(execution, attempt) {
		// Keep the fallback claim through the retained-storage and absence cleanup gates.
		return attempt.AgentStopFailed, nil
	}
	attempt, err = m.refreshRecoveredDockerTeardown(ctx, execution, row, recovered, attempt)
	if err != nil {
		return false, err
	}
	return m.applyRecoveredDockerTeardown(ctx, execution, row, recovered, attempt)
}

func (m *Manager) refreshRecoveredDockerTeardown(ctx context.Context, execution *AgentExecution, row *models.ExecutorRunning,
	recovered *ExecutorInstance, attempt *executionTeardownAttempt,
) (*executionTeardownAttempt, error) {
	if row.Runtime == agentruntime.RuntimeDocker && !recovered.recoveredDockerVersion.IsZero() && !recovered.recoveredContainerAbsent {
		next, err := m.checkpointLocalDockerControl(ctx, row, recovered, attempt, false)
		if err == nil && next != attempt {
			execution.teardownAttempt.Store(next)
		}
		return next, err
	}
	if recovered.Client == nil || !needsDockerFallbackRecheck(execution, attempt) {
		return attempt, nil
	}
	next := *attempt
	next.Confirmed, next.AgentStopFailed = false, false
	if err := m.persistExecutionTeardown(ctx, execution, &next); err != nil {
		return nil, err
	}
	return &next, nil
}

func (m *Manager) applyRecoveredDockerTeardown(ctx context.Context, execution *AgentExecution, row *models.ExecutorRunning,
	recovered *ExecutorInstance, attempt *executionTeardownAttempt,
) (bool, error) {
	switch {
	case recovered.recoveredDockerIncarnation != "" && recovered.recoveredDockerStop != nil:
		return m.confirmRecoveredDockerStop(ctx, execution, recovered.Client, attempt, *recovered.recoveredDockerStop, recovered.recoveredDockerIncarnation)
	case recovered.recoveredDisposal != nil || recovered.recoveredContainerAbsent:
		return m.completeExecutionTeardown(ctx, execution, nil, attempt, types.TeardownResult{
			State: types.TeardownRetainedState, Reaped: true,
		}, nil)
	case recovered.recoveredControlOffline:
		if row.Runtime == agentruntime.RuntimeDocker && dockerTeardownClaimMatchesRow(row, attempt) &&
			(!recovered.recoveredDockerUnavailable || attempt.StopReport == retainedStopRejected) {
			return false, ErrExecutionTeardownClosing
		}
		return m.finishResolvedExecutionTeardown(ctx, execution, nil, attempt, types.TeardownResult{},
			errDockerTeardownControlOffline, attempt.PendingDockerOwner != nil && attempt.CaptureChild)
	case recovered.Client != nil:
		return m.retryTeardownWithRecoveredClient(ctx, execution, attempt, recovered.Client)
	default:
		return false, ErrExecutionTeardownClosing
	}
}

func (m *Manager) checkpointLocalDockerControl(ctx context.Context, row *models.ExecutorRunning,
	recovered *ExecutorInstance, attempt *executionTeardownAttempt, stage bool,
) (*executionTeardownAttempt, error) {
	if recovered.recoveredDockerVersion.IsZero() {
		return attempt, nil
	}
	if err := m.validateLocalDockerControlRecovery(ctx, row, recovered, attempt); err != nil {
		return nil, err
	}
	next := *attempt
	if next.PendingDockerOwner == nil && attempt.dockerRetainPhase() {
		next.PendingDockerOwner = capturePendingDockerTeardownOwner(row, dockerTeardownIncarnation(attempt))
		if next.PendingDockerOwner == nil {
			return nil, models.ErrExecutionRotated
		}
	}
	applyRecoveredLocalDockerControl(&next, recovered)
	if !stage && next == *attempt {
		return attempt, nil
	}
	row.Metadata[executionTeardownMetadataKey] = &next
	if err := m.checkpointPendingDockerTeardown(ctx, row, dockerTeardownIncarnation(attempt)); err != nil {
		return nil, err
	}
	return &next, nil
}

func applyRecoveredLocalDockerControl(next *executionTeardownAttempt, recovered *ExecutorInstance) {
	if recovered.Client != nil && unreportedDockerFallback(next) {
		next.Confirmed, next.AgentStopFailed = false, false
	}
	if result := recovered.recoveredDockerStop; result != nil {
		observeRemoteDockerRetain(next, *result, nil)
	}
	if recovered.recoveredDockerRejected {
		observeRemoteDockerRetain(next, types.TeardownResult{}, errTeardownPeerChanged)
	} else if recovered.recoveredDockerUnavailable {
		observeRemoteDockerRetain(next, types.TeardownResult{}, errDockerTeardownControlOffline)
	}
}

// An authenticated stop receipt proves a reap, not the Engine disposition.
func (m *Manager) confirmRecoveredDockerStop(ctx context.Context, execution *AgentExecution, client *agentctl.Client,
	attempt *executionTeardownAttempt, result types.TeardownResult, incarnation string,
) (bool, error) {
	if attempt.PendingDockerOwner != nil {
		return m.finishResolvedExecutionTeardown(ctx, execution, client, attempt, result, nil, false)
	}
	row, err := m.disconnectedDockerTeardownRow(ctx, execution)
	if err != nil {
		return false, err
	}
	if producer := getMetadataString(row.Metadata, metadataAgentctlProducerID); producer != "" && producer != attempt.Request.ProducerID {
		return false, models.ErrExecutionRotated
	}
	current, err := loadExecutionTeardown(row)
	if err != nil {
		return false, err
	}
	if incarnation == "" || current == nil || !sameDockerTeardownAttempt(current, attempt) ||
		(current.ControlIncarnationID != "" && current.ControlIncarnationID != incarnation) {
		return false, models.ErrExecutionRotated
	}
	next := *attempt
	next.Confirmed, next.AgentStopFailed = true, attempt.Request.Intent == types.TeardownDrainOnly
	next.ControlIncarnationID = incarnation
	next.controlStopResult = nil
	if attempt.Request.Intent == types.TeardownRetained {
		next.StopReport = retainedStopAnswered
	}
	row.Metadata[executionTeardownMetadataKey] = &next
	if err := m.checkpointPendingDockerTeardown(ctx, row, incarnation); err != nil {
		return false, err
	}
	execution.teardownAttempt.Store(&next)
	return next.AgentStopFailed, nil
}

func (m *Manager) disconnectedDockerTeardownRow(ctx context.Context, execution *AgentExecution) (*models.ExecutorRunning, error) {
	sessionID := executionInventorySessionID(execution)
	row, _, err := m.readRetainedInventory(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	expected := &models.ExecutorRunning{Runtime: execution.RuntimeName, AgentExecutionID: execution.ID,
		TaskID: execution.TaskID, SessionID: sessionID, ContainerID: execution.ContainerID, Metadata: execution.MetadataSnapshot()}
	if !sameRemoteRecoveryRecordOwner(expected, row) || !sameDockerRecoveryTarget(expected, row) {
		return nil, models.ErrExecutionRotated
	}
	return row, nil
}

func (m *Manager) validateDisconnectedDockerTeardown(ctx context.Context, row *models.ExecutorRunning, recovered *ExecutorInstance, attempt *executionTeardownAttempt) error {
	current, err := validateDockerTeardownRecovery(row, recovered)
	if err != nil {
		return errors.Join(models.ErrExecutionRotated, err)
	}
	if !sameDockerTeardownAttempt(current, attempt) {
		return models.ErrExecutionRotated
	}
	fresh, _, err := m.readRetainedInventory(ctx, row.SessionID)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.ID != row.ID || !fresh.UpdatedAt.Equal(row.UpdatedAt) {
		return models.ErrExecutionRotated
	}
	return m.checkPendingDockerDispatch(ctx, attempt)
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
		recovered, _ = runtime.recoverRemoteDockerConnection(ctx, row, false)
	}
	if recovered == nil {
		return nil, ErrExecutionTeardownClosing
	}
	return recovered, nil
}

func sameDockerTeardownAttempt(current, expected *executionTeardownAttempt) bool {
	return current.Request == expected.Request && current.HardDeadline.Equal(expected.HardDeadline) &&
		current.StopReport == expected.StopReport && current.CaptureChild == expected.CaptureChild &&
		current.ControlIncarnationID == expected.ControlIncarnationID &&
		current.RetainedState == expected.RetainedState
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
	if row.Runtime == agentruntime.RuntimeDocker && row.Status == models.ExecutorRunningStatusRunning {
		return nil, m.disposeAbsentDetachedRunningDocker(ctx, identity, row)
	}
	return m.claimStoppedDockerTeardown(ctx, identity, row)
}

func (m *Manager) claimStoppedDockerTeardown(ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning) (*AgentExecution, error) {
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
			ControlIncarnationID: identity.incarnationID,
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
	if execution == nil {
		m.discardRemoteRecoveryInstance(instance)
	}
	return execution, err
}

func (m *Manager) registerDetachedDockerTeardown(
	ctx context.Context, identity sessionDeletionIdentity, row, record *models.ExecutorRunning, instance *ExecutorInstance, stage bool,
) (*AgentExecution, error) {
	if err := m.validateObservedDockerRow(ctx, identity, row); err != nil {
		return nil, err
	}
	if instance.recoveredContainerAbsent {
		return nil, m.commitDockerTeardownAbsence(ctx, record, instance)
	}
	execution, err := buildDockerTeardownContinuation(record, instance)
	if err != nil {
		return nil, err
	}
	if incarnation := execution.DeliveryIncarnationID; incarnation != "" && incarnation != identity.incarnationID {
		return nil, models.ErrExecutionRotated
	}
	if row.Runtime == agentruntime.RuntimeDocker && !instance.recoveredDockerVersion.IsZero() {
		attempt, err := m.checkpointLocalDockerControl(ctx, record, instance, execution.teardownAttempt.Load(), stage)
		if err != nil {
			return nil, err
		}
		execution.teardownAttempt.Store(attempt)
	} else if stage {
		store, ok := m.runningWriter.(persistedTeardownCompletionStore)
		if !ok {
			return nil, errors.New("cannot persist detached Docker teardown")
		}
		if err := store.CompleteExecutorRunningTeardownIfCurrent(ctx, record); err != nil {
			return nil, err
		}
	}
	if err := m.executionStore.Add(execution); err != nil {
		return nil, err
	}
	m.armExecutionTeardownWaiter(execution)
	return execution, nil
}

func (m *Manager) disposeAbsentDetachedRunningDocker(ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning) error {
	if m.executorRegistry == nil || !m.recoveryComplete.Load() || !m.detachedRunningDockerUnclaimed(row.SessionID) {
		return ErrExecutionTeardownClosing
	}
	attempt, stage, err := absentDetachedDockerAttempt(row, identity)
	if err != nil {
		return err
	}
	runtime, err := m.verifyDetachedLocalDockerAbsent(ctx, row.Runtime, attempt.PendingDockerOwner.ContainerID)
	if err != nil {
		return err
	}
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return err
	}
	if !attempt.PendingDockerOwner.matches(current) || !current.UpdatedAt.Equal(row.UpdatedAt) ||
		!m.detachedRunningDockerUnclaimed(row.SessionID) {
		return models.ErrExecutionRotated
	}
	if stage {
		current.Metadata[executionTeardownMetadataKey] = attempt
		if err := m.checkpointPendingDockerTeardown(ctx, current, identity.incarnationID); err != nil {
			return err
		}
		current, err = m.pendingDockerTeardownRow(ctx, attempt)
		if err != nil {
			return err
		}
	}
	absence := runtime.recoverLocalDockerAbsence(current, attempt.PendingDockerOwner.ContainerID, StopReasonSessionDeleted)
	return m.completeRecoveredPendingDockerAbsence(ctx, attempt, absence)
}

func absentDetachedDockerAttempt(row *models.ExecutorRunning, identity sessionDeletionIdentity) (*executionTeardownAttempt, bool, error) {
	producer := getMetadataString(row.Metadata, metadataAgentctlProducerID)
	if producer == "" || remoteRecoveryOwnerUnsupported(row) {
		return nil, false, ErrExecutionTeardownClosing
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return nil, false, err
	}
	stage := attempt == nil
	if stage {
		attempt = newPendingDockerStop(producer, StopReasonSessionDeleted, true)
		attempt.PendingDockerOwner = capturePendingDockerTeardownOwner(row, identity.incarnationID)
	}
	if attempt.PendingDockerOwner == nil || attempt.PendingDockerOwner.identity() != identity ||
		attempt.Request.Intent != types.TeardownTerminal || !pendingDockerTeardownMatchesRow(attempt, row) {
		return nil, false, models.ErrExecutionRotated
	}
	return attempt, stage, nil
}

func (m *Manager) verifyDetachedLocalDockerAbsent(ctx context.Context, name agentruntime.Runtime, containerID string) (*DockerExecutor, error) {
	backend, err := m.executorRegistry.GetBackend(name)
	if err != nil {
		return nil, err
	}
	runtime, ok := backend.(*DockerExecutor)
	if !ok {
		return nil, ErrExecutionTeardownClosing
	}
	client, _, err := runtime.ensureClient()
	if err != nil {
		return nil, err
	}
	if verifyLiveRemoteDockerContainer(ctx, client, containerID) != RecoveryOutcomeRecordedResourceAbsent {
		return nil, ErrExecutionTeardownClosing
	}
	return runtime, nil
}

func (m *Manager) detachedRunningDockerUnclaimed(sessionID string) bool {
	_, tracked := m.executionStore.GetBySessionID(sessionID)
	return !tracked && m.pendingRemoteRecoveryForSession(sessionID) == nil
}

func (m *Manager) finishGuardedDockerBackendStop(ctx context.Context, execution *AgentExecution, instance *ExecutorInstance,
	attempt *executionTeardownAttempt, trackedRow *models.ExecutorRunning, force bool,
) error {
	if attempt == nil {
		return nil
	}
	// A Docker stop is not a producer fence without exact Engine absence.
	if !instance.verifiedContainerAbsent {
		if exactDockerTeardownTarget(execution) && (force || shouldRunExecutorCleanup(instance.StopReason)) {
			return ErrExecutionTeardownClosing
		}
		return nil
	}
	if trackedRow != nil {
		return m.completeTrackedDockerAbsence(ctx, execution, trackedRow, instance, attempt)
	}
	if attempt.PendingDockerOwner == nil {
		return m.recordExecutionTeardownEvidence(ctx, execution, instance.SessionID, attempt.Request.ProducerID, true)
	}
	if err := m.completePendingDockerAbsence(ctx, attempt); err != nil {
		return err
	}
	next := *attempt
	next.Confirmed, next.Disposed = true, true
	execution.teardownAttempt.Store(&next)
	return nil
}
