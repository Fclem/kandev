package acp

import (
	"fmt"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// Synthetic OMP 19.0.0 frames; see omp_background_test.go.

func TestOMPJobScopeFencing(t *testing.T) {
	t.Run("terminal first without a live invocation creates nothing", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.update("call-x", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		h.closePrompt()
		if len(h.emitted) != 0 {
			t.Fatalf("rows = %+v, want none", h.emitted)
		}
	})

	t.Run("a held terminal settles the launch that arrives later", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "sleep 3", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "early", nil))
		// Byte-identical progress and result updates do not clear the hold.
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "early", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateCompleted)
		if h.emitted[0].Output != "early" {
			t.Fatalf("settled row = %+v, want the held terminal's output", h.emitted[0])
		}
	})

	t.Run("a held terminal is dropped when the raw call ID becomes ambiguous", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		h.toolCall("call-a", map[string]any{"command": "b", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt()
		if len(h.emitted) != 0 {
			t.Fatalf("rows = %+v, want none on an ambiguous raw call ID", h.emitted)
		}
	})

	t.Run("late frames after retirement change nothing", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.update("call-a", ompStatusError, ompAsyncOutput("failed", "bg_1", "bash", "", nil))
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
	})

	t.Run("a task reusing a retired bash job ID gets its own row", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "x"}}})
		h.update("call-t", ompStatusDone, ompAsyncOutput("running", "bg_1", "task", "", nil))
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted, streams.RunStateRunning)
		if h.emitted[2].WorkID == h.emitted[0].WorkID {
			t.Fatal("the task reused the bash row")
		}
	})

	t.Run("raw call ID reuse makes the earlier binding ambiguous", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.toolCall("call-a", map[string]any{"command": "b", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_2", "bash", "", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_2", "bash", "", nil))
		h.closePrompt()
		h.clock.advance(ompJobPromptGrace + time.Second)
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown)
		h.tracker.reap()
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown, streams.RunStateEnded)
		if !h.emitted[2].ScopeRetirement {
			t.Fatal("the reap projection is not flagged ScopeRetirement")
		}
	})

	t.Run("load replay creates and changes nothing", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		replay := func(callID, state, jobID string) ompRouting {
			return h.tracker.observe(ompFrame{nativeSessionID: h.session, mode: ompIngressLoadReplay, callID: callID,
				status: ompStatusDone, rawOutput: ompAsyncOutput(state, jobID, "bash", "", nil)})
		}
		if replay("call-a", "completed", "bg_1") != ompRouteJobOnly {
			t.Fatal("replay of a bound triple must not reach the tool path")
		}
		h.tracker.observe(ompFrame{nativeSessionID: h.session, mode: ompIngressLoadReplay, toolCall: true, callID: "call-r"})
		replay("call-r", "running", "bg_9")
		h.toolCall("call-r", map[string]any{"command": "r", "async": true})
		h.update("call-r", ompStatusDone, ompAsyncOutput("running", "bg_9", "bash", "", nil))
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning)
	})

	t.Run("launch origin is never taken from a later prompt after an unacknowledged cancel", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt() // A, generation 1
		h.tracker.cancelUnacknowledged()
		h.tracker.promptClosed(false)
		h.openPrompt() // B, generation 2: A's tool_call arrives stamped with B's generation
		h.toolCall("call-a", map[string]any{"command": "a", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt() // B's response observed: the window reopens after B
		h.openPrompt()  // C
		h.toolCall("call-c", map[string]any{"command": "c", "async": true})
		h.update("call-c", ompStatusDone, ompAsyncOutput("running", "bg_2", "bash", "", nil))
		if h.emitted[0].LaunchSubmissionID != "" || h.emitted[0].LaunchPromptGeneration != 0 {
			t.Fatalf("A's origin = %+v, want unset", h.emitted[0])
		}
		if h.emitted[1].LaunchPromptGeneration != 3 {
			t.Fatalf("C's origin = %+v, want generation 3", h.emitted[1])
		}
	})

	t.Run("held terminal overflow discards the oldest without synthesizing a terminal", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		for i := range ompHeldTerminalCap + 1 {
			callID := fmt.Sprintf("call-%d", i)
			h.toolCall(callID, map[string]any{"command": callID, "async": true})
			h.update(callID, ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
		}
		h.update("call-0", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.update("call-1", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
		if h.emitted[0].SourceCallID != "call-0" || h.emitted[1].SourceCallID != "call-1" {
			t.Fatalf("emitted = %+v, want call-0 running and call-1 settled", h.emitted)
		}
	})

	t.Run("the same job ID in a new process incarnation is a distinct row", func(t *testing.T) {
		triple := ompTriple{typ: "bash", callID: "call-a", jobID: "bg_1"}
		if ompWorkID("incarnation-1", "native-1", triple) == ompWorkID("incarnation-2", "native-1", triple) {
			t.Fatal("work IDs collide across process incarnations")
		}
	})

	t.Run("a provisional task job ID is rekeyed on its invocation", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-b", map[string]any{"command": "x", "async": true})
		h.update("call-b", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "bg_1"}}})
		h.update("call-t", "in_progress", ompAsyncOutput("running", "bg_1", "task", "", nil))
		h.update("call-t", "in_progress", ompAsyncOutput("running", "bg_1-2", "task", "", nil))
		h.update("call-t", ompStatusDone, ompAsyncOutput("completed", "bg_1-2", "task", "", nil))
		h.closePrompt()
		var taskRows []streams.WorkloadRunObservation
		for _, obs := range h.emitted {
			if obs.Kind == streams.WorkloadKindSubagent {
				taskRows = append(taskRows, obs)
			}
		}
		if len(taskRows) != 2 || taskRows[0].WorkID != taskRows[1].WorkID || taskRows[1].State != streams.RunStateCompleted {
			t.Fatalf("task rows = %+v, want one task row that settles", taskRows)
		}
	})

	t.Run("an exact triple on a reused raw call ID neither revives nor settles", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "a"}}})
		h.update("call-t", ompStatusDone, ompAsyncOutput("running", "bg_1-2", "task", "", nil))
		h.closePrompt()
		h.clock.advance(ompJobPromptGrace + time.Second)
		h.openPrompt()
		h.toolCall("call-t", map[string]any{"tasks": []any{map[string]any{"agent": "b"}}})
		h.update("call-t", ompStatusDone, ompAsyncOutput("running", "bg_1-2", "task", "", nil))
		h.update("call-t", ompStatusDone, ompAsyncOutput("completed", "bg_1-2", "task", "", nil))
		h.closePrompt()
		h.tracker.reap()
		h.drain()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown, streams.RunStateEnded)
	})
}

