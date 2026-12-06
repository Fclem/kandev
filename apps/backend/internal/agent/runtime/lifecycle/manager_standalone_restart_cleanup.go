package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agent/runtime/activity"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"go.uber.org/zap"
)

type persistedStandaloneCleanupStore interface {
	ListExecutorsRunning(ctx context.Context) ([]*models.ExecutorRunning, error)
}

type persistedTeardownCompletionStore interface {
	CompleteExecutorRunningTeardownIfCurrent(context.Context, *models.ExecutorRunning) error
}

// Persisted control disposals enter startup inventory only to finish the
// exact teardown, including when a tracked stop never returned.
func (m *Manager) startupDetachedStandaloneRecords(ctx context.Context) ([]*models.ExecutorRunning, error) {
	store, ok := m.runningWriter.(persistedStandaloneCleanupStore)
	if !ok {
		return nil, nil
	}
	rows, err := store.ListExecutorsRunning(ctx)
	if err != nil {
		return nil, err
	}
	var detached []*models.ExecutorRunning
	for _, row := range rows {
		if row == nil || row.Runtime != executor.NameStandalone || !HasPersistedExecutionTeardown(row) {
			continue
		}
		attempt, err := loadExecutionTeardown(row)
		if (err != nil && row.Status == models.ExecutorRunningStatusStopped) || (err == nil && attempt.ControlDisposal && !attempt.Disposed) {
			detached = append(detached, row)
		}
	}
	return detached, nil
}

func standaloneControlDisposalPending(row *models.ExecutorRunning) bool {
	attempt, err := loadExecutionTeardown(row)
	return err == nil && attempt != nil && attempt.ControlDisposal && !attempt.Disposed
}

func (m *Manager) guardDetachedStandaloneRecords(rows []*models.ExecutorRunning) {
	for _, row := range rows {
		m.recoveryGuard.RetainAsRemotePending(row.SessionID)
	}
}

func (m *Manager) completeRecoveredStandaloneDisposal(ctx context.Context, instance *ExecutorInstance) error {
	row, _, err := m.readRetainedInventory(ctx, instance.SessionID)
	if err != nil {
		return err
	}
	if row == nil || row.TaskID != instance.TaskID || row.AgentExecutionID != instance.InstanceID ||
		row.Runtime != executor.NameStandalone {
		return models.ErrExecutionRotated
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return err
	}
	receipt := instance.recoveredDisposal
	if attempt == nil || receipt.TeardownRequest != attempt.disposalRequest() {
		return models.ErrExecutionRotated
	}
	if err := m.persistStandaloneDisposal(ctx, row, attempt, *receipt); err != nil {
		return err
	}
	if attempt.ControlDisposal {
		m.recoveryGuard.Release(row.SessionID)
	}
	backend, err := m.executorRegistry.GetBackend(executor.NameStandalone)
	if runtime, ok := backend.(*StandaloneExecutor); err == nil && ok {
		_ = runtime.acknowledgeRecoveredDisposal(ctx, receipt)
	}
	return nil
}

func (m *Manager) persistStandaloneDisposal(
	ctx context.Context, row *models.ExecutorRunning, attempt *executionTeardownAttempt, result types.TeardownResult,
) error {
	if result.InstanceID != row.AgentExecutionID || result.TeardownRequest != attempt.disposalRequest() || !result.Reaped ||
		(result.State != types.TeardownDisposed && result.State != types.TeardownAbandoned) {
		return ErrExecutionTeardownClosing
	}
	if attempt.ControlDisposal {
		if _, err := m.detachedStandaloneIdentity(ctx, row, attempt); err != nil {
			return err
		}
	}
	if m.backgroundWorkProducerDisposed == nil {
		return errors.New("cannot record exact producer death")
	}
	if err := m.backgroundWorkProducerDisposed(ctx, row.SessionID, result.ProducerID); err != nil {
		return err
	}
	if result.State == types.TeardownAbandoned {
		return nil
	}
	store, ok := m.runningWriter.(persistedTeardownCompletionStore)
	if !ok {
		return errors.New("cannot persist exact standalone disposal")
	}
	next := *attempt
	next.Confirmed, next.Disposed = true, true
	observed := *row
	observed.Metadata = maps.Clone(row.Metadata)
	observed.Metadata[executionTeardownMetadataKey] = &next
	return store.CompleteExecutorRunningTeardownIfCurrent(ctx, &observed)
}

