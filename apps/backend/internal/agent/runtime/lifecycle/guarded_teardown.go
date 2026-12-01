package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

const executionTeardownMetadataKey = "guarded_teardown"

var (
	ErrExecutionTeardownClosing = errors.New("execution teardown is still closing")
	ErrRetainedStorageBusy      = errors.New("retained agentctl journal is busy")
	ErrRetainedJournalHeld      = errors.New("previous agentctl still owns the retained delivery journal")
	errTeardownPeerChanged      = errors.New("authenticated teardown peer changed producer")
)

var errDockerTeardownControlOffline = errors.New("saved Docker control listener is unreachable")

type executionTeardownAttempt struct {
	Request         types.TeardownRequest   `json:"request"`
	Reason          string                  `json:"reason"`
	Force           bool                    `json:"force"`
	HardDeadline    time.Time               `json:"hard_deadline"`
	Confirmed       bool                    `json:"confirmed,omitempty"`
	AgentStopFailed bool                    `json:"agent_stop_failed,omitempty"`
	Disposed        bool                    `json:"disposed,omitempty"`
	CaptureChild    bool                    `json:"capture_child,omitempty"`
	StopReport      retainedStopReport      `json:"stop_report,omitempty"`
	ControlOffline  bool                    `json:"-"`
	IdleSuspension  *IdleSuspensionIdentity `json:"idle_suspension,omitempty"`
	// ControlDisposal records that the attempt was dispatched as an exact
	// control-plane instance disposal, not a process stop, so recovery
	// resumes that disposal and its receipt.
	ControlDisposal      bool   `json:"control_disposal,omitempty"`
	ControlIncarnationID string `json:"control_incarnation_id,omitempty"`
}

type retainedStopReport uint8

const (
	retainedStopUnobserved retainedStopReport = iota
	retainedStopUnavailable
	retainedStopAnswered
)

func (a *executionTeardownAttempt) disposalRequest() types.TeardownRequest {
	return types.TeardownRequest{
		AttemptID: a.Request.AttemptID, ProducerID: a.Request.ProducerID, Intent: types.TeardownDrain,
	}
}

// SetSessionDeletionAdmission installs the gate shared with the session
// deletion reservation. It must be wired before starting lifecycle workers.
func (m *Manager) SetSessionDeletionAdmission(check func(context.Context, string, string, bool) error) {
	m.sessionDeletionAdmission = check
}

func (m *Manager) checkSessionDeletionAdmission(ctx context.Context, sessionID, executionID string, stop bool) error {
	if m.sessionDeletionAdmission == nil || sessionID == "" {
		return nil
	}
	return m.sessionDeletionAdmission(ctx, sessionID, executionID, stop)
}

func (m *Manager) checkStopDeletionAdmission(ctx context.Context, executionID string) error {
	if m.sessionDeletionAdmission == nil {
		return nil
	}
	if execution, exists := m.executionStore.Get(executionID); exists {
		return m.checkSessionDeletionAdmission(ctx, execution.SessionID, executionID, true)
	}
	if pending := m.remoteRecoveryForExecution(executionID); pending != nil {
		return m.checkSessionDeletionAdmission(ctx, pending.record.SessionID, executionID, true)
	}
	return nil
}

// VerifySessionDeletionAbsent either proves absence or disposes the exact
// inventory-only standalone owner under the active deletion reservation.
func (m *Manager) VerifySessionDeletionAbsent(ctx context.Context) error {
	identity, ok := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity)
	if !ok {
		return errors.New("session deletion identity is required")
	}
	if err := m.checkSessionDeletionAdmission(ctx, identity.sessionID, "", true); err != nil {
		return err
	}
	if _, err := m.deletionStopInventory(ctx, identity, ""); err != nil {
		return err
	}
	if _, tracked := m.executionStore.GetBySessionID(identity.sessionID); tracked ||
		m.pendingRemoteRecoveryForSession(identity.sessionID) != nil {
		return models.ErrExecutionRotated
	}
	if m.executorRegistry == nil {
		return errors.New("standalone deletion inventory is unavailable")
	}
	backend, err := m.executorRegistry.GetBackend(executor.NameStandalone)
	if err != nil {
		return err
	}
	runtime, ok := backend.(*StandaloneExecutor)
	if !ok {
		return errors.New("standalone deletion inventory is unavailable")
	}
	return m.disposeInventoryOnlyStandalone(ctx, identity, runtime)
}

