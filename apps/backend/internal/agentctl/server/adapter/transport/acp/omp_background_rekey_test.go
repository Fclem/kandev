package acp

import (
	"testing"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// A task invocation reports its agent name first and a registered job ID
// later. The provisional launch result already closed the card, so the
// rekeyed terminal stays off the tool path. After the aggregate settles, a
// later frame under yet another ID neither reopens it nor creates a second
// workload row for the same invocation.
func TestOMPTaskRekeyUsesInvocationAggregateIncludingTombstone(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "explore", "task": "a"}}})
	if got := h.update("call-t", ompStatusDone, ompAsyncOutput("running", "explore", "task", "Started", nil)); got != ompRouteOrdinary {
		t.Fatalf("launch result routing = %v, want the card", got)
	}
	got := h.update("call-t", ompStatusDone, ompAsyncOutput("completed", "task-registered-1", "task", "done", nil))
	if got != ompRouteJobOnly {
		t.Fatalf("rekeyed terminal routing = %v, want job-only after the card closed", got)
	}
	h.update("call-t", "in_progress", ompAsyncOutput("running", "task-registered-2", "task", "again", nil))
	h.closePrompt()

	requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
	if h.emitted[0].WorkID != h.emitted[1].WorkID {
		t.Fatalf("work IDs = %q, %q; want one aggregate row", h.emitted[0].WorkID, h.emitted[1].WorkID)
	}
}