func buildExecutionTeardownContinuation(instance *ExecutorInstance) (*AgentExecution, error) {
	attempt, err := loadExecutionTeardown(&models.ExecutorRunning{Metadata: instance.Metadata})
	if err != nil {
		return nil, err
	}
	if attempt == nil || instance.Client == nil || instance.InstanceID == "" || instance.TaskID == "" ||
		attempt.Request.ProducerID != getMetadataString(instance.Metadata, metadataAgentctlProducerID) {
		return nil, ErrExecutionTeardownClosing
	}
	// This execution remains available to the teardown continuation only. It
	// must not publish running, probe the journal, or initialize a new child.
	execution := &AgentExecution{
		ID: instance.InstanceID, TaskID: instance.TaskID, SessionID: instance.SessionID,
		AgentProfileID: instance.AgentProfileID, RuntimeName: instance.RuntimeName, WorkspacePath: instance.WorkspacePath,
		ContainerID: instance.ContainerID, ContainerIP: instance.ContainerIP,
		ExecutorType: getMetadataString(instance.Metadata, MetadataKeyExecutorType),
		Status:       v1.AgentStatusRunning, metadata: instance.Metadata, agentctl: instance.Client,
		standaloneInstanceID: instance.StandaloneInstanceID, standalonePort: instance.StandalonePort,
	}
	execution.restoreIdleActivity(instance.Metadata)
	execution.teardownAttempt.Store(attempt)
	return execution, nil
}

func (m *Manager) restoreStandaloneExecutionTeardown(instance *ExecutorInstance) error {
	attempt, err := loadExecutionTeardown(&models.ExecutorRunning{Metadata: instance.Metadata})
	if err != nil {
		return err
	}
	if attempt != nil && attempt.ControlDisposal {
		// The dispatched operation was the exact control disposal; resume it
		// and its receipt, never the process stop and seal path.
		if instance.Client != nil {
			instance.Client.Close()
		}
		m.armDetachedStandaloneDisposalWaiter(instance.SessionID, attempt, false)
		return nil
	}
	execution, err := buildExecutionTeardownContinuation(instance)
	if err != nil {
		return err
	}
	if err := m.executionStore.Add(execution); err != nil {
		return err
	}
	m.armExecutionTeardownWaiter(execution)
	return nil
}

// armDetachedStandaloneDisposalWaiter re-dispatches the persisted control
// disposal of a detached standalone owner until its receipt is committed.
// One manager-owned waiter runs per attempt. Each pass reloads the session's
// row and continues only while it still carries this exact attempt, so it
// never acts on whichever row later holds the execution ID. The dispatch is
// idempotent at agentctl for the same attempt.
func (m *Manager) armDetachedStandaloneDisposalWaiter(sessionID string, attempt *executionTeardownAttempt, delayFirst bool) {
	if m.IsShuttingDown() || !m.claimStandaloneDisposalWaiter(attempt.Request.AttemptID) {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.releaseStandaloneDisposalWaiter(attempt.Request.AttemptID)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for wait := delayFirst; ; wait = true {
			if wait {
				select {
				case <-m.stopCh:
					return
				case <-ticker.C:
				}
			}
			err := m.continueDetachedStandaloneDisposal(sessionID, attempt)
			if err == nil || terminalDetachedDisposalError(err) {
				if err != nil {
					m.logger.Warn("detached standalone disposal stopped retrying",
						zap.String("session_id", sessionID), zap.Error(err))
				}
				return
			}
			m.logger.Debug("retrying unresolved detached standalone disposal",
				zap.String("session_id", sessionID), zap.Error(err))
		}
	}()
}