func (m *Manager) disposeInventoryOnlyStandalone(ctx context.Context, identity sessionDeletionIdentity, runtime *StandaloneExecutor) error {
	control, controlCtx, release, _, err := runtime.acquireControl(ctx)
	if err != nil {
		return err
	}
	defer release()
	inventory, err := runtime.listTeardownInventoryWithRetry(controlCtx, control)
	if err != nil {
		return err
	}
	candidate, err := inventoryOnlyDeletionCandidate(inventory.Instances, identity)
	if err != nil || candidate == nil {
		return err
	}
	if m.backgroundWorkProducerDisposed == nil {
		return errors.New("cannot record exact producer death")
	}
	if _, err := m.deletionStopInventory(controlCtx, identity, ""); err != nil {
		return err
	}
	if err := m.checkSessionDeletionAdmission(controlCtx, identity.sessionID, "", true); err != nil {
		return err
	}
	return disposeCapturedAgentctl(controlCtx, control, candidate, types.TeardownDrain,
		func(ctx context.Context, sessionID string, result types.TeardownResult) error {
			return m.backgroundWorkProducerDisposed(ctx, sessionID, result.ProducerID)
		})
}

func inventoryOnlyDeletionCandidate(instances []*agentctl.InstanceInfo, identity sessionDeletionIdentity) (*agentctl.InstanceInfo, error) {
	var candidate *agentctl.InstanceInfo
	for _, instance := range instances {
		if instance == nil || instance.SessionID != identity.sessionID {
			continue
		}
		if candidate != nil || instance.TaskID != identity.taskID || instance.QueueIncarnationID != identity.incarnationID ||
			!instance.GuardedDispose || instance.ProducerID == "" || instance.ID == "" {
			return nil, ErrExecutionTeardownClosing
		}
		candidate = instance
	}
	return candidate, nil
}

