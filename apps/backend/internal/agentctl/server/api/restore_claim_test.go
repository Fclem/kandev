package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
	ws "github.com/kandev/kandev/pkg/websocket"
)

// refusingRestoreAdapter refuses the restore claim, as an OMP adapter does
// after a prompt whose response was never observed.
type refusingRestoreAdapter struct {
	resumeErrorAdapter
	restores atomic.Int32
}

func (a *refusingRestoreAdapter) ClaimNativeRestore(context.Context, string) (context.Context, func(), error) {
	return nil, nil, errors.New("previous prompt response not observed")
}

func (a *refusingRestoreAdapter) ClaimNativeResume(ctx context.Context, sessionID string) (context.Context, func(), error) {
	return a.ClaimNativeRestore(ctx, sessionID)
}

func (a *refusingRestoreAdapter) LoadSession(context.Context, string, []types.McpServer) error {
	a.restores.Add(1)
	return nil
}

func (a *refusingRestoreAdapter) ResumeSession(context.Context, string, []types.McpServer) error {
	a.restores.Add(1)
	return nil
}

// A refused restore must leave a held MCP request intact: the claim runs
// before mcpBackendClient.Reset() and before any attachment attempt.
func TestRefusedRestoreClaimLeavesMCPRequestIntact(t *testing.T) {
	for _, handler := range []struct {
		name   string
		action string
		call   func(*Server, context.Context, *ws.Message) *ws.Message
	}{
		{name: "load", action: "agent.session.load", call: (*Server).handleWSLoadSession},
		{name: "resume", action: "agent.session.resume", call: (*Server).handleWSResumeSession},
	} {
		t.Run(handler.name, func(t *testing.T) {
			s := newTestServer(t)
			backend := mcpserver.NewChannelBackendClient(newTestLogger())
			t.Cleanup(backend.Close)
			s.mcpBackendClient = backend
			agent := &refusingRestoreAdapter{}
			s.procMgr.SetAdapterForTest(agent)

			held := make(chan error, 1)
			go func() { held <- backend.RequestPayload(context.Background(), "mcp.tools.call", nil, nil) }()
			<-backend.GetRequestChannel()

			msg, err := ws.NewRequest("req-restore", handler.action, map[string]any{"session_id": "native-1"})
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp := handler.call(s, context.Background(), msg)
			if resp.Type != ws.MessageTypeError {
				t.Fatalf("response type = %q, want error", resp.Type)
			}
			if agent.restores.Load() != 0 {
				t.Fatal("the refused restore still reached the adapter")
			}
			select {
			case err := <-held:
				t.Fatalf("held MCP request ended after a refused restore: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}