// continueDetachedStandaloneDisposal re-dispatches attempt against the
// session's current row when that row still carries it. A missing row, or a
// row whose attempt changed, is resolved for this waiter.
func (m *Manager) continueDetachedStandaloneDisposal(sessionID string, attempt *executionTeardownAttempt) error {
	ctx, cancel := context.WithTimeout(context.Background(), types.TeardownDrainBudget)
	defer cancel()
	row, _, err := m.readRetainedInventory(ctx, sessionID)
	if err != nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	if row == nil || row.Runtime != agentruntime.RuntimeStandalone {
		return nil
	}
	persisted, err := loadExecutionTeardown(row)
	if err != nil || persisted == nil || persisted.Request != attempt.Request {
		return err
	}
	if persisted.Disposed {
		m.recoveryGuard.Release(sessionID)
		return nil
	}
	if _, err := m.detachedStandaloneIdentity(ctx, row, attempt); err != nil {
		if errors.Is(err, models.ErrExecutionRotated) || errors.Is(err, models.ErrTaskSessionNotFound) {
			return nil
		}
		return err
	}
	if err := m.stopPersistedStandaloneRecord(ctx, row, attempt.Reason, attempt.Force, nil); err != nil {
		return err
	}
	m.recoveryGuard.Release(sessionID)
	return nil
}