func (m *Manager) acquirePromptOperation(ctx context.Context, execution *AgentExecution) (func(), error) {
	release, err := execution.acquireContextResetOperation(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.checkSessionDeletionAdmission(ctx, execution.SessionID, execution.ID, false); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// HasPersistedExecutionTeardown also treats unreadable metadata as an
// owned teardown, so recovery cannot bypass it with an ordinary stop.
func HasPersistedExecutionTeardown(row *models.ExecutorRunning) bool {
	return row != nil && row.Metadata[executionTeardownMetadataKey] != nil
}

func loadExecutionTeardown(row *models.ExecutorRunning) (*executionTeardownAttempt, error) {
	if !HasPersistedExecutionTeardown(row) {
		return nil, nil
	}
	body, err := json.Marshal(row.Metadata[executionTeardownMetadataKey])
	if err != nil {
		return nil, err
	}
	var attempt executionTeardownAttempt
	if err := json.Unmarshal(body, &attempt); err != nil {
		return nil, err
	}
	if attempt.Request.AttemptID == "" || attempt.Request.ProducerID == "" || attempt.HardDeadline.IsZero() {
		return nil, errors.New("invalid persisted guarded teardown attempt")
	}
	return &attempt, nil
}

func (m *Manager) stopAgentctlBeforeRuntime(
	ctx context.Context, execution *AgentExecution, reason string, force, legacyForce bool, idle *IdleSuspensionIdentity,
) (bool, error) {
	attempt := execution.teardownAttempt.Load()
	producer := execution.inspectionProducerSnapshot()
	if producer == "" {
		producer = execution.metadataString(metadataAgentctlProducerID)
	}
	if attempt == nil && producer == "" {
		return m.stopExecutionAgentctl(ctx, execution.ID, execution, legacyForce), nil
	}
	if attempt != nil && attempt.Confirmed {
		return attempt.AgentStopFailed, nil
	}
	// The runtime claim prevents a replacement. Only the short capture and
	// close phases need the agentctl write lock; replay and ACK take readers.
	execution.agentctlLifecycleMu.Lock()
	client := execution.currentAgentCtlClient()
	execution.agentctlLifecycleMu.Unlock()
	if client == nil {
		if attempt != nil && attempt.ControlOffline {
			return m.retryDisconnectedDockerTeardown(ctx, execution, attempt)
		}
		return false, ErrExecutionTeardownClosing
	}
	fresh := attempt == nil
	if fresh {
		var err error
		attempt, err = m.beginExecutionTeardown(ctx, execution, producer, reason, force, idle)
		if err != nil {
			return false, err
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
	defer cancel()
	firstProbe := fresh
	if attempt.CaptureChild {
		captured, err := m.captureRetainedStopChild(ctx, callCtx, execution, client, attempt)
		if err != nil {
			return m.finishResolvedExecutionTeardown(ctx, execution, client, attempt, types.TeardownResult{}, err, firstProbe)
		}
		attempt, fresh = captured, true
	}
	result, err := m.resolveExecutionTeardown(callCtx, client, attempt, fresh)
	return m.finishResolvedExecutionTeardown(ctx, execution, client, attempt, result, err, firstProbe)
}

func (m *Manager) beginExecutionTeardown(
	ctx context.Context, execution *AgentExecution, producer, reason string, force bool,
	idle *IdleSuspensionIdentity,
) (*executionTeardownAttempt, error) {
	if m.runningWriter == nil {
		return nil, errors.New("cannot admit guarded teardown without durable runtime inventory")
	}
	request := types.TeardownRequest{ProducerID: producer, AttemptID: uuid.NewString(), Intent: types.TeardownTerminal}
	if executionTeardownRetainsHelper(execution, reason, force) {
		request.Intent = types.TeardownRetained
	}
	attempt := &executionTeardownAttempt{
		Request: request, Reason: reason, Force: force, HardDeadline: time.Now().Add(types.TeardownHardLimit),
		IdleSuspension: idle, CaptureChild: request.Intent == types.TeardownRetained,
	}
	releaseAdmission, err := execution.acquireContextResetExclusive(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseAdmission()
	if err := m.persistExecutionTeardown(ctx, execution, attempt); err != nil {
		return nil, err
	}
	return attempt, nil
}

func (m *Manager) captureRetainedStopChild(
	ctx, callCtx context.Context, execution *AgentExecution, client *agentctl.Client, attempt *executionTeardownAttempt,
) (*executionTeardownAttempt, error) {
	inventory, err := client.GetTeardownInventory(callCtx)
	if err != nil {
		return nil, err
	}
	generation := client.ProcessGeneration()
	if inventory.ProducerID != attempt.Request.ProducerID || (generation != 0 && generation != inventory.ChildGeneration) {
		return nil, errTeardownPeerChanged
	}
	next := *attempt
	next.Request.ChildGeneration = inventory.ChildGeneration
	next.CaptureChild = false
	if err := m.persistExecutionTeardown(ctx, execution, &next); err != nil {
		return nil, err
	}
	return &next, nil
}

func (m *Manager) finishResolvedExecutionTeardown(
	ctx context.Context, execution *AgentExecution, client *agentctl.Client, attempt *executionTeardownAttempt,
	result types.TeardownResult, stopErr error, firstProbe bool,
) (bool, error) {
	if stopErr == nil && result.State == types.TeardownSealed {
		return m.stopAfterSealedAttempt(ctx, execution, client, attempt)
	}
	if attempt.Request.Intent == types.TeardownRetained && exactDockerTeardownTarget(execution) {
		report := retainedTeardownReport(attempt.StopReport, result, stopErr, firstProbe)
		if report != attempt.StopReport {
			next := *attempt
			next.StopReport = report
			if err := m.persistExecutionTeardown(ctx, execution, &next); err != nil {
				m.armExecutionTeardownWaiter(execution)
				return false, err
			}
			attempt = &next
		}
	}
	return m.completeExecutionTeardown(ctx, execution, client, attempt, result, stopErr)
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

func teardownAttemptUnreported(err error) bool {
	if errors.Is(err, errDockerTeardownControlOffline) {
		return true
	}
	var response *agentctl.TeardownHTTPError
	if errors.As(err, &response) {
		return response.Status == http.StatusNotFound || response.Status >= 500
	}
	var request *url.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &request) && !errors.Is(err, context.Canceled))
}

func executionTeardownRetainsHelper(execution *AgentExecution, reason string, force bool) bool {
	switch execution.RuntimeName {
	case executor.NameDocker, executor.NameRemoteDocker:
		return shouldPreserveRecoverableRuntime(execution, reason) || (!force && !shouldTeardownDockerContainer(reason))
	case executor.NameKubernetes:
		return !execution.metadataBool(metadataKubernetesTaskOwned) && !force && !shouldRunExecutorCleanup(reason)
	case executor.NameSprites, executor.NamePluginRemote:
		return !shouldRunExecutorCleanup(reason)
	default:
		return false
	}
}

func (m *Manager) persistExecutionTeardown(ctx context.Context, execution *AgentExecution, next *executionTeardownAttempt) error {
	execution.agentctlLifecycleMu.Lock()
	prior := execution.teardownAttempt.Swap(next)
	execution.agentctlLifecycleMu.Unlock()
	if err := m.persistExecutorRunningResult(ctx, execution); err != nil {
		execution.teardownAttempt.CompareAndSwap(next, prior)
		return fmt.Errorf("persist exact teardown attempt: %w", err)
	}
	return nil
}

func (m *Manager) resolveExecutionTeardown(
	ctx context.Context, client *agentctl.Client, attempt *executionTeardownAttempt, fresh bool,
) (types.TeardownResult, error) {
	var result types.TeardownResult
	var err error
	if fresh {
		result, err = client.StopGuarded(ctx, attempt.Request)
	} else {
		result, err = readOrSealExecutionTeardown(ctx, client, attempt.Request)
	}
	if err != nil {
		return result, err
	}
	for result.State == types.TeardownRunning {
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		case <-timer.C:
		}
		next, err := readOrSealExecutionTeardown(ctx, client, attempt.Request)
		if err != nil {
			return result, err
		}
		result = next
	}
	return result, nil
}

func readOrSealExecutionTeardown(ctx context.Context, client *agentctl.Client, request types.TeardownRequest) (types.TeardownResult, error) {
	inventory, err := client.GetTeardownInventory(ctx)
	if err != nil {
		return types.TeardownResult{}, err
	}
	if inventory.ProducerID != request.ProducerID {
		return types.TeardownResult{}, errTeardownPeerChanged
	}
	if request.ChildGeneration != 0 && inventory.ChildGeneration != request.ChildGeneration {
		return types.TeardownResult{}, errTeardownPeerChanged
	}
	for _, attempt := range inventory.TeardownAttempts {
		if attempt.TeardownRequest != request {
			continue
		}
		if attempt.State == types.TeardownRetainedState && !attempt.Reaped {
			// A completion without a verified native reap stays fenced and is
			// retried under the same exact claim, so agentctl reaps again.
			return client.StopGuarded(ctx, request)
		}
		return attempt, nil
	}
	return client.SealGuardedStop(ctx, request)
}

func (m *Manager) stopAfterSealedAttempt(
	ctx context.Context, execution *AgentExecution, client *agentctl.Client, prior *executionTeardownAttempt,
) (bool, error) {
	attempt := *prior
	attempt.Request.AttemptID = uuid.NewString()
	if attempt.Request.Intent != types.TeardownDrainOnly {
		attempt.Request.Intent = types.TeardownTerminal
	}
	if err := m.persistExecutionTeardown(ctx, execution, &attempt); err != nil {
		m.armExecutionTeardownWaiter(execution)
		return false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
	defer cancel()
	result, err := m.resolveExecutionTeardown(callCtx, client, &attempt, true)
	return m.completeExecutionTeardown(ctx, execution, client, &attempt, result, err)
}

func (m *Manager) completeExecutionTeardown(
	ctx context.Context, execution *AgentExecution, client *agentctl.Client, attempt *executionTeardownAttempt,
	result types.TeardownResult, stopErr error,
) (bool, error) {
	confirmed := stopErr == nil && result.State == types.TeardownRetainedState && result.Reaped
	fallback := !confirmed && executionTeardownCanForceContainer(execution, attempt, stopErr)
	if !confirmed && !fallback {
		m.armExecutionTeardownWaiter(execution)
		return false, errors.Join(ErrExecutionTeardownClosing, stopErr)
	}
	if confirmed && result.CleanupError != "" && attempt.Request.Intent == types.TeardownRetained {
		drainOnly := *attempt
		drainOnly.Request.AttemptID = uuid.NewString()
		drainOnly.Request.Intent = types.TeardownDrainOnly
		if err := m.persistExecutionTeardown(ctx, execution, &drainOnly); err != nil {
			m.armExecutionTeardownWaiter(execution)
			return false, err
		}
		callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
		defer cancel()
		result, err := m.resolveExecutionTeardown(callCtx, client, &drainOnly, true)
		return m.completeExecutionTeardown(ctx, execution, client, &drainOnly, result, err)
	}
	next := *attempt
	next.Confirmed = true
	next.AgentStopFailed = fallback || attempt.Request.Intent == types.TeardownDrainOnly
	if err := m.persistExecutionTeardown(ctx, execution, &next); err != nil {
		m.armExecutionTeardownWaiter(execution)
		return false, err
	}
	execution.agentctlLifecycleMu.Lock()
	if client != nil && execution.currentAgentCtlClient() == client {
		client.Close()
	}
	execution.agentctlLifecycleMu.Unlock()
	return next.AgentStopFailed, nil
}

func executionTeardownCanForceContainer(execution *AgentExecution, attempt *executionTeardownAttempt, stopErr error) bool {
	// A container ID is an exact destructive target, unlike a reusable
	// listener address or standalone instance ID.
	var rejected *agentctl.TeardownHTTPError
	if errors.As(stopErr, &rejected) && rejected.Status == http.StatusConflict {
		return false
	}
	if !exactDockerTeardownTarget(execution) || time.Now().Before(attempt.HardDeadline) || errors.Is(stopErr, errTeardownPeerChanged) {
		return false
	}
	return attempt.Request.Intent != types.TeardownRetained ||
		(attempt.StopReport == retainedStopUnavailable && teardownAttemptUnreported(stopErr))
}

func exactDockerTeardownTarget(execution *AgentExecution) bool {
	return execution.ContainerID != "" && (execution.RuntimeName == executor.NameDocker || execution.RuntimeName == executor.NameRemoteDocker)
}

func (m *Manager) armExecutionTeardownWaiter(execution *AgentExecution) {
	if m.IsShuttingDown() || !execution.teardownWaiter.CompareAndSwap(false, true) {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer execution.teardownWaiter.Store(false)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-ticker.C:
			}
			attempt := execution.teardownAttempt.Load()
			if attempt == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), types.TeardownDrainBudget)
			err := m.retryExecutionTeardown(ctx, execution, attempt)
			cancel()
			if err == nil || errors.Is(err, ErrExecutionNotFound) {
				return
			}
		}
	}()
}

