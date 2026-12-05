package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"go.uber.org/zap"
)

const StopReasonIdleSuspension = "idle suspension"

var ErrIdleSuspensionRejected = errors.New("idle suspension candidate is no longer eligible")
var ErrIdleSuspensionInProgress = errors.New("idle suspension is in progress")

type idleSuspensionEvent struct {
	event                agentctl.AgentEvent
	enforceResetBoundary bool
	attemptID            string
}

type idleSuspensionStageError struct {
	stage string
	err   error
}

func (e *idleSuspensionStageError) Error() string                      { return e.err.Error() }
func (e *idleSuspensionStageError) Unwrap() error                      { return e.err }
func (e *idleSuspensionStageError) IdleSuspensionFailureStage() string { return e.stage }

// IdleSuspensionFailureStage returns a bounded lifecycle stage for diagnostics.
func IdleSuspensionFailureStage(err error) (string, bool) {
	var stageErr *idleSuspensionStageError
	if !errors.As(err, &stageErr) {
		return "", false
	}
	return stageErr.stage, true
}

// IdleSuspensionIdentity binds a scan result to the exact session turn and
// Kandev-observed activity that made it eligible.
type IdleSuspensionIdentity struct {
	ExecutionID          string
	SessionID            string
	WorkspaceID          string
	PolicyUpdatedAt      time.Time
	RequireCurrentPolicy bool
	PromptGeneration     uint64
	ActivityEpoch        uint64
}

// SuspendIdle stops one settled task-owned ACP process while retaining its
// durable conversation inventory and task-owned workspace resources.
func (m *Manager) SuspendIdle(ctx context.Context, identity IdleSuspensionIdentity) (resultErr error) {
	stage := "identity"
	defer func() {
		if resultErr != nil {
			resultErr = &idleSuspensionStageError{stage: stage, err: resultErr}
		}
	}()
	if identity.ExecutionID == "" || identity.SessionID == "" {
		return fmt.Errorf("idle suspension identity is incomplete")
	}
	if err := m.checkSessionDeletionAdmission(ctx, identity.SessionID, identity.ExecutionID, false); err != nil {
		return err
	}
	stage = "inventory"
	store, ok := m.runningWriter.(idleSuspensionInventory)
	if !ok {
		return fmt.Errorf("idle suspension inventory is unavailable")
	}
	stage = "execution_lookup"
	execution, exists := m.executionStore.Get(identity.ExecutionID)
	if !exists || execution == nil {
		stage = "restart_reconciliation"
		return m.finishPersistedIdleSuspension(ctx, store, identity)
	}
	return m.suspendLiveIdleExecution(ctx, store, execution, identity, &stage)
}

func (e *AgentExecution) beginIdleSuspension() {
	e.idleSuspensionMu.Lock()
	e.idleSuspensionEvents = nil
	e.idleSuspensionInProgress.Store(true)
	e.idleSuspensionMu.Unlock()
}

func (e *AgentExecution) bufferIdleSuspensionEvent(event idleSuspensionEvent) bool {
	if !e.idleSuspensionInProgress.Load() {
		return false
	}
	e.idleSuspensionMu.Lock()
	defer e.idleSuspensionMu.Unlock()
	if !e.idleSuspensionInProgress.Load() {
		return false
	}
	e.idleSuspensionEvents = append(e.idleSuspensionEvents, event)
	return true
}

func (e *AgentExecution) finishIdleSuspension() []idleSuspensionEvent {
	e.idleSuspensionMu.Lock()
	defer e.idleSuspensionMu.Unlock()
	e.idleSuspensionInProgress.Store(false)
	events := e.idleSuspensionEvents
	e.idleSuspensionEvents = nil
	return events
}

func (m *Manager) replayIdleSuspensionEvents(execution *AgentExecution, pending []idleSuspensionEvent) {
	for _, buffered := range pending {
		m.handleAgentEventAtContextResetBoundaryWithIdleSuspensionReplay(
			execution, buffered.event, buffered.enforceResetBoundary, buffered.attemptID,
		)
	}
}