func detachedStandaloneAttemptID(incarnationID, instanceID, producerID string) string {
	key := "kandev/delete-detached/v1\x00" + incarnationID + "\x00" + instanceID + "\x00" + producerID
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

func (m *Manager) detachedStandaloneIdentity(
	ctx context.Context, row *models.ExecutorRunning, attempt *executionTeardownAttempt,
) (string, error) {
	store, ok := m.runningWriter.(interface {
		GetTaskSession(context.Context, string) (*models.TaskSession, error)
	})
	if !ok {
		return "", ErrExecutionTeardownClosing
	}
	session, err := store.GetTaskSession(ctx, row.SessionID)
	if err != nil {
		return "", err
	}
	if session == nil || session.TaskID != row.TaskID || session.QueueIncarnationID == "" ||
		attempt.Request.ProducerID != getMetadataString(row.Metadata, metadataAgentctlProducerID) {
		return "", models.ErrExecutionRotated
	}
	if attempt.ControlIncarnationID != "" {
		if attempt.ControlIncarnationID != session.QueueIncarnationID {
			return "", models.ErrExecutionRotated
		}
	} else if attempt.Request.AttemptID != detachedStandaloneAttemptID(session.QueueIncarnationID, row.AgentExecutionID, attempt.Request.ProducerID) {
		return "", models.ErrExecutionRotated
	}
	return session.QueueIncarnationID, nil
}

func (m *Manager) claimStandaloneDisposalWaiter(attemptID string) bool {
	m.standaloneDisposalMu.Lock()
	defer m.standaloneDisposalMu.Unlock()
	if _, running := m.standaloneDisposalWaiters[attemptID]; running {
		return false
	}
	if m.standaloneDisposalWaiters == nil {
		m.standaloneDisposalWaiters = make(map[string]struct{})
	}
	m.standaloneDisposalWaiters[attemptID] = struct{}{}
	return true
}

func (m *Manager) releaseStandaloneDisposalWaiter(attemptID string) {
	m.standaloneDisposalMu.Lock()
	delete(m.standaloneDisposalWaiters, attemptID)
	m.standaloneDisposalMu.Unlock()
}

// liveStandaloneExecutionRow returns the authoritative standalone row for a
// session whose execution is no longer tracked in memory. Failed adoption
// detaches intentionally leave this row so Stop can still reach the peer.
func (m *Manager) liveStandaloneExecutionRow(ctx context.Context, sessionID string) *models.ExecutorRunning {
	if m == nil || sessionID == "" {
		return nil
	}
	reader, ok := m.runningWriter.(executorRunningReader)
	if !ok {
		return nil
	}
	row, err := reader.GetExecutorRunningBySessionID(ctx, sessionID)
	if err != nil || row == nil || row.Runtime != agentruntime.RuntimeStandalone ||
		row.AgentExecutionID == "" || isTerminalExecutorRunningStatus(row.Status) {
		return nil
	}
	return row
}

// stopPersistedStandaloneExecution stops the exact peer identified by a
// detached execution's authoritative runtime row. Healthy backend shutdown with
// agent survival enabled keeps the peer for the next backend.
func (m *Manager) stopPersistedStandaloneExecution(
	ctx context.Context,
	executionID string,
	reason string,
	force bool,
	stopWatch *stopWaitWatch,
) (bool, error) {
	if reason == StopReasonBackendShutdown && m.agentSurvivalEnabled {
		return false, nil
	}
	store, ok := m.runningWriter.(persistedStandaloneCleanupStore)
	if !ok {
		return false, nil
	}
	rows, err := store.ListExecutorsRunning(ctx)
	if err != nil {
		return true, fmt.Errorf("load persisted standalone runtime inventory: %w", err)
	}
	row, err := uniquePersistedStandaloneExecution(rows, executionID)
	if err != nil {
		return true, err
	}
	if row == nil {
		return false, nil
	}
	return true, m.stopPersistedStandaloneRecord(ctx, row, reason, force, stopWatch)
}

func (m *Manager) stopPersistedStandaloneRecord(
	ctx context.Context,
	row *models.ExecutorRunning,
	reason string,
	force bool,
	stopWatch *stopWaitWatch,
) error {
	if hasRetainedRestart(row) {
		return ErrExecutionTeardownClosing
	}
	if err := m.checkSessionDeletionAdmission(ctx, row.SessionID, row.AgentExecutionID, true); err != nil {
		return err
	}
	if identity, scoped := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity); scoped {
		current, err := m.deletionStopInventory(ctx, identity, row.AgentExecutionID)
		if err != nil {
			return err
		}
		if current == nil || current.TaskID != row.TaskID || current.SessionID != row.SessionID ||
			!current.UpdatedAt.Equal(row.UpdatedAt) {
			return models.ErrExecutionRotated
		}
	}
	stopWatch.advance(stopWaitActivity)
	activityLease, err := m.acquireActivity(ctx, activity.KindExecutionStopping)
	if err != nil {
		return err
	}
	defer activityLease.Release()

	if m.executorRegistry == nil {
		return errors.New("standalone runtime registry is unavailable")
	}
	backend, err := m.executorRegistry.GetBackend(executor.NameStandalone)
	if err != nil {
		return fmt.Errorf("get standalone runtime: %w", err)
	}
	attempt, err := loadExecutionTeardown(row)
	if err != nil {
		return fmt.Errorf("read persisted standalone teardown: %w", err)
	}
	if attempt != nil && attempt.Disposed {
		return m.repairPersistedStandaloneRow(ctx, row)
	}
	if identity, scoped := ctx.Value(sessionDeletionContextKey{}).(sessionDeletionIdentity); scoped && attempt == nil {
		row, attempt, err = m.stageDetachedStandaloneTeardown(ctx, identity, row, reason, force)
		if err != nil {
			return err
		}
	}
	stopWatch.advance(stopWaitRuntime)
	disposed, err := m.disposePersistedStandaloneRow(ctx, backend, row, attempt, reason, force)
	if err != nil {
		if !terminalDetachedDisposalError(err) {
			m.continueUnresolvedControlDisposal(row, attempt)
		}
		return fmt.Errorf("stop persisted standalone runtime: %w", err)
	}
	stopWatch.advance(stopWaitPersistence)
	if attempt != nil {
		if !disposed {
			m.continueUnresolvedControlDisposal(row, attempt)
			return ErrExecutionTeardownClosing
		}
	} else if err := m.repairPersistedStandaloneRow(ctx, row); err != nil {
		return fmt.Errorf("repair persisted standalone runtime row: %w", err)
	}
	m.clearRemoteStatus(row.SessionID)
	return nil
}

