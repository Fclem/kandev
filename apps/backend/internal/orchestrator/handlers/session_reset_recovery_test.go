package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/internal/db"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/orchestrator"
	orchexec "github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/repository/sqlite"
	ws "github.com/kandev/kandev/pkg/websocket"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview39WSResetDeclinesHeldColdRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, row, session := newWSResetRepository(t)
	deadline := time.Now().Add(-time.Minute).UTC()
	attempt := types.TeardownRequest{AttemptID: "held-reap", ProducerID: "original-producer",
		ChildGeneration: 3, Intent: types.TeardownRetained, RestartSubprocess: true}
	row.Metadata = map[string]any{"retained_subprocess_restart": map[string]any{
		"request": attempt, "incarnation_id": session.QueueIncarnationID, "deadline": deadline, "admitted": true,
	}}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))

	receipt := types.TeardownResult{TeardownRequest: attempt, Deadline: deadline,
		State: types.TeardownRetainedState, Reaped: true, FlushComplete: true}
	mgr, peer := newWSResetRecoveryManager(t, repo, row, receipt)
	done := make(chan struct{})
	var startErr error
	go func() { defer close(done); startErr = mgr.Start(ctx) }()
	t.Cleanup(func() { peer.release(); <-done; require.NoError(t, mgr.Stop()) })
	select {
	case <-peer.read:
	case <-ctx.Done():
		t.Fatal("cold recovery did not read the exact reap receipt")
	}

	handler, markers := newWSResetHandler(t, repo, &wsResetAgentManager{manager: mgr})
	before, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	response := requestWSContextReset(t, ctx, handler, session.ID)
	conflict := parseError(t, response)
	require.Equal(t, ws.ErrorCodeConflict, conflict.Code)
	require.Equal(t, "execution_teardown_closing", conflict.Details["kind"])
	pending, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	require.Equal(t, before, pending, "pending reset must not mutate cold recovery inventory")
	require.Empty(t, markers.entries)
	require.Zero(t, peer.destructive.Load())

	peer.release()
	<-done
	require.NoError(t, startErr)
	require.NoError(t, mgr.RecoveryGuard().CheckLaunchAllowed(session.ID))
	require.Equal(t, ws.MessageTypeResponse, requestWSContextReset(t, ctx, handler, session.ID).Type)
	idle, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecutorRunningStatusStopped, idle.Status)
	require.Empty(t, idle.ResumeToken)
	require.Empty(t, idle.LastMessageUUID)
	require.Equal(t, []string{"Context reset — new conversation started"}, markers.entries)
	require.Zero(t, peer.destructive.Load())
}

func TestReview39WSResetCannotClearDisplacedIdleOwner(t *testing.T) {
	for _, successor := range []bool{false, true} {
		name := "removed"
		if successor {
			name = "rotated"
		}
		t.Run(name, func(t *testing.T) { testWSResetDisplacedIdleOwner(t, successor) })
	}
}

func testWSResetDisplacedIdleOwner(t *testing.T, successor bool) {
	t.Helper()
	ctx := t.Context()
	repo, row, session := newWSResetRepository(t)
	row.Status = models.ExecutorRunningStatusStopped
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	log := newWSResetLogger(t)
	mgr := lifecycle.NewManager(nil, bus.NewMemoryEventBus(log), nil, nil, nil, nil, "", t.TempDir(), log)
	t.Cleanup(func() { require.NoError(t, mgr.Stop()) })
	displacing := &wsResetAgentManager{manager: mgr, replace: func() {
		if successor {
			row.AgentExecutionID = "successor-execution"
			row.ResumeToken, row.LastMessageUUID = "successor-native", "successor-message"
			require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
			require.NoError(t, repo.UpdateResumeToken(ctx, row.SessionID, row.AgentExecutionID, row.ResumeToken, row.LastMessageUUID))
			require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, "acp_session_id", row.ResumeToken))
		} else {
			require.NoError(t, repo.DeleteExecutorRunningBySessionID(ctx, row.SessionID))
		}
	}}
	handler, markers := newWSResetHandler(t, repo, displacing)
	response := requestWSContextReset(t, ctx, handler, session.ID)
	if successor {
		current, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
		require.NoError(t, err)
		require.Equal(t, "successor-native", current.ResumeToken)
		require.Equal(t, "successor-message", current.LastMessageUUID)
		currentSession, err := repo.GetTaskSession(ctx, session.ID)
		require.NoError(t, err)
		require.Equal(t, "successor-native", currentSession.Metadata["acp_session_id"])
	}
	require.Empty(t, markers.entries)
	require.Equal(t, ws.MessageTypeError, response.Type)
}

type wsResetAgentManager struct {
	orchexec.AgentManagerClient
	manager *lifecycle.Manager
	replace func()
}

func (m *wsResetAgentManager) GetExecutionIDForSession(ctx context.Context, sessionID string) (string, error) {
	if m.replace != nil {
		m.replace()
		m.replace = nil
	}
	return m.manager.GetExecutionIDForSession(ctx, sessionID)
}

func (m *wsResetAgentManager) ResetAgentContext(ctx context.Context, executionID string) error {
	return m.manager.ResetAgentContext(ctx, executionID)
}

func requestWSContextReset(t *testing.T, ctx context.Context, handler *Handlers, sessionID string) *ws.Message {
	t.Helper()
	response, err := handler.wsResetContext(ctx, createTestMessage(t, ws.ActionSessionResetContext, map[string]interface{}{"session_id": sessionID}))
	require.NoError(t, err)
	return response
}

