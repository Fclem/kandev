package acp

import "testing"

// A plain terminal tool result (no async details) closes the invocation's
// card like a launch result does, so a later job terminal in the same prompt
// stays off the tool path.
func TestOMPOrdinaryTerminalFrameClosesCard(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "explore", "task": "a"}}})
	h.update("call-t", "in_progress", ompAsyncOutput("running", "explore", "task", "progress", nil))
	if got := h.update("call-t", ompStatusDone, map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}}); got != ompRouteOrdinary {
		t.Fatalf("plain terminal routing = %v, want the card", got)
	}
	if got := h.update("call-t", ompStatusDone, ompAsyncOutput("completed", "explore", "task", "finished", nil)); got != ompRouteJobOnly {
		t.Fatalf("job terminal after the card closed routed %v, want job-only", got)
	}
	h.closePrompt()
}

// Live frames on a native handle that was never installed create no binding,
// so reap has nothing to retire for it.
func TestOMPUninstalledHandleCreatesNoWorkloadOrRetirement(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	h.session = "native-never-installed"
	h.toolCall("call-x", map[string]any{"command": "sleep 3", "async": true})
	h.update("call-x", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
	h.session = "native-1"
	h.closePrompt()
	h.tracker.reap()
	h.drain()
	if len(h.emitted) != 0 {
		t.Fatalf("emitted = %+v, want nothing for an uninstalled handle", h.emitted)
	}
}
