package acp

import (
	"context"
	"encoding/json"
	"io"
	"sync"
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
		_, _, err := a.ClaimNativeRestore(t.Context(), "native-1")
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
		drained := drainOMPWireEvents(a)
		require.NoError(t, <-second)
		_, release, err := a.ClaimNativeRestore(t.Context(), "native-1")
		require.NoError(t, err)
		release()

		third := startOMPPrompt(a, 3)
		thirdID := wire.read(t, "session/prompt")
		wire.launch(t, "qualified")
		wire.reply(t, thirdID)
		require.NoError(t, <-third)
		assertOMPPromptWireOffers(t, a.InspectionOffers())
		require.NoError(t, a.Close())
		require.Zero(t, toolUpdatesFor(<-drained, "ambiguous"))
	})
}

func TestReviewRound23SuccessorLosesOwnReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		firstID := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		wire.launch(t, "original")
		cancelled := startOMPWireCancel(a)
		wire.read(t, acpsdk.AgentMethodSessionCancel)
		require.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
		require.ErrorIs(t, awaitOMPWireResult(t, first), errPromptAbandonedAfterCancel)

		second := startOMPPrompt(a, 2)
		secondID := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		sendRound23Text(t, wire, "ambiguous prefix")
		wire.reply(t, firstID)
		wire.update(t, ompToolUpdate("original", acpsdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", "job-original", "bash", "settled", nil)))
		wire.launch(t, "successor-job")
		sendRound23Text(t, wire, "successor answer")
		wire.reply(t, secondID)
		require.NoError(t, awaitOMPWireResult(t, second))

		var messages []AgentEvent
		for _, event := range drainEvents(a) {
			if event.Type == streams.EventTypeMessageChunk {
				messages = append(messages, event)
			}
		}
		require.Len(t, messages, 2)
		require.Equal(t, "ambiguous prefix", messages[0].Text)
		require.Equal(t, "successor answer", messages[1].Text)
		require.True(t, messages[0].OMPPromptUncertain)
		require.Empty(t, messages[0].DeliverySubmissionID)
		require.False(t, messages[1].OMPPromptUncertain)
		require.Equal(t, "submission-successor", messages[1].DeliverySubmissionID)
		require.EqualValues(t, 2, messages[1].PromptGeneration)
		offers := a.InspectionOffers()
		require.Len(t, offers, 2)
		require.Equal(t, "settled", offers[0].Output)
		require.Equal(t, "submission-1", offers[0].LaunchSubmissionID)
		require.Empty(t, offers[1].LaunchSubmissionID, "foreground proof does not reopen the launch window")
	})
}

func TestReviewRound23UnprovenSuccessorAnswerFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		first := startOMPPrompt(a, 1)
		wire.read(t, acpsdk.AgentMethodSessionPrompt)
		cancelled := startOMPWireCancel(a)
		wire.read(t, acpsdk.AgentMethodSessionCancel)
		require.ErrorIs(t, awaitOMPWireResult(t, cancelled), ErrTurnCancelNotAcknowledged)
		require.ErrorIs(t, awaitOMPWireResult(t, first), errPromptAbandonedAfterCancel)

		second := startOMPPrompt(a, 2)
		secondID := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		sendRound23Text(t, wire, "unprovable answer")
		wire.reply(t, secondID)
		require.ErrorIs(t, awaitOMPWireResult(t, second), errOMPUnprovenOutput)
		for _, event := range drainEvents(a) {
			require.NotEqual(t, streams.EventTypeComplete, event.Type)
		}
		third := startOMPPrompt(a, 3)
		wire.reply(t, wire.read(t, acpsdk.AgentMethodSessionPrompt))
		require.NoError(t, awaitOMPWireResult(t, third))
	})
}

func sendRound23Text(t *testing.T, wire ompPromptWire, text string) {
	t.Helper()
	wire.update(t, acpsdk.SessionNotification{SessionId: "native-1", Update: acpsdk.SessionUpdate{
		AgentMessageChunk: &acpsdk.SessionUpdateAgentMessageChunk{Content: acpsdk.TextBlock(text)},
	}})
}

