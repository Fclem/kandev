package acp

import (
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// The frames in these tests are synthetic. Work order 01 could not record
// OMP fixtures (no spend-limited capture key), so each sequence is built from
// the OMP 19.0.0 shapes in docs/plans/omp-background-work/protocol-evidence.md.

type fakeOMPClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeOMPTimer
}

type fakeOMPTimer struct {
	at      time.Time
	fn      func()
	stopped bool
}

func (t *fakeOMPTimer) Stop() bool {
	was := !t.stopped
	t.stopped = true
	return was
}

func newFakeOMPClock() *fakeOMPClock {
	return &fakeOMPClock{now: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeOMPClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeOMPClock) AfterFunc(d time.Duration, f func()) ompTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fakeOMPTimer{at: c.now.Add(d), fn: f}
	c.timers = append(c.timers, timer)
	return timer
}

// advance moves time forward and fires every due, unstopped timer, the way
// time.AfterFunc would.
func (c *fakeOMPClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeOMPTimer
	for _, timer := range c.timers {
		if !timer.stopped && !timer.at.After(c.now) {
			timer.stopped = true
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.fn()
	}
}

// ompHarness drives a tracker and drains every emission before the next
// frame, recording committed observations in order.
type ompHarness struct {
	t               *testing.T
	clock           *fakeOMPClock
	tracker         *ompJobTracker
	emitted         []streams.WorkloadRunObservation
	session         string
	gen             uint64
	launchQualified bool
}

func newOMPHarness(t *testing.T) *ompHarness {
	h := &ompHarness{t: t, clock: newFakeOMPClock(), session: "native-1"}
	h.tracker = newOMPJobTracker("incarnation-1", h.clock, nil)
	h.tracker.setCurrentScope(h.session)
	return h
}

func (h *ompHarness) drain() {
	for _, obs := range h.tracker.pendingOffers() {
		h.emitted = append(h.emitted, obs)
		h.tracker.committed(obs.WorkID, obs.Revision)
	}
}

func (h *ompHarness) openPrompt() {
	h.gen++
	h.launchQualified = h.tracker.promptOpened()
}

func (h *ompHarness) closePrompt() {
	h.tracker.promptClosed(true)
	h.launchQualified = false
	h.drain()
}

func (h *ompHarness) toolCall(callID string, input map[string]any) {
	var launch ompLaunchRef
	if h.launchQualified {
		launch = ompLaunchRef{SubmissionID: "submission-" + string(rune('0'+h.gen)), Generation: h.gen, Epoch: "epoch-1"}
	}
	h.tracker.observe(ompFrame{
		nativeSessionID: h.session, toolCall: true, callID: callID, status: "pending",
		title: "tool", rawInput: input,
		launch: launch,
	})
	h.drain()
}

func (h *ompHarness) update(callID, status string, rawOutput map[string]any) ompRouting {
	routing := h.tracker.observe(ompFrame{
		nativeSessionID: h.session, callID: callID, status: status,
		rawOutput: rawOutput,
	})
	h.drain()
	return routing
}

// ompAsyncOutput builds an OMP 19.0.0 partial result: `content` text blocks
// and `details.async`, plus optional extra detail fields.
func ompAsyncOutput(state, jobID, typ, text string, extra map[string]any) map[string]any {
	details := map[string]any{"async": map[string]any{"state": state, "jobId": jobID, "type": typ}}
	for key, value := range extra {
		details[key] = value
	}
	out := map[string]any{"details": details}
	if text != "" {
		out["content"] = []any{map[string]any{"type": "text", "text": text}}
	}
	return out
}

func requireOMPStates(t *testing.T, got []streams.WorkloadRunObservation, want ...streams.RunState) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("observations = %+v, want states %v", got, want)
	}
	for i, obs := range got {
		if obs.State != want[i] {
			t.Fatalf("observation %d state = %s, want %s (all: %+v)", i, obs.State, want[i], got)
		}
		if i > 0 && obs.WorkID == got[i-1].WorkID && obs.Revision <= got[i-1].Revision {
			t.Fatalf("revisions not increasing: %+v", got)
		}
		if !obs.InspectionOnly || !obs.RequiresCurrentNativeSession || obs.NativeSessionID == "" {
			t.Fatalf("observation %d is missing inspection flags: %+v", i, obs)
		}
	}
}

