package acp

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	acpclient "github.com/kandev/kandev/internal/agentctl/server/acp"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

func TestOMPAbandonedCancelReleasesPromptWhileForwardingIsParked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		firstID := wire.read(t, "session/prompt")
		// Fill the forwarding channel and park the real foreground worker on
		// the first notification; the following job launch is still admitted.
		synctest.Wait()
		for len(a.updatesCh) < cap(a.updatesCh) {
			a.updatesCh <- AgentEvent{Type: streams.EventTypeMessageChunk}
		}
		wire.update(t, acpsdk.SessionNotification{SessionId: "native-1", Update: acpsdk.SessionUpdate{
			AgentMessageChunk: &acpsdk.SessionUpdateAgentMessageChunk{Content: acpsdk.TextBlock("parked")},
		}})
		wire.launch(t, "original")
		synctest.Wait()

		cancelled := make(chan error, 1)
		go func() { cancelled <- a.Cancel(context.Background()) }()
		wire.read(t, "session/cancel")
		require.ErrorIs(t, <-cancelled, ErrTurnCancelNotAcknowledged)
		select {
		case err := <-first:
			require.ErrorIs(t, err, errPromptAbandonedAfterCancel)
		case <-time.After(time.Second):
			t.Fatal("abandoned prompt still holds the gate behind foreground forwarding")
		}
		_, err := a.ClaimNativeRestore(t.Context(), "native-1")
		require.ErrorIs(t, err, errRestoreAfterUnobservedPrompt)

		second := startOMPPrompt(a, 2)
		secondID := wire.read(t, "session/prompt")
		wire.update(t, ompToolUpdate("original", acpsdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", "job-original", "bash", "late output", nil)))
		wire.launch(t, "ambiguous")
		wire.reply(t, firstID) // Late response to the abandoned request is not the successor's reply.
		wire.reply(t, secondID)
		synctest.Wait()
		select {
		case err := <-second:
			t.Fatalf("ordinary completion overtook foreground forwarding: %v", err)
		default:
		}
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range a.updatesCh {
			}
		}()
		require.NoError(t, <-second)
		release, err := a.ClaimNativeRestore(t.Context(), "native-1")
		require.NoError(t, err)
		release()

		third := startOMPPrompt(a, 3)
		thirdID := wire.read(t, "session/prompt")
		wire.launch(t, "qualified")
		wire.reply(t, thirdID)
		require.NoError(t, <-third)
		assertOMPPromptWireOffers(t, a.InspectionOffers())
		require.NoError(t, a.Close())
		<-drained
	})
}

func TestOMPCancelSuccessorWaitingForFullNotificationFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		wire.read(t, "session/prompt")
		parkOMPPromptForwarding(t, a, wire)
		// Fill the real FIFO through wire ingress, not by inserting barriers.
		for range cap(a.notifQueue) {
			wire.update(t, ompPromptMessage())
		}
		synctest.Wait()
		require.Len(t, a.notifQueue, cap(a.notifQueue))

		cancelled := startOMPWireCancel(a)
		wire.read(t, "session/cancel")
		require.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
		require.ErrorIs(t, awaitOMPWireResult(t, first), errPromptAbandonedAfterCancel)

		a.SetPendingContext("retained resume context")
		second := startOMPPrompt(a, 2)
		synctest.Wait()
		require.Equal(t, uint64(2), a.currentPromptGeneration())
		require.NoError(t, awaitOMPWireResult(t, startOMPWireCancel(a)))
		require.ErrorIs(t, awaitOMPWireResult(t, second), errPromptAbandonedAfterCancel)
		_, err := a.ClaimNativeRestore(t.Context(), "native-1")
		require.ErrorIs(t, err, errRestoreAfterUnobservedPrompt, "pre-wire cancellation cannot clear the predecessor's fence")

		drained := drainOMPWireEvents(a)
		third := startOMPPrompt(a, 3)
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		request := wire.readBefore(t, acpsdk.AgentMethodSessionPrompt, timer.C)
		require.Equal(t, "retained resume context", request.Params.Prompt[0].Text.Text)
		wire.reply(t, request.ID)
		require.NoError(t, awaitOMPWireResult(t, third))
		require.NoError(t, a.Close())
		events := <-drained
		var starts int
		for _, event := range events {
			if event.Type == streams.EventTypeTurnStarted {
				starts++
			}
		}
		require.Equal(t, 2, starts, "a prompt cancelled before admission must not emit a start")
	})
}

