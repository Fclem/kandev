package lifecycle

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/kandev/kandev/internal/agent/mcpconfig"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview37ResetWireAdmissionPreservesOrFencesPredecessor(t *testing.T) {
	t.Run("pre-write", testReview37ResetNotSent)
	t.Run("post-write", testReview37ResetSent)
}

func testReview37ResetNotSent(t *testing.T) {
	t.Helper()
	f := newResetSetupFixture(t)
	initializeReview34ResetClient(t, f)
	f.send(t, resetMCPStart(resetNativeA, resetAttemptA))
	repo := newSessionMCPStateFake()
	f.manager.SetMCPSelectionStateRepository(repo)
	execution := f.execution
	execution.WorkspaceID = "workspace-1"
	require.NoError(t, repo.SaveMCPSelectionState(f.ctx, execution.SessionID, mcpconfig.SessionMCPSelectionState{
		AppliedRevision: 1, DesiredRevision: 1, AttachmentAttemptID: resetAttemptA,
	}))
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	entered := make(chan struct{})
	f.manager.mcpResolver = &review37CanceledResolver{review34SelectionResolver: review34SelectionResolver{repo}, entered: entered}
	generation, model := execution.startupAttemptSnapshot(), execution.GetModelState()
	done := make(chan error, 1)
	go func() { done <- f.manager.ResetAgentContext(ctx, execution.ID) }()
	select {
	case <-entered:
	case <-f.ctx.Done():
		t.Fatal("reset did not resolve MCP configuration")
	}
	saveReview34Desired(t, f, repo, 2)
	awaitReview35NoRPC(t, f, startReview34IdleApply(f), nil)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorAs(t, err, new(*agentctl.RequestNotSentError))
	case <-f.ctx.Done():
		t.Fatal("unsent reset did not return")
	}
	require.Equal(t, generation, execution.startupAttemptSnapshot())
	require.Equal(t, resetNativeA, execution.ACPSessionID)
	require.Equal(t, model, execution.GetModelState())
	require.NoError(t, execution.contextResetAdmissionError())
	f.send(t, resetMCPEvidence(resetNativeA, resetAttemptA, "predecessor", streams.MCPAttachmentEvidenceToolsListObserved))
	server, _ := f.history.CurrentServer("predecessor")
	require.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
	verifyReview35DeferredResume(t, f, repo)
}

func testReview37ResetSent(t *testing.T) {
	t.Helper()
	f := newResetSetupFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.manager.ResetAgentContext(ctx, f.execution.ID) }()
	require.Equal(t, "agent.session.reset", review34Request(t, f).Action)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorAs(t, err, new(*agentctl.SessionResetUncertainError))
	case <-f.ctx.Done():
		t.Fatal("sent reset did not return")
	}
	require.ErrorIs(t, f.execution.contextResetAdmissionError(), ErrContextResetFenced)
	require.Nil(t, f.execution.GetModelState())
	require.Equal(t, resetNativeA, f.execution.ACPSessionID)
}

type review37CanceledResolver struct {
	review34SelectionResolver
	entered chan<- struct{}
	blocked atomic.Bool
}

func (r *review37CanceledResolver) Resolve(ctx context.Context, rc mcpconfig.ResolutionContext, policy mcpconfig.Policy) (*mcpconfig.EffectiveMCPResolution, error) {
	if r.blocked.CompareAndSwap(false, true) {
		close(r.entered)
		<-ctx.Done()
	}
	return r.review34SelectionResolver.Resolve(context.WithoutCancel(ctx), rc, policy)
}