func (m *Manager) disposePersistedStandaloneRow(
	ctx context.Context, backend ExecutorBackend, row *models.ExecutorRunning, attempt *executionTeardownAttempt,
	reason string, force bool,
) (bool, error) {
	instance := &ExecutorInstance{
		InstanceID:           row.AgentExecutionID,
		TaskID:               row.TaskID,
		SessionID:            row.SessionID,
		RuntimeName:          agentruntime.RuntimeStandalone,
		StandaloneInstanceID: row.AgentExecutionID,
		StandalonePort:       row.AgentctlPort,
		Metadata:             row.Metadata,
		StopReason:           reason,
	}
	disposed := false
	if attempt != nil {
		instance.teardownRequest = attempt.disposalRequest()
		instance.producerDisposed = func(ctx context.Context, _ string, result types.TeardownResult) error {
			err := m.persistStandaloneDisposal(ctx, row, attempt, result)
			disposed = err == nil && result.State == types.TeardownDisposed
			return err
		}
	}
	err := m.stopWorkspaceRuntime(ctx, backend, instance, force)
	if err != nil && attempt != nil && attempt.ControlDisposal {
		if runtime, ok := backend.(*StandaloneExecutor); ok {
			err = m.confirmStandaloneDisposalWithoutReceipt(ctx, runtime, row, attempt, err)
			disposed = err == nil
		}
	}
	return disposed, err
}

func terminalDetachedDisposalError(err error) bool {
	return errors.Is(err, agentctl.ErrTeardownTargetMismatch)
}

// continueUnresolvedControlDisposal keeps an exact control disposal that
// ended without its receipt, including after a lost reply, moving without a
// restart or another request.
func (m *Manager) continueUnresolvedControlDisposal(row *models.ExecutorRunning, attempt *executionTeardownAttempt) {
	if attempt != nil && attempt.ControlDisposal {
		m.armDetachedStandaloneDisposalWaiter(row.SessionID, attempt, true)
	}
}

// repairPersistedStandaloneRow keeps the row resumable for a later explicit
// continuation while clearing its live process handle.
func (m *Manager) repairPersistedStandaloneRow(ctx context.Context, row *models.ExecutorRunning) error {
	if cas, ok := m.runningWriter.(interface {
		RepairExecutorRunningDeadIfCurrent(context.Context, string, string, time.Time) error
	}); ok {
		return cas.RepairExecutorRunningDeadIfCurrent(ctx, row.SessionID, row.AgentExecutionID, row.UpdatedAt)
	}
	if repair, ok := m.runningWriter.(interface {
		RepairExecutorRunningDead(context.Context, string) error
	}); ok {
		return repair.RepairExecutorRunningDead(ctx, row.SessionID)
	}
	return nil
}

func uniquePersistedStandaloneExecution(
	rows []*models.ExecutorRunning,
	executionID string,
) (*models.ExecutorRunning, error) {
	var found *models.ExecutorRunning
	for _, row := range rows {
		if row == nil || row.Runtime != agentruntime.RuntimeStandalone ||
			strings.TrimSpace(row.AgentExecutionID) != executionID {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("multiple persisted standalone rows match execution %q", executionID)
		}
		found = row
	}
	return found, nil
}

