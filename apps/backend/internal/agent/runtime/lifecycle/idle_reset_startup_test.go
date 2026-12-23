package lifecycle

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/kandev/kandev/internal/agent/agents"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/pkg/agent"
	ws "github.com/kandev/kandev/pkg/websocket"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview43LazyResetStartupRequiresDurableCommit(t *testing.T) {
	for _, fault := range []string{"refused token", "generation insert error"} {
		t.Run(fault, func(t *testing.T) { testIdleResetStartupRequiresCommit(t, fault) })
	}
}

func testIdleResetStartupRequiresCommit(t *testing.T, fault string) {
	t.Helper()
	ctx := t.Context()
	repo, database := runOwnerTestRepository(t)
	session := &models.TaskSession{ID: "reset-session", TaskID: "reset-task", QueueIncarnationID: "reset-incarnation",
		State: models.TaskSessionStateWaitingForInput}
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: session.TaskID, Title: "Lazy startup"}))
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &models.HarnessSessionGeneration{
		SessionID: session.ID, IncarnationID: session.QueueIncarnationID, Generation: 1, NativeSessionID: "old-native",
	}))
	observed, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	require.NoError(t, repo.ResetIdleContextIfCurrent(ctx, observed, nil))
	session, err = repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	intent, ok := models.LoadIdleContextResetIntent(session.Metadata)
	require.True(t, ok)
	require.NoError(t, repo.UpdateTaskSessionState(ctx, session.ID, models.TaskSessionStateStarting, ""))
	require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, models.SessionMetaKeyAgentStartAttemptID, "start-attempt"))

	trigger := `BEFORE UPDATE OF resume_token ON executors_running WHEN NEW.resume_token <> '' BEGIN SELECT RAISE(IGNORE); END`
	if fault == "generation insert error" {
		trigger = `BEFORE INSERT ON harness_session_generations WHEN NEW.generation = 2 BEGIN SELECT RAISE(ABORT, 'injected generation failure'); END`
	}
	_, err = database.ExecContext(ctx, `CREATE TRIGGER refuse_reset_successor `+trigger)
	require.NoError(t, err)
	peer := newIdleResetStartupPeer(t)
	mgr := NewManager(nil, nil, nil, nil, nil, nil, ExecutorFallbackDeny, t.TempDir(), newTestLogger())
	mgr.SetExecutorRunningWriter(repo)
	t.Cleanup(func() { require.NoError(t, mgr.Stop()) })
	mgr.sessionManager.streamManager = nil // The client is already attached to the actual WS peer.
	config := &testAgent{id: "test-agent", enabled: true, runtimeConfig: &agents.RuntimeConfig{
		Cmd: agents.NewCommand("test-agent"), Protocol: agent.ProtocolACP,
	}}
	start := func(id string) (*AgentExecution, bool, error) {
		execution := &AgentExecution{ID: id, TaskID: session.TaskID, SessionID: session.ID,
			DeliveryIncarnationID: session.QueueIncarnationID, DeliveryHarnessGeneration: 2,
			DeliveryStreamID: session.QueueIncarnationID + ":g2", ReplacesNativeConversation: true,
			WorkspacePath: t.TempDir(), agentctl: peer.client}
		metadata := map[string]any{models.SessionMetaKeyIdleContextReset: intent, models.SessionMetaKeyAgentStartAttemptID: "start-attempt"}
		for k, v := range metadata {
			execution.setMetadataValue(k, v)
		}
		require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{SessionID: session.ID, TaskID: session.TaskID,
			AgentExecutionID: id, Metadata: metadata, Status: models.ExecutorRunningStatusStarting}))
		ready := false
		err := mgr.sessionManager.InitializeAndPromptWithLayers(ctx, execution, config, "", nil, nil,
			func(string) error { ready = true; return nil }, "", "", nil, "", "", nil, StartModelPolicy{})
		return execution, ready, err
	}
	failed, ready, err := start("refused-candidate")
	require.Error(t, err)
	require.False(t, ready)
	require.False(t, failed.isSessionInitialized())
	require.Error(t, mgr.sessionManager.callAgentctlPrompt(ctx, failed, "must not send", nil, 1, false, ""))
	require.Zero(t, peer.prompts.Load())
	row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Empty(t, row.ResumeToken)
	current, err := repo.GetCurrentHarnessSessionGeneration(ctx, session.ID, session.QueueIncarnationID)
	require.NoError(t, err)
	require.EqualValues(t, 1, current.Generation)
	reloaded, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	stillPending, ok := models.LoadIdleContextResetIntent(reloaded.Metadata)
	require.True(t, ok)
	require.Equal(t, intent, stillPending)

	_, err = database.ExecContext(ctx, `DROP TRIGGER refuse_reset_successor`)
	require.NoError(t, err)
	fresh, ready, err := start("retry-candidate")
	require.NoError(t, err)
	require.True(t, ready)
	require.NoError(t, mgr.sessionManager.callAgentctlPrompt(ctx, fresh, "first user prompt", nil, 1, false, ""))
	require.EqualValues(t, 1, peer.prompts.Load())
	row, err = repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, "retry-native", row.ResumeToken)
	current, err = repo.GetCurrentHarnessSessionGeneration(ctx, session.ID, session.QueueIncarnationID)
	require.NoError(t, err)
	require.EqualValues(t, 2, current.Generation)
	require.EqualValues(t, 1, current.PredecessorGeneration)
	require.Equal(t, row.ResumeToken, current.NativeSessionID)
}

type idleResetStartupPeer struct {
	client  *agentctl.Client
	new     atomic.Int32
	prompts atomic.Int32
}

func newIdleResetStartupPeer(t *testing.T) *idleResetStartupPeer {
	t.Helper()
	peer := &idleResetStartupPeer{}
	server := httptest.NewServer(http.HandlerFunc(peer.serve))
	t.Cleanup(server.Close)
	address := server.Listener.Addr().(*net.TCPAddr)
	peer.client = agentctl.NewClient(address.IP.String(), address.Port, newTestLogger())
	t.Cleanup(peer.client.Close)
	require.NoError(t, peer.client.StreamUpdates(t.Context(), func(agentctl.AgentEvent) {}, nil, nil))
	return peer
}

func (p *idleResetStartupPeer) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/agent/stream" {
		http.NotFound(w, r)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	for {
		var request ws.Message
		if err := conn.ReadJSON(&request); err != nil {
			return
		}
		data := map[string]any{"success": true}
		switch request.Action {
		case "agent.session.new":
			data["session_id"] = "refused-native"
			if p.new.Add(1) == 2 {
				data["session_id"] = "retry-native"
			}
		case "agent.prompt":
			p.prompts.Add(1)
		}
		response, _ := ws.NewResponse(request.ID, request.Action, data)
		body, _ := json.Marshal(response)
		if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
			return
		}
	}
}
