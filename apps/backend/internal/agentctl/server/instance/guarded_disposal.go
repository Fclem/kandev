package instance

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
)

var ErrDisposalUnknown = errors.New("guarded disposal attempt not found")

type disposalKey struct {
	instanceID string
	attemptID  string
}

type guardedDisposal struct {
	request  types.TeardownRequest
	instance *Instance
	deadline time.Time
	done     chan struct{}
	mu       sync.Mutex
	result   types.TeardownResult
	// internal marks an automatic disposal under a generated attempt that no
	// caller can acknowledge.
	internal bool
}

// DisposeGuarded obtains a stable claim on the exact producer. A completed
// request returns its original receipt even when that instance ID has been
// reused, rather than looking up and stopping the successor.
func (m *Manager) DisposeGuarded(ctx context.Context, id string, request types.TeardownRequest) (types.TeardownResult, error) {
	attempt, err := m.claimGuardedDisposal(ctx, id, request, false)
	if err != nil {
		return types.TeardownResult{}, err
	}
	return attempt.waitSnapshot(ctx), nil
}

func (attempt *guardedDisposal) waitSnapshot(ctx context.Context) types.TeardownResult {
	wait, cancel := context.WithDeadline(ctx, attempt.deadline)
	defer cancel()
	select {
	case <-attempt.done:
	case <-wait.Done():
	}
	return attempt.snapshot()
}

func (m *Manager) stopCapturedInstance(ctx context.Context, id string, inst *Instance) error {
	m.mu.RLock()
	existing, shuttingDown := inst.disposal, m.shuttingDown
	m.mu.RUnlock()
	if existing == nil && shuttingDown {
		return m.performInstanceStop(ctx, id, inst, false)
	}
	if existing == nil {
		var err error
		existing, err = m.claimGuardedDisposal(ctx, id, types.TeardownRequest{
			ProducerID: inst.producerID, AttemptID: uuid.NewString(), Intent: types.TeardownDrain,
		}, true)
		if err != nil {
			return err
		}
	}
	result := existing.waitSnapshot(ctx)
	if result.State == types.TeardownDisposed {
		return nil
	}
	if result.CleanupError != "" {
		return errors.New(result.CleanupError)
	}
	return process.ErrInspectionTeardownClosing
}

func (m *Manager) claimGuardedDisposal(ctx context.Context, id string, request types.TeardownRequest, internal bool) (*guardedDisposal, error) {
	if !validGuardedDisposal(request) {
		return nil, process.ErrTeardownInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := disposalKey{instanceID: id, attemptID: request.AttemptID}
	if existing := m.disposals[key]; existing != nil {
		if existing.request != request {
			return nil, process.ErrTeardownTargetMismatch
		}
		snapshot := existing.snapshot()
		if snapshot.State != types.TeardownClosing || snapshot.CleanupError == "" {
			return existing, nil
		}
	}
	instance := m.instances[id]
	if instance == nil {
		return nil, ErrDisposalUnknown
	}
	if request.ProducerID != instance.producerID {
		return nil, process.ErrTeardownTargetMismatch
	}
	if m.shuttingDown {
		return nil, ErrManagerShuttingDown
	}
	if instance.disposal != nil && instance.disposal != m.disposals[key] {
		return nil, process.ErrManagerStopping
	}
	proc, ok := instance.manager.(*process.Manager)
	if !ok {
		return nil, process.ErrTeardownTargetMismatch
	}
	attempt := &guardedDisposal{
		request: request, instance: instance, deadline: time.Now().Add(types.TeardownDrainBudget), done: make(chan struct{}),
		result:   types.TeardownResult{TeardownRequest: request, InstanceID: id, State: types.TeardownRunning},
		internal: internal,
	}
	if m.disposals == nil {
		m.disposals = make(map[disposalKey]*guardedDisposal)
	}
	m.disposals[key] = attempt
	instance.disposal = attempt
	go m.runGuardedDisposal(context.WithoutCancel(ctx), attempt, proc)
	return attempt, nil
}

func validGuardedDisposal(request types.TeardownRequest) bool {
	return request.ProducerID != "" && request.AttemptID != "" && len(request.AttemptID) <= 128 &&
		request.ChildGeneration == 0 && (request.Intent == types.TeardownDrain || request.Intent == types.TeardownNoDrain)
}

func (m *Manager) runGuardedDisposal(ctx context.Context, attempt *guardedDisposal, proc *process.Manager) {
	defer close(attempt.done)
	inst := attempt.instance
	hardLimit := time.AfterFunc(types.TeardownHardLimit, func() { m.abandonGuardedDisposal(attempt, proc) })
	defer hardLimit.Stop()
	discard := attempt.request.Intent == types.TeardownNoDrain
	err := m.performInstanceStop(ctx, inst.ID, inst, discard)
	if errors.Is(err, process.ErrInspectionTeardownClosing) {
		err = proc.AwaitInstanceTeardown(ctx)
		if err == nil {
			err = m.performInstanceStop(ctx, inst.ID, inst, discard)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	if attempt.internal {
		// Nobody can acknowledge an automatic disposal, so its completed
		// entry must not keep the stopped instance or grow the inventory.
		defer delete(m.disposals, disposalKey{instanceID: inst.ID, attemptID: attempt.request.AttemptID})
	}
	if err == nil {
		attempt.result.State = types.TeardownDisposed
		attempt.result.Reaped = true
		attempt.result.CleanupError = ""
		return
	}
	if attempt.result.State != types.TeardownAbandoned {
		attempt.result.State = types.TeardownClosing
	}
	attempt.result.CleanupError = err.Error()
	inst.disposal = nil
}

func (m *Manager) abandonGuardedDisposal(attempt *guardedDisposal, proc *process.Manager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst := attempt.instance
	if m.instances[inst.ID] != inst || inst.disposal != attempt || !proc.AbandonInstanceTeardown() {
		return
	}
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	attempt.result.State = types.TeardownAbandoned
	attempt.result.Reaped = true
	inst.setStatus(string(types.TeardownAbandoned))
}

func (a *guardedDisposal) snapshot() types.TeardownResult {
	a.mu.Lock()
	defer a.mu.Unlock()
	result := a.result
	if result.State == types.TeardownRunning {
		result.Deadline = a.deadline
		if !time.Now().Before(a.deadline) {
			result.State = types.TeardownClosing
		}
	}
	return result
}

// DisposalReceipts gives authenticated inventory exact stop evidence without
// querying a per-instance journal, including after port or ID reuse.
func (m *Manager) DisposalReceipts() []types.TeardownResult {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []types.TeardownResult
	for _, attempt := range m.disposals {
		result = append(result, attempt.snapshot())
	}
	return result
}

// AckDisposalReceipt releases only a positively identified completion receipt.
func (m *Manager) AckDisposalReceipt(id string, request types.TeardownRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := disposalKey{instanceID: id, attemptID: request.AttemptID}
	attempt := m.disposals[key]
	if attempt == nil {
		return ErrDisposalUnknown
	}
	if attempt.request != request {
		return process.ErrTeardownTargetMismatch
	}
	if attempt.snapshot().State != types.TeardownDisposed {
		return process.ErrManagerStopping
	}
	delete(m.disposals, key)
	return nil
}
