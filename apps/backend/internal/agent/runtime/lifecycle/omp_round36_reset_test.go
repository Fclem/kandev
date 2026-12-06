package lifecycle

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agent/mcpconfig"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview36CancelAfterExclusiveBeforeProviderDispatch(t *testing.T) {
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
	f.manager.mcpResolver = &review36BlockingResolver{review34SelectionResolver: review34SelectionResolver{repo}, entered: entered}
	generation := execution.startupAttemptSnapshot()
	model := execution.GetModelState()
	done := make(chan error, 1)
	go func() { done <- f.manager.ResetAgentContext(ctx, execution.ID) }()
	select {
	case <-entered:
	case <-f.ctx.Done():
		t.Fatal("reset did not reach MCP resolution")
	}

	saveReview34Desired(t, f, repo, 2)
	awaitReview35NoRPC(t, f, startReview34IdleApply(f), nil)
	f.send(t, resetMCPEvidence(resetNativeA, resetAttemptA, "predecessor", streams.MCPAttachmentEvidenceToolsListObserved))
	server, _ := f.history.CurrentServer("predecessor")
	assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status, "pre-dispatch resolution hid outgoing evidence")

	cancel()
	awaitReview35NoRPC(t, f, done, context.Canceled)
	assert.Equal(t, generation, execution.startupAttemptSnapshot(), "local cancellation entered process restart")
	assert.Equal(t, resetNativeA, execution.ACPSessionID)
	assert.Equal(t, model, execution.GetModelState())
	require.NoError(t, execution.contextResetAdmissionError())
	f.send(t, resetMCPEvidence(resetNativeA, resetAttemptA, "still-reading", streams.MCPAttachmentEvidenceInitializeObserved))
	_, live := f.history.CurrentServer("still-reading")
	require.True(t, live, "outgoing reader or binding was lost")
	verifyReview35DeferredResume(t, f, repo)
}

type review36BlockingResolver struct {
	review34SelectionResolver
	entered chan<- struct{}
	blocked atomic.Bool
}

func (r *review36BlockingResolver) Resolve(ctx context.Context, rc mcpconfig.ResolutionContext, policy mcpconfig.Policy) (*mcpconfig.EffectiveMCPResolution, error) {
	if r.blocked.CompareAndSwap(false, true) {
		close(r.entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.review34SelectionResolver.Resolve(ctx, rc, policy)
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview36ResetConnectionPressure(t *testing.T) {
	for _, beforeReply := range []bool{true, false} {
		for _, closeWinner := range []bool{false, true} {
			t.Run(fmt.Sprintf("before-reply=%t/close=%t", beforeReply, closeWinner), func(t *testing.T) {
				testReview36ResetPressure(t, beforeReply, closeWinner)
			})
		}
	}
}

func testReview36ResetPressure(t *testing.T, beforeReply, closeWinner bool) {
	t.Helper()
	f := newResetSetupFixture(t)
	const left, right = "left", "right"
	init := func(id string) map[string]any {
		return review35Connection(streams.MCPAttachmentEvidenceInitializeObserved, id, time.Time{})
	}
	closeConnection := func(id string, at time.Time) map[string]any {
		return review35Connection(streams.MCPAttachmentEvidenceConnectionClosed, id, at)
	}
	closedAt := time.Unix(100, 0).UTC()
	frames := make([]map[string]any, 0, 256)
	for i := range 40 {
		id := fmt.Sprintf("obsolete-%d", i)
		frames = append(frames, init(id), review35Connection(streams.MCPAttachmentEvidenceSessionAccepted, id, time.Time{}),
			review35Catalog(id, "obsolete"), closeConnection(id, closedAt))
	}
	frames = append(frames, init(left), init(right))
	for range 80 {
		frames = append(frames, review35Catalog(left, "ordinary-left"), review35Catalog(right, "ordinary-right"))
	}
	frames = append(frames, review35Catalog(left, "winning-tool"), closeConnection(right, closedAt.Add(time.Second)))
	stale := review35Catalog(right, "late-after-close")
	stale["omp_setup_attempt_id"] = "refused-attempt"
	wrong := stale["mcp_attachment"].(streams.MCPAttachmentEvidence)
	wrong.AttemptID = "refused-attempt"
	stale["mcp_attachment"] = wrong
	frames = append(frames, stale)
	if closeWinner {
		closedAt = closedAt.Add(2 * time.Second)
		frames = append(frames, closeConnection(left, closedAt), review35Catalog(left, "late-after-close"))
	}
	review35ResetWithEvidence(t, f, beforeReply, resetMCPStart(resetNativeB, resetAttemptB), frames)
	require.Equal(t, resetAttemptB, f.history.Current.AttemptID)
	server, exists := f.history.CurrentServer("kandev")
	require.True(t, exists)
	assert.Equal(t, left, server.ConnectionID)
	assert.Equal(t, &closedAt, server.DisconnectedAt)
	if closeWinner {
		assert.Equal(t, streams.MCPAttachmentStatusConnected, server.Status)
	} else {
		assert.Equal(t, streams.MCPAttachmentStatusActive, server.Status)
		assert.Equal(t, []streams.MCPToolSummary{{Name: "winning-tool"}}, server.Tools)
	}
}
