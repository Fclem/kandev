package acp

import (
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// Synthetic OMP 19.0.0 frames; see omp_background_test.go.

func TestOMPJobCardRouting(t *testing.T) {
	t.Run("frames after the card is terminal are job-only", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "sleep 3", "async": true})
		if got := h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil)); got != ompRouteOrdinary {
			t.Fatal("the launch result must reach the card")
		}
		if got := h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil)); got != ompRouteJobOnly {
			t.Fatal("progress after the card is terminal must not reach the card")
		}
		if got := h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "ok", nil)); got != ompRouteJobOnly {
			t.Fatal("the job's terminal frame must not reach a terminal card")
		}
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
	})

	t.Run("zero-registration mixed batch keeps its inline result and creates no row", func(t *testing.T) {
		for _, order := range [][]string{{"failed", "failed"}, {"failed", "text-only"}, {"failed", "result"}} {
			h := newOMPHarness(t)
			h.openPrompt()
			h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "inline"}}})
			failed := ompAsyncOutput("failed", "inline", "task", "registration failed", nil)
			if got := h.update("call-t", ompStatusError, failed); got != ompRouteOrdinary {
				t.Fatalf("order %v: first async.failed must reach the card", order)
			}
			last := failed
			want := ompRouteJobOnly
			switch order[1] {
			case "text-only":
				last = ompAsyncOutput("failed", "inline", "task", "different text is not proof of an inline result", nil)
			case "result":
				last = ompAsyncOutput("failed", "inline", "task", "inline child result", map[string]any{
					"results": []any{map[string]any{"id": "inline"}},
				})
				want = ompRouteOrdinary
			}
			if got := h.update("call-t", ompStatusError, last); got != want {
				t.Fatalf("order %v: routing = %v, want %v", order, got, want)
			}
			h.closePrompt()
			if len(h.emitted) != 0 {
				t.Fatalf("order %v: rows = %+v, want none", order, h.emitted)
			}
		}
	})

	t.Run("unbound frames after the launch prompt closes are dropped from the tool path", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "a"}}})
		h.closePrompt()
		h.openPrompt()
		if got := h.update("call-t", ompStatusError, ompAsyncOutput("failed", "a", "task", "", nil)); got != ompRouteJobOnly {
			t.Fatal("an unbound frame from a closed launch prompt must not reach the card")
		}
	})

	t.Run("cancel during a bound pre-return task update", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "a"}}})
		if got := h.update("call-t", "in_progress", ompAsyncOutput("running", "a", "task", "", nil)); got != ompRouteOrdinary {
			t.Fatal("pre-return progress must reach the open card")
		}
		h.closePrompt() // prompt A cancelled before the invocation result
		h.openPrompt()  // prompt B
		if got := h.update("call-t", "in_progress", ompAsyncOutput("running", "a", "task", "", nil)); got != ompRouteJobOnly {
			t.Fatal("a job frame during prompt B must be inspection-only")
		}
	})

	t.Run("frames bound to an earlier invocation are never forwarded", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.toolCall("call-a", map[string]any{"command": "b", "async": true})
		if got := h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil)); got != ompRouteJobOnly {
			t.Fatal("a late terminal for A must not reach B's card")
		}
	})
}

func TestOMPJobPromptGrace(t *testing.T) {
	t.Run("expiry yields unknown and a later terminal settles", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt()
		h.clock.advance(ompJobPromptGrace - time.Second)
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning)
		h.clock.advance(2 * time.Second)
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown)

		h.openPrompt()
		h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown,
			streams.RunStateRunning, streams.RunStateCompleted)
	})

	t.Run("a prompt inside the grace keeps jobs running", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt()
		h.clock.advance(time.Second)
		h.openPrompt()
		h.clock.advance(5 * ompJobPromptGrace)
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning)
	})

	t.Run("deadlines are per binding", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.toolCall("call-b", map[string]any{"command": "b", "async": true})
		h.update("call-b", ompStatusDone, ompAsyncOutput("running", "bg_2", "bash", "", nil))
		h.closePrompt()
		// A's late running evidence repeats with no prompt open (a prompt
		// abandoned after its cancel join timeout); B stays silent.
		for range 3 {
			h.clock.advance(4 * time.Second)
			h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil))
		}
		var bUnknown, aUnknown bool
		for _, obs := range h.emitted {
			if obs.State == streams.RunStateUnknown {
				bUnknown = bUnknown || obs.SourceCallID == "call-b"
				aUnknown = aUnknown || obs.SourceCallID == "call-a"
			}
		}
		if !bUnknown || aUnknown {
			t.Fatalf("emitted = %+v, want only the silent B aged to unknown", h.emitted)
		}
	})

	t.Run("a stale expiry callback does not age fresh evidence", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt()
		h.tracker.mu.Lock()
		staleToken := h.tracker.scopeToken
		h.tracker.mu.Unlock()
		h.clock.advance(ompJobPromptGrace - time.Second)
		h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.clock.mu.Lock()
		h.clock.now = h.clock.now.Add(2 * time.Second)
		h.clock.mu.Unlock()
		h.tracker.expire(staleToken)
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning)
	})

	t.Run("an aborted task child with no frame goes unknown", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "a"}}})
		h.update("call-t", ompStatusDone, ompAsyncOutput("running", "a", "task", "", nil))
		h.closePrompt()
		h.clock.advance(ompJobPromptGrace + time.Second)
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown)
	})
}