func (m *Manager) suspendLiveIdleExecution(
	ctx context.Context,
	store idleSuspensionInventory,
	execution *AgentExecution,
	identity IdleSuspensionIdentity,
	stage *string,
) error {
	var pending []idleSuspensionEvent
	resultErr := func() error {
		*stage = "execution_lifecycle_lock"
		execution.remoteInstanceLifecycleMu.Lock()
		defer func() {
			pending = execution.finishIdleSuspension()
			execution.remoteInstanceLifecycleMu.Unlock()
		}()
		if current, currentExists := m.executionStore.Get(identity.ExecutionID); !currentExists || current != execution {
			return ErrExecutionNotFound
		}
		running, err := m.claimIdleSuspension(ctx, store, execution, identity, stage)
		if err != nil {
			return err
		}
		return m.stopAndPersistIdleSuspension(ctx, store, execution, running, identity, stage)
	}()
	if !execution.idleSuspensionAgentStopped.Load() {
		m.replayIdleSuspensionEvents(execution, pending)
	}
	return resultErr
}

func (m *Manager) claimIdleSuspension(
	ctx context.Context,
	store idleSuspensionInventory,
	execution *AgentExecution,
	identity IdleSuspensionIdentity,
	stage *string,
) (*models.ExecutorRunning, error) {
	execution.beginIdleSuspension()
	*stage = "execution_admission"
	if attempt := execution.teardownAttempt.Load(); attempt != nil {
		if attempt.IdleSuspension == nil {
			return nil, ErrExecutionTeardownClosing
		}
	} else {
		releaseAdmission, err := m.acquireIdleSuspensionClaim(ctx, execution, identity, stage)
		if err != nil {
			return nil, err
		}
		defer releaseAdmission()
	}
	*stage = "running_inventory"
	running, err := store.GetExecutorRunningBySessionID(ctx, identity.SessionID)
	if err != nil {
		return nil, fmt.Errorf("read idle suspension inventory: %w", err)
	}
	if running == nil || running.AgentExecutionID != execution.ID || running.TaskID != execution.TaskID ||
		!running.Resumable || strings.TrimSpace(running.ResumeToken) == "" ||
		running.IdleSuspensionState == models.ExecutorIdleSuspensionSuspended {
		*stage = "restore_data"
		return nil, fmt.Errorf("idle suspension restore data or identity is unavailable: %w", ErrIdleSuspensionRejected)
	}
	if running.IdleSuspensionState == models.ExecutorIdleSuspensionNone {
		if err := m.claimIdleSuspensionInventory(ctx, store, execution, running, identity, stage); err != nil {
			return nil, err
		}
	} else if running.IdleSuspensionState != models.ExecutorIdleSuspensionInProgress &&
		running.IdleSuspensionState != models.ExecutorIdleSuspensionAgentStopped {
		*stage = "suspension_state"
		return nil, fmt.Errorf("idle suspension state %q is not resumable: %w", running.IdleSuspensionState, ErrIdleSuspensionRejected)
	}
	return running, nil
}

func (m *Manager) acquireIdleSuspensionClaim(
	ctx context.Context, execution *AgentExecution, identity IdleSuspensionIdentity, stage *string,
) (func(), error) {
	release, err := execution.acquireContextResetExclusive(ctx)
	if err != nil {
		return nil, err
	}
	if *stage, err = validateIdleSuspensionCandidate(execution, identity); err != nil {
		release()
		return nil, err
	}
	if m.hasTrackedExecutionActivity(execution.ID) {
		*stage = "active_execution_work"
		release()
		return nil, fmt.Errorf("known execution activity is active: %w", ErrIdleSuspensionRejected)
	}
	return release, nil
}

func (m *Manager) claimIdleSuspensionInventory(
	ctx context.Context,
	store idleSuspensionInventory,
	execution *AgentExecution,
	running *models.ExecutorRunning,
	identity IdleSuspensionIdentity,
	stage *string,
) error {
	*stage = "suspension_claim"
	claimed, err := store.ClaimExecutorRunningIdleSuspension(
		ctx, identity.SessionID, identity.ExecutionID, running.UpdatedAt,
		identity.WorkspaceID, identity.PolicyUpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("claim idle suspension: %w", err)
	}
	if !claimed {
		*stage = "claim_conflict"
		return fmt.Errorf("idle suspension policy or execution changed before claim: %w", ErrIdleSuspensionRejected)
	}
	running.IdleSuspensionState = models.ExecutorIdleSuspensionInProgress
	return nil
}

