package api

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	ws "github.com/kandev/kandev/pkg/websocket"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound31PublicCreateKeepsExactMCPAttachment(t *testing.T) {
	for _, action := range []string{"agent.session.new", "agent.session.reset"} {
		for _, name := range []string{"committed", "refused"} {
			t.Run(action+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { testRound31PublicCreateMCP(t, action, name == "committed") })
			})
		}
	}
}

func testRound31PublicCreateMCP(t *testing.T, action string, commit bool) {
	t.Helper()
	s, a, peer := newRound30PublicRestore(t, sdk.AgentMethodSessionLoad)
	socket := dialRound30AgentStream(t, s)
	s.procMgr.SetStatusForTest(process.StatusRunning)
	observed := make(chan streams.MCPAttachmentEvidence, 32)
	s.mcpServer.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) {
		observed <- e
		s.procMgr.PublishMCPAttachment(e)
	})
	startRound30Load(t, socket, round30NativeA)
	attemptA := finishRound30Load(t, socket, peer, peer.request(t, sdk.AgentMethodSessionLoad))
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, attemptA, attemptA)

	startRound30Load(t, socket, round25NativeB)
	loadID, attemptB := readRound30ForeignLoad(t, peer)
	initializeRound30MCP(t, s, attemptB)
	assertRound30MCPEvidence(t, observed)
	msg, err := ws.NewRequest("create-c", action, NewSessionRequest{})
	require.NoError(t, err)
	require.NoError(t, socket.WriteJSON(msg))
	synctest.Wait()
	require.Empty(t, peer.pending, "C is queued behind B's native load")
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, attemptA, attemptA)
	assert.Equal(t, attemptB, finishRound30Load(t, socket, peer, loadID))
	assertRound30MCPEvidence(t, observed, attemptB, attemptB)
	require.Equal(t, 2, round27AttachmentAttempts(a.Updates()))

	create := <-peer.pending
	attemptC := round31CreateAttachment(t, create)
	assert.NotEmpty(t, attemptC, "C's MCP request needs its own attempt before the reply")
	assert.NotEqual(t, attemptA, attemptC)
	assert.NotEqual(t, attemptB, attemptC)
	initializeRound30MCP(t, s, attemptC)
	assertRound30MCPEvidence(t, observed)
	initializeRound30MCP(t, s, attemptB)
	retired := <-observed
	assert.Equal(t, attemptB, retired.AttemptID)
	assertRound30MCPEvidence(t, observed, attemptB)
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, attemptB, attemptB)
	current := finishRound31PublicCreate(t, s, socket, peer, create.ID, attemptB, attemptC, commit, observed)
	assert.Equal(t, current, a.GetSessionID())
	events := round30Drain(a.Updates())
	var scoped []streams.AgentEvent
	for _, event := range events {
		if event.MCPAttachmentAttempt != nil || (event.MCPAttachment != nil && event.MCPAttachment.AttemptID == attemptC) {
			scoped = append(scoped, event)
		}
	}
	if !commit {
		assert.Empty(t, scoped)
		return
	}
	assertRound32CommittedMCP(t, scoped, current, attemptC)
	// A callback that captured B before C's promotion still owns B.
	s.procMgr.PublishMCPAttachment(retired)
	for _, event := range round30Drain(a.Updates()) {
		assert.Nil(t, event.MCPAttachment, "a retired scoped observer must not publish")
	}
}

func assertRound32CommittedMCP(t *testing.T, events []streams.AgentEvent, native, attemptID string) {
	t.Helper()
	require.NotEmpty(t, events)
	require.NotNil(t, events[0].MCPAttachmentAttempt)
	assert.Equal(t, attemptID, events[0].MCPAttachmentAttempt.AttemptID)
	assert.Equal(t, native, events[0].MCPAttachmentAttempt.ACPSessionID)
	var connections []string
	for _, event := range events {
		assert.Equal(t, native, event.SessionID)
		if evidence := event.MCPAttachment; evidence != nil && evidence.Kind == streams.MCPAttachmentEvidenceInitializeObserved {
			connections = append(connections, evidence.ConnectionID)
		}
	}
	assert.Len(t, connections, 3, "the buffered connection and both post-bind connections publish")
}

func round31CreateAttachment(t *testing.T, create round25RestoreRequest) string {
	t.Helper()
	require.Equal(t, sdk.AgentMethodSessionNew, create.Method)
	var request sdk.NewSessionRequest
	require.NoError(t, json.Unmarshal(create.Params, &request))
	require.Len(t, request.McpServers, 1)
	require.NotNil(t, request.McpServers[0].Http)
	for _, header := range request.McpServers[0].Http.Headers {
		if header.Name == mcpserver.HeaderAttachmentAttempt {
			return header.Value
		}
	}
	return ""
}

func finishRound31PublicCreate(t *testing.T, s *Server, socket *websocket.Conn, peer round25RestoreWire,
	id json.RawMessage, attemptB, attemptC string, commit bool, observed <-chan streams.MCPAttachmentEvidence,
) string {
	t.Helper()
	const nativeC = "native-C"
	var response ws.Message
	if !commit {
		require.NoError(t, peer.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id,
			"error": map[string]any{"code": -32603, "message": "session refused"}}))
		require.NoError(t, socket.ReadJSON(&response))
		require.Equal(t, ws.MessageTypeError, response.Type)
		if attemptC != "" {
			initializeRound30MCP(t, s, attemptC)
		}
		assertRound30MCPEvidence(t, observed)
		initializeRound30MCP(t, s, "")
		assertRound30MCPEvidence(t, observed, attemptB, attemptB)
		return round25NativeB
	}
	peer.reply(t, id, sdk.NewSessionResponse{SessionId: nativeC})
	require.NoError(t, socket.ReadJSON(&response))
	require.Equal(t, ws.MessageTypeResponse, response.Type)
	var result NewSessionResponse
	require.NoError(t, response.ParsePayload(&result))
	assert.Equal(t, attemptC, result.AttachmentAttemptID)
	assertRound30MCPEvidence(t, observed, result.AttachmentAttemptID, result.AttachmentAttemptID)
	initializeRound30MCP(t, s, attemptB)
	assertRound30MCPEvidence(t, observed)
	initializeRound30MCP(t, s, attemptC)
	assertRound30MCPEvidence(t, observed, result.AttachmentAttemptID, result.AttachmentAttemptID)
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, result.AttachmentAttemptID, result.AttachmentAttemptID)
	return nativeC
}
