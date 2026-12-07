package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/server/process"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview39PublicResetRefusalRestoresOutgoingAgent(t *testing.T) {
	for _, guardedOnly := range []bool{false, true} {
		name := "sealed"
		if guardedOnly {
			name = "guarded-only"
		}
		t.Run(name, func(t *testing.T) { testPublicResetRefusal(t, guardedOnly) })
	}
}

func testPublicResetRefusal(t *testing.T, guardedOnly bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var ready atomic.Bool
	var stops atomic.Int32
	var peer *review36RestartPeer
	peer = newReview36RestartPeer(t, false, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/agent/teardown":
				if guardedOnly && !ready.Load() {
					inventory := peer.process.TeardownInventory()
					inventory.RestartSubprocess = false
					_ = json.NewEncoder(w).Encode(inventory)
					return
				}
			case "/api/v1/agent/teardown/stop":
				stops.Add(1)
				if !ready.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	manager, execution, repo := startReview37RestartExecution(t, ctx, peer)
	catalog := &CachedModelState{ConfigOptionsSettled: true}
	execution.SetModelState(catalog)
	generation := peer.process.ProcessGeneration()
	if !guardedOnly {
		require.ErrorIs(t, manager.ResetAgentContext(ctx, execution.ID), ErrExecutionTeardownClosing)
		require.ErrorIs(t, execution.contextResetAdmissionError(), ErrExecutionTeardownClosing)
	}
	require.ErrorIs(t, manager.ResetAgentContext(ctx, execution.ID), ErrContextResetNotAdmitted,
		"a refusal did not reset the conversation")
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	require.False(t, hasRetainedRestart(row))
	if guardedOnly {
		require.Zero(t, stops.Load())
		require.Empty(t, peer.process.TeardownInventory().TeardownAttempts)
	} else {
		require.EqualValues(t, 1, stops.Load(), "seal continuation must not send another stop")
		require.Equal(t, types.TeardownSealed, review37ExactReceipt(t, peer).State)
	}
	require.NoError(t, execution.contextResetAdmissionError())
	require.Equal(t, crashNativeID, execution.ACPSessionID)
	require.Equal(t, catalog, manager.GetModelStateForSession(execution.SessionID))
	require.Equal(t, generation, peer.process.ProcessGeneration())
	require.Equal(t, process.StatusRunning, peer.process.Status())
	release, err := manager.acquirePromptOperation(ctx, execution)
	require.NoError(t, err)
	promptErr := peer.process.GetAdapter().Prompt(ctx, "continue after refusal", nil, 1)
	release()
	require.NoError(t, promptErr)
	require.Positive(t, waitReview36Observation(t, ctx, peer.journal, repo, false))

	ready.Store(true)
	require.NoError(t, manager.ResetAgentContext(ctx, execution.ID))
	require.Equal(t, "native-successor", execution.ACPSessionID)
	require.Zero(t, peer.legacyStops.Load())
}
