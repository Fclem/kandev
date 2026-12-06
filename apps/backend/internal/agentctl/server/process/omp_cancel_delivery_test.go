package process

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/journal"
	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/pkg/agent"
)

const ompTestStream = "omp-cancel-stream"

type ompCancelPeer struct {
	projectDeliveryACP
	prompts     chan chan sdk.StopReason
	cancelled   chan struct{}
	fixtureDone <-chan struct{}
	loads       chan ompDeliveryLoad
}

type ompDeliveryLoad struct {
	sessionID sdk.SessionId
	reply     chan struct{}
}

func (p *ompCancelPeer) Initialize(ctx context.Context, req sdk.InitializeRequest) (sdk.InitializeResponse, error) {
	resp, err := p.projectDeliveryACP.Initialize(ctx, req)
	resp.AgentCapabilities.SessionCapabilities.Resume = nil
	return resp, err
}

func (p *ompCancelPeer) LoadSession(ctx context.Context, req sdk.LoadSessionRequest) (sdk.LoadSessionResponse, error) {
	load := ompDeliveryLoad{sessionID: req.SessionId, reply: make(chan struct{})}
	select {
	case p.loads <- load:
	case <-ctx.Done():
		return sdk.LoadSessionResponse{}, ctx.Err()
	}
	select {
	case <-load.reply:
		return sdk.LoadSessionResponse{}, nil
	case <-ctx.Done():
		return sdk.LoadSessionResponse{}, ctx.Err()
	}
}

func (p *ompCancelPeer) Prompt(_ context.Context, _ sdk.PromptRequest) (sdk.PromptResponse, error) {
	reply := make(chan sdk.StopReason, 1)
	p.prompts <- reply
	select {
	case reason := <-reply:
		if reason == round21ProviderError {
			return sdk.PromptResponse{}, &sdk.RequestError{Code: -32000, Message: "provider failed"}
		}
		return sdk.PromptResponse{StopReason: reason}, nil
	case <-p.fixtureDone:
		return sdk.PromptResponse{}, context.Canceled
	}
}

func (p *ompCancelPeer) Cancel(context.Context, sdk.CancelNotification) error {
	p.cancelled <- struct{}{}
	return nil
}

type parkedOMPForwarder struct {
	adapter.AgentAdapter
	parked  chan struct{}
	release chan struct{}
}

func (a *parkedOMPForwarder) Updates() <-chan adapter.AgentEvent {
	close(a.parked)
	<-a.release
	return a.AgentAdapter.Updates()
}

func newOMPCancelDelivery(t *testing.T, ctx context.Context) (*Manager, *ompCancelPeer, string, func()) {
	t.Helper()
	cfg := &config.InstanceConfig{AgentType: "omp-acp", SessionID: "task-session", DeliveryIncarnationID: "omp-instance", DeliveryHarnessGeneration: 1,
		DeliveryStreamID: ompTestStream, DurableJournalPath: filepath.Join(t.TempDir(), "delivery.bbolt")}
	log := newTestLogger(t)
	m := NewManager(cfg, log)
	t.Cleanup(func() { m.lifetimeCancel(); require.NoError(t, m.closeDeliveryJournal()) })
	a, err := adapter.NewAdapter(agent.ProtocolACP, &adapter.Config{AgentID: "omp-acp", WorkDir: t.TempDir(), AgentBackgroundWorkEnabled: true}, log)
	require.NoError(t, err)
	toAgent, clientOut := io.Pipe()
	toClient, agentOut := io.Pipe()
	peer := &ompCancelPeer{
		prompts: make(chan chan sdk.StopReason, 2), cancelled: make(chan struct{}, 1),
		fixtureDone: ctx.Done(), loads: make(chan ompDeliveryLoad),
	}
	peer.conn = sdk.NewAgentSideConnection(peer, agentOut, toAgent)
	t.Cleanup(func() { _ = clientOut.Close(); _ = agentOut.Close(); _ = a.Close() })
	require.NoError(t, a.Connect(clientOut, toClient))
	require.NoError(t, a.Initialize(ctx))
	nativeID, err := a.NewSession(ctx, nil)
	require.NoError(t, err)
	tail := &parkedOMPForwarder{AgentAdapter: a, parked: make(chan struct{}), release: make(chan struct{})}
	m.adapter = a
	m.wg.Add(1)
	go m.forwardUpdates(tail, nil)
	awaitOMPDelivery(t, ctx, tail.parked)
	var once sync.Once
	unpark := func() { once.Do(func() { close(tail.release) }) }
	t.Cleanup(func() { unpark(); _ = a.Close(); m.wg.Wait() })
	return m, peer, nativeID, unpark
}

