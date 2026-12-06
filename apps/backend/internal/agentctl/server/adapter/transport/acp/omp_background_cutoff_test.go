package acp

import (
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// The worker is parked in foreground work, the queue is full, and the SDK
// sender is already blocked on one more notification: the job's terminal.
// The teardown cutoff must neither wait for that sender's queue capacity nor
// for the worker, and must still reduce the terminal it accepted.
func TestOMPCutoffDoesNotDeadlockBehindBlockedSenderOnFullQueue(t *testing.T) {
	a := newOMPTestAdapter(t, true)
	turn := openOMPPrompt(a, 1)
	defer a.clearPromptTurn(turn)
	entered, release := make(chan struct{}), make(chan struct{})
	go a.syncNotifQueueThen(func() {
		close(entered)
		<-release
	})
	defer close(release)
	<-entered
	a.enqueueACPUpdate(ompToolCall("call-a", map[string]any{"command": "sleep 3", "async": true}))
	a.enqueueACPUpdate(ompToolUpdate("call-a", acpsdk.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil)))
	filler := acpsdk.SessionNotification{SessionId: "native-1", Update: acpsdk.SessionUpdate{
		AgentMessageChunk: &acpsdk.SessionUpdateAgentMessageChunk{Content: acpsdk.TextBlock("x")},
	}}
	for len(a.notifQueue) < cap(a.notifQueue) {
		a.enqueueACPUpdate(filler)
	}
	go a.enqueueACPUpdate(ompToolUpdate("call-a", acpsdk.ToolCallStatusCompleted,
		ompAsyncOutput("completed", "bg_1", "bash", "BGDONE", nil)))
	waitForOMPUnreduced(t, a, 3) // The two launch frames and the blocked terminal.

	reaped := make(chan []streams.WorkloadRunObservation, 1)
	go func() {
		a.ReapInspection()
		reaped <- a.InspectionOffers()
	}()
	select {
	case offers := <-reaped:
		if len(offers) != 1 || offers[0].State != streams.RunStateCompleted || offers[0].Output != "BGDONE" {
			t.Fatalf("reap offers = %+v, want the blocked sender's terminal reduced", offers)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cutoff deadlocked behind a blocked sender and a parked worker")
	}
}

// waitForOMPUnreduced waits until want admitted frames await reduction,
// without a queue barrier the parked worker could never reach.
func waitForOMPUnreduced(t *testing.T, a *Adapter, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.omp.claim.Lock()
		admitted := len(a.omp.unreduced)
		a.omp.claim.Unlock()
		if admitted >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("fewer than %d frames were admitted", want)
}
