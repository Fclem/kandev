package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agent/mcpconfig"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	ws "github.com/kandev/kandev/pkg/websocket"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview35QueuedResetClosesNewModeAdmission(t *testing.T) {
	f := newResetSetupFixture(t)
	initializeReview34ResetClient(t, f)
	f.send(t, resetMCPStart(resetNativeA, resetAttemptA))
	repo := newSessionMCPStateFake()
	f.manager.SetMCPSelectionStateRepository(repo)
	f.manager.mcpResolver = review34SelectionResolver{repo}
	f.execution.WorkspaceID = "workspace-1"
	require.NoError(t, repo.SaveMCPSelectionState(f.ctx, f.execution.SessionID, mcpconfig.SessionMCPSelectionState{
		DesiredRevision: 2, AppliedRevision: 1, AttachmentAttemptID: resetAttemptA,
		ApplyState: mcpconfig.SessionMCPApplyStatePendingIdle,
	}))

	release, err := f.execution.acquireContextResetOperation(f.ctx)
	require.NoError(t, err)
	t.Cleanup(release)
	resetQueued := make(chan struct{})
	f.manager.SetSessionDeletionAdmission(func(context.Context, string, string, bool) error {
		close(resetQueued)
		return nil
	})
	ctx, cancel := context.WithCancel(f.ctx)
	t.Cleanup(cancel)
	resetDone := make(chan error, 1)
	go func() { resetDone <- f.manager.ResetAgentContext(ctx, f.execution.ID) }()
	select {
	case <-resetQueued:
	case <-f.ctx.Done():
		t.Fatal("reset did not reach admission with the old lease held")
	}

	modeDone := make(chan error, 1)
	go func() {
		_, modeErr := f.manager.SetSessionModeWithResult(f.ctx, f.execution.ID, "plan")
		modeDone <- modeErr
	}()
	awaitReview35NoRPC(t, f, modeDone, errContextResetInProgress)
	require.ErrorIs(t, f.manager.ResetAgentContext(f.ctx, f.execution.ID), errContextResetInProgress,
		"overlapping reset must not clear the first reset's intent")
	awaitReview35NoRPC(t, f, startReview34IdleApply(f), nil)
	pending, err := repo.GetMCPSelectionState(f.ctx, f.execution.SessionID)
	require.NoError(t, err)
	require.Equal(t, mcpconfig.SessionMCPApplyStatePendingIdle, pending.ApplyState)
	require.Equal(t, resetAttemptA, pending.AttachmentAttemptID)
	f.send(t, resetMCPEvidence(resetNativeA, resetAttemptA, "old-reader", streams.MCPAttachmentEvidenceInitializeObserved))
	server, exists := f.history.CurrentServer("old-reader")
	require.True(t, exists, "queued reset hid evidence from an admitted operation")
	require.Equal(t, streams.MCPAttachmentStatusConnected, server.Status)

	cancel()
	require.ErrorIs(t, <-resetDone, context.Canceled)
	verifyReview35DeferredResume(t, f, repo)
}

func awaitReview35NoRPC(t *testing.T, f *resetSetupFixture, done <-chan error, want error) {
	t.Helper()
	select {
	case req := <-f.request:
		t.Fatalf("provider RPC %q entered during queued reset", req.Action)
	case err := <-done:
		require.ErrorIs(t, err, want)
	case <-f.ctx.Done():
		t.Fatal("provider operation did not refuse or defer during queued reset")
	}
}

func verifyReview35DeferredResume(t *testing.T, f *resetSetupFixture, repo *sessionMCPStateFake) {
	t.Helper()
	rpc := review34Request(t, f)
	require.Equal(t, "agent.session.resume", rpc.Action)
	var input struct {
		SessionID string            `json:"session_id"`
		Servers   []types.McpServer `json:"mcp_servers"`
	}
	require.NoError(t, rpc.ParsePayload(&input))
	require.Equal(t, resetNativeA, input.SessionID, "cancelled reset must hand back the unchanged native session")
	require.Len(t, input.Servers, 1)
	require.Equal(t, "revision-2", input.Servers[0].Name)
	const resumed = "attempt-A-reconfigured"
	response, err := ws.NewResponse(rpc.ID, rpc.Action, agentctl.NewSessionResponse{
		Success: true, SessionID: resetNativeA, AttachmentAttemptID: resumed,
	})
	require.NoError(t, err)
	require.NoError(t, f.write(response))
	require.Eventually(t, func() bool {
		state, _ := repo.GetMCPSelectionState(f.ctx, f.execution.SessionID)
		return state.AppliedRevision == 2 && state.AttachmentAttemptID == resumed
	}, time.Second, time.Millisecond, "cancelled reset did not hand off the deferred selection")
}
