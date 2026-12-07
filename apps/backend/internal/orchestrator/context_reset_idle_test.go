package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/agentruntime"
	"github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/task/models"
	sqliterepo "github.com/kandev/kandev/internal/task/repository/sqlite"
	wfmodels "github.com/kandev/kandev/internal/workflow/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"github.com/stretchr/testify/require"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview41ResetAfterGuardedIdleDisposal(t *testing.T) {
	for _, receipt := range []string{"disposed", "pending", "unreadable", "rotated producer", "rotated execution", "rotated incarnation"} {
		for _, entry := range []string{"manual", "on-enter"} {
			t.Run(receipt+"/"+entry, func(t *testing.T) {
				testResetAfterGuardedIdleDisposal(t, receipt, entry)
			})
		}
	}
}

func testResetAfterGuardedIdleDisposal(t *testing.T, receipt, entry string) {
	t.Helper()
	ctx := t.Context()
	repo := setupTestRepo(t)
	const incarnation = "idle-owner-incarnation"
	seedSession(t, repo, "task", "session", "step1", incarnation)
	require.NoError(t, repo.UpdateTaskSessionState(ctx, "session", models.TaskSessionStateWaitingForInput, ""))
	mgr, metadata := detachedDockerProbeManager(t, repo, agentruntime.RuntimeDocker, &retainedDockerInventoryRead{}, true)
	identity := lifecycle.IdleSuspensionIdentity{SessionID: "session", ExecutionID: retainedDockerInstance}
	marker := map[string]any{
		"request": types.TeardownRequest{AttemptID: "guarded-idle-stop", ProducerID: retainedDockerProducer, Intent: types.TeardownRetained},
		"reason":  lifecycle.StopReasonIdleSuspension, "hard_deadline": time.Now().Add(time.Minute),
		"idle_suspension": identity, "control_incarnation_id": incarnation,
	}
	metadata["guarded_teardown"] = marker
	row := &models.ExecutorRunning{SessionID: "session", TaskID: "task", AgentExecutionID: identity.ExecutionID,
		Runtime: agentruntime.RuntimeDocker, ContainerID: retainedDockerContainer, Status: models.ExecutorRunningStatusStopped,
		IdleSuspensionState: models.ExecutorIdleSuspensionSuspended, Resumable: true, ResumeToken: "old-native",
		LastMessageUUID: "old-cursor", Metadata: metadata}
	if receipt == "disposed" {
		row.Status = models.ExecutorRunningStatusRunning
		row.IdleSuspensionState = models.ExecutorIdleSuspensionInProgress
	} else if receipt != "pending" {
		marker["confirmed"], marker["disposed"] = true, true
		invalidateIdleDisposalReceipt(row, marker, receipt)
	}
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	if receipt == "disposed" {
		// Reconcile the original guarded attempt through the real lifecycle
		// manager: the Engine fixture proves the exact container is absent.
		require.NoError(t, mgr.StartDeferredRemoteRecovery(ctx))
		require.NoError(t, mgr.SuspendIdle(ctx, identity))
	}
	before, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	require.Equal(t, models.ExecutorIdleSuspensionSuspended, before.IdleSuspensionState)
	require.Equal(t, models.ExecutorRunningStatusStopped, before.Status)
	if receipt == "disposed" {
		require.Equal(t, true, before.Metadata["guarded_teardown"].(map[string]any)["disposed"])
	}
	adapter := &pendingDockerDeleteAdapter{manager: mgr}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), adapter)
	wantSuccess := receipt == "disposed"
	assertIdleResetEntry(t, svc, row.SessionID, entry, wantSuccess)
	after, err := repo.GetExecutorRunningBySessionID(ctx, row.SessionID)
	require.NoError(t, err)
	require.Equal(t, before.Metadata, after.Metadata, "keep guarded teardown evidence")
	if wantSuccess {
		require.Empty(t, after.ResumeToken)
		require.Empty(t, after.LastMessageUUID)
	} else {
		require.Equal(t, before, after)
	}
}

func invalidateIdleDisposalReceipt(row *models.ExecutorRunning, marker map[string]any, receipt string) {
	switch receipt {
	case "unreadable":
		row.Metadata["guarded_teardown"] = "not a receipt"
	case "rotated producer":
		row.Metadata["agentctl_producer_id"] = "replacement-producer"
	case "rotated execution":
		row.AgentExecutionID = "replacement-execution"
	case "rotated incarnation":
		marker["control_incarnation_id"] = "retired-incarnation"
	}
}

