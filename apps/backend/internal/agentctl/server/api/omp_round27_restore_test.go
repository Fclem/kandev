package api

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	ws "github.com/kandev/kandev/pkg/websocket"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReviewRound27MissingPromptStopReasonRefusesPublicRestores(t *testing.T) {
	for _, method := range []string{sdk.AgentMethodSessionLoad, sdk.AgentMethodSessionResume} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRound27RestoreSideEffects(t, method) })
		})
	}
}

func testRound27RestoreSideEffects(t *testing.T, method string) {
	t.Helper()
	ctx := t.Context()
	s := newTestServerWithMCP(t)
	backend := mcpserver.NewChannelBackendClient(newTestLogger())
	t.Cleanup(backend.Close)
	s.mcpBackendClient = backend
	a, peer := newRound25RestoreWire(t, method)
	s.procMgr.SetAdapterForTest(a.round25ACP)
	round27AttachmentAttempts(a.Updates()) // Drop setup events from session/new.

	prompt := make(chan error, 1)
	go func() { prompt <- a.Prompt(ctx, "missing stop reason", nil, 1) }()
	peer.reply(t, peer.request(t, sdk.AgentMethodSessionPrompt), map[string]any{})
	assert.Error(t, <-prompt, "an empty prompt result is not success")
	mcpDone := make(chan error, 1)
	go func() { mcpDone <- backend.RequestPayload(ctx, "mcp.tools.call", nil, nil) }()
	held := <-backend.GetRequestChannel()
	blocked := startRound25WSRestore(t, s, ctx, method, "native-A")
	synctest.Wait()
	select {
	case unexpected := <-peer.pending:
		t.Errorf("unproven prompt response allowed %s to reach the peer", unexpected.Method)
		peer.reply(t, unexpected.ID, sdk.LoadSessionResponse{})
	default:
	}
	assertRound25RestoreConflict(t, <-blocked, "previous prompt's response was not observed")
	response, err := ws.NewResponse(held.ID, held.Action, nil)
	require.NoError(t, err)
	backend.HandleResponse(response)
	assert.NoError(t, <-mcpDone, "refused restore must preserve the actual pending MCP request")
	assert.Zero(t, round27AttachmentAttempts(a.Updates()), "refused restore must not publish an attachment attempt")

	// Establish a joined, valid boundary and exercise both effects through
	// the exact same public endpoint and adapter.
	go func() { prompt <- a.Prompt(ctx, "valid stop reason", nil, 2) }()
	peer.reply(t, peer.request(t, sdk.AgentMethodSessionPrompt), sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	require.NoError(t, <-prompt)
	go func() { mcpDone <- backend.RequestPayload(ctx, "mcp.tools.call", nil, nil) }()
	<-backend.GetRequestChannel()
	allowed := startRound25WSRestore(t, s, ctx, method, "native-A")
	peer.reply(t, peer.request(t, method), sdk.LoadSessionResponse{})
	require.Equal(t, ws.MessageTypeResponse, (<-allowed).Type)
	require.ErrorContains(t, <-mcpDone, "MCP request cancelled: session reset")
	require.Equal(t, 1, round27AttachmentAttempts(a.Updates()))
}

func round27AttachmentAttempts(updates <-chan streams.AgentEvent) int {
	attempts := 0
	for {
		select {
		case event := <-updates:
			if event.MCPAttachmentAttempt != nil {
				attempts++
			}
		default:
			return attempts
		}
	}
}
