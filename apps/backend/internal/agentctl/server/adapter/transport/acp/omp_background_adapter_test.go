package acp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/kandev/kandev/internal/agentctl/server/adapter/transport/shared"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/common/logger"
)

// Synthetic OMP 19.0.0 frames driven through the real ingress, worker, and
// card path; see omp_background_test.go.

type fakeInspectionHost struct{ epoch uint64 }

func (h *fakeInspectionHost) AttachEpoch() uint64 { return h.epoch }

func newOMPTestAdapter(t *testing.T, enabled bool) *Adapter {
	t.Helper()
	log, _ := logger.NewLogger(logger.LoggingConfig{Level: "error", Format: "json", OutputPath: "stderr"})
	a := NewAdapter(&shared.Config{AgentID: ompAgentID, WorkDir: t.TempDir(), AgentBackgroundWorkEnabled: enabled}, log)
	t.Cleanup(func() { _ = a.Close() })
	a.SetInspectionHost(&fakeInspectionHost{epoch: 1})
	a.installNativeBindingBarrier("native-1", false, false)
	return a
}

func ompToolCall(callID string, input map[string]any) acp.SessionNotification {
	return acp.SessionNotification{SessionId: "native-1", Update: acp.SessionUpdate{ToolCall: &acp.SessionUpdateToolCall{
		ToolCallId: acp.ToolCallId(callID), Title: "bash", Kind: acp.ToolKindExecute,
		Status: acp.ToolCallStatusPending, RawInput: input,
	}}}
}

func ompToolUpdate(callID string, status acp.ToolCallStatus, rawOutput map[string]any) acp.SessionNotification {
	return acp.SessionNotification{SessionId: "native-1", Update: acp.SessionUpdate{ToolCallUpdate: &acp.SessionToolCallUpdate{
		ToolCallId: acp.ToolCallId(callID), Status: &status, RawOutput: rawOutput,
	}}}
}

// openOMPPrompt installs a prompt turn the way sendPrompt does, so ingress
// stamps frames with its generation, and opens the tracker window.
func openOMPPrompt(a *Adapter, generation uint64) *promptTurnState {
	_, turn := a.registerPromptTurn(context.Background(), generation)
	a.ompPromptOpened("native-1", ompLaunchRef{SubmissionID: "submission-for-prompt", Generation: generation, Epoch: "counter-epoch"}, 0)
	return turn
}

func toolUpdatesFor(events []AgentEvent, callID string) int {
	count := 0
	for _, event := range events {
		if event.ToolCallID == callID && (event.Type == streams.EventTypeToolUpdate || event.Type == streams.EventTypeToolCall) {
			count++
		}
	}
	return count
}

func TestOMPAdapterTracksLiveJobAndKeepsJobFramesOffTerminalCard(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	turn := openOMPPrompt(a, 7)
	a.enqueueACPUpdate(ompToolCall("call-a", map[string]any{"command": "sleep 3", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "Backgrounded", nil)))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusInProgress, ompAsyncOutput("running", "bg_1", "bash", "", nil)))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusCompleted, ompAsyncOutput("completed", "bg_1", "bash", "BGDONE", nil)))
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)

	offers := a.InspectionOffers()
	if len(offers) != 1 || offers[0].State != streams.RunStateCompleted || offers[0].Output != "BGDONE" {
		t.Fatalf("offers = %+v, want one completed slot", offers)
	}
	if offers[0].LaunchSubmissionID != "submission-for-prompt" || offers[0].LaunchPromptGeneration != 7 ||
		offers[0].LaunchCounterEpoch != "counter-epoch" || offers[0].AttachEpoch != 1 || offers[0].NativeSessionID != "native-1" {
		t.Fatalf("offer identity = %+v", offers[0])
	}
	// The tool_call and the launch result reach the card; the job frames do not.
	a.syncNotifQueue()
	if got := toolUpdatesFor(drainEvents(a), "call-a"); got != 2 {
		t.Fatalf("card events for call-a = %d, want the tool_call and the launch result only", got)
	}
	select {
	case <-a.InspectionWake():
	default:
		t.Fatal("placing a slot did not signal the inspection wake")
	}
	a.InspectionCommitted(offers[0].WorkID, offers[0].Revision)
	if len(a.InspectionOffers()) != 0 {
		t.Fatal("a committed slot stayed pending")
	}
}

