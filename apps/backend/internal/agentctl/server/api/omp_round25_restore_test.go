package api

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/server/adapter"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	"github.com/kandev/kandev/pkg/agent"
	ws "github.com/kandev/kandev/pkg/websocket"
)

const round25NativeB = "native-B"

type round25RestoreKey struct{}

type round25ACP interface {
	adapter.AgentAdapter
	adapter.InspectionSource
	adapter.NativeRestoreClaimer
	ResumeSession(context.Context, string, []types.McpServer) error
	SupportsSessionLoad() bool
	SupportsSessionResume() bool
	PublishesMCPAttachmentResults() bool
}

// Keep the first WS request open after its real bind, so B can acquire the
// prompt gate before that request releases its transition ownership.
type round25RestoreAdapter struct {
	round25ACP
	bound, promptOpen chan struct{}
}

func (a *round25RestoreAdapter) LoadSession(ctx context.Context, id string, servers []types.McpServer) error {
	if ctx.Value(round25RestoreKey{}) == true {
		err := a.round25ACP.LoadSession(ctx, id, servers)
		close(a.bound)
		select {
		case <-a.promptOpen:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-a.promptOpen:
		return a.round25ACP.LoadSession(ctx, id, servers)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *round25RestoreAdapter) ResumeSession(ctx context.Context, id string, servers []types.McpServer) error {
	select {
	case <-a.promptOpen:
		return a.round25ACP.ResumeSession(ctx, id, servers)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReviewRound25ForeignClaimBecomesSameHandle(t *testing.T) {
	for _, resume := range []bool{false, true} {
		method := sdk.AgentMethodSessionLoad
		if resume {
			method = sdk.AgentMethodSessionResume
		}
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRound25ForeignRestore(t, method) })
		})
	}
}

func testRound25ForeignRestore(t *testing.T, method string) {
	t.Helper()
	ctx := t.Context()
	s := newTestServerWithMCP(t)
	backend := mcpserver.NewChannelBackendClient(newTestLogger())
	t.Cleanup(backend.Close)
	s.mcpBackendClient = backend
	a, peer := newRound25RestoreWire(t, method)
	s.procMgr.SetAdapterForTest(a)
	first := startRound25WSRestore(t, s, context.WithValue(ctx, round25RestoreKey{}, true), sdk.AgentMethodSessionLoad, round25NativeB)
	firstID := peer.request(t, method)
	second := startRound25WSRestore(t, s, ctx, method, round25NativeB)
	synctest.Wait()
	peer.reply(t, firstID, sdk.LoadSessionResponse{})
	<-a.bound
	mcpDone := make(chan error, 1)
	go func() { mcpDone <- backend.RequestPayload(ctx, "mcp.tools.call", nil, nil) }()
	held := <-backend.GetRequestChannel()
	prompt := make(chan error, 1)
	go func() { prompt <- a.Prompt(ctx, "B's prompt", nil, 2) }()
	peer.request(t, sdk.AgentMethodSessionPrompt)
	close(a.promptOpen)
	require.Equal(t, ws.MessageTypeResponse, (<-first).Type)
	synctest.Wait()

	// Old code writes the now-same-handle RPC; leave it open across B's real
	// job offer to expose the live/replay mixup before unwinding the fixture.
	var overlapping json.RawMessage
	select {
	case req := <-peer.pending:
		overlapping = req.ID
		t.Errorf("wrote %s while B's prompt was open", req.Method)
	default:
	}
	peer.launch(t)
	synctest.Wait()
	offers := a.InspectionOffers()
	if assert.Len(t, offers, 1, "B's live bash offer was swallowed as replay") {
		assert.Equal(t, "live-bash", offers[0].SourceCallID)
		assert.Equal(t, round25NativeB, offers[0].NativeSessionID)
	}
	if overlapping != nil {
		peer.reply(t, overlapping, sdk.LoadSessionResponse{})
	}
	assert.Error(t, a.Cancel(ctx))
	assert.Error(t, <-prompt)
	assertRound25RestoreConflict(t, <-second, "previous prompt's response was not observed")
	response, err := ws.NewResponse(held.ID, held.Action, nil)
	require.NoError(t, err)
	backend.HandleResponse(response)
	assert.NoError(t, <-mcpDone, "a refused competing restore must not reset pending MCP calls")
	assertRound25AttachmentAttempts(t, a.Updates())
	assertRound25RestoreReleased(t, s, a, peer, method)
}