func (m *Manager) stopAndPersistIdleSuspension(
	ctx context.Context,
	store idleSuspensionInventory,
	execution *AgentExecution,
	running *models.ExecutorRunning,
	identity IdleSuspensionIdentity,
	stage *string,
) error {
	attempt := execution.teardownAttempt.Load()
	if running.IdleSuspensionState != models.ExecutorIdleSuspensionAgentStopped || needsIdleTeardownRetry(execution, attempt) {
		if err := m.stopIdleACPProcess(ctx, store, execution, running, identity, stage); err != nil {
			return err
		}
		attempt = execution.teardownAttempt.Load()
	}
	*stage = "runtime_stop"
	stoppedRow, err := m.idleDockerSuspensionRow(ctx, execution, attempt, identity)
	if err != nil {
		return err
	}
	agentStopFailed := attempt != nil && attempt.AgentStopFailed
	if err := m.stopAgentViaBackend(ctx, execution.ID, execution, StopReasonIdleSuspension, false, agentStopFailed); err != nil {
		if attempt != nil {
			m.armExecutionTeardownWaiter(execution)
		}
		return fmt.Errorf("stop ACP runtime for idle suspension: %w", err)
	}
	execution.agentctlLifecycleMu.Lock()
	execution.detachAgentctlClient()
	execution.agentctlLifecycleMu.Unlock()
	*stage = "suspension_persistence"
	if err := m.persistIdleSuspensionResult(ctx, store, execution, identity, stoppedRow); err != nil {
		if attempt != nil {
			m.armExecutionTeardownWaiter(execution)
		}
		return fmt.Errorf("persist idle suspension result: %w", err)
	}
	_ = m.executionStore.WithLock(execution.ID, func(exec *AgentExecution) {
		exec.Status = v1.AgentStatusStopped
		now := time.Now().UTC()
		exec.FinishedAt = &now
	})
	execution.EndSessionSpan()
	m.RemoveExecution(execution.ID)
	m.clearRemoteStatus(execution.SessionID)
	m.logger.Info("suspended idle ACP execution",
		zap.String("execution_id", execution.ID),
		zap.String("session_id", execution.SessionID),
		zap.String("task_id", execution.TaskID),
		zap.Stringer("runtime", execution.RuntimeName))
	return nil
}

func ownsExactDockerIdleSuspension(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return attempt != nil && (attempt.PendingDockerOwner != nil ||
		execution.RuntimeName == executor.NameDocker && attempt.ControlIncarnationID != "")
}

func (m *Manager) idleDockerSuspensionRow(ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt,
	identity IdleSuspensionIdentity,
) (*models.ExecutorRunning, error) {
	if !ownsExactDockerIdleSuspension(execution, attempt) {
		return nil, nil
	}
	if !attempt.Confirmed || !attempt.retainsDockerContainer() || attempt.Reason != StopReasonIdleSuspension || attempt.IdleSuspension == nil ||
		attempt.IdleSuspension.SessionID != identity.SessionID || attempt.IdleSuspension.ExecutionID != identity.ExecutionID {
		return nil, ErrExecutionTeardownClosing
	}
	var row *models.ExecutorRunning
	var err error
	if attempt.PendingDockerOwner != nil {
		row, err = m.pendingDockerTeardownRow(ctx, attempt)
	} else {
		row, err = m.trackedDockerTeardownRow(ctx, execution, attempt)
	}
	if err != nil {
		return nil, err
	}
	if row.IdleSuspensionState != models.ExecutorIdleSuspensionAgentStopped &&
		row.IdleSuspensionState != models.ExecutorIdleSuspensionInProgress {
		return nil, models.ErrExecutionRotated
	}
	return row, nil
}