func (m *Manager) retryExecutionTeardown(ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt) error {
	if attempt.IdleSuspension != nil {
		return m.SuspendIdle(ctx, *attempt.IdleSuspension)
	}
	return m.StopAgentWithReason(ctx, execution.ID, attempt.Reason, attempt.Force)
}

func (m *Manager) recordExecutionTeardownDisposal(
	ctx context.Context, execution *AgentExecution, sessionID string, result types.TeardownResult,
) error {
	return m.recordExecutionTeardownEvidence(ctx, execution, sessionID, result.ProducerID, result.State == types.TeardownDisposed)
}

func (m *Manager) recordExecutionTeardownEvidence(
	ctx context.Context, execution *AgentExecution, sessionID, producerID string, disposed bool,
) error {
	if m.backgroundWorkProducerDisposed != nil && execution.Owner.Kind != ExecutionOwnerRun {
		if err := m.backgroundWorkProducerDisposed(ctx, sessionID, producerID); err != nil {
			return err
		}
	}
	attempt := execution.teardownAttempt.Load()
	if attempt == nil || !disposed {
		return nil
	}
	next := *attempt
	next.Disposed = true
	return m.persistExecutionTeardown(ctx, execution, &next)
}

type sessionDeletionContextKey struct{}

type sessionDeletionIdentity struct {
	sessionID, taskID, incarnationID string
}

