package orchestrator

import (
	"context"
	"errors"
	"testing"

	runtimeapi "github.com/kandev/kandev/internal/agent/runtime"
	"github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/orchestrator/watcher"
	"github.com/kandev/kandev/internal/task/models"
	sqliterepo "github.com/kandev/kandev/internal/task/repository/sqlite"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	resetPredecessorNative = "previous-native"
	resetSuccessorNative   = "fresh-native"
	resetSuccessorExec     = "fresh-execution"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview42LazyResetLaunchesSuccessorGeneration(t *testing.T) {
	for _, entry := range []string{"manual", "on-enter"} {
		for _, inventory := range []string{"rowless", "stopped"} {
			t.Run(entry+"/"+inventory, func(t *testing.T) { testLazyResetSuccessor(t, entry, inventory) })
		}
	}
}

func TestReview42LazyResetRefusesRotatedStoppedRuntime(t *testing.T) {
	ctx := t.Context()
	repo := setupTestRepo(t)
	session := seedRowlessResetSession(t, repo, resetPredecessorNative)
	agent := &mockAgentManager{launchAgentFunc: func(context.Context, *executor.LaunchAgentRequest) (*executor.LaunchAgentResponse, error) {
		t.Error("rotated runtime reached allocation")
		return nil, models.ErrExecutionRotated
	}}
	svc := newLazyResetService(repo, session, agent)
	assertIdleResetEntry(t, svc, session.ID, "manual", true)
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: "different-owner",
		Status: models.ExecutorRunningStatusStopped, Resumable: true, ResumeToken: "different-native",
	}))
	status, err := svc.GetTaskSessionStatus(ctx, session.TaskID, session.ID)
	require.NoError(t, err)
	require.False(t, status.NeedsResume)
	_, current, resumed, err := svc.focusTaskSession(ctx, session.TaskID, session.ID)
	require.NoError(t, err)
	require.False(t, resumed)
	_, err = svc.executor.ResumeSession(ctx, current, true)
	require.ErrorIs(t, err, models.ErrExecutionRotated)
	row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, "different-native", row.ResumeToken)
}

func testLazyResetSuccessor(t *testing.T, entry, inventory string) {
	t.Helper()
	ctx := t.Context()
	repo := setupTestRepo(t)
	session := seedRowlessResetSession(t, repo, resetPredecessorNative)
	predecessor := models.HarnessSessionGeneration{SessionID: session.ID, IncarnationID: session.QueueIncarnationID,
		Generation: 1, NativeSessionID: resetPredecessorNative, CreationReason: "native_started"}
	require.NoError(t, repo.CreateHarnessSessionGeneration(ctx, &predecessor))
	if inventory == "stopped" {
		require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
			SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: "old-execution",
			Status: models.ExecutorRunningStatusStopped, IdleSuspensionState: models.ExecutorIdleSuspensionSuspended,
			Resumable: true, ResumeToken: predecessor.NativeSessionID, LastMessageUUID: "old-cursor",
		}))
	}
	service := newLazyResetService(repo, session, &mockAgentManager{
		getExecutionIDForSessionFunc: func(context.Context, string) (string, error) {
			return "", runtimeapi.ErrNoExecutionForSession
		},
	})
	assertIdleResetEntry(t, service, session.ID, entry, true)
	service.handleACPSessionCreated(ctx, watcher.ACPSessionEventData{
		TaskID: session.TaskID, SessionID: session.ID, AgentExecutionID: "old-execution", ACPSessionID: predecessor.NativeSessionID,
		DeliveryIncarnationID: session.QueueIncarnationID, DeliveryHarnessGeneration: 1,
	})
	if inventory == "stopped" {
		row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
		require.NoError(t, err)
		assert.Empty(t, row.ResumeToken, "late predecessor event refilled reset token")
	}
	var request executor.LaunchAgentRequest
	var attemptID string
	service = newLazyResetService(repo, session, &mockAgentManager{
		repoForExecutionLookup: repo,
		isAgentReadyFn:         func(context.Context, string) bool { return true },
		launchAgentFunc: func(ctx context.Context, req *executor.LaunchAgentRequest) (*executor.LaunchAgentResponse, error) {
			request = *req
			attemptID = executor.ResumeAttemptIDFromContext(ctx)
			return persistLazyResetLaunch(ctx, repo, req)
		},
	})
	status, err := service.GetTaskSessionStatus(ctx, session.TaskID, session.ID)
	require.NoError(t, err)
	assert.True(t, status.NeedsResume && status.IsResumable && status.AutoResumeAllowed, "fresh start not advertised: %+v", status)
	_, _, resumed, err := service.focusTaskSession(ctx, session.TaskID, session.ID)
	require.NoError(t, err)
	if !assert.True(t, resumed, "focus did not launch the fresh conversation") {
		// Check request selection independently of the pre-fix focus refusal.
		current, readErr := repo.GetTaskSession(ctx, session.ID)
		require.NoError(t, readErr)
		_, err = service.executor.ResumeSession(ctx, current, true)
		require.NoError(t, err)
	}
	require.True(t, request.ReplaceNativeConversation)
	require.EqualValues(t, 2, request.DeliveryHarnessGeneration)
	require.Equal(t, session.QueueIncarnationID+":g2", request.DeliveryStreamID)
	require.Empty(t, request.ACPSessionID)
	require.Empty(t, request.TaskDescription)
	require.NotEmpty(t, attemptID)
	assertLazyResetCommit(t, service, repo, session, request, attemptID)
}

