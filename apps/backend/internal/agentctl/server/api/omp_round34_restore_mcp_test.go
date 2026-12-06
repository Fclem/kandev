package api

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	mcpserver "github.com/kandev/kandev/internal/mcp/server"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview34RefusedResumeEvidenceDoesNotEnterAcceptedFallback(t *testing.T) {
	t.Run("only-refused-resume-initialized", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { testReview34RestoreMCP(t, false) })
	})
	t.Run("winning-load-initialized", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { testReview34RestoreMCP(t, true) })
	})
}

func testReview34RestoreMCP(t *testing.T, winningInit bool) {
	t.Helper()
	s, a, peer := newRound30PublicRestore(t, sdk.AgentMethodSessionResume)
	socket := dialRound30AgentStream(t, s)
	observed := make(chan streams.MCPAttachmentEvidence, 16)
	s.mcpServer.SetAttachmentReporter(func(e streams.MCPAttachmentEvidence) {
		if e.Kind == streams.MCPAttachmentEvidenceInitializeObserved {
			observed <- e
		}
	})
	startRound30Load(t, socket, round30NativeA)
	resumeID, resumeTag := readReview34Resume(t, peer)
	initializeRound30MCP(t, s, resumeTag)
	assert.Empty(t, observed, "the speculative resume must not publish immediately")
	round33PeerRefuse(t, peer, resumeID, -32601, "resume not implemented")
	loadID, loadTag := readRound30ForeignLoad(t, peer)
	assert.NotEqual(t, resumeTag, loadTag, "fallback must use a distinct wire tag")
	initializeRound30MCP(t, s, resumeTag) // Refused while the fallback is still speculative.
	assert.Empty(t, observed)
	if winningInit {
		initializeRound30MCP(t, s, loadTag)
	}
	sendSetupPlan(t, peer, round30NativeA, "winning replay plan")
	round30Catalog(t, peer, round30NativeA, "winning-command")
	winner := finishRound30Load(t, socket, peer, loadID)
	assert.Equal(t, loadTag, winner)
	if winningInit {
		assertRound30MCPEvidence(t, observed, winner)
	} else {
		assertRound30MCPEvidence(t, observed)
	}
	assertReview34ReplaySetup(t, round30Drain(a.Updates()), winner)

	initializeRound30MCP(t, s, resumeTag)
	assertRound30MCPEvidence(t, observed)
	initializeRound30MCP(t, s, winner)
	assertRound30MCPEvidence(t, observed, winner)
}

func readReview34Resume(t *testing.T, peer round25RestoreWire) (json.RawMessage, string) {
	t.Helper()
	req := <-peer.pending
	require.Equal(t, sdk.AgentMethodSessionResume, req.Method)
	var input sdk.ResumeSessionRequest
	require.NoError(t, json.Unmarshal(req.Params, &input))
	require.Len(t, input.McpServers, 1)
	require.NotNil(t, input.McpServers[0].Http)
	for _, header := range input.McpServers[0].Http.Headers {
		if header.Name == mcpserver.HeaderAttachmentAttempt {
			return req.ID, header.Value
		}
	}
	t.Fatal("resume had no MCP attachment tag")
	return nil, ""
}

func assertReview34ReplaySetup(t *testing.T, events []streams.AgentEvent, winner string) {
	t.Helper()
	var plans, commands []string
	for _, event := range events {
		if event.Type != streams.EventTypePlan && event.Type != streams.EventTypeAvailableCommands {
			continue
		}
		assert.Equal(t, winner, event.OMPSetupAttemptID)
		for _, entry := range event.PlanEntries {
			plans = append(plans, entry.Description)
		}
		for _, command := range event.AvailableCommands {
			commands = append(commands, command.Name)
		}
	}
	assert.Equal(t, []string{"winning replay plan"}, plans)
	assert.Equal(t, []string{"winning-command"}, commands)
}