func TestOMPAdapterLoadReplayFramesStayUntracked(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	a.omp.noteLoadWrite("native-1", 1)
	a.enqueueACPUpdate(ompToolCall("call-r", map[string]any{"command": "old", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-r", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil)))
	// The flip happens after the replay frames were stamped but possibly
	// before the worker processed them; their stamp still holds.
	observeTestOMPLoadResponse(a)
	turn := openOMPPrompt(a, 1)
	a.enqueueACPUpdate(ompToolCall("call-r", map[string]any{"command": "new", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-r", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_2", "bash", "", nil)))
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)
	if offers := a.InspectionOffers(); len(offers) != 0 {
		t.Fatalf("offers = %+v, want none for a raw call ID seen in replay", offers)
	}
}

func observeTestOMPLoadResponse(a *Adapter) {
	raw := json.RawMessage("1")
	a.omp.observeWireResponse(ompWireHeader{JSONRPC: "2.0", ID: &raw, Result: json.RawMessage("{}")})
}

func TestOMPAdapterRestoreClaim(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	turn := openOMPPrompt(a, 1)
	a.ompPromptClosed(0, false, true) // cancel never acknowledged
	a.clearPromptTurn(turn)

	if _, _, err := a.ClaimNativeRestore(context.Background(), "native-1"); !errors.Is(err, errRestoreAfterUnobservedPrompt) {
		t.Fatalf("same-handle claim err = %v, want refusal", err)
	}
	_, release, err := a.ClaimNativeRestore(context.Background(), "native-other")
	if err != nil {
		t.Fatalf("different-handle claim err = %v", err)
	}
	release()

	turn = openOMPPrompt(a, 2)
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)
	_, release, err = a.ClaimNativeRestore(context.Background(), "native-1")
	if err != nil {
		t.Fatalf("claim after an observed response err = %v", err)
	}
	// The claim holds the prompt gate: a prompt waits until it is released.
	acquired := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, next := newPromptTurnState(ctx, 3, false)
		acquired <- a.acquirePromptTurn(ctx, next, true)
	}()
	select {
	case err := <-acquired:
		t.Fatalf("prompt acquired the gate during a restore claim: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-acquired; err != nil {
		t.Fatalf("prompt after release: %v", err)
	}
}

func TestOMPAdapterDisabledKeepsTodayBehavior(t *testing.T) {
	a := newOMPTestAdapter(t, false)
	turn := openOMPPrompt(a, 1)
	a.enqueueACPUpdate(ompToolCall("call-a", map[string]any{"command": "sleep 3", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil)))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusInProgress, ompAsyncOutput("running", "bg_1", "bash", "", nil)))
	a.ompPromptClosed(0, false, true)
	a.syncNotifQueue()
	a.clearPromptTurn(turn)
	if a.InspectionOffers() != nil || a.InspectionWake() != nil {
		t.Fatal("a disabled tracker produced inspection state")
	}
	if got := toolUpdatesFor(drainEvents(a), "call-a"); got != 3 {
		t.Fatalf("card events = %d, want every frame on the tool path", got)
	}
	_, release, err := a.ClaimNativeRestore(context.Background(), "native-1")
	if err != nil {
		t.Fatalf("disabled claim err = %v", err)
	}
	release()
}

func TestOMPAdapterNativeReplacementRetiresScope(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	turn := openOMPPrompt(a, 1)
	a.enqueueACPUpdate(ompToolCall("call-a", map[string]any{"command": "sleep 3", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil)))
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)
	running := a.InspectionOffers()
	a.InspectionCommitted(running[0].WorkID, running[0].Revision)

	a.installNativeBindingBarrier("native-2", false, false)
	offers := a.InspectionOffers()
	if len(offers) != 1 || offers[0].State != streams.RunStateUnknown || !offers[0].ScopeRetirement ||
		offers[0].NativeSessionID != "native-2" || offers[0].WorkID != running[0].WorkID {
		t.Fatalf("retirement offers = %+v", offers)
	}
}

// A reap while the worker is stuck on foreground work still sees every frame
// accepted before it: the cutoff reducer reduces the queued frames' evidence
// and hands them back to the worker for their foreground part.
func TestOMPAdapterReapReducesFramesQueuedBehindBlockedWorker(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	turn := openOMPPrompt(a, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	go a.syncNotifQueueThen(func() {
		close(entered)
		<-release
	})
	<-entered
	a.enqueueACPUpdate(ompToolCall("call-a", map[string]any{"command": "sleep 3", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acp.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil)))

	a.ReapInspection()
	offers := a.InspectionOffers()
	close(release)
	a.syncNotifQueueThen(nil)
	a.clearPromptTurn(turn)
	if len(offers) != 1 || !offers[0].ScopeRetirement || offers[0].State != streams.RunStateEnded {
		t.Fatalf("reap offers = %+v, want the queued job's retirement projection", offers)
	}
	if got := toolUpdatesFor(drainEvents(a), "call-a"); got != 2 {
		t.Fatalf("card events for call-a = %d, want the handed-back tool_call and launch result", got)
	}
}
