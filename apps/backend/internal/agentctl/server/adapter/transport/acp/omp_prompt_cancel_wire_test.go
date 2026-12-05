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
	a.acpConn = acpsdk.NewClientSideConnection(client, clientOut, clientIn)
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
	for {
		select {
		case req, ok := <-w.in:
			require.True(t, ok, "ACP input closed before %s", method)
			if req.Method == method {
				return req.ID
			}
			require.Contains(t, []string{"session/cancel", "$/cancel_request"}, req.Method)
		case <-timeout.C:
			t.Fatalf("no wire request for %s", method)
			return nil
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
	require.NotEmpty(t, id)
	require.NoError(t, w.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]string{"stopReason": "end_turn"}}))
}