func TestOMPJobTrackerReplay(t *testing.T) {
	t.Run("bash-complete", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "sleep 3; echo MARKER", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "Backgrounded as job bg_1", nil))
		h.update("call-a", "in_progress", ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash",
			"0123456789abcdef01234567\n\nWall time: 3.01 seconds", map[string]any{"exitCode": float64(0)}))
		h.closePrompt()

		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
		done := h.emitted[1]
		if done.Output != "0123456789abcdef01234567\n\nWall time: 3.01 seconds" || done.ExitCode == nil || *done.ExitCode != 0 {
			t.Fatalf("terminal = %+v, want job output and exit code 0", done)
		}
		if done.Title != "sleep 3; echo MARKER" || done.Kind != streams.WorkloadKindShell || done.SourceCallID != "call-a" {
			t.Fatalf("terminal identity = %+v", done)
		}
		if done.LaunchSubmissionID != "submission-1" || done.LaunchPromptGeneration != 1 || done.LaunchCounterEpoch != "epoch-1" {
			t.Fatalf("launch reference = %+v", done)
		}
		if done.FinishedAt == nil || done.Capabilities.Output != "snapshot" || done.Capabilities.Discovery != "events_only" {
			t.Fatalf("terminal metadata = %+v", done)
		}
	})

	cases := []struct {
		name, state, typ, text string
		extra                  map[string]any
		want                   streams.RunState
		wantOutput             string
		wantExit               *int
	}{
		{name: "bash-failed", state: "failed", typ: "bash", text: "boom", extra: map[string]any{"exitCode": float64(3)},
			want: streams.RunStateFailed, wantOutput: "boom", wantExit: new(3)},
		{name: "job-cancelled", state: "cancelled", typ: "bash", want: streams.RunStateInterrupted},
		{name: "eval-auto-background", state: "completed", typ: "eval", text: "a1b2c3d4e5f60718293a4b5c",
			want: streams.RunStateCompleted, wantOutput: "a1b2c3d4e5f60718293a4b5c"},
		{name: "eval-failed", state: "failed", typ: "eval", text: "RuntimeError: KANDEV_EVAL_FAILED a1b2",
			want: streams.RunStateFailed, wantOutput: "RuntimeError: KANDEV_EVAL_FAILED a1b2"},
		{name: "non-integer exit code is unavailable", state: "failed", typ: "bash", text: "x",
			extra: map[string]any{"exitCode": 1.5}, want: streams.RunStateFailed, wantOutput: "x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newOMPHarness(t)
			h.openPrompt()
			h.toolCall("call-a", map[string]any{"command": "run", "async": true})
			h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", tc.typ, "", nil))
			h.update("call-a", ompStatusError, ompAsyncOutput(tc.state, "bg_1", tc.typ, tc.text, tc.extra))
			h.closePrompt()
			requireOMPStates(t, h.emitted, streams.RunStateRunning, tc.want)
			done := h.emitted[1]
			if done.Output != tc.wantOutput {
				t.Fatalf("output = %q, want %q", done.Output, tc.wantOutput)
			}
			if (done.ExitCode == nil) != (tc.wantExit == nil) || (done.ExitCode != nil && *done.ExitCode != *tc.wantExit) {
				t.Fatalf("exit code = %v, want %v", done.ExitCode, tc.wantExit)
			}
		})
	}

	t.Run("task-batch", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-t", map[string]any{"tasks": []any{
			map[string]any{"agent": "explore", "task": "a"}, map[string]any{"agent": "explore", "task": "b"},
		}})
		if got := h.update("call-t", "in_progress", ompAsyncOutput("running", "explore", "task", "progress", nil)); got != ompRouteOrdinary {
			t.Fatal("pre-return task progress must reach the card")
		}
		h.update("call-t", ompStatusDone, ompAsyncOutput("running", "explore", "task", "Started", nil))
		h.update("call-t", ompStatusDone, ompAsyncOutput("completed", "explore", "task",
			"Background task explore complete", nil))
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
		done := h.emitted[1]
		if done.Output != "" || done.Kind != streams.WorkloadKindSubagent || done.Title != "explore" ||
			done.Capabilities.Output != "none" {
			t.Fatalf("task terminal = %+v, want no output, subagent kind, shared agent title", done)
		}
	})

	t.Run("cancel-then-prompt", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "gated", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt() // prompt A returns cancelled
		h.openPrompt()  // prompt B
		got := h.update("call-a", ompStatusDone, ompAsyncOutput("completed", "bg_1", "bash", "BGDONE", nil))
		h.closePrompt()
		if got != ompRouteJobOnly {
			t.Fatal("a job frame for prompt A's card must not reach the tool path during prompt B")
		}
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateCompleted)
	})

	t.Run("cancel-wait-grace", func(t *testing.T) {
		h := newOMPHarness(t)
		h.openPrompt()
		h.toolCall("call-a", map[string]any{"command": "gated", "async": true})
		h.update("call-a", ompStatusDone, ompAsyncOutput("running", "bg_1", "bash", "", nil))
		h.closePrompt() // cancelled; the job ends with no prompt open and no frame
		h.clock.advance(ompJobPromptGrace + time.Second)
		h.drain()
		h.openPrompt()
		h.closePrompt()
		requireOMPStates(t, h.emitted, streams.RunStateRunning, streams.RunStateUnknown)
	})
}