func assertIdleResetEntry(t *testing.T, svc *Service, sessionID, entry string, wantSuccess bool) {
	t.Helper()
	ctx := t.Context()
	messages := &mockMessageCreator{}
	svc.messageCreator = messages
	if entry == "manual" {
		err := svc.ResetAgentContext(ctx, sessionID)
		if wantSuccess {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	} else {
		session, err := svc.repo.GetTaskSession(ctx, sessionID)
		require.NoError(t, err)
		step := &wfmodels.WorkflowStep{ID: "step1", Name: "Review", Events: wfmodels.StepEvents{OnEnter: []wfmodels.OnEnterAction{
			{Type: wfmodels.OnEnterResetAgentContext},
		}}}
		done := make(chan bool, 1)
		svc.processOnEnterWithCompletion(ctx, session.TaskID, session, step, "", 0, nil, func(delivered bool) { done <- delivered })
		select {
		case delivered := <-done:
			require.Equal(t, wantSuccess, delivered)
		case <-time.After(5 * time.Second):
			t.Fatal("workflow did not finish step entry")
		}
	}
	if wantSuccess {
		require.Len(t, messages.sessionMessages, 1)
		require.Equal(t, contextResetMessage, messages.sessionMessages[0].content)
	} else {
		require.Empty(t, messages.sessionMessages)
	}
}

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestReview41RowlessResetClearsLazyLaunchIdentity(t *testing.T) {
	for _, entry := range []string{"manual", "on-enter"} {
		for _, downstream := range []string{"", "old-routed-native"} {
			name := "acp metadata"
			if downstream != "" {
				name = "downstream and acp metadata"
			}
			t.Run(entry+"/"+name, func(t *testing.T) {
				testRowlessResetClearsLazyLaunchIdentity(t, entry, downstream)
			})
		}
	}
}

func testRowlessResetClearsLazyLaunchIdentity(t *testing.T, entry, downstream string) {
	t.Helper()
	ctx := t.Context()
	repo := setupTestRepo(t)
	session := seedRowlessResetSession(t, repo, downstream)
	taskRepo := newMockTaskRepo()
	taskRepo.tasks[session.TaskID] = &v1.Task{ID: session.TaskID, State: v1.TaskStateInProgress}
	var selectedNativeID string
	launchStopped := errors.New("stop at runtime launch boundary")
	agent := &mockAgentManager{
		launchAgentFunc: func(_ context.Context, req *executor.LaunchAgentRequest) (*executor.LaunchAgentResponse, error) {
			selectedNativeID = req.ACPSessionID
			return nil, launchStopped
		},
	}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), taskRepo, agent)
	svc.executor = withTestCapabilities(executor.NewExecutor(agent, repo, testLogger(), executor.ExecutorConfig{}))
	generation := svc.captureContextWindowGeneration(session.ID)
	assertIdleResetEntry(t, svc, session.ID, entry, true)
	current, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	require.Nil(t, current.Metadata[models.SessionMetaKeyContextWindow])
	require.False(t, svc.contextWindowGenerationCurrent(session.ID, generation))
	require.Empty(t, current.Metadata["acp_session_id"])
	require.Empty(t, current.DownstreamACPSessionID)
	require.Equal(t, map[string]any{"title": "keep title"}, current.Metadata["acp"])
	_, err = repo.GetExecutorRunningBySessionID(ctx, session.ID)
	require.ErrorIs(t, err, models.ErrExecutorRunningNotFound)
	_, err = svc.executor.ResumeSession(ctx, current, true)
	require.ErrorIs(t, err, launchStopped)
	require.Empty(t, selectedNativeID, "lazy launch must not resume the old conversation")
}

func seedRowlessResetSession(t *testing.T, repo *sqliterepo.Repository, downstream string) *models.TaskSession {
	t.Helper()
	ctx := t.Context()
	seedSession(t, repo, "task", "session", "step1", "idle-owner")
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	session.State, session.AgentProfileID = models.TaskSessionStateWaitingForInput, "profile1"
	session.DownstreamACPSessionID = downstream
	require.NoError(t, repo.UpdateTaskSession(ctx, session))
	require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, "acp_session_id", "old-top-level"))
	require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, "acp", map[string]any{"session_id": "old-mirror", "title": "keep title"}))
	require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, models.SessionMetaKeyContextWindow, map[string]any{"used": 95}))
	return session
}

func TestReview41RowlessResetRefusesSuccessor(t *testing.T) {
	for _, entry := range []string{"manual", "on-enter"} {
		for _, change := range []string{"row insertion", "session revision"} {
			t.Run(entry+"/"+change, func(t *testing.T) { testRowlessResetRefusesSuccessor(t, entry, change) })
		}
	}
}

func testRowlessResetRefusesSuccessor(t *testing.T, entry, change string) {
	t.Helper()
	ctx := t.Context()
	repo := setupTestRepo(t)
	session := seedRowlessResetSession(t, repo, "old-routed-native")
	lookupCalled := false
	agent := &mockAgentManager{getExecutionIDForSessionFunc: func(context.Context, string) (string, error) {
		lookupCalled = true
		// Commit a competing write after reset observed the runtime's absence
		// and session revision, without taking the service's admission locks.
		if change == "row insertion" {
			require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
				SessionID: session.ID, TaskID: session.TaskID, AgentExecutionID: "successor-execution",
				Status: models.ExecutorRunningStatusStopped, ResumeToken: "successor-native",
			}))
		} else {
			require.NoError(t, repo.SetSessionMetadataKey(ctx, session.ID, "acp_session_id", "successor-native"))
		}
		return "", lifecycle.ErrNoExecutionForSession
	}}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), agent)
	generation := svc.captureContextWindowGeneration(session.ID)
	assertIdleResetEntry(t, svc, session.ID, entry, false)
	require.True(t, lookupCalled)
	current, err := repo.GetTaskSession(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, "old-routed-native", current.DownstreamACPSessionID)
	require.NotNil(t, current.Metadata[models.SessionMetaKeyContextWindow])
	require.Nil(t, current.Metadata[models.SessionMetaKeyLastAgentError], "do not settle a refused reset on the successor")
	require.True(t, svc.contextWindowGenerationCurrent(session.ID, generation))
	if change == "row insertion" {
		row, err := repo.GetExecutorRunningBySessionID(ctx, session.ID)
		require.NoError(t, err)
		require.Equal(t, "successor-native", row.ResumeToken)
	} else {
		require.Equal(t, "successor-native", current.Metadata["acp_session_id"])
	}
}
