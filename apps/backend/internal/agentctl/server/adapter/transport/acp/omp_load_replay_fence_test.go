package acp

import (
	"context"
	"io"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	acpclient "github.com/kandev/kandev/internal/agentctl/server/acp"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// heldReplayAgent holds its first session/load past the caller's deadline and
// streams that load's replay only when released. Later loads answer at once.
type heldReplayAgent struct {
	sessionRequestCaptureAgent
	conn     *acpsdk.AgentSideConnection
	loads    int
	entered  chan struct{}
	release  chan struct{}
	replayed chan struct{}
}

func (a *heldReplayAgent) LoadSession(ctx context.Context, req acpsdk.LoadSessionRequest) (acpsdk.LoadSessionResponse, error) {
	a.mu.Lock()
	a.loads++
	first := a.loads == 1
	a.mu.Unlock()
	if !first {
		return acpsdk.LoadSessionResponse{}, nil
	}
	close(a.entered)
	<-a.release
	call := ompToolCall("call-r", map[string]any{"command": "old", "async": true})
	running := ompToolUpdate("call-r", acpsdk.ToolCallStatusCompleted, ompAsyncOutput("running", "bg_1", "bash", "", nil))
	call.SessionId, running.SessionId = req.SessionId, req.SessionId
	_ = a.conn.SessionUpdate(context.Background(), call)
	_ = a.conn.SessionUpdate(context.Background(), running)
	close(a.replayed)
	return acpsdk.LoadSessionResponse{}, nil
}

func newHeldReplayAdapter(t *testing.T) (*Adapter, *heldReplayAgent, *acpsdk.ClientSideConnection) {
	t.Helper()
	a := newOMPTestAdapter(t, true)
	toAgent, fromClient := io.Pipe()
	toClient, fromAgent := io.Pipe()
	t.Cleanup(func() {
		_ = toAgent.Close()
		_ = fromClient.Close()
		_ = toClient.Close()
		_ = fromAgent.Close()
	})
	fake := &heldReplayAgent{entered: make(chan struct{}), release: make(chan struct{}), replayed: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-fake.release:
		default:
			close(fake.release)
		}
	})
	capacity := acpNotifQueueCapacity(a.cfg.NotificationQueueCapacity)
	client, reader := a.ompWireIngress(acpclient.NewClient(), toClient, capacity)
	conn := acpsdk.NewClientSideConnection(client, a.ompPromptWriter(fromClient), reader,
		acpsdk.WithMaxQueuedNotifications(capacity))
	fake.conn = acpsdk.NewAgentSideConnection(fake, fromAgent, toAgent)
	return a, fake, conn
}

// The SDK RPC waits for the notifications preceding its response, then the
// worker barrier joins normalization for this fixture.
func waitForHeldReplayUpdates(t *testing.T, a *Adapter, conn *acpsdk.ClientSideConnection) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := conn.SetSessionMode(ctx, acpsdk.SetSessionModeRequest{SessionId: "native-1", ModeId: "test"})
	require.NoError(t, err)
	require.True(t, a.syncNotifQueue())
}

// A load that timed out locally may still stream replay after a later load
// succeeds. The later response says nothing about the earlier replay, so the
// handle stays in load-replay and the late frames create no inspection slot.
func TestOMPTimedOutLoadReplayStaysFencedAfterLaterLoadSucceeds(t *testing.T) {
	a, fake, conn := newHeldReplayAdapter(t)
	req := acpsdk.LoadSessionRequest{SessionId: "native-1", Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}}

	timeoutCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	_, err := a.loadSessionWithReplay(timeoutCtx, conn, req)
	cancel()
	if err == nil {
		t.Fatal("the held load returned without timing out")
	}
	if _, err := a.loadSessionWithReplay(t.Context(), conn, req); err != nil {
		t.Fatalf("second load: %v", err)
	}

	turn := openOMPPrompt(a, 1)
	close(fake.release)
	<-fake.replayed
	waitForHeldReplayUpdates(t, a, conn)
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)
	if offers := a.InspectionOffers(); len(offers) != 0 {
		t.Fatalf("offers = %+v, want none for the timed-out load's replay", offers)
	}
}

// Positive control: the same frames on the same real connection, after a load
// that succeeded with no earlier failure, are live and tracked.
func TestOMPLiveFramesAfterSuccessfulLoadAreTracked(t *testing.T) {
	a, fake, conn := newHeldReplayAdapter(t)
	fake.loads = 1 // Every load answers at once.
	req := acpsdk.LoadSessionRequest{SessionId: "native-1", Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}}
	if _, err := a.loadSessionWithReplay(t.Context(), conn, req); err != nil {
		t.Fatalf("load: %v", err)
	}
	turn := openOMPPrompt(a, 1)
	_ = fake.conn.SessionUpdate(t.Context(), ompToolCall("call-l", map[string]any{"command": "new", "async": true}))
	_ = fake.conn.SessionUpdate(t.Context(), ompToolUpdate("call-l", acpsdk.ToolCallStatusCompleted,
		ompAsyncOutput("running", "bg_2", "bash", "", nil)))
	waitForHeldReplayUpdates(t, a, conn)
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)
	if offers := a.InspectionOffers(); len(offers) != 1 {
		t.Fatalf("offers = %+v, want the live job tracked", offers)
	}
}

func TestOMPForeignLoadAndItsFailureDoNotSwallowCurrentTerminals(t *testing.T) {
	a, fake, conn := newHeldReplayAdapter(t)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	turn := openOMPPrompt(a, 1)
	for _, call := range []string{"during", "after"} {
		require.NoError(t, fake.conn.SessionUpdate(ctx, ompToolCall(call, map[string]any{"command": call, "async": true})))
		require.NoError(t, fake.conn.SessionUpdate(ctx, ompToolUpdate(call, acpsdk.ToolCallStatusCompleted,
			ompAsyncOutput("running", "job-"+call, "bash", "", nil))))
	}
	waitForHeldReplayUpdates(t, a, conn)
	require.Len(t, a.InspectionOffers(), 2)

	loadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.loadSessionWithReplay(loadCtx, conn, acpsdk.LoadSessionRequest{SessionId: "native-other", Cwd: t.TempDir()})
		done <- err
	}()
	select {
	case <-fake.entered:
	case <-ctx.Done():
		t.Fatal("foreign session/load did not reach provider")
	}
	sendTerminal := func(call string) {
		t.Helper()
		require.NoError(t, fake.conn.SessionUpdate(ctx, ompToolUpdate(call, acpsdk.ToolCallStatusCompleted,
			ompAsyncOutput("completed", "job-"+call, "bash", "done-"+call, nil))))
	}
	sendTerminal("during")
	waitForHeldReplayUpdates(t, a, conn)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("failed load did not return")
	}
	close(fake.release)
	sendTerminal("after")
	<-fake.replayed
	waitForHeldReplayUpdates(t, a, conn)
	a.ompPromptClosed(0, true, false)
	a.clearPromptTurn(turn)

	offers := a.InspectionOffers()
	require.Len(t, offers, 2, "the failed load's uninstalled handle owns no workload")
	for _, offer := range offers {
		require.Equal(t, streams.RunStateCompleted, offer.State, offer.SourceCallID)
		require.Equal(t, "done-"+offer.SourceCallID, offer.Output)
		require.Equal(t, "native-1", offer.NativeSessionID)
	}
}
