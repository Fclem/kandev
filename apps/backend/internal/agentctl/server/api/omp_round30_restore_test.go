package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	ws "github.com/kandev/kandev/pkg/websocket"
)

const round30NativeA = "native-A"

// @covers AC-AGENTS-BACKGROUND-WORK-012.6, AC-AGENTS-BACKGROUND-WORK-012.7
func TestRound30PublicForeignRefusalPreservesOutgoingMCP(t *testing.T) {
	for _, name := range []string{"prompt already open", "prompt starts during load"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRound30ForeignMCP(t, name == "prompt already open") })
		})
	}
}

func testRound30ForeignMCP(t *testing.T, promptFirst bool) {
	t.Helper()
	s, a, peer := newRound30PublicRestore(t, sdk.AgentMethodSessionLoad)
	backend := mcpserver.NewChannelBackendClient(newTestLogger())
	t.Cleanup(backend.Close)
	s.mcpBackendClient = backend
	socket := dialRound30AgentStream(t, s)
	observed := make(chan streams.MCPAttachmentEvidence, 16)
	s.mcpServer.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) { observed <- e })
	startRound30Load(t, socket, round30NativeA)
	current := finishRound30Load(t, socket, peer, peer.request(t, sdk.AgentMethodSessionLoad))
	require.Equal(t, 1, round27AttachmentAttempts(a.Updates()))
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, current, current)

	done := make(chan error, 1)
	go func() { done <- backend.RequestPayload(t.Context(), "mcp.tools.call", nil, nil) }()
	var held ws.Message
	require.NoError(t, socket.ReadJSON(&held))
	require.Equal(t, "mcp.tools.call", held.Action)
	var promptID json.RawMessage
	if promptFirst {
		promptID = startRound30PublicPrompt(t, socket, peer)
	}
	startRound30Load(t, socket, round25NativeB)
	load, refusedAttempt := readRound30ForeignLoad(t, peer)
	if !promptFirst {
		promptID = startRound30PublicPrompt(t, socket, peer)
	}
	initializeRound30MCP(t, s, refusedAttempt)
	assertRound30MCPEvidence(t, observed)
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, current, current)
	peer.reply(t, load, sdk.LoadSessionResponse{})
	var refusal ws.Message
	require.NoError(t, socket.ReadJSON(&refusal))
	require.Equal(t, ws.MessageTypeError, refusal.Type)
	assert.Equal(t, round30NativeA, a.GetSessionID())
	initializeRound30MCP(t, s, refusedAttempt)
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, current, current)
	answer, err := ws.NewResponse(held.ID, held.Action, nil)
	require.NoError(t, err)
	require.NoError(t, socket.WriteJSON(answer))
	assert.NoError(t, <-done, "the outgoing MCP request must receive its real reply")
	assert.Zero(t, round27AttachmentAttempts(a.Updates()))

	peer.reply(t, promptID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	synctest.Wait()
	var terminal int
	for _, e := range round30Drain(a.Updates()) {
		if e.Type == streams.EventTypeComplete {
			assert.Equal(t, round30NativeA, e.SessionID)
			terminal++
		}
	}
	assert.Equal(t, 1, terminal)
	startRound30Load(t, socket, round25NativeB)
	retryLoad, retryAttempt := readRound30ForeignLoad(t, peer)
	initializeRound30MCP(t, s, retryAttempt)
	assertRound30MCPEvidence(t, observed)
	retry := finishRound30Load(t, socket, peer, retryLoad)
	assert.Equal(t, retryAttempt, retry)
	assert.NotEqual(t, current, retry)
	assert.NotEqual(t, refusedAttempt, retry)
	assertRound30MCPEvidence(t, observed, retry, retry)
	initializeRound30MCP(t, s, "")
	assertRound30MCPEvidence(t, observed, retry, retry)
	assert.Equal(t, 1, round27AttachmentAttempts(a.Updates()))
	assert.Equal(t, round25NativeB, a.GetSessionID())
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound30RefusedForeignReadyCatalogStaysOffOutgoingSession(t *testing.T) {
	for _, method := range []string{sdk.AgentMethodSessionLoad, sdk.AgentMethodSessionResume} {
		for _, name := range []string{"refused", "committed"} {
			t.Run(method+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { testRound30ForeignCatalog(t, method, name == "committed") })
			})
		}
	}
}

