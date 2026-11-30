package journal_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agent/registry"
	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/common/config"
	"github.com/kandev/kandev/internal/common/logger"
	"github.com/kandev/kandev/internal/db"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/orchestrator"
	orchexecutor "github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/secrets"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
)

const forceContainerID = "exact-container"
const forceExecutionID = "execution"
const forceSessionID = "session"
const forceTaskID = "task"
const forceToken = "guarded-force-fixture-token"

// Use real lifecycle, SQL, instance routes and delivery; the Docker daemon
// and its control inventory are supplied by HTTP fixtures.
func startGuardedForceOwner(t *testing.T, log *logger.Logger, request types.TeardownRequest, agentctlPort string) func() {
	t.Helper()
	ctx := t.Context()
	engineState := &guardedForceEngineState{}
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engineState.serve(w, r, agentctlPort)
	}))
	t.Cleanup(engine.Close)
	backend := lifecycle.NewDockerExecutor(config.DockerConfig{Host: "tcp" + strings.TrimPrefix(engine.URL, "http")}, "", log)
	backends := lifecycle.NewExecutorRegistry(log)
	backends.Register(backend)
	eventBus := bus.NewMemoryEventBus(log)
	manager := lifecycle.NewManager(registry.NewRegistry(log), eventBus, backends, nil, nil, nil,
		lifecycle.ExecutorFallbackWarn, t.TempDir(), log)
	connection, err := db.OpenSQLite(filepath.Join(t.TempDir(), "delivery.sqlite"))
	require.NoError(t, err)
	database := sqlx.NewDb(connection, "sqlite3")
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	repo, err := tasksqlite.NewWithDB(database, database, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	manager.SetExecutorRunningWriter(repo)
	manager.SetSecretStore(forceFixtureSecrets{})
	service := orchestrator.NewService(orchestrator.DefaultServiceConfig(), eventBus,
		forceLifecycleAdapter{manager: manager}, nil, repo, nil, nil, nil, log)
	manager.SetSessionDeletionAdmission(service.CheckSessionDeletionAdmission)
	var dead atomic.Bool
	manager.SetBackgroundWorkProducerDisposed(func(_ context.Context, sessionID, producer string) error {
		if sessionID != forceSessionID || producer != request.ProducerID {
			return fmt.Errorf("unexpected disposition for %s/%s", sessionID, producer)
		}
		dead.Store(true)
		return nil
	})
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: forceTaskID, Title: "Test guarded force during mmap"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{
		ID: forceSessionID, TaskID: forceTaskID, State: models.TaskSessionStateWaitingForInput,
	}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		TaskID: forceTaskID, SessionID: forceSessionID, AgentExecutionID: forceExecutionID, ContainerID: forceContainerID,
		Runtime: executor.NameDocker, Status: models.ExecutorRunningStatusRunning, Resumable: true, ResumeToken: "keep",
		Metadata: map[string]any{
			lifecycle.MetadataKeyAuthTokenSecret: "guarded-force-test-secret",
			"agentctl_producer_id":               request.ProducerID,
			"guarded_teardown": map[string]any{
				"request": request, "reason": lifecycle.StopReasonSessionDeleted, "force": true,
				"hard_deadline": time.Now().Add(time.Minute),
			},
		},
	}))
	require.NoError(t, manager.StartDeferredRemoteRecovery(ctx))
	owner, exists := manager.GetExecution(forceExecutionID)
	require.True(t, exists, "the exact closing owner must be restored at restart")
	for range 2 {
		require.ErrorIs(t, service.DeleteSession(ctx, forceSessionID), lifecycle.ErrExecutionTeardownClosing)
		_, err := repo.GetTaskSession(ctx, forceSessionID)
		require.NoError(t, err, "a stop without exact disposition must leave the session intact")
	}
	stillTracked, exists := manager.GetExecution(forceExecutionID)
	require.True(t, exists)
	require.Same(t, owner, stillTracked)
	require.Zero(t, engineState.kills.Load())
	require.Zero(t, engineState.removalAttempts.Load())
	require.False(t, dead.Load())
	return func() {
		require.Eventually(t, func() bool {
			return engineState.removalAttempts.Load() > 0
		}, 5*time.Second, 10*time.Millisecond, "the waiter did not retry after journal release")
		stillTracked, exists := manager.GetExecution(forceExecutionID)
		require.True(t, exists)
		require.Same(t, owner, stillTracked)
		require.False(t, dead.Load(), "a rejected daemon removal cannot fence the producer")
		engineState.allowRemoval.Store(true)
		require.Eventually(t, func() bool {
			_, exists := manager.GetExecution(forceExecutionID)
			return !exists && dead.Load()
		}, 5*time.Second, 10*time.Millisecond, "the durable waiter did not complete after journal release")
		require.GreaterOrEqual(t, engineState.kills.Load(), int32(2))
		require.EqualValues(t, 1, engineState.removals.Load())
		require.NoError(t, service.DeleteSession(ctx, forceSessionID))
		_, err := repo.GetTaskSession(ctx, forceSessionID)
		require.ErrorIs(t, err, models.ErrTaskSessionNotFound)
		require.EqualValues(t, 1, engineState.removals.Load(), "a durable receipt must not remove another owner")
	}
}

type forceLifecycleAdapter struct {
	orchexecutor.AgentManagerClient
	manager *lifecycle.Manager
}

func (a forceLifecycleAdapter) GetExecutionIDForSession(ctx context.Context, id string) (string, error) {
	return a.manager.GetExecutionIDForSession(ctx, id)
}

func (a forceLifecycleAdapter) StopAgentWithReason(ctx context.Context, id, reason string, force bool) error {
	return a.manager.StopAgentWithReason(ctx, id, reason, force)
}

func (a forceLifecycleAdapter) VerifySessionDeletionAbsent(ctx context.Context) error {
	return a.manager.VerifySessionDeletionAbsent(ctx)
}

type forceFixtureSecrets struct{ secrets.SecretStore }

func (forceFixtureSecrets) Reveal(_ context.Context, id string) (string, error) {
	if id != "guarded-force-test-secret" {
		return "", fmt.Errorf("unexpected secret %q", id)
	}
	return forceToken, nil
}

type guardedForceEngineState struct {
	kills, removalAttempts, removals atomic.Int32
	allowRemoval                     atomic.Bool
}

func (e *guardedForceEngineState) serve(w http.ResponseWriter, r *http.Request, agentctlPort string) {
	w.Header().Set("Api-Version", "1.51")
	w.Header().Set("Ostype", "linux")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+forceContainerID+"/json") && e.removals.Load() == 0:
		binding := []map[string]string{{"HostIp": "127.0.0.1", "HostPort": agentctlPort}}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": forceContainerID, "State": map[string]any{"Status": "running"}, "Config": map[string]string{"Image": "test-fixture"},
			"NetworkSettings": map[string]any{
				"Networks": map[string]any{"bridge": map[string]string{"IPAddress": "127.0.0.1"}},
				"Ports":    map[string]any{fmt.Sprintf("%d/tcp", lifecycle.AgentCtlPort): binding, "41001/tcp": binding},
			},
		})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/"+forceContainerID+"/kill"):
		e.kills.Add(1)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/"+forceContainerID):
		allowRemoval := e.allowRemoval.Load()
		e.removalAttempts.Add(1)
		if !allowRemoval {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"removal not yet possible"}`))
			return
		}
		e.removals.Add(1)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such container"}`))
	}
}