// stageDetachedStandaloneTeardown durably records the exact deletion attempt
// for a detached standalone owner before its stop is dispatched, with a CAS
// on the observed row, and returns the row as stored. A restart after the
// stop was accepted but before its receipt commits then finds the fence, so
// adoption and Resume cannot select that owner and the receipt still matches.
// A row without producer evidence keeps the legacy path.
func (m *Manager) stageDetachedStandaloneTeardown(
	ctx context.Context, identity sessionDeletionIdentity, row *models.ExecutorRunning, reason string, force bool,
) (*models.ExecutorRunning, *executionTeardownAttempt, error) {
	producer := getMetadataString(row.Metadata, metadataAgentctlProducerID)
	if producer == "" {
		return row, nil, nil
	}
	attemptID := detachedStandaloneAttemptID(identity.incarnationID, row.AgentExecutionID, producer)
	attempt := &executionTeardownAttempt{
		Request: types.TeardownRequest{
			AttemptID:  attemptID,
			ProducerID: producer, Intent: types.TeardownTerminal,
		},
		Reason: reason, Force: force, HardDeadline: row.UpdatedAt.Add(types.TeardownDrainBudget), ControlDisposal: true,
	}
	store, ok := m.runningWriter.(persistedTeardownCompletionStore)
	if !ok {
		return nil, nil, errors.New("cannot persist detached standalone teardown")
	}
	staged := *row
	staged.Metadata = maps.Clone(row.Metadata)
	staged.Metadata[executionTeardownMetadataKey] = attempt
	if err := store.CompleteExecutorRunningTeardownIfCurrent(ctx, &staged); err != nil {
		return nil, nil, err
	}
	stored, _, err := m.readRetainedInventory(ctx, row.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if stored == nil || stored.ID != row.ID || stored.AgentExecutionID != row.AgentExecutionID {
		return nil, nil, models.ErrExecutionRotated
	}
	persisted, err := loadExecutionTeardown(stored)
	if err != nil {
		return nil, nil, err
	}
	if persisted == nil || persisted.Request != attempt.Request {
		return nil, nil, models.ErrExecutionRotated
	}
	return stored, persisted, nil
}

// A guarded 404 alone proves nothing. The authenticated helper must account
// for the same owner, and an exclusive writer must not still hold its
// validated retained journal.
func (m *Manager) confirmStandaloneDisposalWithoutReceipt(
	ctx context.Context, runtime *StandaloneExecutor, row *models.ExecutorRunning, attempt *executionTeardownAttempt, stopErr error,
) error {
	var response *agentctl.TeardownHTTPError
	if !errors.As(stopErr, &response) || response.Status != http.StatusNotFound {
		return stopErr
	}
	incarnation, err := m.detachedStandaloneIdentity(ctx, row, attempt)
	if err != nil {
		return err
	}
	generations, ok := m.runningWriter.(harnessGenerationReader)
	if !ok {
		return stopErr
	}
	generation, err := generations.GetCurrentHarnessSessionGeneration(ctx, row.SessionID, incarnation)
	if err != nil || generation == nil || generation.Generation <= 0 {
		return errors.Join(stopErr, err)
	}
	if err := runtime.verifyDetachedStandaloneAbsence(ctx, row, attempt, journal.RetainedReconstructionEvidenceRequest{
		Root: m.dataDir, SessionID: row.SessionID, IncarnationID: incarnation, HarnessGeneration: uint64(generation.Generation),
	}); err != nil {
		return errors.Join(stopErr, err)
	}
	return m.persistStandaloneDisposal(ctx, row, attempt, types.TeardownResult{
		InstanceID: row.AgentExecutionID, TeardownRequest: attempt.disposalRequest(), State: types.TeardownDisposed, Reaped: true,
	})
}

func (r *StandaloneExecutor) verifyDetachedStandaloneAbsence(
	ctx context.Context, row *models.ExecutorRunning, attempt *executionTeardownAttempt, request journal.RetainedReconstructionEvidenceRequest,
) error {
	control, controlCtx, release, lease, err := r.acquireControl(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := checkDetachedStandaloneInventory(controlCtx, control, row, attempt); err != nil {
		return err
	}
	proof, err := control.ReadRetainedReconstructionEvidence(controlCtx, request)
	if err != nil {
		return err
	}
	d := proof.Descriptor
	if !d.Durable || d.SessionID != request.SessionID || d.IncarnationID != request.IncarnationID ||
		d.HarnessGeneration != request.HarnessGeneration {
		return ErrExecutionTeardownClosing
	}
	if err := checkDetachedStandaloneInventory(controlCtx, control, row, attempt); err != nil {
		return err
	}
	return checkStandaloneOwnerLease(lease)
}

func checkDetachedStandaloneInventory(
	ctx context.Context, control *agentctl.ControlClient, row *models.ExecutorRunning, attempt *executionTeardownAttempt,
) error {
	inventory, err := control.ListTeardownInventory(ctx)
	if err != nil || !inventory.GuardedDispose || inventory.Instances == nil {
		return errors.Join(ErrExecutionTeardownClosing, err)
	}
	for _, info := range inventory.Instances {
		if info == nil || info.ID == row.AgentExecutionID || info.SessionID == row.SessionID || info.ProducerID == attempt.Request.ProducerID {
			return ErrExecutionTeardownClosing
		}
	}
	for _, receipt := range inventory.TeardownReceipts {
		if receipt.ProducerID == attempt.Request.ProducerID || receipt.InstanceID == row.AgentExecutionID {
			return ErrExecutionTeardownClosing
		}
	}
	return nil
}