func TestOMPBackgroundContextReset(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	h.toolCall("call-a", map[string]any{"command": "a", "async": true})
	h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
	h.toolCall("call-b", map[string]any{"command": "b", "async": true})
	h.update("call-b", ompStatusDone, ompAsyncOutput("running", "bg_2", "bash", "", nil))
	h.update("call-b", ompStatusDone, ompAsyncOutput("completed", "bg_2", "bash", "out", nil))
	h.closePrompt()
	before := len(h.emitted)

	h.tracker.retireScope("native-1", "native-2")
	h.drain()
	retired := h.emitted[before:]
	if len(retired) != 2 {
		t.Fatalf("retirements = %+v, want two", retired)
	}
	for _, obs := range retired {
		if !obs.ScopeRetirement || obs.NativeSessionID != "native-2" {
			t.Fatalf("retirement = %+v, want ScopeRetirement stamped with the committed session", obs)
		}
	}
	if retired[0].State != streams.RunStateUnknown || retired[1].State != streams.RunStateCompleted || retired[1].Output != "out" {
		t.Fatalf("retirements = %+v, want unknown and the re-emitted terminal", retired)
	}

	// Frames from the old native session change nothing.
	h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "", nil))
	if len(h.emitted) != before+2 {
		t.Fatalf("old-session frame changed rows: %+v", h.emitted[before+2:])
	}

	// Reap covers the retired scope's nonterminal binding too.
	h.tracker.reap()
	h.drain()
	final := h.emitted[before+2:]
	if len(final) != 2 || final[0].State != streams.RunStateEnded || final[1].State != streams.RunStateCompleted {
		t.Fatalf("reap projections = %+v, want ended and the real outcome", final)
	}
}
