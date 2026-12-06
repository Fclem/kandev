package api

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/server/config"
	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	"github.com/kandev/kandev/pkg/agent"
	ws "github.com/kandev/kandev/pkg/websocket"
)

const round33PeerEnv = "KANDEV_TEST_OMP_ROUND33_PEER"

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound33PublicSameHandleMCPReconfiguration(t *testing.T) {
	s, backend, stream := newRound33MCPStream(t)
	stream.request(t, "agent.initialize", InitializeRequest{}, ws.MessageTypeResponse)
	initial := stream.request(t, "agent.session.new", NewSessionRequest{}, ws.MessageTypeResponse)
	var created NewSessionResponse
	require.NoError(t, initial.ParsePayload(&created))
	initializeRound30MCP(t, s, created.AttachmentAttemptID)
	require.Equal(t, created.AttachmentAttemptID, stream.initialized(t).AttemptID)
	oldEvidence := <-stream.observed
	require.Equal(t, created.AttachmentAttemptID, stream.history.Current.AttemptID)
	require.Equal(t, created.AttachmentAttemptID, oldEvidence.AttemptID)
	require.True(t, oldEvidence.NativeBindingScoped)

	for _, action := range []string{"agent.session.resume", "agent.session.load"} {
		t.Run(action, func(t *testing.T) {
			assertRound33Refusal(t, stream, s, backend, action, created)
		})
	}

	resumed := assertRound33Apply(t, stream, s, "agent.session.resume", created, created.AttachmentAttemptID, oldEvidence)
	loaded := assertRound33Apply(t, stream, s, "agent.session.load", created, resumed, oldEvidence)
	assert.Equal(t, []string{created.AttachmentAttemptID, resumed, loaded}, stream.preambles)
	assert.Equal(t, []string{"", created.AttachmentAttemptID, resumed}, stream.predecessors)
	assert.Equal(t, []string{created.AttachmentAttemptID, created.AttachmentAttemptID}, stream.planOwners)
	assert.Equal(t, []string{created.AttachmentAttemptID, created.AttachmentAttemptID}, stream.catalogOwners)
}

func assertRound33Apply(t *testing.T, stream *round33MCPStream, s *Server, action string, created NewSessionResponse,
	previous string, oldEvidence streams.MCPAttachmentEvidence,
) string {
	t.Helper()
	response := stream.request(t, action, LoadSessionRequest{SessionID: created.SessionID}, ws.MessageTypeResponse)
	var applied NewSessionResponse
	require.NoError(t, response.ParsePayload(&applied))
	require.NotEmpty(t, applied.AttachmentAttemptID)
	require.NotEqual(t, previous, applied.AttachmentAttemptID)
	s.procMgr.PublishMCPAttachment(oldEvidence) // The observer retained an immutable, retired attempt.
	initializeRound30MCP(t, s, previous)
	initializeRound30MCP(t, s, applied.AttachmentAttemptID)
	assert.Equal(t, applied.AttachmentAttemptID, stream.initialized(t).AttemptID)
	assert.Equal(t, applied.AttachmentAttemptID, stream.history.Current.AttemptID)
	assert.Equal(t, created.SessionID, stream.history.Current.ACPSessionID)
	return applied.AttachmentAttemptID
}

func assertRound33Refusal(t *testing.T, stream *round33MCPStream, s *Server, backend *mcpserver.ChannelBackendClient,
	action string, created NewSessionResponse,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- backend.RequestPayload(ctx, "mcp.tools.call", nil, nil) }()
	held := stream.readUntil(t, func(msg ws.Message, _ streams.AgentEvent) bool { return msg.Action == "mcp.tools.call" })
	stream.request(t, action, LoadSessionRequest{SessionID: created.SessionID}, ws.MessageTypeError)
	initializeRound30MCP(t, s, "")
	assert.Equal(t, created.AttachmentAttemptID, stream.initialized(t).AttemptID)
	assert.Equal(t, created.AttachmentAttemptID, stream.history.Current.AttemptID)
	assert.Equal(t, []string{created.AttachmentAttemptID}, stream.preambles)
	assert.Empty(t, stream.planOwners, "failed restore must not publish its Plan")
	assert.Empty(t, stream.catalogOwners, "failed restore must not publish its commands")
	answer, err := ws.NewResponse(held.ID, held.Action, nil)
	require.NoError(t, err)
	require.NoError(t, stream.socket.WriteJSON(answer))
	assert.NoError(t, <-done, "the already-sent MCP request must receive its real reply")
}

type round33MCPStream struct {
	socket        *websocket.Conn
	observed      <-chan streams.MCPAttachmentEvidence
	history       streams.MCPAttachmentHistory
	preambles     []string
	predecessors  []string
	planOwners    []string
	catalogOwners []string
}

func (s *round33MCPStream) request(t *testing.T, action string, payload any, want ws.MessageType) ws.Message {
	t.Helper()
	msg, err := ws.NewRequest(action, action, payload)
	require.NoError(t, err)
	require.NoError(t, s.socket.WriteJSON(msg))
	response := s.readUntil(t, func(reply ws.Message, _ streams.AgentEvent) bool { return reply.ID == msg.ID })
	require.Equal(t, want, response.Type, "%s", response.Payload)
	return response
}

