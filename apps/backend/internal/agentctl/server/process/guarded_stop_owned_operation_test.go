package process

import (
	"context"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types"
)

// A WS request owner such as a successful LoadSession can be parked on an
// adapter barrier that only the adapter's close releases, while the update
// worker behind it is blocked on a journal append. A terminal stop must close
// that exact adapter before it joins its request owners, so the native reap
// completes while the append is still blocked.
func TestTerminalStopReapsBeforeParkedRequestOwnerAndBlockedAppend(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	manager, appended, unblock := managerWithStalledAppend(t, ctx)
	defer unblock()
	stub := newStubAdapter()
	manager.mu.Lock()
	manager.adapter = stub
	manager.mu.Unlock()

	_, release, err := manager.BeginOwnedOperation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ownerDone := make(chan struct{})
	go func() {
		defer close(ownerDone)
		defer release()
		// The barrier watches the adapter's lifetime, not the request.
		for range stub.updatesCh {
		}
	}()

	request := types.TeardownRequest{
		AttemptID: "terminal-stop", ProducerID: manager.ProcessManagerID(),
		Intent: types.TeardownTerminal, ChildGeneration: manager.ProcessGeneration(),
	}
	reaped := make(chan types.TeardownResult, 1)
	go func() {
		attempt, err := manager.claimGuardedStop(ctx, request, false)
		if err != nil {
			t.Errorf("claim terminal stop: %v", err)
			close(reaped)
			return
		}
		for {
			if result := attempt.snapshot(); result.Reaped {
				reaped <- result
				return
			}
			select {
			case <-ctx.Done():
				close(reaped)
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	select {
	case _, ok := <-reaped:
		if !ok {
			t.Fatal("terminal stop never verified the native reap")
		}
	case <-ctx.Done():
		t.Fatal("terminal stop never verified the native reap")
	}
	select {
	case err := <-appended:
		t.Fatalf("the append was released before the native reap: %v", err)
	default:
	}
	select {
	case <-ownerDone:
	case <-ctx.Done():
		t.Fatal("the parked request owner was never released")
	}
}