func newWSResetRepository(t *testing.T) (*sqlite.Repository, *models.ExecutorRunning, *models.TaskSession) {
	t.Helper()
	conn, err := db.OpenSQLite(filepath.Join(t.TempDir(), "reset.db"))
	require.NoError(t, err)
	database := sqlx.NewDb(conn, "sqlite3")
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	repo, err := sqlite.NewWithDB(database, database, nil)
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "reset-task", Title: "Reset task"}))
	session := &models.TaskSession{ID: "reset-session", TaskID: "reset-task", State: models.TaskSessionStateWaitingForInput,
		QueueIncarnationID: "original-incarnation", Metadata: map[string]any{"acp_session_id": "old-native"}}
	require.NoError(t, repo.CreateTaskSession(ctx, session))
	row := &models.ExecutorRunning{ID: "running-row", AgentExecutionID: "original-execution", SessionID: session.ID,
		TaskID: session.TaskID, Runtime: executor.NameKubernetes, ContainerID: "original-pod", Status: models.ExecutorRunningStatusRunning,
		ResumeToken: "old-native", LastMessageUUID: "old-message", Resumable: true}
	return repo, row, session
}

func newWSResetHandler(t *testing.T, repo *sqlite.Repository, mgr orchexec.AgentManagerClient) (*Handlers, *recordedWSResetMarkers) {
	t.Helper()
	log := newWSResetLogger(t)
	svc := orchestrator.NewService(orchestrator.ServiceConfig{}, bus.NewMemoryEventBus(log), mgr, nil, repo, nil, nil, nil, log)
	markers := &recordedWSResetMarkers{}
	svc.SetMessageCreator(markers)
	return NewHandlers(svc, log), markers
}

func newWSResetLogger(t *testing.T) *logger.Logger {
	t.Helper()
	log, err := logger.NewLogger(logger.LoggingConfig{Level: "error", Format: "console", OutputPath: "stderr"})
	require.NoError(t, err)
	return log
}

type recordedWSResetMarkers struct {
	orchestrator.MessageCreator
	entries []string
}

func (m *recordedWSResetMarkers) CreateLifecycleSessionMessage(_ context.Context, _, content, _, _ string, _ map[string]interface{}) error {
	m.entries = append(m.entries, content)
	return nil
}

type wsResetRecoveryPeer struct {
	read        chan struct{}
	release     func()
	destructive atomic.Int32
}

func newWSResetRecoveryManager(t *testing.T, repo *sqlite.Repository, row *models.ExecutorRunning, receipt types.TeardownResult) (*lifecycle.Manager, *wsResetRecoveryPeer) {
	t.Helper()
	held := make(chan struct{})
	peer := &wsResetRecoveryPeer{read: make(chan struct{}), release: sync.OnceFunc(func() { close(held) })}
	markRead := sync.OnceFunc(func() { close(peer.read) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/agent/teardown" {
			peer.destructive.Add(1)
			http.NotFound(w, r)
			return
		}
		markRead()
		select {
		case <-r.Context().Done():
		case <-held:
			_ = json.NewEncoder(w).Encode(types.TeardownInventory{ProducerID: receipt.ProducerID,
				ChildGeneration: receipt.ChildGeneration, GuardedDispose: true, RestartSubprocess: true,
				TeardownAttempts: []types.TeardownResult{receipt}})
		}
	}))
	t.Cleanup(server.Close)
	log := newWSResetLogger(t)
	port, err := strconv.Atoi(server.Listener.Addr().String()[len("127.0.0.1:"):])
	require.NoError(t, err)
	backend := &wsResetKubeDiscovery{row: *row, port: port, log: log, destructive: &peer.destructive}
	runtimes := lifecycle.NewExecutorRegistry(log)
	runtimes.Register(backend)
	mgr := lifecycle.NewManager(nil, bus.NewMemoryEventBus(log), runtimes, nil, nil, nil, "", t.TempDir(), log)
	mgr.SetExecutorRunningWriter(repo)
	return mgr, peer
}

type wsResetKubeDiscovery struct {
	lifecycle.ExecutorBackend
	row         models.ExecutorRunning
	port        int
	log         *logger.Logger
	destructive *atomic.Int32
}

func (*wsResetKubeDiscovery) Name() executor.Name               { return executor.NameKubernetes }
func (*wsResetKubeDiscovery) HealthCheck(context.Context) error { return nil }
func (b *wsResetKubeDiscovery) StopInstance(context.Context, *lifecycle.ExecutorInstance, bool) error {
	b.destructive.Add(1)
	return nil
}

func (b *wsResetKubeDiscovery) RecoverInstances(_ context.Context, rows []*models.ExecutorRunning) ([]*lifecycle.ExecutorInstance, error) {
	for _, row := range rows {
		if row.AgentExecutionID == b.row.AgentExecutionID {
			client := agentctl.NewClient("127.0.0.1", b.port, b.log, agentctl.WithExecutionID(row.AgentExecutionID))
			return []*lifecycle.ExecutorInstance{{InstanceID: row.AgentExecutionID, TaskID: row.TaskID,
				SessionID: row.SessionID, ContainerID: row.ContainerID, RuntimeName: row.Runtime, Client: client}}, nil
		}
	}
	return nil, nil
}
