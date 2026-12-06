package acp

import (
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.3, AC-AGENTS-BACKGROUND-WORK-012.6
func TestReviewRound25MalformedLoadReplyDoesNotQualifyReplay(t *testing.T) {
	for _, tc := range []struct {
		name      string
		badKey    string
		badReply  any
		goodReply any
		goodKey   string
	}{
		{name: "typed-invalid-result", badKey: "result", badReply: map[string]any{"models": false}},
		{name: "incomplete-error", badKey: "error", badReply: map[string]any{"code": -32603}},
		{name: "duplicate-typed-result", badKey: "result", badReply: map[string]any{"models": false},
			goodKey: "result", goodReply: sdk.LoadSessionResponse{LegacyModels: &sdk.LegacyModels{CurrentModelId: "model"}}},
		{name: "duplicate-valid-error", badKey: "error", badReply: map[string]any{"code": -32603},
			goodKey: "error", goodReply: &sdk.RequestError{Code: -32603, Message: "load did not finish"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, wire := newOMPPromptWire(t)
				a.capabilities.LoadSession = true
				first := startRound24Restore(t.Context(), a, "native-1")
				firstID := wire.read(t, sdk.AgentMethodSessionLoad)
				require.NoError(t, wire.out.Encode(map[string]any{"jsonrpc": "2.0", "id": firstID, tc.badKey: tc.badReply}))
				require.Error(t, awaitOMPWireResult(t, first))

				second := startRound24Restore(t.Context(), a, "native-1")
				secondID := wire.read(t, sdk.AgentMethodSessionLoad)
				sendRound24ReplayUI(t, wire, "native-1", "ambiguous")
				sendRound23Text(t, wire, "history")
				wire.launch(t, "replayed-bash")
				if tc.goodReply != nil {
					// The SDK consumed the invalid first response. A
					// duplicate cannot make the second installer unique.
					require.NoError(t, wire.out.Encode(map[string]any{"jsonrpc": "2.0", "id": firstID, tc.goodKey: tc.goodReply}))
					sendRound24ReplayUI(t, wire, "native-1", "still-ambiguous")
				}
				wire.replyResult(t, secondID, sdk.LoadSessionResponse{})
				require.NoError(t, awaitOMPWireResult(t, second))
				events := drainEvents(a)
				assertRound24ReplayUI(t, events, false)
				for _, event := range events {
					require.NotEqual(t, streams.EventTypeMessageChunk, event.Type)
					require.NotEqual(t, "replayed-bash", event.ToolCallID)
				}
				require.Empty(t, a.InspectionOffers())
				prompt := startOMPPrompt(a, 1)
				synctest.Wait()
				select {
				case req := <-wire.in:
					wire.reply(t, req.ID)
					t.Error("unqualified replay let a live prompt reach the peer")
				default:
				}
				require.ErrorIs(t, awaitOMPWireResult(t, prompt), errOMPLoadReplayPending)
			})
		})
	}
}
