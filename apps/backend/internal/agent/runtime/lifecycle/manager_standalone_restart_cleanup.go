package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agent/runtime/activity"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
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
	return m.stopPersistedStandaloneRecord(ctx, row, attempt.Reason, attempt.Force, nil)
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
	stopWatch.advance(stopWaitRuntime)
	if err := m.stopWorkspaceRuntime(ctx, backend, instance, force); err != nil {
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

func terminalDetachedDisposalError(err error) bool {
	return errors.Is(err, models.ErrExecutionRotated) || errors.Is(err, agentctl.ErrTeardownTargetMismatch)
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
	key := "kandev/delete-detached/v1\x00" + identity.incarnationID + "\x00" + row.AgentExecutionID + "\x00" + producer
	attempt := &executionTeardownAttempt{
		Request: types.TeardownRequest{
			AttemptID:  uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String(),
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
