package process

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types"
)

var (
	ErrTeardownTargetMismatch = errors.New(types.TeardownTargetMismatch)
	ErrTeardownSealed         = errors.New("teardown attempt was sealed before admission")
	ErrTeardownInvalid        = errors.New("invalid guarded teardown request")
)

// guardedStopLedger is indexed under startMu, which also protects the claim
// against a child generation changing before the guarded stop captures it.
type guardedStopLedger struct {
	attempts map[string]*guardedStop
	active   *guardedStop
	terminal *guardedStop
	legacy   int
}

type guardedStop struct {
	request  types.TeardownRequest
	deadline time.Time
	flushed  chan struct{}
	done     chan struct{}
	// generation is the child generation the stop claim was taken on.
	generation uint64

	mu             sync.Mutex
	result         types.TeardownResult
	retainedBusyAt time.Time
	restartDrainIO bool
}

// GuardedStop admits exactly one producer/generation-qualified stop. The
// caller may leave once the flush target is known; the attempt lives until
// it either sees that ACK or runs out of drain budget.
func (m *Manager) GuardedStop(ctx context.Context, request types.TeardownRequest) (types.TeardownResult, error) {
	attempt, err := m.claimGuardedStop(ctx, request, false)
	if err != nil {
		if attempt != nil {
			return attempt.snapshot(), err
		}
		return types.TeardownResult{}, err
	}
	waitCtx, cancel := context.WithDeadline(ctx, attempt.deadline)
	defer cancel()
	if request.RestartSubprocess {
		select {
		case <-attempt.done:
		case <-waitCtx.Done():
		}
		return attempt.snapshot(), nil
	}
	select {
	case <-attempt.done:
	case <-attempt.flushed:
	case <-waitCtx.Done():
	}
	return attempt.snapshot(), nil
}

// SealGuardedStop proves a not-yet-admitted stop cannot execute later, or
// returns the admitted attempt's current state instead.
func (m *Manager) SealGuardedStop(ctx context.Context, request types.TeardownRequest) (types.TeardownResult, error) {
	attempt, err := m.claimGuardedStop(ctx, request, true)
	if err != nil {
		return types.TeardownResult{}, err
	}
	return attempt.snapshot(), nil
}

func (m *Manager) claimGuardedStop(ctx context.Context, request types.TeardownRequest, seal bool) (*guardedStop, error) {
	if !validGuardedStop(request) {
		return nil, ErrTeardownInvalid
	}
	m.startMu.Lock()
	defer m.startMu.Unlock()
	if request.ProducerID != m.ProcessManagerID() {
		return nil, ErrTeardownTargetMismatch
	}
	ledger := &m.guardedStops
	if existing := ledger.attempts[request.AttemptID]; existing != nil {
		return m.reclaimGuardedStop(ctx, existing, request, seal)
	}
	if (request.Intent == types.TeardownRetained || request.ChildGeneration != 0) &&
		request.ChildGeneration != m.ProcessGeneration() {
		return nil, ErrTeardownTargetMismatch
	}
	if !seal && m.guardedStopAdmissionClosed(ledger) {
		return nil, ErrManagerStopping
	}
	if seal {
		attempt := newGuardedStop(request)
		attempt.result.State = types.TeardownSealed
		close(attempt.flushed)
		close(attempt.done)
		m.registerGuardedStop(attempt)
		return attempt, nil
	}
	return m.startGuardedStop(ctx, request), nil
}

// reclaimGuardedStop answers a claim for an attempt already in the ledger;
// the caller holds startMu.
func (m *Manager) reclaimGuardedStop(
	ctx context.Context, existing *guardedStop, request types.TeardownRequest, seal bool,
) (*guardedStop, error) {
	if existing.request != request {
		return nil, ErrTeardownTargetMismatch
	}
	if seal {
		return existing, nil
	}
	if existing.snapshot().State == types.TeardownSealed {
		return existing, ErrTeardownSealed
	}
	if !request.RestartSubprocess && existing.completedWithoutReap() && m.unverifiedReapRetryAdmissible(existing) {
		// The exact attempt completed without a verified native reap. A
		// retry under the same producer and child claim reaps again instead
		// of repeating a completion that can never become terminal; the
		// instance stays fenced meanwhile.
		return m.startGuardedStop(ctx, request), nil
	}
	return existing, nil
}

