package api

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	ws "github.com/kandev/kandev/pkg/websocket"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestRound32PublicSessionSetupPlan(t *testing.T) {
	for _, tc := range []struct{ action, method string }{
		{"agent.session.new", sdk.AgentMethodSessionNew},
		{"agent.session.reset", sdk.AgentMethodSessionNew},
		{"agent.session.load", sdk.AgentMethodSessionLoad},
		{"agent.session.load", sdk.AgentMethodSessionResume},
	} {
		t.Run(tc.action+"/"+tc.method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testPublicSessionSetupPlan(t, tc.action, tc.method) })
		})
	}
}

func testPublicSessionSetupPlan(t *testing.T, action, method string) {
	t.Helper()
	capabilities := method
	if action == "agent.session.reset" {
		capabilities = sdk.AgentMethodSessionResume
	}
	s, a, peer := newRound30PublicRestore(t, capabilities)
	socket := dialRound30AgentStream(t, s)
	if method == sdk.AgentMethodSessionNew {
		msg, err := ws.NewRequest("create-b", action, NewSessionRequest{})
		require.NoError(t, err)
		require.NoError(t, socket.WriteJSON(msg))
	} else {
		startRound30Load(t, socket, round25NativeB)
	}
	id := peer.request(t, method)
	if method == sdk.AgentMethodSessionNew {
		peer.reply(t, id, sdk.NewSessionResponse{SessionId: round25NativeB})
	} else {
		sendSetupPlan(t, peer, round25NativeB, "restored")
		peer.reply(t, id, sdk.LoadSessionResponse{})
	}
	var response ws.Message
	require.NoError(t, socket.ReadJSON(&response))
	require.Equal(t, ws.MessageTypeResponse, response.Type)
	var result NewSessionResponse
	require.NoError(t, response.ParsePayload(&result))
	require.NotEmpty(t, result.AttachmentAttemptID)
	if action == "agent.session.reset" {
		resume, err := ws.NewRequest("resume-b", "agent.session.resume", ResumeSessionRequest{SessionID: round25NativeB})
		require.NoError(t, err)
		require.NoError(t, socket.WriteJSON(resume))
		resumeID := peer.request(t, sdk.AgentMethodSessionResume)
		sendSetupPlan(t, peer, round25NativeB, "restored")
		peer.reply(t, resumeID, sdk.ResumeSessionResponse{})
		require.NoError(t, socket.ReadJSON(&response))
		require.Equal(t, ws.MessageTypeResponse, response.Type)
		var applied ResumeSessionResponse
		require.NoError(t, response.ParsePayload(&applied))
		require.NotEmpty(t, applied.AttachmentAttemptID)
		require.NotEqual(t, result.AttachmentAttemptID, applied.AttachmentAttemptID)
		require.NoError(t, socket.WriteJSON(resume))
		refusedID := peer.request(t, sdk.AgentMethodSessionResume)
		sendSetupPlan(t, peer, round25NativeB, "refused plan")
		require.NoError(t, peer.out.Encode(map[string]any{"jsonrpc": "2.0", "id": refusedID,
			"error": map[string]any{"code": -32603, "message": "resume refused"}}))
		require.NoError(t, socket.ReadJSON(&response))
		require.Equal(t, ws.MessageTypeError, response.Type)
	}

	sendSetupPlan(t, peer, round30NativeA, "retired")
	sendSetupPlan(t, peer, round25NativeB, "late setup")
	sendSetupPlan(t, peer, round25NativeB, "")
	// Use a barrier before starting a real prompt so the setup updates cannot
	// be misclassified by a newer prompt's mutable state.
	synctest.Wait()
	prompt, err := ws.NewRequest("prompt-b", "agent.prompt", PromptRequest{Text: "start B", PromptGeneration: 7})
	require.NoError(t, err)
	require.NoError(t, socket.WriteJSON(prompt))
	promptID := peer.request(t, sdk.AgentMethodSessionPrompt)
	require.NoError(t, socket.ReadJSON(&response))
	sendSetupPlan(t, peer, round25NativeB, "live prompt")
	peer.reply(t, promptID, sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn})
	synctest.Wait()

	var labels, owners []string
	var generations []uint64
	for _, event := range round30Drain(a.Updates()) {
		if event.Type != streams.EventTypePlan {
			continue
		}
		require.Equal(t, round25NativeB, event.SessionID)
		label := ""
		if len(event.PlanEntries) > 0 {
			label = event.PlanEntries[0].Description
		}
		labels = append(labels, label)
		data, err := json.Marshal(event)
		require.NoError(t, err)
		var wire struct {
			SetupOwner string `json:"omp_setup_attempt_id"`
		}
		require.NoError(t, json.Unmarshal(data, &wire))
		owners = append(owners, wire.SetupOwner)
		generations = append(generations, event.PromptGeneration)
	}
	wantLabels := []string{"late setup", "", "live prompt"}
	wantOwners := []string{result.AttachmentAttemptID, result.AttachmentAttemptID, ""}
	wantGenerations := []uint64{0, 0, 7}
	if method != sdk.AgentMethodSessionNew || action == "agent.session.reset" {
		wantLabels = append([]string{"restored"}, wantLabels...)
		wantOwners = append([]string{result.AttachmentAttemptID}, wantOwners...)
		wantGenerations = append([]uint64{0}, wantGenerations...)
	}
	assert.Equal(t, wantLabels, labels)
	assert.Equal(t, wantOwners, owners)
	assert.Equal(t, wantGenerations, generations)
}

func sendSetupPlan(t *testing.T, peer round25RestoreWire, native, text string) {
	t.Helper()
	entries := []sdk.PlanEntry{}
	if text != "" {
		entries = append(entries, sdk.PlanEntry{Content: text, Priority: sdk.PlanEntryPriorityMedium, Status: sdk.PlanEntryStatusPending})
	}
	round30WireUpdate(t, peer, native, sdk.SessionUpdate{Plan: &sdk.SessionUpdatePlan{Entries: entries}})
}
