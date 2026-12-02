package lifecycle

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

func TestSealedRetainedStopReapsWithFreshTerminalAttempt(t *testing.T) {
	t.Run("same child", func(t *testing.T) { testSealedRetainedStop(t, false) })
	t.Run("child replaced after inventory", func(t *testing.T) { testSealedRetainedStop(t, true) })
}

func testSealedRetainedStop(t *testing.T, rotatedChild bool) {
	ctx := t.Context()
	sealed := types.TeardownRequest{AttemptID: "sealed-attempt", ProducerID: "captured-producer", ChildGeneration: 4, Intent: types.TeardownRetained}
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Retry a sealed stop"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	confirmedDeath := make(chan string, 1)
	terminal := make(chan types.TeardownRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/teardown":
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{
				GuardedDispose: true, ProducerID: sealed.ProducerID, ChildGeneration: sealed.ChildGeneration,
				TeardownAttempts: []types.TeardownResult{{TeardownRequest: sealed, State: types.TeardownSealed}},
			})
		case "/api/v1/agent/teardown/stop":
			var request types.TeardownRequest
			decodeErr := json.NewDecoder(r.Body).Decode(&request)
			row, err := repo.GetExecutorRunningBySessionID(r.Context(), "session")
			stored, loadErr := loadExecutionTeardown(row)
			if decodeErr != nil || err != nil || loadErr != nil || stored == nil || stored.Request != request ||
				request.ProducerID != sealed.ProducerID || request.AttemptID == sealed.AttemptID ||
				request.ChildGeneration != sealed.ChildGeneration || request.Intent != types.TeardownTerminal {
				t.Error("terminal reap requires a new exact committed attempt")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"wrong attempt"}`))
				return
			}
			terminal <- request
			if rotatedChild {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"guarded teardown target changed"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(types.TeardownResult{TeardownRequest: request, State: types.TeardownRetainedState, Reaped: true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	fixture := newRemoteDockerRecoveryFixture(t, "running", remoteDockerRecoveryInstance{})
	fixture.engine.allowRemoval = true
	fixture.engine.removed = true // The exact target is absent at Engine readback.
	docker := &DockerExecutor{docker: fixture.remoteSession.dockerClient, initialized: true, logger: newTestLogger()}
	manager, _ := newRuntimeSelectionManager(t, docker)
	manager.SetExecutorRunningWriter(repo)
	manager.closeStopCh() // no autonomous retries in this test
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		confirmedDeath <- producer
		return nil
	}
	execution := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", ContainerID: "container-preserved",
		RuntimeName: executor.NameDocker, Status: v1.AgentStatusRunning, agentctl: agentctl.NewClient(host, port, newTestLogger()),
	}
	deadline := time.Now().Add(time.Minute)
	if rotatedChild {
		deadline = time.Now().Add(-time.Second)
	}
	execution.teardownAttempt.Store(&executionTeardownAttempt{Request: sealed, HardDeadline: deadline})
	require.NoError(t, manager.executionStore.Add(execution))
	require.NoError(t, manager.persistExecutorRunningResult(ctx, execution))
	if rotatedChild {
		require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, "", false), ErrExecutionTeardownClosing)
		require.Zero(t, fixture.engine.mutationCalls(), "a conflicting child is not an unreachable peer")
		require.Empty(t, confirmedDeath)
		require.Len(t, terminal, 1, "new terminal stop must check the original child at agentctl")
		return
	}
	require.NoError(t, manager.StopAgentWithReason(ctx, execution.ID, "", false))
	require.Equal(t, 1, fixture.engine.mutationCalls())
	select {
	case producer := <-confirmedDeath:
		require.Equal(t, sealed.ProducerID, producer)
	default:
		t.Fatal("no producer death recorded after terminal cleanup")
	}
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	completed, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	require.NotNil(t, completed)
	require.True(t, completed.Disposed)
	require.False(t, completed.AgentStopFailed, "peer confirmed an exact native reap")
	require.True(t, completed.HardDeadline.Equal(deadline))
	select {
	case request := <-terminal:
		require.Equal(t, request, completed.Request)
	default:
		t.Fatal("terminal stop did not reach authenticated peer")
	}
}