// unverifiedReapRetryAdmissible re-checks, under startMu, that a retry would
// still target the child the original claim was taken on and that no other
// teardown owns the manager. Otherwise the caller only reads the old receipt.
func (m *Manager) unverifiedReapRetryAdmissible(existing *guardedStop) bool {
	ledger := &m.guardedStops
	if ledger.active != nil || ledger.terminal != nil || ledger.legacy != 0 {
		return false
	}
	return m.ProcessGeneration() == existing.generation
}

func newGuardedStop(request types.TeardownRequest) *guardedStop {
	return &guardedStop{
		request: request, deadline: time.Now().Add(types.TeardownDrainBudget),
		flushed: make(chan struct{}), done: make(chan struct{}),
		result: types.TeardownResult{TeardownRequest: request, State: types.TeardownRunning},
	}
}

// registerGuardedStop indexes an attempt; the caller holds startMu.
func (m *Manager) registerGuardedStop(attempt *guardedStop) {
	ledger := &m.guardedStops
	if ledger.attempts == nil {
		ledger.attempts = make(map[string]*guardedStop)
	}
	ledger.attempts[attempt.request.AttemptID] = attempt
}

// startGuardedStop admits and runs an attempt; the caller holds startMu.
func (m *Manager) startGuardedStop(ctx context.Context, request types.TeardownRequest) *guardedStop {
	attempt := newGuardedStop(request)
	attempt.generation = m.ProcessGeneration()
	m.registerGuardedStop(attempt)
	m.guardedStops.active = attempt
	go m.runGuardedStop(context.WithoutCancel(ctx), attempt)
	return attempt
}

// completedWithoutReap reports a finished attempt whose native reap was not
// verified. The caller holds startMu, which finishGuardedStop also holds.
func (a *guardedStop) completedWithoutReap() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.result.State == types.TeardownRetainedState && !a.result.Reaped
}

func (m *Manager) guardedStopAdmissionClosed(ledger *guardedStopLedger) bool {
	m.admissionMu.Lock()
	closed := m.stopping
	m.admissionMu.Unlock()
	return closed || ledger.active != nil || ledger.legacy != 0 || ledger.terminal != nil
}

func validGuardedStop(request types.TeardownRequest) bool {
	if request.AttemptID == "" || len(request.AttemptID) > 128 || request.ProducerID == "" {
		return false
	}
	if request.RestartSubprocess && request.Intent != types.TeardownRetained {
		return false
	}
	switch request.Intent {
	case types.TeardownTerminal, types.TeardownDrainOnly, types.TeardownRetained:
		return true
	default:
		return false
	}
}

func (m *Manager) runGuardedStop(parent context.Context, attempt *guardedStop) {
	ctx, cancel := context.WithDeadline(parent, attempt.deadline)
	defer cancel()
	terminal := attempt.request.Intent != types.TeardownRetained
	if terminal && attempt.request.Intent == types.TeardownTerminal {
		m.CloseAdmission()
		m.fenceAdapterForTeardown()
		_ = m.WaitForAdmission(context.WithoutCancel(ctx))
	}
	var source *inspectionSourceEntry
	if inspection, ok := m.GetAdapter().(adapter.InspectionSource); ok {
		source = m.inspectionEntry(inspection)
	}
	var cleanupErr error
	if attempt.request.Intent == types.TeardownDrainOnly {
		if !m.nativeTeardownReaped() {
			cleanupErr = errors.New("terminal drain requires verified native reap")
		} else {
			m.CloseAdmission()
		}
	} else {
		cleanupErr = m.stop(ctx, true)
	}
	reaped := m.nativeTeardownReaped()
	attempt.recordReap(reaped, cleanupErr)
	ready := func(target inspectionCheckpoint) {
		attempt.publishFlushTarget(target)
	}
	if reaped {
		// Native reap must not wait for the durable writer. The attempt
		// still owns the delivery drain and must not release the journal
		// or admit a successor while that writer is in flight.
		m.wg.Wait()
		if attempt.request.RestartSubprocess {
			m.drainRestartInspection(source, attempt)
		} else {
			m.drainInspection(ctx, terminal, source, ready)
		}
		// The append arbiter may still be owned after the bounded slot pass.
		release := m.acquireForegroundAppend()
		release()
	} else {
		ready(inspectionCheckpoint{})
	}
	m.finishGuardedStop(attempt, terminal && reaped)
}

