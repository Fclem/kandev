package lifecycle

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

// A standalone stop whose exact attempt completed without a verified native
// reap has no container fallback. The retry re-claims the same attempt so
// agentctl reaps again; until the child exits the stop stays closing, and
// once the same child exits the retry confirms it.
func TestUnverifiedReapIsRetriedUnderTheSameAttempt(t *testing.T) {
	ctx := t.Context()
	request := types.TeardownRequest{AttemptID: "terminal-attempt", ProducerID: "producer", Intent: types.TeardownTerminal}
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Retry an unverified reap"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	var childExited atomic.Bool
	var stops atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/teardown":
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{
				GuardedDispose: true, ProducerID: request.ProducerID,
				TeardownAttempts: []types.TeardownResult{{TeardownRequest: request, State: types.TeardownRetainedState}},
			})
		case "/api/v1/agent/teardown/stop":
			var got types.TeardownRequest
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got != request {
				t.Errorf("retry request = %+v, %v; want the same exact attempt", got, err)
			}
			stops.Add(1)
			_ = json.NewEncoder(w).Encode(types.TeardownResult{
				TeardownRequest: request, State: types.TeardownRetainedState, Reaped: childExited.Load(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, rawPort, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(rawPort)
	require.NoError(t, err)
	standalone := &MockExecutor{name: executor.NameStandalone}
	manager, _ := newRuntimeSelectionManager(t, standalone)
	manager.SetExecutorRunningWriter(repo)
	manager.closeStopCh() // drive the waiter's retries by hand
	execution := &AgentExecution{
		ID: "execution", TaskID: "task", SessionID: "session", RuntimeName: executor.NameStandalone,
		Status: v1.AgentStatusRunning, agentctl: agentctl.NewClient(host, port, newTestLogger()),
	}
	execution.teardownAttempt.Store(&executionTeardownAttempt{Request: request, HardDeadline: time.Now().Add(time.Minute)})
	require.NoError(t, manager.executionStore.Add(execution))
	require.NoError(t, manager.persistExecutorRunningResult(ctx, execution))

	require.ErrorIs(t, manager.StopAgentWithReason(ctx, execution.ID, "", false), ErrExecutionTeardownClosing)
	require.EqualValues(t, 1, stops.Load(), "the stale completion was returned without re-claiming the attempt")
	require.Empty(t, standalone.stopInstanceCalls, "the runtime stopped before a verified reap")

	childExited.Store(true)
	require.NoError(t, manager.StopAgentWithReason(ctx, execution.ID, "", false))
	require.EqualValues(t, 2, stops.Load())
	row, err := repo.GetExecutorRunningBySessionID(ctx, execution.SessionID)
	require.NoError(t, err)
	stored, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	require.True(t, stored == nil || stored.Confirmed, "the verified reap was not recorded")
}