func (s *round33MCPStream) initialized(t *testing.T) streams.MCPAttachmentEvidence {
	t.Helper()
	var observed streams.MCPAttachmentEvidence
	s.readUntil(t, func(_ ws.Message, event streams.AgentEvent) bool {
		if event.MCPAttachment == nil || event.MCPAttachment.Kind != streams.MCPAttachmentEvidenceInitializeObserved {
			return false
		}
		observed = *event.MCPAttachment
		return true
	})
	return observed
}

func (s *round33MCPStream) readUntil(t *testing.T, stop func(ws.Message, streams.AgentEvent) bool) ws.Message {
	t.Helper()
	require.NoError(t, s.socket.SetReadDeadline(time.Now().Add(5*time.Second)))
	for {
		_, data, err := s.socket.ReadMessage()
		require.NoError(t, err)
		var msg ws.Message
		var event streams.AgentEvent
		require.NoError(t, json.Unmarshal(data, &msg))
		if msg.ID == "" {
			require.NoError(t, json.Unmarshal(data, &event))
			if event.MCPAttachmentAttempt != nil {
				s.history.StartAttempt(*event.MCPAttachmentAttempt)
				s.preambles = append(s.preambles, event.MCPAttachmentAttempt.AttemptID)
				s.predecessors = append(s.predecessors, event.OMPPreviousMCPAttachmentAttemptID)
			}
			if event.MCPAttachment != nil {
				s.history.Apply(*event.MCPAttachment)
			}
			if event.Type == streams.EventTypePlan {
				s.planOwners = append(s.planOwners, event.OMPSetupAttemptID)
			}
			if event.Type == streams.EventTypeAvailableCommands {
				s.catalogOwners = append(s.catalogOwners, event.OMPSetupAttemptID)
			}
		}
		if stop(msg, event) {
			return msg
		}
	}
}

func newRound33MCPStream(t *testing.T) (*Server, *mcpserver.ChannelBackendClient, *round33MCPStream) {
	t.Helper()
	log := newTestLogger()
	cfg := &config.InstanceConfig{
		WorkDir: t.TempDir(), Protocol: agent.ProtocolACP, AgentType: ompPromptAgentID, AgentBackgroundWorkEnabled: true,
		SessionID: "test-session", TaskID: "test-task", InstanceID: "test-execution",
		AgentEnv: append(os.Environ(), round33PeerEnv+"=1"),
	}
	manager := process.NewManager(cfg, log)
	backend := mcpserver.NewChannelBackendClient(log)
	t.Cleanup(backend.Close)
	mcp := mcpserver.New(backend, cfg.SessionID, cfg.TaskID, 0, log, "", false, mcpserver.ModeTask)
	t.Cleanup(func() { require.NoError(t, mcp.Close(context.Background())) })
	observed := make(chan streams.MCPAttachmentEvidence, 8)
	mcp.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) {
		if e.Kind == streams.MCPAttachmentEvidenceInitializeObserved {
			observed <- e
		}
		manager.PublishMCPAttachment(e)
	})
	s := NewServer(cfg, manager, mcp, backend, log)
	executable, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, manager.Configure("", []string{executable, "-test.run=^TestRound33MCPProcessPeer$"}, true, nil, "", nil, false))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, manager.StopForTeardown(ctx))
	})
	require.NoError(t, manager.Start(t.Context()))
	return s, backend, &round33MCPStream{socket: dialRound30AgentStream(t, s), observed: observed}
}

func TestRound33MCPProcessPeer(t *testing.T) {
	if os.Getenv(round33PeerEnv) != "1" {
		return
	}
	peer := round25RestoreWire{out: json.NewEncoder(os.Stdout)}
	input := json.NewDecoder(os.Stdin)
	var resumes, loads int
	for {
		var request round25RestoreRequest
		if input.Decode(&request) != nil {
			os.Exit(0)
		}
		switch request.Method {
		case sdk.AgentMethodInitialize:
			caps := sdk.AgentCapabilities{LoadSession: true}
			caps.McpCapabilities.Http = true
			caps.SessionCapabilities.Resume = &sdk.SessionResumeCapabilities{}
			peer.reply(t, request.ID, sdk.InitializeResponse{ProtocolVersion: sdk.ProtocolVersionNumber, AgentCapabilities: caps})
		case sdk.AgentMethodSessionNew:
			peer.reply(t, request.ID, sdk.NewSessionResponse{SessionId: round30NativeA})
		case sdk.AgentMethodSessionResume:
			resumes++
			sendSetupPlan(t, peer, round30NativeA, "resume plan")
			round30Catalog(t, peer, round30NativeA, "resume-command")
			switch resumes {
			case 1:
				round33PeerRefuse(t, peer, request.ID, -32603, "resume refused")
			case 2, 4:
				round33PeerRefuse(t, peer, request.ID, -32601, "resume not implemented")
			default:
				peer.reply(t, request.ID, sdk.ResumeSessionResponse{})
			}
		case sdk.AgentMethodSessionLoad:
			loads++
			sendSetupPlan(t, peer, round30NativeA, "load plan")
			round30Catalog(t, peer, round30NativeA, "load-command")
			if loads == 1 {
				round33PeerRefuse(t, peer, request.ID, -32603, "load refused")
			} else {
				peer.reply(t, request.ID, sdk.LoadSessionResponse{})
			}
		}
	}
}

func round33PeerRefuse(t *testing.T, peer round25RestoreWire, id json.RawMessage, code int, message string) {
	t.Helper()
	require.NoError(t, peer.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message}}))
}