func (m *Manager) nativeTeardownReaped() bool {
	return m.Status() == StatusStopped && !m.mainReapPending.Load()
}

func (m *Manager) finishGuardedStop(attempt *guardedStop, terminal bool) {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	attempt.mu.Lock()
	attempt.result.State = types.TeardownRetainedState
	attempt.mu.Unlock()
	if terminal {
		m.guardedStops.terminal = attempt
	}
	m.guardedStops.active = nil
	close(attempt.done)
}

func (a *guardedStop) recordReap(reaped bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.result.Reaped = reaped
	if reaped && a.request.Intent == types.TeardownRetained {
		a.retainedBusyAt = time.Now().Add(types.TeardownHardLimit)
	}
	if err != nil {
		a.result.CleanupError = err.Error()
	}
}

func (a *guardedStop) publishFlushTarget(target inspectionCheckpoint) {
	a.mu.Lock()
	a.result.StreamID = target.streamID
	a.result.FlushTarget = target.sequence
	a.mu.Unlock()
	close(a.flushed)
}

func (a *guardedStop) setRestartDrainIO(active bool) {
	a.mu.Lock()
	a.restartDrainIO = active
	a.mu.Unlock()
}

func (a *guardedStop) snapshot() types.TeardownResult {
	return a.snapshotAt(time.Now())
}

func (a *guardedStop) snapshotAt(now time.Time) types.TeardownResult {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := a.result
	if a.request.RestartSubprocess {
		result.Deadline = a.deadline
	}
	if result.State != types.TeardownRunning {
		return result
	}
	if !a.retainedBusyAt.IsZero() && !now.Before(a.retainedBusyAt) &&
		(!a.request.RestartSubprocess || a.restartDrainIO) {
		result.State = types.TeardownRetainedState
		result.JournalIOStalled = true
		return result
	}
	result.Deadline = a.deadline
	if !now.Before(a.deadline) {
		result.State = types.TeardownClosing
	}
	return result
}

// TeardownInventory is process-only; it never reads the journal or waits
// for its writer lock, including while an attempt is closing.
func (m *Manager) TeardownInventory() types.TeardownInventory {
	return m.teardownInventoryAt(time.Now())
}

func (m *Manager) teardownInventoryAt(now time.Time) types.TeardownInventory {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	result := types.TeardownInventory{
		ProducerID: m.ProcessManagerID(), GuardedDispose: true,
		RestartSubprocess: true,
		ChildGeneration:   m.ProcessGeneration(),
		TeardownAttempts:  make([]types.TeardownResult, 0, len(m.guardedStops.attempts)),
	}
	for _, attempt := range m.guardedStops.attempts {
		snapshot := attempt.snapshotAt(now)
		result.TeardownAttempts = append(result.TeardownAttempts, snapshot)
		result.JournalIOStalled = result.JournalIOStalled || snapshot.JournalIOStalled
	}
	return result
}

func (m *Manager) hasGuardedStop() bool {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	return m.guardedStops.active != nil || m.guardedStops.terminal != nil
}

// Terminal stop and instance disposal share one flush. A retained stop is
// joined before permanent teardown claims the native subprocess.
func (m *Manager) joinPriorGuardedStop() (flushed bool, cleanupFailed bool) {
	m.startMu.Lock()
	active := m.guardedStops.active
	prior := m.guardedStops.terminal
	m.startMu.Unlock()
	if active != nil {
		<-active.done
		m.startMu.Lock()
		prior = m.guardedStops.terminal
		m.startMu.Unlock()
	}
	if prior == nil {
		return false, false
	}
	return true, prior.snapshot().CleanupError != ""
}
