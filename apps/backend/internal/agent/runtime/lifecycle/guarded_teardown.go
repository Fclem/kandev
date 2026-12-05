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
	Request           types.TeardownRequest `json:"request"`
	Reason            string                `json:"reason"`
	Force             bool                  `json:"force"`
	HardDeadline      time.Time             `json:"hard_deadline"`
	Confirmed         bool                  `json:"confirmed,omitempty"`
	AgentStopFailed   bool                  `json:"agent_stop_failed,omitempty"`
	Disposed          bool                  `json:"disposed,omitempty"`
	CaptureChild      bool                  `json:"capture_child,omitempty"`
	StopReport        retainedStopReport    `json:"stop_report,omitempty"`
	RetainedState     types.TeardownState   `json:"retained_state,omitempty"`
	ControlOffline    bool                  `json:"-"`
	controlStopResult *types.TeardownResult
	IdleSuspension    *IdleSuspensionIdentity `json:"idle_suspension,omitempty"`
	// ControlDisposal records that the attempt was dispatched as an exact
	// control-plane instance disposal, not a process stop, so recovery
	// resumes that disposal and its receipt.
	ControlDisposal      bool                        `json:"control_disposal,omitempty"`
	ControlIncarnationID string                      `json:"control_incarnation_id,omitempty"`
	PendingDockerOwner   *pendingDockerTeardownOwner `json:"pending_docker_owner,omitempty"`
}

type retainedStopReport uint8

const (
	retainedStopUnobserved retainedStopReport = iota
	retainedStopUnavailable
	retainedStopAnswered
	retainedStopRejected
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
	if err := m.checkPendingDockerDispatch(ctx, attempt); err != nil {
		return false, err
	}
	if attempt != nil {
		if attempt.Confirmed {
			return attempt.AgentStopFailed, nil
		}
		if attempt.controlStopResult != nil {
			return m.confirmRecoveredDockerStop(ctx, execution, attempt, *attempt.controlStopResult, execution.DeliveryIncarnationID)
		}
	}
	// The runtime claim prevents a replacement. Only the short capture and
	// close phases need the agentctl write lock; replay and ACK take readers.
	execution.agentctlLifecycleMu.Lock()
	client := execution.currentAgentCtlClient()
	execution.agentctlLifecycleMu.Unlock()
	if attempt != nil && m.remoteDockerTeardownDisconnected(execution, client) {
		return m.retryDisconnectedDockerTeardown(ctx, execution, attempt)
	}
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
	return m.dispatchExecutionTeardown(ctx, execution, client, attempt, fresh)
}

func (m *Manager) dispatchExecutionTeardown(ctx context.Context, execution *AgentExecution, client *agentctl.Client, attempt *executionTeardownAttempt, fresh bool) (bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
	defer cancel()
	firstProbe := fresh || (attempt.PendingDockerOwner != nil && attempt.CaptureChild)
	if attempt.CaptureChild {
		captured, err := m.captureRetainedStopChild(ctx, callCtx, execution, client, attempt)
		if err != nil {
			return m.finishDispatchedDockerTeardown(ctx, execution, client, attempt, types.TeardownResult{}, err, firstProbe)
		}
		attempt, fresh = captured, true
	}
	result, err := m.resolveExecutionTeardown(callCtx, client, attempt, fresh)
	return m.finishDispatchedDockerTeardown(ctx, execution, client, attempt, result, err, firstProbe)
}

