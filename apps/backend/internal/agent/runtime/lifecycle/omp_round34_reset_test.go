package lifecycle

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/mcpconfig"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	ws "github.com/kandev/kandev/pkg/websocket"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview34IdleApplyInsideResetFinalDrain(t *testing.T) {
	f := newResetSetupFixture(t)
	repo := newSessionMCPStateFake()
	f.manager.SetMCPSelectionStateRepository(repo)
	f.execution.WorkspaceID = "workspace-1"
	f.manager.mcpResolver = review34SelectionResolver{repo}
	sessionID := f.execution.SessionID
	require.NoError(t, repo.SaveMCPSelectionState(f.ctx, sessionID, mcpconfig.SessionMCPSelectionState{
		DesiredRevision: 1, AppliedRevision: 1, AttachmentAttemptID: resetAttemptA,
	}))
	initializeReview34ResetClient(t, f)

	const first, second = "reconfigured-first", "reconfigured-second"
	previous := resetAttemptB
	var appliedInsideDrain bool
	f.atPreamble = func() {
		saveReview34Desired(t, f, repo, 2)
		done := startReview34IdleApply(f)
		// The synchronous reset publication does not complete until this callback
		// returns. Service any incorrectly admitted provider RPC so RED can
		// observe the durable/stream divergence, rather than a timeout.
		select {
		case rpc := <-f.request:
			appliedInsideDrain = true
			replyReview34Reconfigure(t, f, rpc, first, previous, "revision-2")
			previous = first
			require.NoError(t, <-done)
		case err := <-done:
			require.NoError(t, err)
		case <-f.ctx.Done():
			t.Error("idle apply neither deferred nor reached the provider")
			return
		}
		saveReview34Desired(t, f, repo, 3)
	}
	f.reset(t, nil, []map[string]any{resetMCPStart(resetNativeB, resetAttemptB)})
	assert.False(t, appliedInsideDrain, "idle apply entered the provider during final reset publication")

	next := first
	if appliedInsideDrain {
		next = second
	}
	replyReview34Reconfigure(t, f, review34Request(t, f), next, previous, "revision-3")
	require.Eventually(t, func() bool {
		state, _ := repo.GetMCPSelectionState(f.ctx, sessionID)
		return state.AppliedRevision == 3 && state.AttachmentAttemptID == next && state.FailureCode == ""
	}, time.Second, time.Millisecond, "reset handoff must apply the newest desired revision")
	assert.Equal(t, next, f.history.Current.AttemptID, "accepted and observed attempts diverged")
	f.send(t, resetMCPEvidence(resetNativeB, next, "kandev", streams.MCPAttachmentEvidenceToolsListObserved))
	server, _ := f.history.CurrentServer("kandev")
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	if appliedInsideDrain {
		return
	}

	saveReview34Desired(t, f, repo, 4)
	done := startReview34IdleApply(f)
	replyReview34Reconfigure(t, f, review34Request(t, f), second, first, "revision-4")
	require.NoError(t, <-done)
	state, err := repo.GetMCPSelectionState(f.ctx, sessionID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), state.AppliedRevision)
	assert.Equal(t, state.AttachmentAttemptID, f.history.Current.AttemptID)
	assert.Equal(t, []string{resetAttemptB, first, second}, f.preambles)
}

type review34SelectionResolver struct{ repo *sessionMCPStateFake }

func (r review34SelectionResolver) Resolve(ctx context.Context, rc mcpconfig.ResolutionContext, _ mcpconfig.Policy) (*mcpconfig.EffectiveMCPResolution, error) {
	state, err := r.repo.GetMCPSelectionState(ctx, rc.SessionID)
	if err != nil {
		return nil, err
	}
	return &mcpconfig.EffectiveMCPResolution{
		DesiredRevision: state.DesiredRevision,
		Servers: []mcpconfig.ResolvedServer{{
			Name: fmt.Sprintf("revision-%d", state.DesiredRevision), Type: mcpconfig.ServerTypeHTTP, URL: "http://localhost/mcp",
		}},
	}, nil
}

func initializeReview34ResetClient(t *testing.T, f *resetSetupFixture) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := f.client.Initialize(f.ctx, "kandev-test", "1")
		done <- err
	}()
	rpc := review34Request(t, f)
	require.Equal(t, "agent.initialize", rpc.Action)
	response, err := ws.NewResponse(rpc.ID, rpc.Action, map[string]any{
		"success": true, "agent_info": map[string]any{"supports_session_resume": true},
	})
	require.NoError(t, err)
	require.NoError(t, f.write(response))
	require.NoError(t, <-done)
}

func startReview34IdleApply(f *resetSetupFixture) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f.manager.applyPendingSessionMCP(f.ctx, f.execution.SessionID) }()
	return done
}

func saveReview34Desired(t *testing.T, f *resetSetupFixture, repo *sessionMCPStateFake, revision int64) {
	t.Helper()
	state, err := repo.GetMCPSelectionState(f.ctx, f.execution.SessionID)
	require.NoError(t, err)
	state.DesiredRevision = revision
	state.ApplyState = mcpconfig.SessionMCPApplyStatePendingIdle
	require.NoError(t, repo.SaveMCPSelectionState(f.ctx, f.execution.SessionID, state))
}

func review34Request(t *testing.T, f *resetSetupFixture) ws.Message {
	t.Helper()
	select {
	case msg := <-f.request:
		return msg
	case <-f.ctx.Done():
		t.Fatal("runtime WebSocket request did not arrive")
		return ws.Message{}
	}
}