func TestOMPClippedResultAndEvalTitleReleaseLargeBackingStrings(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	code := "first line\n" + strings.Repeat("x", 4*ompOutputCap)
	h.toolCall("call-eval", map[string]any{"code": code})
	want := strings.Repeat("z", ompOutputCap-1)
	text := strings.Repeat("x", 4*ompOutputCap) + "é" + want
	h.update("call-eval", ompStatusDone, ompAsyncOutput("completed", "bg_1", "eval", text, nil))
	h.update("call-eval", ompStatusDone, ompAsyncOutput("running", "bg_1", "eval", "", nil))
	h.closePrompt()
	requireOMPStates(t, h.emitted, streams.RunStateCompleted)
	done := h.emitted[0]
	if done.Title != "first line" || done.Output != want || !done.OutputTruncated {
		t.Fatalf("unexpected title %q, output len %d, truncated %t", done.Title, len(done.Output), done.OutputTruncated)
	}
	if unsafe.StringData(done.Title) == unsafe.StringData(code) {
		t.Error("stored eval title still references the entire cell")
	}
	if unsafe.StringData(done.Output) == unsafe.StringData(text[len(text)-len(want):]) {
		t.Error("stored output tail still references the entire result")
	}
}

func TestOMPJobTrackerCoalescesPendingSlot(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	h.toolCall("call-a", map[string]any{"command": "sleep 1", "async": true})
	// The drainer is blocked: running and terminal coalesce in one slot.
	h.tracker.observe(ompFrame{nativeSessionID: h.session, callID: "call-a", status: ompStatusDone,
		rawOutput: ompAsyncOutput("running", "bg_1", "bash", "", nil)})
	h.tracker.observe(ompFrame{nativeSessionID: h.session, callID: "call-a", status: ompStatusDone,
		rawOutput: ompAsyncOutput("completed", "bg_1", "bash", "done", nil)})
	offers := h.tracker.pendingOffers()
	if len(offers) != 1 || offers[0].State != streams.RunStateCompleted || offers[0].Revision != 2 ||
		offers[0].SourceCallID != "call-a" || offers[0].LaunchSubmissionID != "submission-1" {
		t.Fatalf("offers = %+v, want one completed@2 slot with the launch association", offers)
	}
	// A commit of a stale revision leaves the slot pending.
	h.tracker.committed(offers[0].WorkID, 1)
	if len(h.tracker.pendingOffers()) != 1 {
		t.Fatal("stale commit released the slot")
	}
	h.tracker.committed(offers[0].WorkID, 2)
	if len(h.tracker.pendingOffers()) != 0 {
		t.Fatal("matching commit did not release the slot")
	}
}

func TestOMPJobTrackerFreezeKeepsSlotsAndRejectsFrames(t *testing.T) {
	h := newOMPHarness(t)
	h.openPrompt()
	h.toolCall("call-a", map[string]any{"command": "a", "async": true})
	h.tracker.observe(ompFrame{nativeSessionID: h.session, callID: "call-a", status: ompStatusDone,
		rawOutput: ompAsyncOutput("completed", "bg_1", "bash", "", nil)})
	h.tracker.observe(ompFrame{nativeSessionID: h.session, callID: "call-a", status: ompStatusDone,
		rawOutput: ompAsyncOutput("running", "bg_1", "bash", "", nil)})
	h.tracker.freeze()
	h.tracker.observe(ompFrame{nativeSessionID: h.session, toolCall: true, callID: "call-b"})
	h.tracker.observe(ompFrame{nativeSessionID: h.session, callID: "call-b", status: ompStatusDone,
		rawOutput: ompAsyncOutput("running", "bg_2", "bash", "", nil)})
	h.drain()
	requireOMPStates(t, h.emitted, streams.RunStateCompleted)
}

func TestOMPTrackerRunsOnlyForOMPWithBackgroundWork(t *testing.T) {
	if !ompTrackerEnabled("omp-acp", true) || ompTrackerEnabled("omp-acp", false) || ompTrackerEnabled(claudeAgentID, true) {
		t.Fatal("the tracker must run only for omp-acp with features.agentBackgroundWork")
	}
}

func TestReadOMPAsyncAcceptsOnlyDocumentedShape(t *testing.T) {
	valid := ompAsyncOutput("running", "bg_1", "bash", "", nil)
	if got, ok := readOMPAsync(valid); !ok || got.JobID != "bg_1" {
		t.Fatalf("readOMPAsync(valid) = %+v, %v", got, ok)
	}
	if got, ok := readOMPAsync(map[string]any{"rawOutput": valid}); !ok || got.Type != "bash" {
		t.Fatalf("readOMPAsync(envelope) = %+v, %v", got, ok)
	}
	invalid := []map[string]any{
		ompAsyncOutput("paused", "bg_1", "bash", "", nil),
		ompAsyncOutput("running", "", "bash", "", nil),
		ompAsyncOutput("running", "bg_1", "python", "", nil),
		{"content": []any{map[string]any{"type": "text", "text": "Backgrounded as job bg_1"}}},
	}
	for _, raw := range invalid {
		if got, ok := readOMPAsync(raw); ok {
			t.Fatalf("readOMPAsync(%v) = %+v, want ignored", raw, got)
		}
	}
}
