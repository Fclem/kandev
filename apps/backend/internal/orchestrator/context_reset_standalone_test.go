package orchestrator

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/task/models"
	sqliterepo "github.com/kandev/kandev/internal/task/repository/sqlite"
	"github.com/stretchr/testify/require"
)

const standaloneResetIncarnation = "standalone-reset-incarnation"

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview42ResetAfterStandaloneGuardedSuspension(t *testing.T) {
	for _, entry := range []string{"manual", "on-enter"} {
		for _, change := range []string{"exact", "legacy", "missing", "null", "rotated producer", "rotated incarnation", "pending", "unreadable", "not control disposal"} {
			t.Run(entry+"/"+change, func(t *testing.T) { testStandaloneIdleReset(t, entry, change) })
		}
	}
}

func testStandaloneIdleReset(t *testing.T, entry, change string) {
	t.Helper()
	ctx := t.Context()
	repo := setupTestRepo(t)
	seedSession(t, repo, "task", "session", "step1", standaloneResetIncarnation)
	require.NoError(t, repo.UpdateTaskSessionState(ctx, "session", models.TaskSessionStateWaitingForInput, ""))
	mgr := suspendStandaloneThroughRecovery(t, repo)
	before, err := repo.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	require.Equal(t, models.ExecutorRunningStatusStopped, before.Status)
	require.Equal(t, models.ExecutorIdleSuspensionSuspended, before.IdleSuspensionState)
	marker := before.Metadata["guarded_teardown"].(map[string]any)
	require.Equal(t, true, marker["disposed"])
	if change != "exact" {
		switch change {
		case "legacy":
			delete(before.Metadata, "guarded_teardown")
			delete(before.Metadata, "agentctl_producer_id")
		case "missing":
			delete(before.Metadata, "guarded_teardown")
		case "null":
			before.Metadata["guarded_teardown"] = nil
		case "pending":
			delete(marker, "disposed")
		case "not control disposal":
			delete(marker, "control_disposal")
		default:
			invalidateIdleDisposalReceipt(before, marker, change)
		}
		require.NoError(t, repo.UpsertExecutorRunning(ctx, before))
		before, err = repo.GetExecutorRunningBySessionID(ctx, "session")
		require.NoError(t, err)
	}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), &pendingDockerDeleteAdapter{manager: mgr})
	allowed := change == "exact" || change == "legacy"
	assertIdleResetEntry(t, svc, "session", entry, allowed)
	after, err := repo.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	if allowed {
		require.Empty(t, after.ResumeToken)
		require.Empty(t, after.LastMessageUUID)
		require.Equal(t, before.Metadata, after.Metadata)
	} else {
		require.Equal(t, before, after)
	}
}

func suspendStandaloneThroughRecovery(t *testing.T, repo *sqliterepo.Repository) *lifecycle.Manager {
	t.Helper()
	ctx := t.Context()
	identity := lifecycle.IdleSuspensionIdentity{SessionID: "session", ExecutionID: "standalone-instance"}
	request := types.TeardownRequest{AttemptID: "tracked-idle-stop", ProducerID: "standalone-producer", Intent: types.TeardownTerminal}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: identity.SessionID, TaskID: "task", AgentExecutionID: identity.ExecutionID,
		Runtime: agentruntime.RuntimeStandalone, Status: models.ExecutorRunningStatusRunning,
		IdleSuspensionState: models.ExecutorIdleSuspensionAgentStopped, Resumable: true,
		ResumeToken: "old-native", LastMessageUUID: "old-cursor",
		Metadata: map[string]any{"agentctl_producer_id": request.ProducerID, "guarded_teardown": map[string]any{
			"request": request, "reason": lifecycle.StopReasonIdleSuspension, "confirmed": true,
			"hard_deadline": time.Now().Add(time.Minute), "idle_suspension": identity,
			"control_disposal": true, "control_incarnation_id": standaloneResetIncarnation,
		}},
	}))
	request.Intent = types.TeardownDrain
	control := newStandaloneIdleResetControl(t, types.TeardownResult{
		InstanceID: identity.ExecutionID, TeardownRequest: request, State: types.TeardownDisposed, Reaped: true,
	})
	log := testLogger()
	registry := lifecycle.NewExecutorRegistry(log)
	registry.Register(lifecycle.NewStandaloneExecutor(control, "127.0.0.1", 0, log))
	mgr := lifecycle.NewManager(nil, nil, registry, nil, nil, nil, lifecycle.ExecutorFallbackDeny, t.TempDir(), log)
	mgr.SetExecutorRunningWriter(repo)
	mgr.SetBackgroundWorkProducerDisposed(repo.InstallBackgroundWorkOwnerFence)
	t.Cleanup(func() { require.NoError(t, mgr.Stop()) })
	require.NoError(t, mgr.Start(ctx))
	require.NoError(t, mgr.SuspendIdle(ctx, identity))
	return mgr
}

const standaloneResetToken = "test-control-token"

func newStandaloneIdleResetControl(t *testing.T, receipt types.TeardownResult) *agentctl.ControlClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" && r.Header.Get("Authorization") != "Bearer "+standaloneResetToken {
			t.Error("unauthenticated standalone control request")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /health":
		case "GET /api/v1/instances":
			_ = json.NewEncoder(w).Encode(agentctl.ControlInventory{GuardedDispose: true, TeardownReceipts: []types.TeardownResult{receipt}})
		case "POST /api/v1/instances/standalone-instance/dispose", "POST /api/v1/instances/standalone-instance/dispose/ack":
			var request types.TeardownRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request != receipt.TeardownRequest {
				t.Errorf("not the exact guarded disposal: %+v, %v", request, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.URL.Path == "/api/v1/instances/standalone-instance/dispose" {
				_ = json.NewEncoder(w).Encode(receipt)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected standalone control request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	address := server.Listener.Addr().(*net.TCPAddr)
	control := agentctl.NewControlClient(address.IP.String(), address.Port, testLogger(), agentctl.WithControlAuthToken(standaloneResetToken))
	t.Cleanup(control.Close)
	return control
}