func TestOMPAcknowledgedCancellationRetainsExactlyOneTerminal(t *testing.T) {
	for _, name := range []string{"ordered drain", "explicit settlement before successor", "explicit settlement after close"} {
		t.Run(name, func(t *testing.T) { testOMPCancelDelivery(t, name) })
	}
}

func testOMPCancelDelivery(t *testing.T, scenario string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, peer, nativeID, unpark := newOMPCancelDelivery(t, ctx)
	store, err := m.DeliveryJournal()
	require.NoError(t, err)
	first := dispatchOMPCancelTestPrompt(t, ctx, m, "first", 1)
	var reply chan sdk.StopReason
	select {
	case reply = <-peer.prompts:
	case err := <-first:
		t.Fatalf("dispatch returned before wire prompt: %v", err)
	case <-ctx.Done():
		t.Fatal("wire prompt missing")
	}
	parkOMPCancelCard(t, ctx, m.adapter, peer, nativeID)
	cancelled := make(chan error, 1)
	go func() { cancelled <- m.adapter.Cancel(ctx) }()
	select {
	case <-peer.cancelled:
	case err := <-cancelled:
		t.Fatalf("cancel returned before wire acknowledgement: %v", err)
	case <-ctx.Done():
		t.Fatal("wire cancel missing")
	}
	reply <- sdk.StopReasonCancelled
	require.NoError(t, awaitOMPDelivery(t, ctx, cancelled))
	require.NoError(t, awaitOMPDelivery(t, ctx, first))
	before, err := store.GetSubmission(ctx, "first")
	require.NoError(t, err)
	require.Equal(t, journal.SubmissionDispatching, before.State, "peer acknowledgement is not a retained terminal")
	require.False(t, before.TerminalEventRetained)
	require.True(t, m.DeliveryCapability().Unresolved)

	switch scenario {
	case "ordered drain":
		unpark()
		waitForOMPCancelTerminal(t, ctx, store)
	case "explicit settlement after close":
		require.NoError(t, m.adapter.Close())
		unpark()
		m.wg.Wait()
		require.NoError(t, m.closeDeliveryJournal())
		m = NewManager(m.cfg, newTestLogger(t))
		resumed := m
		t.Cleanup(func() { resumed.lifetimeCancel(); require.NoError(t, resumed.closeDeliveryJournal()) })
		store, err = m.DeliveryJournal()
		require.NoError(t, err)
		abandoned, err := store.GetSubmission(ctx, "first")
		require.NoError(t, err)
		require.Equal(t, journal.SubmissionInterruptedUnknown, abandoned.State)
		require.False(t, abandoned.TerminalEventRetained)
	}
	require.NoError(t, m.CancelDeliverySubmission(ctx, "first"))
	retained := waitForOMPCancelTerminal(t, ctx, store)
	require.False(t, m.DeliveryCapability().Unresolved)
	if scenario != "explicit settlement after close" {
		assertOMPCancelSuccessor(t, ctx, m, peer, store, unpark, scenario)
	}
	assertOMPCancelReplay(t, ctx, m, store, retained.TerminalSequence)
}

func parkOMPCancelCard(t *testing.T, ctx context.Context, a adapter.AgentAdapter, peer *ompCancelPeer, nativeID string) {
	t.Helper()
	sid := sdk.SessionId(nativeID)
	require.NoError(t, peer.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: sid, Update: sdk.SessionUpdate{
		ToolCall: &sdk.SessionUpdateToolCall{ToolCallId: "first-tool", Title: "bash", Kind: sdk.ToolKindExecute, Status: sdk.ToolCallStatusPending},
	}}))
	// The real adapter worker stops on its output channel, before the queued
	// cancellation sweep, even though the SDK can receive the prompt reply.
	for range cap(a.Updates()) + 1 {
		require.NoError(t, peer.conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: sid, Update: sdk.SessionUpdate{
			AgentMessageChunk: &sdk.SessionUpdateAgentMessageChunk{Content: sdk.TextBlock("parked")},
		}}))
	}
}

