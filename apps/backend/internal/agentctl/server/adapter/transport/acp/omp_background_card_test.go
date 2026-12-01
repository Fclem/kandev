package acp

import (
	"testing"

	"github.com/coder/acp-go-sdk"
)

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

// A load replays its target before the binding barrier installs it. The
// replayed raw call IDs must still count as possibly owned once the handle is
// bound, so a later prompt reusing one cannot bind it as a new launch.
func TestOMPFirstLoadReplayKeepsReplayedCallIDAmbiguous(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	replayed := ompToolCall("reused", map[string]any{"command": "old", "async": true})
	replayed.SessionId = "native-2"
	a.ompBeginLoadReplay("native-2")
	a.enqueueACPUpdate(replayed)
	a.ompEndLoadReplay("native-2", true)
	a.installNativeBindingBarrier("native-2", true, false)
	turn := openOMPPrompt(a, 1)
	live := ompToolCall("reused", map[string]any{"command": "new", "async": true})
	live.SessionId = "native-2"
	a.enqueueACPUpdate(live)
	running := ompToolUpdate("reused", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil))
	running.SessionId = "native-2"
	a.enqueueACPUpdate(running)
	a.ompPromptClosed(true, false)
	a.clearPromptTurn(turn)
	if got := a.InspectionOffers(); len(got) != 0 {
		t.Fatalf("a replayed raw call ID was bound as a new launch: %+v", got)
	}
}

// The tracker keeps compact ownership evidence for ordinary tool calls: no
// tool input is retained unless the call is a plausible launch, a reused raw
// call ID keeps one current invocation, and a retired scope records no new
// call IDs. Launch titles still come from structured input.
func TestOMPTrackerRetainsOnlyCompactCallEvidence(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	large := map[string]any{"path": "/tmp/file", "content": string(make([]byte, 1<<16))}
	for range 3 {
		h.toolCall("call-edit", large)
	}
	h.toolCall("call-a", map[string]any{"command": "sleep 3", "async": true})
	h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
	h.closePrompt()

	h.tracker.mu.Lock()
	scope := h.tracker.scopes[h.session]
	edit := scope.invocations["call-edit"]
	if edit == nil || edit.count != 3 || edit.current.launchTitles != nil {
		h.tracker.mu.Unlock()
		t.Fatalf("ordinary call evidence = %+v, want one current invocation with no retained input", edit)
	}
	h.tracker.mu.Unlock()
	if len(h.emitted) == 0 || h.emitted[0].Title != "sleep 3" {
		t.Fatalf("emitted = %+v, want the launch titled by its command", h.emitted)
	}

	h.tracker.retireScope(h.session, "native-2")
	h.drain()
	h.toolCall("call-after-retire", large)
	h.tracker.mu.Lock()
	_, recorded := scope.invocations["call-after-retire"]
	h.tracker.mu.Unlock()
	if recorded {
		t.Fatal("a retired scope recorded a new call ID")
	}
}