func TestReviewRound23LateLoadReplayDoesNotReachLivePrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, wire := newOMPPromptWire(t)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		pending := startRound23Load(a, ctx)
		firstID := wire.read(t, acpsdk.AgentMethodSessionLoad)
		require.Error(t, awaitOMPWireResult(t, pending))
		wire.read(t, "$/cancel_request")
		later := startRound23Load(a, t.Context())
		wire.replyResult(t, wire.read(t, acpsdk.AgentMethodSessionLoad), acpsdk.LoadSessionResponse{})
		require.NoError(t, awaitOMPWireResult(t, later))

		wire.launch(t, "historical")
		sendRound23Text(t, wire, "historical text")
		synctest.Wait()
		require.Empty(t, drainEvents(a), "late replay must not become live cards or transcript")
		require.Empty(t, a.InspectionOffers())
		refused := startOMPPrompt(a, 1)
		synctest.Wait()
		select {
		case err := <-refused:
			require.ErrorIs(t, err, errOMPLoadReplayPending)
		case req := <-wire.in:
			t.Fatalf("poisoned handle wrote %s before the exact load response", req.Method)
		default:
			t.Fatal("poisoned handle did not reject prompt admission")
		}

		wire.replyResult(t, firstID, acpsdk.LoadSessionResponse{})
		synctest.Wait()
		live := startOMPPrompt(a, 2)
		id := wire.read(t, acpsdk.AgentMethodSessionPrompt)
		sendRound23Text(t, wire, "live text")
		wire.launch(t, "live")
		wire.reply(t, id)
		require.NoError(t, awaitOMPWireResult(t, live))
		require.Len(t, a.InspectionOffers(), 1)
		require.Equal(t, "live", a.InspectionOffers()[0].SourceCallID)
		events := drainEvents(a)
		require.Equal(t, 2, toolUpdatesFor(events, "live"))
		require.Equal(t, 0, toolUpdatesFor(events, "historical"))
		var text string
		for _, event := range events {
			if event.Type == streams.EventTypeMessageChunk {
				text += event.Text
				require.Equal(t, "submission-successor", event.DeliverySubmissionID)
			}
		}
		require.Equal(t, "live text", text)
	})
}

func startRound23Load(a *Adapter, ctx context.Context) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := a.loadSessionWithReplay(ctx, a.acpConn, acpsdk.LoadSessionRequest{
			SessionId: "native-1", Cwd: a.cfg.WorkDir, McpServers: []acpsdk.McpServer{},
		})
		done <- err
	}()
	return done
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
		_, _, err := a.ClaimNativeRestore(t.Context(), "native-1")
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

func TestOMPCommittedPromptCancelRefusesExactQueuedWrite(t *testing.T) {
	parked, unpark := make(chan struct{}), make(chan struct{})
	var release, firstWrite sync.Once
	a, wire := newOMPPromptWireWithWriter(t, func(w io.Writer) io.Writer {
		return ompParkFirstWrite{w: w, park: func() {
			firstWrite.Do(func() { close(parked); <-unpark })
		}}
	})
	defer release.Do(func() { close(unpark) })
	modeDone := make(chan error, 1)
	go func() {
		_, err := a.acpConn.SetSessionMode(t.Context(), acpsdk.SetSessionModeRequest{SessionId: "native-1", ModeId: "mode"})
		modeDone <- err
	}()
	awaitOMPStage(t, parked)

	first := startOMPPrompt(a, 1)
	requireOMPCommitted(t, a, 1)
	var refusedRPC <-chan struct{}
	require.Eventually(t, func() bool {
		a.promptTurnMu.Lock()
		defer a.promptTurnMu.Unlock()
		if turn := a.omp.request; turn != nil && turn.promptGeneration == 1 {
			refusedRPC = turn.rpcDone
			return true
		}
		return false
	}, time.Second, time.Millisecond, "first prompt never registered its exact write claim")
	require.NoError(t, awaitOMPWireResult(t, startOMPWireCancel(a)))
	require.ErrorIs(t, awaitOMPWireResult(t, first), errPromptAbandonedAfterCancel)

	a.SetPendingContext("successor only")
	second := startOMPPrompt(a, 2)
	requireOMPCommitted(t, a, 2)
	release.Do(func() { close(unpark) })
	wire.reply(t, wire.read(t, acpsdk.AgentMethodSessionSetMode))
	require.NoError(t, awaitOMPWireResult(t, modeDone))
	select {
	case req := <-wire.in:
		require.Equal(t, acpsdk.AgentMethodSessionPrompt, req.Method)
		require.Equal(t, "successor only", req.Params.Prompt[0].Text.Text)
		wire.reply(t, req.ID)
	case <-time.After(time.Second):
		t.Fatal("successor did not write after the SDK lock released")
	}
	drained := drainOMPWireEvents(a)
	require.NoError(t, awaitOMPWireResult(t, second))
	awaitOMPStage(t, refusedRPC)
	require.NoError(t, wire.closeClientOutput())
	require.NoError(t, a.Close())
	starts := 0
	for _, event := range <-drained {
		if event.Type == streams.EventTypeTurnStarted {
			starts++
		}
	}
	require.Equal(t, 1, starts)
	require.Empty(t, collectOMPRequests(wire.in), "neither A's prompt nor a cancel may reach the peer")
}

