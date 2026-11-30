package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/runtime/lifecycle"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/events"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/orchestrator/executor"
	"github.com/kandev/kandev/internal/task/models"
)

func TestDeleteSession_PreservesTaskWorkspaceAndNeverEnqueuesCleanup(t *testing.T) {
	ctx := context.Background()
	repo := setupTestRepo(t)
	seedTaskAndSession(t, repo, "task-session-only", "session-only", models.TaskSessionStateCompleted)
	now := time.Now().UTC()
	if err := repo.CreateRepository(ctx, &models.Repository{
		ID: "repo-session-only", WorkspaceID: "ws1", Name: "repo", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if err := repo.CreateTaskEnvironment(ctx, &models.TaskEnvironment{
		ID: "env-session-only", TaskID: "task-session-only", ExecutorType: "worktree",
		WorkspacePath: "/tmp/ws-session-only", Status: models.TaskEnvironmentStatusReady,
		Repos: []*models.TaskEnvironmentRepo{{
			ID: "env-repo-session-only", RepositoryID: "repo-session-only",
			WorktreeID: "wt-session-only", WorktreePath: "/tmp/ws-session-only/repo",
			WorktreeBranch: "feature/x", Status: "active",
		}},
	}); err != nil {
		t.Fatalf("CreateTaskEnvironment: %v", err)
	}
	session, err := repo.GetTaskSession(ctx, "session-only")
	if err != nil {
		t.Fatalf("GetTaskSession: %v", err)
	}
	session.TaskEnvironmentID = "env-session-only"
	if err := repo.UpdateTaskSession(ctx, session); err != nil {
		t.Fatalf("link session: %v", err)
	}

	manager := &mockAgentManager{}
	svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), manager)
	svc.executor = withTestCapabilities(executor.NewExecutor(manager, repo, testLogger(), executor.ExecutorConfig{}))

	if err := svc.DeleteSession(ctx, "session-only"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	// The session row is gone.
	if _, err := repo.GetTaskSession(ctx, "session-only"); err == nil {
		t.Fatal("expected session to be gone after deletion")
	}

	// The task-owned environment and its repository worktree row survive.
	env, err := repo.GetTaskEnvironment(ctx, "env-session-only")
	if err != nil {
		t.Fatalf("GetTaskEnvironment: %v", err)
	}
	if len(env.Repos) != 1 || env.Repos[0].WorktreeID != "wt-session-only" || env.Repos[0].Status != "active" {
		t.Fatalf("task-owned worktree row lost: %+v", env.Repos)
	}

	// No cleanup job of any kind was reserved for the task.
	var jobCount int
	if err := repo.DB().QueryRow(
		`SELECT COUNT(*) FROM task_resource_cleanup_jobs WHERE task_id = 'task-session-only'`,
	).Scan(&jobCount); err != nil {
		t.Fatalf("count cleanup jobs: %v", err)
	}
	if jobCount != 0 {
		t.Fatalf("cleanup jobs = %d, want 0 — session deletion must not reserve cleanup", jobCount)
	}
}

func TestDeleteSessionPublishesTerminalOrderedEvent(t *testing.T) {
	ctx := context.Background()
	repo := setupTestRepo(t)
	seedTaskAndSession(t, repo, "task-terminal", "session-terminal", models.TaskSessionStateCompleted)
	svc := createTestServiceWithAgent(
		repo,
		newMockStepGetter(),
		newMockTaskRepo(),
		&mockAgentManager{},
	)
	eventBus := bus.NewMemoryEventBus(testLogger())
	t.Cleanup(func() { eventBus.Close() })
	svc.eventBus = eventBus
	var received map[string]interface{}
	if _, err := svc.eventBus.Subscribe(
		events.SessionRemoved,
		func(_ context.Context, event *bus.Event) error {
			received, _ = event.Data.(map[string]interface{})
			return nil
		},
	); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if err := svc.DeleteSession(ctx, "session-terminal"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}

	if received["session_id"] != "session-terminal" || received["task_id"] != "task-terminal" {
		t.Fatalf("terminal event payload = %#v", received)
	}
}

func TestDeleteSessionPreservesReplacementOfAuthorizedIncarnation(t *testing.T) {
	for _, stage := range []string{"authorization", "stop"} {
		t.Run(stage, func(t *testing.T) {
			const taskID, sessionID = "task-delete-identity", "session-delete-identity"
			ctx := t.Context()
			repo := setupTestRepo(t)
			seedTaskAndSession(t, repo, taskID, sessionID, models.TaskSessionStateWaitingForInput)
			original, err := repo.GetTaskSession(ctx, sessionID)
			require.NoError(t, err)
			replacement := &models.TaskSession{
				ID: sessionID, TaskID: taskID,
				State: models.TaskSessionStateWaitingForInput,
			}
			replace := func(ctx context.Context) error {
				require.NoError(t, repo.DeleteTaskSession(ctx, original))
				for range 8 {
					result, err := repo.RunAgentDeliveryRetirementBatch(ctx, models.AgentDeliveryRetirementBatchOptions{MaxCandidates: 1})
					require.NoError(t, err)
					if result.Completed == 1 {
						break
					}
				}
				require.NoError(t, repo.CreateTaskSession(ctx, replacement), "A must finish retirement before B can reuse its ID")
				require.NotEqual(t, original.QueueIncarnationID, replacement.QueueIncarnationID)
				return nil
			}
			manager := &mockAgentManager{
				getExecutionIDForSessionFunc: func(context.Context, string) (string, error) { return "original-execution", nil },
			}
			if stage == "stop" {
				manager.stopAgentWithReasonFunc = func(ctx context.Context, _ string, _ string, _ bool) error {
					return replace(ctx)
				}
			}
			svc := createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), manager)
			svc.executor = withTestCapabilities(executor.NewExecutor(manager, repo, testLogger(), executor.ExecutorConfig{}))
			if stage == "authorization" {
				// The session is replaced after authorization read and approved A.
				svc.SetSessionAccessSnapshotChecker(func(ctx context.Context, id string) (*models.TaskSession, error) {
					authorized, err := repo.GetTaskSession(ctx, id)
					if err != nil {
						return nil, err
					}
					return authorized, replace(ctx)
				})
			}
			require.ErrorIs(t, svc.DeleteSession(ctx, sessionID), models.ErrTaskSessionNotFound)
			actual, err := repo.GetTaskSession(ctx, sessionID)
			require.NoError(t, err)
			require.Equal(t, replacement.QueueIncarnationID, actual.QueueIncarnationID)
			if stage == "authorization" {
				require.Empty(t, manager.stopAgentWithReasonArgs)
			}
		})
	}
}