func dispatchOMPCancelTestPrompt(t *testing.T, ctx context.Context, m *Manager, id string, generation uint64) <-chan error {
	t.Helper()
	_, err := m.AdmitDeliverySubmission(ctx, journal.Submission{ID: id, Hash: id, SessionID: m.cfg.SessionID,
		IncarnationID: m.DeliveryIncarnationID(), HarnessGeneration: 1, StreamID: ompTestStream})
	require.NoError(t, err)
	epoch := "epoch-" + id
	m.TrackDeliverySubmission(id, generation, epoch)
	done := make(chan error, 1)
	go func() {
		_, err := m.DispatchDeliverySubmission(ctx, id, func(ctx context.Context) error {
			return m.adapter.Prompt(streams.WithPromptCounterEpoch(ctx, epoch), id, nil, generation)
		})
		done <- err
	}()
	return done
}

func assertOMPCancelSuccessor(t *testing.T, ctx context.Context, m *Manager, peer *ompCancelPeer, store *journal.Journal, unpark func(), scenario string) {
	t.Helper()
	second := dispatchOMPCancelTestPrompt(t, ctx, m, "second", 2)
	reply := awaitOMPDelivery(t, ctx, peer.prompts)
	require.Equal(t, "second", m.activeDeliverySubmissionID())
	unpark()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		events, _, err := store.Replay(ctx, ompTestStream, 0, 256)
		require.NoError(c, err)
		for _, record := range events {
			var event streams.AgentEvent
			require.NoError(c, json.Unmarshal(record.Payload, &event))
			if event.ToolCallID == "first-tool" && event.ToolStatus == "cancelled" {
				require.Equal(c, "first", record.SubmissionID)
				require.EqualValues(c, 1, event.PromptGeneration)
				require.Equal(c, "epoch-first", event.PromptCounterEpoch)
				return
			}
		}
		require.Fail(c, "no predecessor card reconciliation reached replay", scenario)
	}, 2*time.Second, time.Millisecond)
	reply <- sdk.StopReasonEndTurn
	require.NoError(t, awaitOMPDelivery(t, ctx, second))
	require.NoError(t, m.adapter.Close())
	m.wg.Wait()
	next, err := store.GetSubmission(ctx, "second")
	require.NoError(t, err)
	require.True(t, next.TerminalEventRetained)
	require.Equal(t, journal.SubmissionCompleted, next.State)
}

func waitForOMPCancelTerminal(t *testing.T, ctx context.Context, store *journal.Journal) journal.Submission {
	t.Helper()
	var retained journal.Submission
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		retained, err = store.GetSubmission(ctx, "first")
		require.NoError(c, err)
		require.True(c, retained.TerminalEventRetained)
	}, 2*time.Second, time.Millisecond)
	require.Equal(t, journal.SubmissionCancelled, retained.State)
	return retained
}

func assertOMPCancelReplay(t *testing.T, ctx context.Context, m *Manager, store *journal.Journal, sequence uint64) {
	t.Helper()
	events, cursor, err := store.Replay(ctx, ompTestStream, 0, 256)
	require.NoError(t, err)
	count := 0
	for _, event := range events {
		if event.Terminal && event.SubmissionID == "first" {
			count++
			require.Equal(t, sequence, event.Sequence)
			var terminal streams.AgentEvent
			require.NoError(t, json.Unmarshal(event.Payload, &terminal))
			require.Equal(t, stopReasonCancelled, terminal.Data["stop_reason"])
		}
	}
	require.Equal(t, 1, count)
	require.NoError(t, store.Acknowledge(ctx, ompTestStream, cursor.HighWater))
	require.NoError(t, m.CancelDeliverySubmission(ctx, "first"))
	events, afterACK, err := store.Replay(ctx, ompTestStream, cursor.HighWater, 256)
	require.NoError(t, err)
	require.Empty(t, events)
	require.Equal(t, cursor.HighWater, afterACK.HighWater)
	require.Equal(t, cursor.HighWater, afterACK.Acknowledged)
}

func awaitOMPDelivery[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}
