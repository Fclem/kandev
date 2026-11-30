package process

import (
	"context"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/types"
)

// The first guarded stop cannot verify the native reap; the same child exits
// afterwards. A retry of the same exact attempt must verify the reap instead
// of returning the stale completion forever, and only then becomes terminal.
func TestGuardedStopRetriesUnverifiedReapUnderSameAttempt(t *testing.T) {
	manager := NewManager(&config.InstanceConfig{WorkDir: t.TempDir(), SessionID: "session-1"}, newTestLogger(t))
	t.Cleanup(manager.CloseAdmission)
	stub := newStubAdapter()
	stub.requiresProcessKill = true
	manager.adapter = stub
	manager.status.Store(StatusStopped)
	manager.mainReapPending.Store(true)
	childExited := make(chan struct{})
	manager.doneCh = childExited

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request := types.TeardownRequest{AttemptID: "terminal-stop", ProducerID: manager.ProcessManagerID(), Intent: types.TeardownTerminal}
	first, err := manager.GuardedStop(ctx, request)
	if err != nil || first.Reaped {
		t.Fatalf("first stop = %+v, %v; want a completion without a verified reap", first, err)
	}
	waitGuardedStopDone(t, ctx, manager, request.AttemptID)
	if manager.guardedStops.terminal != nil {
		t.Fatal("an unverified reap made the stop terminal")
	}

	close(childExited)
	retry, err := manager.GuardedStop(ctx, request)
	if err != nil || !retry.Reaped || retry.TeardownRequest != request {
		t.Fatalf("retry = %+v, %v; want the same attempt with a verified reap", retry, err)
	}
	waitGuardedStopDone(t, ctx, manager, request.AttemptID)
	manager.startMu.Lock()
	terminal := manager.guardedStops.terminal
	manager.startMu.Unlock()
	if terminal == nil || terminal.request != request {
		t.Fatal("the verified retry did not become the terminal stop")
	}
}

func waitGuardedStopDone(t *testing.T, ctx context.Context, manager *Manager, attemptID string) {
	t.Helper()
	manager.startMu.Lock()
	attempt := manager.guardedStops.attempts[attemptID]
	manager.startMu.Unlock()
	select {
	case <-attempt.done:
	case <-ctx.Done():
		t.Fatal("guarded stop did not finish")
	}
}

// A retained stop of child generation 1 completes without a verified reap,
// and a successor child (generation 2) starts. A late retry of the old
// request reads the old receipt; it must never take a new stop claim on the
// successor.
func TestGuardedStopRetryNeverStopsSuccessorGeneration(t *testing.T) {
	manager := NewManager(&config.InstanceConfig{WorkDir: t.TempDir(), SessionID: "session-1"}, newTestLogger(t))
	t.Cleanup(manager.CloseAdmission)
	stub := newStubAdapter()
	stub.requiresProcessKill = true
	manager.adapter = stub
	manager.status.Store(StatusStopped)
	manager.mainReapPending.Store(true)
	manager.doneCh = make(chan struct{})
	manager.startupEvidenceMu.Lock()
	manager.startupGeneration = 1
	manager.startupEvidenceMu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request := types.TeardownRequest{
		AttemptID: "retained-stop", ProducerID: manager.ProcessManagerID(), Intent: types.TeardownRetained, ChildGeneration: 1,
	}
	if first, err := manager.GuardedStop(ctx, request); err != nil || first.Reaped {
		t.Fatalf("first stop = %+v, %v; want a completion without a verified reap", first, err)
	}
	waitGuardedStopDone(t, ctx, manager, request.AttemptID)

	// The successor child is installed and running.
	manager.startupEvidenceMu.Lock()
	manager.startupGeneration = 2
	manager.startupEvidenceMu.Unlock()
	manager.mainReapPending.Store(false)
	manager.status.Store(StatusRunning)

	retry, err := manager.GuardedStop(ctx, request)
	if err != nil || retry.Reaped || retry.State != types.TeardownRetainedState {
		t.Fatalf("retry = %+v, %v; want the old unverified receipt", retry, err)
	}
	manager.startMu.Lock()
	active := manager.guardedStops.active
	manager.startMu.Unlock()
	if active != nil || manager.Status() != StatusRunning {
		t.Fatalf("the old request took a new stop claim on generation 2 (active=%v, status=%s)", active != nil, manager.Status())
	}
}