func newLazyResetService(repo *sqliterepo.Repository, session *models.TaskSession, agent *mockAgentManager) *Service {
	tasks := newMockTaskRepo()
	tasks.tasks[session.TaskID] = &v1.Task{ID: session.TaskID, State: v1.TaskStateInProgress}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), tasks, agent)
	svc.executor = withTestCapabilities(executor.NewExecutor(agent, repo, testLogger(), executor.ExecutorConfig{}))
	svc.turnService = &inactiveTurnService{}
	return svc
}

func persistLazyResetLaunch(ctx context.Context, repo *sqliterepo.Repository, req *executor.LaunchAgentRequest) (*executor.LaunchAgentResponse, error) {
	if err := repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: req.SessionID, TaskID: req.TaskID, AgentExecutionID: resetSuccessorExec,
		Status: models.ExecutorRunningStatusRunning, Resumable: true,
	}); err != nil {
		return nil, err
	}
	if err := repo.UpdateTaskSessionState(ctx, req.SessionID, models.TaskSessionStateWaitingForInput, ""); err != nil {
		return nil, err
	}
	return &executor.LaunchAgentResponse{AgentExecutionID: resetSuccessorExec}, nil
}

func assertLazyResetCommit(t *testing.T, svc *Service, repo *sqliterepo.Repository, session *models.TaskSession, req executor.LaunchAgentRequest, attemptID string) {
	t.Helper()
	ctx := t.Context()
	data := watcher.ACPSessionEventData{TaskID: req.TaskID, SessionID: req.SessionID, AgentExecutionID: resetSuccessorExec, AttemptID: attemptID,
		ACPSessionID: resetSuccessorNative, DeliveryIncarnationID: req.DeliveryIncarnationID,
		DeliveryHarnessGeneration: req.DeliveryHarnessGeneration, DeliveryReplacesNativeConversation: req.ReplaceNativeConversation}
	foreign := data
	foreign.DeliveryIncarnationID = "rotated-incarnation"
	svc.handleACPSessionCreated(ctx, foreign)
	stale := data
	stale.AgentExecutionID = "old-execution"
	svc.handleACPSessionCreated(ctx, stale)
	stale = data
	stale.DeliveryHarnessGeneration--
	stale.ACPSessionID = "unowned-native"
	svc.handleACPSessionCreated(ctx, stale)
	untouched, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Empty(t, untouched.ResumeToken)
	before, err := repo.GetCurrentHarnessSessionGeneration(ctx, session.ID, session.QueueIncarnationID)
	require.NoError(t, err)
	require.EqualValues(t, 1, before.Generation)
	svc.handleACPSessionCreated(ctx, data)
	svc.handleACPSessionCreated(ctx, data)
	current, err := repo.GetCurrentHarnessSessionGeneration(ctx, session.ID, session.QueueIncarnationID)
	require.NoError(t, err)
	require.EqualValues(t, 2, current.Generation)
	require.EqualValues(t, 1, current.PredecessorGeneration)
	require.Equal(t, resetSuccessorNative, current.NativeSessionID)
	require.Equal(t, "native_replaced", current.CreationReason)
	row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, resetSuccessorNative, row.ResumeToken)
	row.Status = models.ExecutorRunningStatusStopped
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	launchBoundary := errors.New("observed restarted launch")
	restarted := newLazyResetService(repo, session, &mockAgentManager{launchAgentFunc: func(_ context.Context, next *executor.LaunchAgentRequest) (*executor.LaunchAgentResponse, error) {
		require.False(t, next.ReplaceNativeConversation)
		require.Equal(t, req.DeliveryStreamID, next.DeliveryStreamID)
		require.Equal(t, resetSuccessorNative, next.ACPSessionID)
		return nil, launchBoundary
	}})
	reloaded, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	_, err = restarted.executor.ResumeSession(ctx, reloaded, true)
	require.ErrorIs(t, err, launchBoundary)
}