func TestOMPCancelCannotWaitForToolCardOutput(t *testing.T) {
	t.Run("abandoned", func(t *testing.T) { testOMPCancelWithParkedToolCard(t, false) })
	t.Run("acknowledged", func(t *testing.T) { testOMPCancelWithParkedToolCard(t, true) })
}

func testOMPCancelWithParkedToolCard(t *testing.T, acknowledge bool) {
	t.Helper()
	// A mutex waiter is not durably blocked for synctest's clock.
	deadline := time.After(5 * time.Second)
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		firstID := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		wire.update(t, ompToolCall("foreground", map[string]any{"command": "sleep 3"}))
		synctest.Wait()
		parkOMPPromptForwarding(t, a, wire)

		cancelled := startOMPWireCancel(a)
		wire.readBefore(t, acpsdk.AgentMethodSessionCancel, deadline)
		if acknowledge {
			wire.replyWithStopReason(t, firstID, acpsdk.StopReasonCancelled)
			require.NoError(t, awaitOMPWireResult(t, cancelled))
			require.NoError(t, awaitOMPWireResult(t, first))
			release, err := a.ClaimNativeRestore(t.Context(), "native-1")
			require.NoError(t, err, "an acknowledged cancellation does not fence same-handle restore")
			release()
		} else {
			require.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
			require.ErrorIs(t, awaitOMPWireResult(t, first), errPromptAbandonedAfterCancel)
		}
		second := startOMPPrompt(a, 2)
		id := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		wire.reply(t, id)

		drained := drainOMPWireEvents(a)
		require.NoError(t, awaitOMPWireResult(t, second))
		require.NoError(t, a.Close())
		var ordered []string
		for _, event := range <-drained {
			switch {
			case event.Type == streams.EventTypeTurnStarted:
				ordered = append(ordered, "start")
			case event.ToolCallID == "foreground":
				ordered = append(ordered, event.ToolStatus)
			case event.Type == streams.EventTypeComplete && event.PromptGeneration == 1:
				require.Equal(t, string(acpsdk.StopReasonCancelled), event.Data["stop_reason"])
				ordered = append(ordered, "cancel complete")
			}
		}
		want := []string{"start", "pending", toolStatusCancelled}
		if acknowledge {
			want = append(want, "cancel complete")
		}
		require.Equal(t, append(want, "start"), ordered)
	})
}

func ompPromptMessage() acpsdk.SessionNotification {
	return acpsdk.SessionNotification{SessionId: "native-1", Update: acpsdk.SessionUpdate{
		AgentMessageChunk: &acpsdk.SessionUpdateAgentMessageChunk{Content: acpsdk.TextBlock("parked")},
	}}
}

func parkOMPPromptForwarding(t *testing.T, a *Adapter, wire ompPromptWire) {
	t.Helper()
	synctest.Wait()
	for len(a.updatesCh) < cap(a.updatesCh) {
		a.updatesCh <- AgentEvent{Type: streams.EventTypeMessageChunk}
	}
	wire.update(t, ompPromptMessage())
	synctest.Wait()
}

func startOMPWireCancel(a *Adapter) <-chan error {
	done := make(chan error, 1)
	go func() { done <- a.Cancel(context.Background()) }()
	return done
}

func awaitOMPWireResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		t.Fatal("prompt control did not return while foreground forwarding was parked")
		return nil
	}
}

func drainOMPWireEvents(a *Adapter) <-chan []AgentEvent {
	drained := make(chan []AgentEvent, 1)
	go func() {
		var events []AgentEvent
		for event := range a.updatesCh {
			events = append(events, event)
		}
		drained <- events
	}()
	return drained
}