func (m *Manager) finishDispatchedDockerTeardown(ctx context.Context, execution *AgentExecution, client *agentctl.Client,
	attempt *executionTeardownAttempt, result types.TeardownResult, err error, firstProbe bool,
) (bool, error) {
	if execution.RuntimeName == executor.NameRemoteDocker && result.State == "" && teardownAttemptUnreported(err) &&
		executionTeardownFallbackEligible(execution, attempt, err) {
		return m.retryDisconnectedDockerTeardown(ctx, execution, attempt)
	}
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
	if execution.RuntimeName == executor.NameRemoteDocker || execution.RuntimeName == executor.NameDocker {
		attempt.ControlIncarnationID = execution.DeliveryIncarnationID
		if attempt.ControlIncarnationID == "" {
			attempt.ControlIncarnationID = BackgroundWorkDisposalIncarnation(ctx, execution.SessionID)
		}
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
	if execution.RuntimeName == executor.NameRemoteDocker && (!inventory.GuardedDispose || inventory.ChildGeneration == 0) {
		return nil, errTeardownPeerChanged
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
	trackedRetain := tracksDockerRetainEvidence(execution, attempt) && attempt.dockerRetainPhase()
	if stopErr == nil && result.State == types.TeardownSealed {
		if !trackedRetain || canReplaceSealedRemoteDockerRetain(attempt) {
			return m.stopAfterSealedAttempt(ctx, execution, client, attempt)
		}
		m.armExecutionTeardownWaiter(execution)
		return false, ErrExecutionTeardownClosing
	}
	if attempt.dockerRetainPhase() && exactDockerTeardownTarget(execution) {
		next, err := m.checkpointResolvedRetainedDockerStop(ctx, execution, attempt, result, stopErr, firstProbe)
		if err != nil {
			return false, err
		}
		attempt = next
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
	var control *agentctl.ControlHTTPError
	if errors.As(err, &control) {
		return control.Status >= 500
	}
	var response *agentctl.TeardownHTTPError
	if errors.As(err, &response) {
		return response.Status == http.StatusNotFound || response.Status >= 500
	}
	if errors.Is(err, errContainerEndpointResolution) && !errors.Is(err, context.Canceled) {
		return true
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
	// Capture and commit the exact owner before publishing an immutable attempt.
	if execution.teardownAttempt.Load() == nil && exactDockerTeardownTarget(execution) &&
		next.Request.Intent == types.TeardownRetained && next.ControlIncarnationID != "" {
		if err := m.persistNewTrackedDockerRetain(ctx, execution, next); err != nil {
			return fmt.Errorf("persist exact teardown attempt: %w", err)
		}
		execution.teardownAttempt.Store(next)
		return nil
	}
	execution.agentctlLifecycleMu.Lock()
	prior := execution.teardownAttempt.Swap(next)
	execution.agentctlLifecycleMu.Unlock()
	var err error
	if prior != nil && prior.PendingDockerOwner != nil {
		err = m.persistPendingDockerTeardown(ctx, prior, next)
	} else {
		err = m.persistExecutorRunningResult(ctx, execution)
	}
	if err != nil {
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
		if err := m.checkPendingDockerDispatch(ctx, attempt); err != nil {
			return result, err
		}
		result, err = client.StopGuarded(ctx, attempt.Request)
	} else {
		result, err = m.readOrSealExecutionTeardown(ctx, client, attempt)
	}
	if err != nil {
		return result, err
	}
	if attempt.PendingDockerOwner != nil && attempt.PendingDockerOwner.Runtime == executor.NameRemoteDocker &&
		attempt.dockerRetainPhase() {
		if result.InstanceID != "" && result.InstanceID != attempt.PendingDockerOwner.InstanceID {
			return types.TeardownResult{}, errTeardownPeerChanged
		}
		return result, nil
	}
	for result.State == types.TeardownRunning {
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		case <-timer.C:
		}
		next, err := m.readOrSealExecutionTeardown(ctx, client, attempt)
		if err != nil {
			return result, err
		}
		result = next
	}
	return result, nil
}

func (m *Manager) readOrSealExecutionTeardown(ctx context.Context, client *agentctl.Client, pending *executionTeardownAttempt) (types.TeardownResult, error) {
	request := pending.Request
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
	if err := m.checkPendingDockerDispatch(ctx, pending); err != nil {
		return types.TeardownResult{}, err
	}
	if pending.dockerRetainPhase() && pending.PendingDockerOwner != nil &&
		pending.PendingDockerOwner.Runtime == executor.NameRemoteDocker {
		return readOrSealRemoteDockerRetain(ctx, client, pending, inventory.TeardownAttempts)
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
	attempt.RetainedState = ""
	if attempt.Request.Intent != types.TeardownDrainOnly &&
		(attempt.PendingDockerOwner == nil || attempt.Request.Intent != types.TeardownRetained) {
		attempt.Request.Intent = types.TeardownTerminal
	}
	if err := m.persistExecutionTeardown(ctx, execution, &attempt); err != nil {
		m.armExecutionTeardownWaiter(execution)
		return false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, types.TeardownDrainBudget)
	defer cancel()
	result, err := m.resolveExecutionTeardown(callCtx, client, &attempt, true)
	if execution.RuntimeName == executor.NameRemoteDocker && attempt.dockerRetainPhase() {
		return m.finishResolvedExecutionTeardown(ctx, execution, client, &attempt, result, err, true)
	}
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
	retainCleanupFailed := confirmed && result.CleanupError != "" && attempt.Request.Intent == types.TeardownRetained
	if retainCleanupFailed && needsTerminalDrain(execution, attempt) {
		return m.drainAfterReap(ctx, execution, client, attempt)
	}
	next := *attempt
	next.Confirmed = true
	next.AgentStopFailed = fallback || retainCleanupFailed || attempt.Request.Intent == types.TeardownDrainOnly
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

func needsTerminalDrain(execution *AgentExecution, attempt *executionTeardownAttempt) bool {
	return !exactDockerTeardownTarget(execution) || attempt.Force || shouldRunExecutorCleanup(attempt.Reason)
}

func (m *Manager) drainAfterReap(ctx context.Context, execution *AgentExecution, client *agentctl.Client, attempt *executionTeardownAttempt) (bool, error) {
	drainOnly := *attempt
	drainOnly.Request.AttemptID = uuid.NewString()
	drainOnly.RetainedState = ""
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

func executionTeardownCanForceContainer(execution *AgentExecution, attempt *executionTeardownAttempt, stopErr error) bool {
	if execution.RuntimeName == executor.NameRemoteDocker && attempt.Request.Intent == types.TeardownRetained &&
		!errors.Is(stopErr, errDockerTeardownControlOffline) {
		return false
	}
	return executionTeardownFallbackEligible(execution, attempt, stopErr)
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
	if dockerRetainBlocksFallback(execution, attempt) {
		return false
	}
	return attempt.Request.Intent != types.TeardownRetained ||
		(attempt.StopReport == retainedStopUnavailable && teardownAttemptUnreported(stopErr))
}

func dockerDrainFallbackAuthorized(attempt *executionTeardownAttempt, stopErr error) bool {
	return (attempt.Force || shouldRunExecutorCleanup(attempt.Reason)) &&
		attempt.StopReport != retainedStopRejected && attempt.RetainedState == "" &&
		!remoteDockerRetainRefused(stopErr) && teardownAttemptUnreported(stopErr)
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
	attempt := execution.teardownAttempt.Load()
	if execution.RuntimeName == executor.NameRemoteDocker && attempt != nil && attempt.ControlIncarnationID != "" {
		ctx = context.WithValue(ctx, sessionDeletionContextKey{}, sessionDeletionIdentity{
			taskID: execution.TaskID, sessionID: sessionID, incarnationID: attempt.ControlIncarnationID,
		})
	}
	if m.backgroundWorkProducerDisposed != nil && execution.Owner.Kind != ExecutionOwnerRun {
		if err := m.backgroundWorkProducerDisposed(ctx, sessionID, producerID); err != nil {
			return err
		}
	}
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

// BackgroundWorkDisposalIncarnation qualifies a disposal callback when its
// caller captured an exact queue incarnation.
func BackgroundWorkDisposalIncarnation(ctx context.Context, sessionID string) string {
	identity, _ := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity)
	if identity.sessionID != sessionID {
		return ""
	}
	return identity.incarnationID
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
	disposed, err := hasPersistedDeletionDisposal(row, identity.incarnationID)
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
func hasPersistedDeletionDisposal(row *models.ExecutorRunning, incarnation string) (bool, error) {
	if row == nil || row.Status != models.ExecutorRunningStatusStopped {
		return false, nil
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return false, err
	}
	if attempt != nil && attempt.ControlIncarnationID != "" && attempt.ControlIncarnationID != incarnation {
		return false, models.ErrExecutionRotated
	}
	if attempt != nil && attempt.PendingDockerOwner != nil {
		owner := attempt.PendingDockerOwner
		if !owner.matches(row) || attempt.Request.ProducerID != getMetadataString(row.Metadata, metadataAgentctlProducerID) ||
			owner.IncarnationID != incarnation {
			return false, models.ErrExecutionRotated
		}
	}
	return attempt != nil && attempt.Disposed && attempt.Confirmed, nil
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
	return dockerTeardownOfflineCandidate(record, containerID)
}

func dockerTeardownIncarnation(attempt *executionTeardownAttempt) string {
	if attempt.PendingDockerOwner != nil {
		return attempt.PendingDockerOwner.IncarnationID
	}
	return attempt.ControlIncarnationID
}

func dockerTeardownOfflineCandidate(record *models.ExecutorRunning, containerID string) *ExecutorInstance {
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
	if row.Runtime == executor.NameDocker && !matchesLocalDockerRecoveryVersion(row, instance) {
		return models.ErrExecutionRotated
	}
	if attempt.PendingDockerOwner != nil {
		return m.completeRecoveredPendingDockerAbsence(ctx, attempt, instance)
	}
	if row.Runtime == executor.NameRemoteDocker {
		return m.completeRecoveredTrackedDockerAbsence(ctx, row, instance, attempt)
	}
	if dockerTeardownClaimMatchesRow(row, attempt) {
		identity := sessionDeletionIdentity{taskID: row.TaskID, sessionID: row.SessionID, incarnationID: dockerTeardownIncarnation(attempt)}
		return m.completeRecoveredTrackedDockerAbsence(context.WithValue(ctx, sessionDeletionContextKey{}, identity), row, instance, attempt)
	}
	if instance.cleanupRecoveredDockerAbsence != nil {
		return models.ErrExecutionRotated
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