func TestDeleteSessionLetsStreamFinishWhileStopOwnsDeletion(t *testing.T) {
	const taskID, sessionID, executionID = "task-drain-delete", "session-drain-delete", "execution-drain-delete"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	repo := setupTestRepo(t)
	seedTaskAndSession(t, repo, taskID, sessionID, models.TaskSessionStateWaitingForInput)
	stopEntered, streamFinished, acknowledge := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var svc *Service
	manager := &mockAgentManager{
		getExecutionIDForSessionFunc: func(context.Context, string) (string, error) { return executionID, nil },
		stopAgentWithReasonFunc: func(ctx context.Context, _ string, _ string, _ bool) error {
			select {
			case <-stopEntered:
				return context.Canceled
			default:
				close(stopEntered)
			}
			select {
			case <-acknowledge:
				return svc.CheckSessionDeletionAdmission(ctx, sessionID, executionID, true)
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	svc = createTestServiceWithAgent(repo, newMockStepGetter(), newMockTaskRepo(), manager)
	svc.executor = withTestCapabilities(executor.NewExecutor(manager, repo, testLogger(), executor.ExecutorConfig{}))

	deleted := make(chan error, 1)
	go func() { deleted <- svc.DeleteSession(ctx, sessionID) }()
	waitForDeletionStep(t, ctx, stopEntered, "runtime stop")
	go func() {
		svc.handleAgentStreamEvent(ctx, &lifecycle.AgentStreamEventPayload{
			TaskID: taskID, SessionID: sessionID, ExecutionID: executionID,
			Data: &lifecycle.AgentStreamEventData{Type: streams.EventTypeBackgroundWorkUpdated},
		})
		close(streamFinished)
	}()
	waitForDeletionStep(t, ctx, streamFinished, "stream drain while runtime stop is pending")
	_, err := repo.GetTaskSession(ctx, sessionID)
	require.NoError(t, err, "session must still exist before the drain ACK")
	require.ErrorIs(t, svc.DeleteSession(ctx, sessionID), ErrSessionDeletionInProgress)
	require.ErrorIs(t, svc.StopExecution(ctx, executionID, "competing stop", true), ErrSessionDeletionInProgress)
	require.ErrorIs(t, svc.StopSessionSynchronously(ctx, sessionID, "competing stop", true), ErrSessionDeletionInProgress)
	require.ErrorIs(t, svc.CancelTaskExecution(ctx, taskID, "competing task stop", true), ErrSessionDeletionInProgress)
	require.ErrorIs(t, svc.ResetAgentContext(ctx, sessionID), ErrSessionDeletionInProgress)
	preserved, err := repo.GetTaskSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, models.TaskSessionStateWaitingForInput, preserved.State)
	require.ErrorIs(t, svc.CheckSessionDeletionAdmission(ctx, sessionID, executionID, true), ErrSessionDeletionInProgress)
	close(acknowledge)
	select {
	case err := <-deleted:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("deletion did not finish after the stream drained")
	}
	_, err = repo.GetTaskSession(ctx, sessionID)
	require.ErrorIs(t, err, models.ErrTaskSessionNotFound)
}

func waitForDeletionStep(t *testing.T, ctx context.Context, done <-chan struct{}, step string) {
	t.Helper()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", step, ctx.Err())
	}
}