func assertRound25RestoreReleased(t *testing.T, s *Server, a *round25RestoreAdapter, peer round25RestoreWire, method string) {
	t.Helper()
	prompt := make(chan error, 1)
	go func() { prompt <- a.Prompt(t.Context(), "another prompt", nil, 3) }()
	promptID := peer.request(t, sdk.AgentMethodSessionPrompt)
	waiting, stop := context.WithCancel(t.Context())
	defer stop()
	restore := startRound25WSRestore(t, s, waiting, method, round25NativeB)
	synctest.Wait()
	stop()
	assertRound25RestoreConflict(t, <-restore, context.Canceled.Error())
	peer.reply(t, promptID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	require.NoError(t, <-prompt)
	foreign := startRound25WSRestore(t, s, t.Context(), sdk.AgentMethodSessionLoad, "native-C")
	peer.reply(t, peer.request(t, method), sdk.LoadSessionResponse{})
	require.Equal(t, ws.MessageTypeResponse, (<-foreign).Type, "cancellation/refusal leaked the transition claim")
}

func assertRound25RestoreConflict(t *testing.T, response *ws.Message, reason string) {
	t.Helper()
	assert.Equal(t, ws.MessageTypeError, response.Type)
	var failure ws.ErrorPayload
	require.NoError(t, response.ParsePayload(&failure))
	assert.Equal(t, ws.ErrorCodeConflict, failure.Code)
	assert.Contains(t, failure.Message, reason)
}

func assertRound25AttachmentAttempts(t *testing.T, updates <-chan streams.AgentEvent) {
	t.Helper()
	attempts := 0
	for {
		select {
		case event := <-updates:
			if event.MCPAttachmentAttempt != nil {
				attempts++
			}
		default:
			assert.Equal(t, 1, attempts, "only L1 may publish an MCP attachment attempt")
			return
		}
	}
}

func startRound25WSRestore(t *testing.T, s *Server, ctx context.Context, method, id string) <-chan *ws.Message {
	t.Helper()
	msg, err := ws.NewRequest("restore-"+id, method, map[string]string{"session_id": id})
	require.NoError(t, err)
	result := make(chan *ws.Message, 1)
	go func() {
		if method == sdk.AgentMethodSessionResume {
			result <- s.handleWSResumeSession(ctx, msg)
			return
		}
		result <- s.handleWSLoadSession(ctx, msg)
	}()
	return result
}

type round25RestoreRequest struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

type round25RestoreWire struct {
	out     *json.Encoder
	pending chan round25RestoreRequest
}

func newRound25RestoreWire(t *testing.T, method string) (*round25RestoreAdapter, round25RestoreWire) {
	t.Helper()
	base, err := adapter.NewAdapter(agent.ProtocolACP, &adapter.Config{
		AgentID: ompPromptAgentID, WorkDir: t.TempDir(), AgentBackgroundWorkEnabled: true,
	}, newTestLogger())
	require.NoError(t, err)
	acp, ok := base.(round25ACP)
	require.True(t, ok)
	a := &round25RestoreAdapter{round25ACP: acp, bound: make(chan struct{}), promptOpen: make(chan struct{})}
	peerIn, adapterOut := io.Pipe()
	adapterIn, peerOut := io.Pipe()
	t.Cleanup(func() {
		_ = adapterOut.Close()
		_ = peerOut.Close()
		_ = a.Close()
	})
	peer := round25RestoreWire{out: json.NewEncoder(peerOut), pending: make(chan round25RestoreRequest, 4)}
	go peer.serve(peerIn, method)
	require.NoError(t, a.Connect(adapterOut, adapterIn))
	require.NoError(t, a.Initialize(t.Context()))
	_, err = a.NewSession(t.Context(), nil)
	require.NoError(t, err)
	return a, peer
}

func (p round25RestoreWire) serve(in io.Reader, restoreMethod string) {
	d := json.NewDecoder(in)
	firstNew := true
	for {
		var req round25RestoreRequest
		if d.Decode(&req) != nil {
			return
		}
		var result any
		switch req.Method {
		case sdk.AgentMethodInitialize:
			caps := sdk.AgentCapabilities{LoadSession: true}
			caps.McpCapabilities.Http = true
			if restoreMethod == sdk.AgentMethodSessionResume {
				caps.SessionCapabilities.Resume = &sdk.SessionResumeCapabilities{}
			}
			result = sdk.InitializeResponse{ProtocolVersion: sdk.ProtocolVersionNumber, AgentCapabilities: caps}
		case sdk.AgentMethodSessionNew:
			if !firstNew {
				p.pending <- req
				continue
			}
			firstNew = false
			result = sdk.NewSessionResponse{SessionId: "native-A"}
		case sdk.AgentMethodSessionLoad, sdk.AgentMethodSessionResume, sdk.AgentMethodSessionPrompt:
			p.pending <- req
			continue
		default:
			continue // The peer intentionally never acknowledges B's cancel.
		}
		if p.writeReply(req.ID, result) != nil {
			return
		}
	}
}

func (p round25RestoreWire) request(t *testing.T, method string) json.RawMessage {
	t.Helper()
	req := <-p.pending
	require.Equal(t, method, req.Method)
	return req.ID
}

func (p round25RestoreWire) reply(t *testing.T, id json.RawMessage, result any) {
	t.Helper()
	require.NoError(t, p.writeReply(id, result))
}

func (p round25RestoreWire) writeReply(id json.RawMessage, result any) error {
	return p.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (p round25RestoreWire) launch(t *testing.T) {
	t.Helper()
	const id = "live-bash"
	for _, update := range []sdk.SessionUpdate{
		sdk.StartToolCall(id, "bash", sdk.WithStartKind(sdk.ToolKindExecute),
			sdk.WithStartRawInput(map[string]any{"command": "sleep 3", "async": true})),
		sdk.UpdateToolCall(id, sdk.WithUpdateStatus(sdk.ToolCallStatusCompleted),
			sdk.WithUpdateRawOutput(map[string]any{"details": map[string]any{"async": map[string]any{
				"state": "running", "jobId": "bg_B", "type": "bash",
			}}})),
	} {
		require.NoError(t, p.out.Encode(map[string]any{"jsonrpc": "2.0", "method": sdk.ClientMethodSessionUpdate,
			"params": sdk.SessionNotification{SessionId: round25NativeB, Update: update}}))
	}
}
