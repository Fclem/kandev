package client

import (
	"context"
	"errors"
	"testing"
	"time"

	ws "github.com/kandev/kandev/pkg/websocket"
)

// A stream whose caller claim was superseded while its preflight stalled must
// neither start nor install a dial: the newer stream stays current and keeps
// serving requests.
func TestSupersededUpdatesStreamClaimCannotReplaceCurrentStream(t *testing.T) {
	server := newWSTestServer(t, func(msg ws.Message) *ws.Message {
		response, err := ws.NewResponse(msg.ID, msg.Action, map[string]bool{"ok": true})
		if err != nil {
			t.Errorf("build response: %v", err)
			return nil
		}
		return response
	})
	defer server.Close()
	client := newCloseBarrierTestClient(t, server.server.URL)
	t.Cleanup(client.Close)

	superseded := WithUpdatesStreamInstallGate(context.Background(), func() bool { return false })
	if err := client.StreamUpdates(context.Background(), func(AgentEvent) {}, nil, nil); err != nil {
		t.Fatalf("install current updates stream: %v", err)
	}
	client.mu.RLock()
	current := client.agentStreamConn
	client.mu.RUnlock()

	err := client.StreamUpdates(superseded, func(AgentEvent) {}, nil, nil)
	if !errors.Is(err, ErrUpdatesStreamSuperseded) {
		t.Fatalf("superseded stream error = %v, want ErrUpdatesStreamSuperseded", err)
	}

	gated, _, err := client.beginUpdatesStreamDial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gated.ctx = WithUpdatesStreamInstallGate(gated.ctx, func() bool { return false })
	lateConn, _, err := client.dialWebSocket(context.Background(), "/api/v1/agent/stream", nil)
	if err != nil {
		t.Fatalf("open simulated late handshake result: %v", err)
	}
	if _, err := client.completeUpdatesStreamDial(gated, lateConn); !errors.Is(err, ErrUpdatesStreamSuperseded) {
		t.Fatalf("superseded completion error = %v, want ErrUpdatesStreamSuperseded", err)
	}

	client.mu.RLock()
	stillCurrent := client.agentStreamConn == current
	client.mu.RUnlock()
	if !stillCurrent {
		t.Fatal("a superseded claim replaced the current stream")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	response, err := client.sendStreamRequest(ctx, "test.current", nil)
	if err != nil || response.Type != ws.MessageTypeResponse {
		t.Fatalf("current stream stopped serving after the superseded attempt: %v", err)
	}
}
