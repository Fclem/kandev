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