func (m *Manager) persistIdleSuspensionResult(ctx context.Context, store idleSuspensionInventory, execution *AgentExecution,
	identity IdleSuspensionIdentity, row *models.ExecutorRunning,
) error {
	if row == nil {
		return store.CompareAndSetExecutorRunningIdleSuspension(ctx, identity.SessionID, identity.ExecutionID, time.Time{},
			models.ExecutorIdleSuspensionAgentStopped, models.ExecutorIdleSuspensionSuspended)
	}
	completed := execution.teardownAttempt.Load()
	if completed.Disposed {
		// Exact absence already committed under this claim. Retain the receipt.
		current, err := m.idleDockerSuspensionRow(ctx, execution, completed, identity)
		if err != nil {
			return err
		}
		row = current
	}
	return completeDockerIdleSuspension(ctx, store, row, completed)
}

func completeDockerIdleSuspension(ctx context.Context, store any, row *models.ExecutorRunning, attempt *executionTeardownAttempt) error {
	if !matchesIdleTeardown(row, attempt) {
		return ErrIdleSuspensionRejected
	}
	if !dockerTeardownClaimMatchesRow(row, attempt) {
		return models.ErrExecutionRotated
	}
	completed := *row
	if !attempt.Disposed {
		completed.Metadata = maps.Clone(row.Metadata)
		delete(completed.Metadata, executionTeardownMetadataKey)
	}
	writer, ok := store.(interface {
		CompleteDockerIdleSuspensionIfCurrent(context.Context, *models.ExecutorRunning, string) error
	})
	if !ok {
		return errors.New("retained Docker suspension needs exact runtime completion persistence")
	}
	return writer.CompleteDockerIdleSuspensionIfCurrent(ctx, &completed, dockerTeardownIncarnation(attempt))
}

func (m *Manager) stopIdleACPProcess(
	ctx context.Context,
	store idleSuspensionInventory,
	execution *AgentExecution,
	running *models.ExecutorRunning,
	identity IdleSuspensionIdentity,
	stage *string,
) error {
	attempt := execution.teardownAttempt.Load()
	if execution.idleSuspensionAgentStopped.Load() && !needsIdleTeardownRetry(execution, attempt) {
		return m.persistIdleAgentStopped(ctx, store, execution, running, identity, stage)
	}
	if attempt == nil {
		if err := m.validateLiveIdleSuspensionPolicy(ctx, store, identity, running, stage); err != nil {
			return err
		}
	}
	*stage = "agentctl_stop"
	agentStopFailed, err := m.stopAgentctlBeforeRuntime(ctx, execution, StopReasonIdleSuspension, false, false, &identity)
	if err != nil {
		return fmt.Errorf("stop ACP process for idle suspension: %w", err)
	}
	if agentStopFailed && execution.teardownAttempt.Load() == nil {
		resetErr := store.CompareAndSetExecutorRunningIdleSuspension(
			ctx, identity.SessionID, identity.ExecutionID, time.Time{},
			models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionNone,
		)
		if resetErr == nil {
			execution.idleSuspensionAgentStopped.Store(false)
		}
		return errors.Join(fmt.Errorf("stop ACP process for idle suspension: agentctl rejected stop"), resetErr)
	}
	execution.idleSuspensionAgentStopped.Store(true)
	return m.persistIdleAgentStopped(ctx, store, execution, running, identity, stage)
}

func (m *Manager) persistIdleAgentStopped(ctx context.Context, store idleSuspensionInventory, execution *AgentExecution,
	running *models.ExecutorRunning, identity IdleSuspensionIdentity, stage *string,
) error {
	// The guarded checkpoint already records the reap under the exact owner.
	// Commit the idle phase only with the verified runtime disposition.
	if ownsExactDockerIdleSuspension(execution, execution.teardownAttempt.Load()) {
		return nil
	}
	if running.IdleSuspensionState != models.ExecutorIdleSuspensionInProgress {
		return nil
	}
	*stage = "agent_stopped_persistence"
	if err := store.CompareAndSetExecutorRunningIdleSuspension(
		ctx, identity.SessionID, identity.ExecutionID, time.Time{},
		models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionAgentStopped,
	); err != nil {
		if execution.teardownAttempt.Load() != nil {
			m.armExecutionTeardownWaiter(execution)
		}
		return fmt.Errorf("persist ACP stop for idle suspension: %w", err)
	}
	return nil
}