func replyReview34Reconfigure(t *testing.T, f *resetSetupFixture, rpc ws.Message, attempt, previous, serverName string) {
	t.Helper()
	require.Equal(t, "agent.session.resume", rpc.Action)
	var input struct {
		SessionID  string            `json:"session_id"`
		McpServers []types.McpServer `json:"mcp_servers"`
	}
	require.NoError(t, rpc.ParsePayload(&input))
	require.Equal(t, resetNativeB, input.SessionID)
	require.Len(t, input.McpServers, 1)
	assert.Equal(t, serverName, input.McpServers[0].Name)
	start := resetMCPStart(resetNativeB, attempt)
	start["omp_previous_mcp_attachment_attempt_id"] = previous
	f.send(t, start, resetMCPEvidence(resetNativeB, attempt, "kandev", streams.MCPAttachmentEvidenceInitializeObserved))
	response, err := ws.NewResponse(rpc.ID, rpc.Action, agentctl.NewSessionResponse{
		Success: true, SessionID: resetNativeB, AttachmentAttemptID: attempt,
	})
	require.NoError(t, err)
	require.NoError(t, f.write(response))
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview34AcceptedSetupSaturation(t *testing.T) {
	t.Run("before-reply", func(t *testing.T) { testReview34AcceptedSetup(t, true) })
	t.Run("final-drain", func(t *testing.T) { testReview34AcceptedSetup(t, false) })
}

func testReview34AcceptedSetup(t *testing.T, beforeReply bool) {
	t.Helper()
	f := newResetSetupFixture(t)
	f.send(t, resetMCPStart(resetNativeA, resetAttemptA))
	frames := review34ResolutionPrefix()
	frames = append(frames, resetPlan(resetNativeB, resetAttemptB, "superseded"),
		review34Commands(resetNativeB, resetAttemptB, "superseded"),
		resetMCPEvidence(resetNativeB, resetAttemptB, "accepted-stdio", streams.MCPAttachmentEvidenceSessionAccepted),
		resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceInitializeObserved),
		resetPlan(resetNativeB, resetAttemptB, "accepted"), review34Commands(resetNativeB, resetAttemptB, "accepted"),
		resetPlan(resetNativeB, "refused", "not selected"), review34Commands("wrong-handle", resetAttemptB, "not selected"),
		resetMCPEvidence(resetNativeB, "refused", "wrong-server", streams.MCPAttachmentEvidenceToolsListObserved))
	if beforeReply {
		f.reset(t, frames, nil)
	} else {
		f.atPreamble = func() {
			f.send(t, resetMCPEvidence(resetNativeB, resetAttemptB, "kandev", streams.MCPAttachmentEvidenceToolsListObserved),
				resetPlan(resetNativeB, resetAttemptB, ""), review34Commands(resetNativeB, resetAttemptB, ""),
				resetPlan(resetNativeA, resetAttemptA, "predecessor"), review34Commands(resetNativeB, "refused", "not selected"))
		}
		f.reset(t, nil, frames)
	}
	assert.Equal(t, []string{resetAttemptA, resetAttemptB}, f.preambles)
	wantOrder := []string{resetAttemptA, resetAttemptB, "initialize_observed", "plan", "commands"}
	wantPlans := [][]streams.PlanEntry{{{Description: "accepted"}}}
	wantCommands := [][]streams.AvailableCommand{{{Name: "accepted"}}}
	wantStatus := streams.MCPAttachmentStatusConnected
	if !beforeReply {
		wantOrder = append(wantOrder, "tools_list_observed", "plan", "commands")
		wantPlans = append(wantPlans, nil)
		wantCommands = append(wantCommands, nil)
		wantStatus = streams.MCPAttachmentStatusActive
	}
	assert.Equal(t, wantOrder, f.setupOrder)
	assert.Equal(t, wantPlans, f.plans)
	assert.Equal(t, wantCommands, f.commands)
	assert.Equal(t, wantCommands[len(wantCommands)-1], f.execution.GetAvailableCommands())
	server, _ := f.history.CurrentServer("kandev")
	assert.Equal(t, wantStatus, server.Status)
	delivered, _ := f.history.CurrentServer("accepted-stdio")
	assert.Equal(t, streams.MCPAttachmentStatusDelivered, delivered.Status, "resolution exclusions must not hide provider acceptance")
	_, wrong := f.history.CurrentServer("wrong-server")
	assert.False(t, wrong)
	assert.Zero(t, f.running)
}

func review34ResolutionPrefix() []map[string]any {
	entries := make([]streams.MCPResolutionEntry, 1024)
	for i := range entries {
		entries[i] = streams.MCPResolutionEntry{RuntimeName: fmt.Sprintf("excluded-%04d", i), ReasonCode: "session_excluded"}
	}
	frames := []map[string]any{resetMCPStart(resetNativeB, resetAttemptB)}
	for _, evidence := range streams.MCPResolutionEvidence(resetAttemptB, entries, time.Now()) {
		frames = append(frames, map[string]any{"type": streams.EventTypeMCPAttachment, "session_id": resetNativeB,
			"omp_setup_attempt_id": resetAttemptB, "mcp_attachment": evidence})
	}
	return frames
}

func review34Commands(native, owner, name string) map[string]any {
	var commands []streams.AvailableCommand
	if name != "" {
		commands = []streams.AvailableCommand{{Name: name}}
	}
	return map[string]any{"type": streams.EventTypeAvailableCommands, "session_id": native,
		"omp_setup_attempt_id": owner, "available_commands": commands}
}