func collectOMPRequests(in <-chan ompWireRequest) []string {
	var methods []string
	for req := range in {
		methods = append(methods, req.Method)
	}
	return methods
}

func awaitOMPStage(t *testing.T, reached <-chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(time.Second):
		t.Fatal("SDK writer did not reach the barrier")
	}
}

func requireOMPCommitted(t *testing.T, a *Adapter, generation uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		a.promptTurnMu.Lock()
		defer a.promptTurnMu.Unlock()
		turn := a.promptTurn
		return turn != nil && turn.promptGeneration == generation && turn.ompDispatch.committed
	}, time.Second, time.Millisecond)
}

type ompParkFirstWrite struct {
	w    io.Writer
	park func()
}

func (w ompParkFirstWrite) Write(frame []byte) (int, error) {
	w.park()
	return w.w.Write(frame)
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
			require.ErrorIs(t, awaitOMPWireResult(t, first), streams.ErrPromptCancellationTerminalPending)
			_, release, err := a.ClaimNativeRestore(t.Context(), "native-1")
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
				require.NotZero(t, event.PromptGeneration)
				require.NotEmpty(t, event.DeliverySubmissionID)
				ordered = append(ordered, "start")
			case event.ToolCallID == "foreground":
				if event.ToolStatus == toolStatusCancelled {
					require.Equal(t, uint64(1), event.PromptGeneration)
					require.Equal(t, "submission-1", event.DeliverySubmissionID)
				}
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
	require.Equal(t, "submission-successor", byCall["qualified"].LaunchSubmissionID)
	require.Equal(t, "successor-epoch", byCall["qualified"].LaunchCounterEpoch)
}

func startOMPPrompt(a *Adapter, generation uint64) <-chan error {
	done := make(chan error, 1)
	go func() {
		id := "submission-1"
		if generation != 1 {
			id = "submission-successor"
		}
		ctx := streams.WithPromptSubmissionID(context.Background(), id)
		ctx = streams.WithPromptCounterEpoch(ctx, "successor-epoch")
		done <- a.Prompt(ctx, "work", nil, generation)
	}()
	return done
}

type ompPromptWire struct {
	in                <-chan ompWireRequest
	out               *json.Encoder
	closeClientOutput func() error
}

type ompWireRequest struct {
	Method string
	ID     json.RawMessage
	Params acpsdk.PromptRequest
}

func newOMPPromptWire(t *testing.T) (*Adapter, ompPromptWire) {
	t.Helper()
	return newOMPPromptWireWithWriter(t, nil)
}

func newOMPPromptWireWithWriter(t *testing.T, wrapWriter func(io.Writer) io.Writer) (*Adapter, ompPromptWire) {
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
	var writer io.Writer = clientOut
	if wrapWriter != nil {
		writer = wrapWriter(writer)
	}
	capacity := acpNotifQueueCapacity(a.cfg.NotificationQueueCapacity)
	sdkClient, reader := a.ompWireIngress(client, clientIn, capacity)
	a.acpConn = acpsdk.NewClientSideConnection(sdkClient, a.ompPromptWriter(writer), reader,
		acpsdk.WithMaxQueuedNotifications(capacity), acpsdk.WithStrictResponses())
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
	return a, ompPromptWire{in: in, out: json.NewEncoder(agentOut), closeClientOutput: clientOut.Close}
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
	w.replyResult(t, id, acpsdk.PromptResponse{StopReason: stopReason})
}

func (w ompPromptWire) replyResult(t *testing.T, id json.RawMessage, result any) {
	t.Helper()
	require.NotEmpty(t, id)
	require.NoError(t, w.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result}))
}