func needsIdleTeardownRetry(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return attempt != nil && (!attempt.Confirmed || needsDockerFallbackRecheck(execution, attempt))
}

func (m *Manager) validateLiveIdleSuspensionPolicy(
	ctx context.Context,
	store idleSuspensionInventory,
	identity IdleSuspensionIdentity,
	running *models.ExecutorRunning,
	stage *string,
) error {
	if running.IdleSuspensionState != models.ExecutorIdleSuspensionInProgress {
		return nil
	}
	policyCurrent, err := store.ValidateExecutorRunningIdleSuspensionPolicy(
		ctx, identity.SessionID, identity.ExecutionID, identity.WorkspaceID, identity.PolicyUpdatedAt,
	)
	if err != nil {
		*stage = "suspension_policy_validation"
		return fmt.Errorf("validate idle suspension policy before stop: %w", err)
	}
	if policyCurrent {
		return nil
	}
	resetErr := store.CompareAndSetExecutorRunningIdleSuspension(
		ctx, identity.SessionID, identity.ExecutionID, time.Time{},
		models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionNone,
	)
	*stage = "suspension_policy_changed"
	return errors.Join(ErrIdleSuspensionRejected, resetErr)
}

// CancelIdleSuspension releases a provisional event/prompt fence after the
// durable claim was atomically returned to the unsuspended state.
func (m *Manager) CancelIdleSuspension(ctx context.Context, sessionID, executionID string) error {
	store, ok := m.runningWriter.(idleSuspensionInventory)
	if !ok {
		return fmt.Errorf("idle suspension inventory is unavailable")
	}
	running, err := store.GetExecutorRunningBySessionID(ctx, sessionID)
	if err != nil {
		return err
	}
	if running.AgentExecutionID != executionID || running.IdleSuspensionState != models.ExecutorIdleSuspensionNone {
		return ErrIdleSuspensionRejected
	}
	execution, exists := m.executionStore.Get(executionID)
	if !exists || execution == nil {
		return nil
	}
	execution.remoteInstanceLifecycleMu.Lock()
	if current, currentExists := m.executionStore.Get(executionID); !currentExists || current != execution {
		execution.remoteInstanceLifecycleMu.Unlock()
		return ErrExecutionNotFound
	}
	execution.idleSuspensionAgentStopped.Store(false)
	pending := execution.finishIdleSuspension()
	execution.remoteInstanceLifecycleMu.Unlock()
	m.replayIdleSuspensionEvents(execution, pending)
	return nil
}

func validateIdleSuspensionCandidate(execution *AgentExecution, identity IdleSuspensionIdentity) (string, error) {
	if err := validateIdleSuspensionIdentity(execution, identity); err != nil {
		return "candidate_identity", err
	}
	if err := validateIdleSuspensionTaskOwner(execution); err != nil {
		return "task_ownership", err
	}
	if stage, err := validateIdleSuspensionRuntime(execution); err != nil {
		return stage, err
	}
	if stage, err := validateIdleSuspensionSettledState(execution, identity); err != nil {
		return stage, err
	}
	return "", nil
}

func validateIdleSuspensionIdentity(execution *AgentExecution, identity IdleSuspensionIdentity) error {
	if execution == nil || execution.ID != identity.ExecutionID || execution.SessionID != identity.SessionID {
		return ErrIdleSuspensionRejected
	}
	return nil
}

func validateIdleSuspensionTaskOwner(execution *AgentExecution) error {
	ownerKind := execution.Owner.Kind
	if ownerKind == "" {
		ownerKind = executionOwnerKind(execution)
	}
	ownerTaskID := execution.Owner.TaskID
	if ownerTaskID == "" {
		ownerTaskID = execution.TaskID
	}
	if execution.TaskID == "" || ownerKind != ExecutionOwnerTask || ownerTaskID != execution.TaskID {
		return ErrIdleSuspensionRejected
	}
	return nil
}

func validateIdleSuspensionRuntime(execution *AgentExecution) (string, error) {
	if execution.IsPassthrough {
		return "passthrough_execution", ErrIdleSuspensionRejected
	}
	if execution.RuntimeName == "" {
		return "runtime_unavailable", ErrIdleSuspensionRejected
	}
	return "", nil
}