// WithSessionDeletionIdentity qualifies a forced stop with the session
// incarnation authorized for deletion.
func WithSessionDeletionIdentity(ctx context.Context, session *models.TaskSession) context.Context {
	return context.WithValue(ctx, sessionDeletionContextKey{}, sessionDeletionIdentity{
		sessionID: session.ID, taskID: session.TaskID, incarnationID: session.QueueIncarnationID,
	})
}

func (m *Manager) checkScopedDeletionStop(
	ctx context.Context, identity sessionDeletionIdentity, executionID, reason string, force bool,
) (*models.ExecutorRunning, bool, error) {
	if reason != StopReasonSessionDeleted || !force {
		return nil, false, errors.New("deletion identity is restricted to forced session deletion")
	}
	if err := m.checkSessionDeletionAdmission(ctx, identity.sessionID, executionID, true); err != nil {
		return nil, false, err
	}
	row, err := m.deletionStopInventory(ctx, identity, executionID)
	if err != nil {
		return nil, false, err
	}
	if tracked, exists := m.executionStore.Get(executionID); exists {
		if tracked.TaskID != identity.taskID || tracked.SessionID != identity.sessionID {
			return nil, false, models.ErrExecutionRotated
		}
		return row, false, nil
	}
	if row == nil {
		return nil, false, ErrExecutionNotFound
	}
	disposed, err := hasPersistedDeletionDisposal(row)
	return row, disposed, err
}