func testRound30ForeignCatalog(t *testing.T, method string, commit bool) {
	t.Helper()
	s, a, peer := newRound30PublicRestore(t, method)
	socket := dialRound30AgentStream(t, s)
	var promptID json.RawMessage
	if !commit {
		promptID = startRound30PublicPrompt(t, socket, peer)
	}
	// Use the real notification worker and park it in the foreground channel,
	// so the response and ready frame are read while conversion is backlogged.
	updates := a.Updates()
	chunk := sdk.SessionUpdate{AgentMessageChunk: &sdk.SessionUpdateAgentMessageChunk{Content: sdk.TextBlock("parked")}}
	for i := 0; i <= cap(updates); i++ {
		round30WireUpdate(t, peer, round30NativeA, chunk)
	}
	synctest.Wait()
	require.Len(t, updates, cap(updates))
	startRound30Load(t, socket, round25NativeB)
	loadID := peer.request(t, method)
	round30Catalog(t, peer, round30NativeA, "current-a")
	round30Catalog(t, peer, "native-never-bound", "unowned")
	peer.reply(t, loadID, sdk.LoadSessionResponse{})
	round30Catalog(t, peer, round25NativeB, "ready-b")
	// A second wire write proves the ready frame has passed the read tap.
	round30WireUpdate(t, peer, round30NativeA, chunk)
	if !commit {
		var refusal ws.Message
		require.NoError(t, socket.ReadJSON(&refusal))
		require.Equal(t, ws.MessageTypeError, refusal.Type)
		peer.reply(t, promptID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	}
	events := round30Drain(updates)
	synctest.Wait()
	if commit {
		var response ws.Message
		require.NoError(t, socket.ReadJSON(&response))
		require.Equal(t, ws.MessageTypeResponse, response.Type)
		round30Catalog(t, peer, round30NativeA, "retired-a")
		synctest.Wait()
	}
	var catalogs []string
	for _, e := range append(events, round30Drain(updates)...) {
		for _, command := range e.AvailableCommands {
			catalogs = append(catalogs, e.SessionID+":"+command.Name)
		}
	}
	want := []string{round30NativeA + ":current-a"}
	if commit {
		want = append(want, round25NativeB+":ready-b")
	}
	assert.Equal(t, want, catalogs)
}

func newRound30PublicRestore(t *testing.T, method string) (*Server, round25ACP, round25RestoreWire) {
	t.Helper()
	s := newTestServerWithMCP(t)
	s.cfg.AgentType = ompPromptAgentID
	a, peer := newRound25RestoreWire(t, method)
	s.procMgr.SetAdapterForTest(a.round25ACP)
	_ = round30Drain(a.Updates())
	return s, a.round25ACP, peer
}

func startRound30Load(t *testing.T, socket *websocket.Conn, id string) {
	t.Helper()
	msg, err := ws.NewRequest("restore-"+id, "agent.session.load", LoadSessionRequest{SessionID: id})
	require.NoError(t, err)
	require.NoError(t, socket.WriteJSON(msg))
}

func startRound30PublicPrompt(t *testing.T, socket *websocket.Conn, peer round25RestoreWire) json.RawMessage {
	t.Helper()
	msg, err := ws.NewRequest("prompt-a", "agent.prompt", PromptRequest{Text: "held on A", PromptGeneration: 1})
	require.NoError(t, err)
	require.NoError(t, socket.WriteJSON(msg))
	var response ws.Message
	require.NoError(t, socket.ReadJSON(&response))
	require.Equal(t, ws.MessageTypeResponse, response.Type)
	return peer.request(t, sdk.AgentMethodSessionPrompt)
}

func finishRound30Load(t *testing.T, socket *websocket.Conn, peer round25RestoreWire, id json.RawMessage) string {
	t.Helper()
	peer.reply(t, id, sdk.LoadSessionResponse{})
	var msg ws.Message
	require.NoError(t, socket.ReadJSON(&msg))
	require.Equal(t, ws.MessageTypeResponse, msg.Type)
	var result LoadSessionResponse
	require.NoError(t, msg.ParsePayload(&result))
	require.NotEmpty(t, result.AttachmentAttemptID)
	return result.AttachmentAttemptID
}

func readRound30ForeignLoad(t *testing.T, peer round25RestoreWire) (json.RawMessage, string) {
	t.Helper()
	req := <-peer.pending
	require.Equal(t, sdk.AgentMethodSessionLoad, req.Method)
	var load sdk.LoadSessionRequest
	require.NoError(t, json.Unmarshal(req.Params, &load))
	require.Len(t, load.McpServers, 1)
	require.NotNil(t, load.McpServers[0].Http)
	for _, header := range load.McpServers[0].Http.Headers {
		if header.Name == mcpserver.HeaderAttachmentAttempt {
			return req.ID, header.Value
		}
	}
	t.Fatal("foreign MCP setup was not qualified by its attachment attempt")
	return nil, ""
}

func initializeRound30MCP(t *testing.T, s *Server, tag string) {
	t.Helper()
	const body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"omp","version":"1"}}}`
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if tag != "" {
		r.Header.Set(mcpserver.HeaderAttachmentAttempt, tag)
	}
	response := httptest.NewRecorder()
	s.Router().ServeHTTP(response, r)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotEmpty(t, response.Header().Get("Mcp-Session-Id"))
}

func assertRound30MCPEvidence(t *testing.T, observed <-chan streams.MCPAttachmentEvidence, want ...string) {
	t.Helper()
	var ids []string
	for len(observed) > 0 {
		ids = append(ids, (<-observed).AttemptID)
	}
	assert.Equal(t, want, ids)
}

func round30WireUpdate(t *testing.T, peer round25RestoreWire, id string, update sdk.SessionUpdate) {
	t.Helper()
	require.NoError(t, peer.out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": sdk.SessionNotification{SessionId: sdk.SessionId(id), Update: update}}))
}

func round30Catalog(t *testing.T, peer round25RestoreWire, id, name string) {
	t.Helper()
	round30WireUpdate(t, peer, id, sdk.SessionUpdate{AvailableCommandsUpdate: &sdk.SessionAvailableCommandsUpdate{
		AvailableCommands: []sdk.AvailableCommand{{Name: name}},
	}})
}

func round30Drain(updates <-chan streams.AgentEvent) []streams.AgentEvent {
	var events []streams.AgentEvent
	for {
		select {
		case event, ok := <-updates:
			if !ok {
				return events
			}
			events = append(events, event)
		default:
			return events
		}
	}
}

// Drive a real WebSocket handshake and stream against the router without
// external network I/O, so synctest can quiesce the actual ACP worker.
func dialRound30AgentStream(t *testing.T, s *Server) *websocket.Conn {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	serveErr := make(chan error, 1)
	go func() {
		buf := bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))
		request, err := http.ReadRequest(buf.Reader)
		serveErr <- err
		if err == nil {
			s.Router().ServeHTTP(round30Hijacker{httptest.NewRecorder(), server, buf}, request)
		}
	}()
	dialer := websocket.Dialer{NetDialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	socket, response, err := dialer.DialContext(t.Context(), "ws://localhost/api/v1/agent/stream", nil)
	if response != nil {
		defer func() { _ = response.Body.Close() }()
	}
	require.NoError(t, err)
	require.NoError(t, <-serveErr)
	t.Cleanup(func() { _ = socket.Close() })
	return socket
}

type round30Hijacker struct {
	*httptest.ResponseRecorder
	conn net.Conn
	buf  *bufio.ReadWriter
}

func (w round30Hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.buf, nil
}