func validateIdleSuspensionSettledState(execution *AgentExecution, identity IdleSuspensionIdentity) (string, error) {
	if execution.Status != v1.AgentStatusReady && execution.Status != v1.AgentStatusCompleted {
		return "execution_not_settled", ErrIdleSuspensionRejected
	}
	if execution.dispatchedPromptPending.Load() {
		return "prompt_dispatch_pending", ErrIdleSuspensionRejected
	}
	if execution.activeToolSnapshot() != nil {
		return "active_tool", ErrIdleSuspensionRejected
	}
	if execution.promptGenerationSnapshot() != identity.PromptGeneration {
		return "prompt_generation_changed", ErrIdleSuspensionRejected
	}
	if execution.promptActivityEpochSnapshot() != identity.ActivityEpoch {
		return "prompt_activity_changed", ErrIdleSuspensionRejected
	}
	return "", nil
}

func (m *Manager) finishPersistedIdleSuspension(
	ctx context.Context,
	store idleSuspensionInventory,
	identity IdleSuspensionIdentity,
) error {
	running, err := store.GetExecutorRunningBySessionID(ctx, identity.SessionID)
	if err != nil {
		return fmt.Errorf("read persisted idle suspension: %w", err)
	}
	if running == nil || running.AgentExecutionID != identity.ExecutionID || running.TaskID == "" ||
		!running.Resumable || strings.TrimSpace(running.ResumeToken) == "" || !isIdleSuspensionCompletionPhase(running.IdleSuspensionState) {
		return fmt.Errorf("persisted idle suspension identity changed: %w", ErrIdleSuspensionRejected)
	}
	attempt, err := loadExecutionTeardown(running)
	if err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	if running.IdleSuspensionState == models.ExecutorIdleSuspensionSuspended {
		if !completedDockerIdleSuspension(running, attempt) {
			return ErrIdleSuspensionRejected
		}
		return completeDockerIdleSuspension(ctx, store, running, attempt)
	}
	if attempt != nil {
		return finishGuardedIdleSuspension(ctx, store, running, attempt)
	}
	if err := validatePersistedIdleSuspensionPolicy(ctx, store, identity, running); err != nil {
		return err
	}
	if m.executorRegistry == nil {
		return fmt.Errorf("idle suspension runtime registry is unavailable")
	}
	runtime, err := m.executorRegistry.GetBackend(running.Runtime)
	if err != nil {
		return fmt.Errorf("get persisted idle suspension runtime: %w", err)
	}
	instance := &ExecutorInstance{
		InstanceID:           running.AgentExecutionID,
		TaskID:               running.TaskID,
		SessionID:            running.SessionID,
		RuntimeName:          running.Runtime,
		ContainerID:          running.ContainerID,
		StandaloneInstanceID: running.AgentExecutionID,
		StandalonePort:       running.AgentctlPort,
		WorkspacePath:        running.WorktreePath,
		Metadata:             running.Metadata,
		StopReason:           StopReasonIdleSuspension,
	}
	if instance.RuntimeName == "kubernetes" {
		metadata, resolveErr := m.currentKubernetesConnectionMetadata(ctx, instance.Metadata)
		if resolveErr != nil {
			return fmt.Errorf("resolve persisted idle suspension Kubernetes connection: %w", resolveErr)
		}
		instance.Metadata = metadata
	}
	if err := m.stopWorkspaceRuntime(ctx, runtime, instance, false); err != nil {
		return fmt.Errorf("stop persisted ACP runtime for idle suspension: %w", err)
	}
	if err := store.CompareAndSetExecutorRunningIdleSuspension(
		ctx, identity.SessionID, identity.ExecutionID, time.Time{},
		running.IdleSuspensionState, models.ExecutorIdleSuspensionSuspended,
	); err != nil {
		return fmt.Errorf("persist recovered idle suspension: %w", err)
	}
	return nil
}

func isIdleSuspensionCompletionPhase(phase string) bool {
	return phase == models.ExecutorIdleSuspensionInProgress || phase == models.ExecutorIdleSuspensionAgentStopped ||
		phase == models.ExecutorIdleSuspensionSuspended
}