func (m *Manager) deletionStopInventory(ctx context.Context, identity sessionDeletionIdentity, executionID string) (*models.ExecutorRunning, error) {
	if identity.incarnationID == "" {
		return nil, errors.New("session deletion requires a queue incarnation")
	}
	store, ok := m.runningWriter.(interface {
		GetTaskSession(context.Context, string) (*models.TaskSession, error)
	})
	if !ok {
		return nil, errors.New("session deletion runtime inventory is unavailable")
	}
	current, err := store.GetTaskSession(ctx, identity.sessionID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.TaskID != identity.taskID || current.QueueIncarnationID != identity.incarnationID {
		return nil, models.ErrExecutionRotated
	}
	row, available, err := m.readRetainedInventory(ctx, identity.sessionID)
	if err != nil {
		return nil, err
	}
	if !available {
		return nil, errors.New("session deletion runtime inventory is unavailable")
	}
	if row != nil && (row.TaskID != identity.taskID || row.AgentExecutionID != executionID) {
		return nil, models.ErrExecutionRotated
	}
	return row, nil
}

// A deletion retry may arrive after the waiter removed the live execution.
// An exact persisted disposal is evidence; an absent execution alone isn't.
func hasPersistedDeletionDisposal(row *models.ExecutorRunning) (bool, error) {
	if row == nil || row.Status != models.ExecutorRunningStatusStopped {
		return false, nil
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return false, err
	}
	return attempt != nil && attempt.Disposed && attempt.Confirmed, nil
}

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
	execution.teardownAttempt.Store(current)
	execution.AgentProfileID = row.ExecutionProfileID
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

func dockerTeardownAbsence(record *models.ExecutorRunning, containerID string) *ExecutorInstance {
	return &ExecutorInstance{
		InstanceID: record.AgentExecutionID, SessionID: record.SessionID, TaskID: record.TaskID,
		RuntimeName: record.Runtime, ContainerID: containerID, Metadata: record.Metadata, recoveredContainerAbsent: true,
	}
}

func dockerTeardownControlOffline(record *models.ExecutorRunning, containerID string, attempt *executionTeardownAttempt, err error) *ExecutorInstance {
	if attempt == nil || !teardownAttemptUnreported(err) ||
		(attempt.Request.Intent == types.TeardownRetained && attempt.StopReport != retainedStopUnavailable) {
		return nil
	}
	return &ExecutorInstance{
		InstanceID: record.AgentExecutionID, SessionID: record.SessionID, TaskID: record.TaskID,
		RuntimeName: record.Runtime, ContainerID: containerID, Metadata: record.Metadata, recoveredControlOffline: true,
	}
}

func (m *Manager) commitDockerTeardownAbsence(ctx context.Context, row *models.ExecutorRunning, instance *ExecutorInstance) error {
	attempt, err := validateDockerTeardownRecovery(row, instance)
	if err != nil {
		return err
	}
	store, ok := m.runningWriter.(persistedTeardownCompletionStore)
	if !ok || m.backgroundWorkProducerDisposed == nil {
		return errors.New("cannot persist verified Docker producer absence")
	}
	if err := m.backgroundWorkProducerDisposed(ctx, row.SessionID, attempt.Request.ProducerID); err != nil {
		return err
	}
	attempt.Disposed, attempt.Confirmed = true, true
	observed := *row
	observed.Metadata = maps.Clone(row.Metadata)
	observed.Metadata[executionTeardownMetadataKey] = attempt
	return store.CompleteExecutorRunningTeardownIfCurrent(ctx, &observed)
}

func (m *Manager) restoreLocalDockerTeardown(ctx context.Context, instance *ExecutorInstance) error {
	row, _, err := m.readRetainedInventory(ctx, instance.SessionID)
	if err != nil {
		return err
	}
	if instance.recoveredContainerAbsent {
		return m.commitDockerTeardownAbsence(ctx, row, instance)
	}
	execution, err := buildDockerTeardownContinuation(row, instance)
	if err != nil {
		return err
	}
	if err := m.executionStore.Add(execution); err != nil {
		return err
	}
	m.armExecutionTeardownWaiter(execution)
	return nil
}

func (m *Manager) finishRetainedExecutionTeardown(ctx context.Context, execution *AgentExecution, attempt *executionTeardownAttempt) error {
	row, _, err := m.readRetainedInventory(ctx, executionInventorySessionID(execution))
	if err != nil {
		return err
	}
	if row == nil || row.TaskID != execution.TaskID || row.AgentExecutionID != execution.ID || row.Runtime != execution.RuntimeName {
		return models.ErrExecutionRotated
	}
	stored, err := loadExecutionTeardown(row)
	if err != nil {
		return err
	}
	if stored == nil && row.Status == models.ExecutorRunningStatusStopped &&
		getMetadataString(row.Metadata, metadataAgentctlProducerID) == attempt.Request.ProducerID {
		return nil
	}
	if stored == nil || stored.Request != attempt.Request || !stored.Confirmed || stored.Disposed {
		return models.ErrExecutionRotated
	}
	store, ok := m.runningWriter.(persistedTeardownCompletionStore)
	if !ok {
		return errors.New("cannot persist retained runtime stop")
	}
	row.Metadata = maps.Clone(row.Metadata)
	delete(row.Metadata, executionTeardownMetadataKey)
	row.Metadata[metadataAgentctlProducerID] = stored.Request.ProducerID
	return store.CompleteExecutorRunningTeardownIfCurrent(ctx, row)
}

func (m *Manager) claimDetachedDockerTeardown(
	ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning,
) (*AgentExecution, error) {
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
	if err != nil {
		m.discardRemoteRecoveryInstance(instance)
	}
	return execution, err
}

func (m *Manager) registerDetachedDockerTeardown(
	ctx context.Context, identity sessionDeletionIdentity, row, record *models.ExecutorRunning, instance *ExecutorInstance, stage bool,
) (*AgentExecution, error) {
	current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.ID != row.ID || !current.UpdatedAt.Equal(row.UpdatedAt) {
		return nil, models.ErrExecutionRotated
	}
	if instance.recoveredContainerAbsent {
		return nil, m.commitDockerTeardownAbsence(ctx, record, instance)
	}
	if stage {
		store, ok := m.runningWriter.(persistedTeardownCompletionStore)
		if !ok {
			return nil, errors.New("cannot persist detached Docker teardown")
		}
		if err := store.CompleteExecutorRunningTeardownIfCurrent(ctx, record); err != nil {
			return nil, err
		}
	}
	execution, err := buildDockerTeardownContinuation(record, instance)
	if err != nil {
		return nil, err
	}
	if err := m.executionStore.Add(execution); err != nil {
		return nil, err
	}
	m.armExecutionTeardownWaiter(execution)
	return execution, nil
}