func assertOMPPromptWireOffers(t *testing.T, offers []streams.WorkloadRunObservation) {
	t.Helper()
	byCall := make(map[string]streams.WorkloadRunObservation, len(offers))
	for _, offer := range offers {
		byCall[offer.SourceCallID] = offer
	}
	require.Len(t, byCall, 3)
	require.Equal(t, uint64(1), byCall["original"].LaunchPromptGeneration)
	require.Equal(t, streams.RunStateCompleted, byCall["original"].State)
	require.Equal(t, "late output", byCall["original"].Output)
	require.Zero(t, byCall["ambiguous"].LaunchPromptGeneration)
	require.Empty(t, byCall["ambiguous"].LaunchSubmissionID)
	require.Equal(t, uint64(3), byCall["qualified"].LaunchPromptGeneration)
	require.Equal(t, "submission-for-prompt", byCall["qualified"].LaunchSubmissionID)
}

func startOMPPrompt(a *Adapter, generation uint64) <-chan error {
	done := make(chan error, 1)
	go func() { done <- a.Prompt(context.Background(), "work", nil, generation) }()
	return done
}

type ompPromptWire struct {
	in  <-chan ompWireRequest
	out *json.Encoder
}

type ompWireRequest struct {
	Method string
	ID     json.RawMessage
	Params acpsdk.PromptRequest
}

func newOMPPromptWire(t *testing.T) (*Adapter, ompPromptWire) {
	t.Helper()
	a := newOMPTestAdapter(t, true)
	a.cancelJoinTimeout = 20 * time.Millisecond
	agentIn, clientOut := io.Pipe()
	clientIn, agentOut := io.Pipe()
	t.Cleanup(func() {
		_ = agentIn.Close()
		_ = clientOut.Close()
		_ = clientIn.Close()
		_ = agentOut.Close()
	})
	client := acpclient.NewClient(acpclient.WithUpdateHandler(a.enqueueACPUpdate))
	a.acpConn = acpsdk.NewClientSideConnection(client, a.ompPromptWriter(clientOut), clientIn)
	in := make(chan ompWireRequest, 8)
	go func() {
		defer close(in)
		decoder := json.NewDecoder(agentIn)
		for {
			var req ompWireRequest
			if err := decoder.Decode(&req); err != nil {
				return
			}
			in <- req
		}
	}()
	return a, ompPromptWire{in: in, out: json.NewEncoder(agentOut)}
}

func (w ompPromptWire) read(t *testing.T, method string) json.RawMessage {
	t.Helper()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	return w.readBefore(t, method, timeout.C).ID
}

func (w ompPromptWire) readBefore(t *testing.T, method string, deadline <-chan time.Time) ompWireRequest {
	t.Helper()
	for {
		select {
		case req, ok := <-w.in:
			require.True(t, ok, "ACP input closed before %s", method)
			if req.Method == method {
				return req
			}
			require.Contains(t, []string{"session/cancel", "$/cancel_request"}, req.Method)
		case <-deadline:
			t.Fatalf("no wire request for %s", method)
			return ompWireRequest{}
		}
	}
}

func (w ompPromptWire) update(t *testing.T, n acpsdk.SessionNotification) {
	t.Helper()
	require.NoError(t, w.out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": n}))
}

func (w ompPromptWire) launch(t *testing.T, call string) {
	t.Helper()
	w.update(t, ompToolCall(call, map[string]any{"command": "sleep 3", "async": true}))
	w.update(t, ompToolUpdate(call, acpsdk.ToolCallStatusCompleted, ompAsyncOutput("running", "job-"+call, "bash", "", nil)))
}

func (w ompPromptWire) reply(t *testing.T, id json.RawMessage) {
	t.Helper()
	w.replyWithStopReason(t, id, acpsdk.StopReasonEndTurn)
}

func (w ompPromptWire) replyWithStopReason(t *testing.T, id json.RawMessage, stopReason acpsdk.StopReason) {
	t.Helper()
	require.NotEmpty(t, id)
	require.NoError(t, w.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]string{"stopReason": string(stopReason)}}))
}