func finishGuardedIdleSuspension(
	ctx context.Context, store idleSuspensionInventory, running *models.ExecutorRunning, attempt *executionTeardownAttempt,
) error {
	if !matchesIdleTeardown(running, attempt) {
		return ErrIdleSuspensionRejected
	}
	if !attempt.Confirmed {
		return ErrExecutionTeardownClosing
	}
	if running.Runtime == executor.NameDocker || running.Runtime == executor.NameRemoteDocker {
		if !attempt.Disposed && !verifiedRetainedDockerIdleStop(running, attempt) {
			return ErrExecutionTeardownClosing
		}
		return completeDockerIdleSuspension(ctx, store, running, attempt)
	}
	if !attempt.Disposed {
		return ErrExecutionTeardownClosing
	}
	return store.CompareAndSetExecutorRunningIdleSuspension(
		ctx, running.SessionID, running.AgentExecutionID, running.UpdatedAt,
		running.IdleSuspensionState, models.ExecutorIdleSuspensionSuspended,
	)
}

func matchesIdleTeardown(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	return attempt != nil && attempt.IdleSuspension != nil && attempt.Reason == StopReasonIdleSuspension &&
		attempt.IdleSuspension.ExecutionID == row.AgentExecutionID && attempt.IdleSuspension.SessionID == row.SessionID
}

func verifiedRetainedDockerIdleStop(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	return (row.Runtime == executor.NameDocker || row.Runtime == executor.NameRemoteDocker) &&
		matchesIdleTeardown(row, attempt) && attempt.retainsDockerContainer() &&
		attempt.Confirmed && !attempt.AgentStopFailed && attempt.Request.Intent == types.TeardownRetained &&
		dockerTeardownClaimMatchesRow(row, attempt)
}

func completedDockerIdleSuspension(row *models.ExecutorRunning, attempt *executionTeardownAttempt) bool {
	if attempt == nil || attempt.Disposed || row.Status != models.ExecutorRunningStatusStopped ||
		row.IdleSuspensionState != models.ExecutorIdleSuspensionSuspended {
		return false
	}
	if verifiedRetainedDockerIdleStop(row, attempt) {
		return true
	}
	// Older backends wrote Suspended after exact Engine readback but left
	// the authorized fallback attempt in metadata.
	return isRemoteDockerRetain(row, attempt) && attempt.PendingDockerOwner != nil && qualifiedRemoteDockerRetain(row, attempt) &&
		matchesIdleTeardown(row, attempt) && authorizedDockerStopOnly(attempt) && unreportedDockerFallback(attempt)
}

func dockerTeardownNeedsRecovery(row *models.ExecutorRunning) bool {
	if !HasPersistedExecutionTeardown(row) {
		return false
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return true
	}
	return !attempt.Disposed && !completedDockerIdleSuspension(row, attempt)
}

func validatePersistedIdleSuspensionPolicy(
	ctx context.Context,
	store idleSuspensionInventory,
	identity IdleSuspensionIdentity,
	running *models.ExecutorRunning,
) error {
	if !identity.RequireCurrentPolicy || running.IdleSuspensionState != models.ExecutorIdleSuspensionInProgress {
		return nil
	}
	policyCurrent, err := store.ValidateExecutorRunningIdleSuspensionPolicy(
		ctx, identity.SessionID, identity.ExecutionID, identity.WorkspaceID, identity.PolicyUpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("validate persisted idle suspension policy before stop: %w", err)
	}
	if policyCurrent {
		return nil
	}
	resetErr := store.CompareAndSetExecutorRunningIdleSuspension(
		ctx, identity.SessionID, identity.ExecutionID, time.Time{},
		models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionNone,
	)
	return errors.Join(ErrIdleSuspensionRejected, resetErr)
}

func (m *Manager) hasTrackedExecutionActivity(executionID string) bool {
	key := executionActivityKey(executionID)
	m.activityMu.Lock()
	defer m.activityMu.Unlock()
	return m.activityLeases[key] != nil || len(m.activityPending[key]) > 0
}
