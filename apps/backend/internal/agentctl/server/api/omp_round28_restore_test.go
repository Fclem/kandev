package api

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	ws "github.com/kandev/kandev/pkg/websocket"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview28PublicRestoreRetiredHandleNeedsItsOwnBoundary(t *testing.T) {
	for _, method := range []string{sdk.AgentMethodSessionLoad, sdk.AgentMethodSessionResume} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRound28PublicRestore(t, method) })
		})
	}
}

func testRound28PublicRestore(t *testing.T, method string) {
	t.Helper()
	ctx := t.Context()
	s := newTestServerWithMCP(t)
	backend := mcpserver.NewChannelBackendClient(newTestLogger())
	t.Cleanup(backend.Close)
	s.mcpBackendClient = backend
	a, peer := newRound25RestoreWire(t, method)
	s.procMgr.SetAdapterForTest(a.round25ACP)

	prompt := make(chan error, 2)
	go func() { prompt <- a.Prompt(ctx, "open on A", nil, 1) }()
	oldID := peer.request(t, sdk.AgentMethodSessionPrompt)
	require.Error(t, a.Cancel(ctx)) // The peer keeps the RPC open after local abandonment.
	require.Error(t, <-prompt)
	mcpDone := make(chan error, 1)
	go func() { mcpDone <- backend.RequestPayload(ctx, "mcp.tools.call", nil, nil) }()
	<-backend.GetRequestChannel()
	foreign := startRound25WSRestore(t, s, ctx, sdk.AgentMethodSessionLoad, round25NativeB)
	peer.reply(t, peer.request(t, method), sdk.LoadSessionResponse{})
	require.Equal(t, ws.MessageTypeResponse, (<-foreign).Type)
	require.ErrorContains(t, <-mcpDone, "MCP request cancelled: session reset")
	require.Positive(t, round27AttachmentAttempts(a.Updates()))

	// B's joined reply must not qualify A. Neither may A's valid late reply
	// after local abandonment.
	peer.reply(t, oldID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	go func() { prompt <- a.Prompt(ctx, "qualified on B", nil, 2) }()
	peer.reply(t, peer.request(t, sdk.AgentMethodSessionPrompt), sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	require.NoError(t, <-prompt)
	assertRound28NoRestoreSideEffects(t, s, backend, a, peer, method, "native-A", "previous prompt's response was not observed")
	if method == sdk.AgentMethodSessionResume {
		assertRound28NoRestoreSideEffects(t, s, backend, a, peer, method, "native-never-bound", "cannot resume a different native session")
	}
}

func assertRound28NoRestoreSideEffects(t *testing.T, s *Server, backend *mcpserver.ChannelBackendClient,
	a *round25RestoreAdapter, peer round25RestoreWire, method, sessionID, reason string,
) {
	t.Helper()
	mcpDone := make(chan error, 1)
	go func() { mcpDone <- backend.RequestPayload(t.Context(), "mcp.tools.call", nil, nil) }()
	held := <-backend.GetRequestChannel()
	blocked := startRound25WSRestore(t, s, t.Context(), method, sessionID)
	synctest.Wait()
	select {
	case unexpected := <-peer.pending:
		t.Errorf("refused restore wrote %s to the peer", unexpected.Method)
		peer.reply(t, unexpected.ID, sdk.LoadSessionResponse{})
	default:
	}
	assertRound25RestoreConflict(t, <-blocked, reason)
	response, err := ws.NewResponse(held.ID, held.Action, nil)
	require.NoError(t, err)
	backend.HandleResponse(response)
	assert.NoError(t, <-mcpDone, "refused restore must preserve the actual pending MCP request")
	assert.Zero(t, round27AttachmentAttempts(a.Updates()), "refused restore must not publish an attachment attempt")
}
