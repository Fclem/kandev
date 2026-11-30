package lifecycle

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agent/executor"
	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
)

// dispatchProbeExecutor runs onStop when the runtime receives the stop, the
// point after which a backend restart can no longer know whether agentctl
// accepted the disposal.
type dispatchProbeExecutor struct {
	*MockExecutor
	onStop func(*ExecutorInstance)
}

func (e *dispatchProbeExecutor) StopInstance(ctx context.Context, instance *ExecutorInstance, force bool) error {
	e.onStop(instance)
	return e.MockExecutor.StopInstance(ctx, instance, force)
}

// A detached standalone deletion records its exact attempt before the stop
// is dispatched. A restart after agentctl accepted the disposal but before its
// receipt commits finds the fence, so adoption cannot select that owner and
// the receipt can still complete the exact attempt.
func TestDetachedStandaloneDeletionPersistsAttemptBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	repo, _ := openRetentionLifecycleRepository(t, filepath.Join(t.TempDir(), "delivery.db"))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: "task", Title: "Delete detached owner"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: "session", TaskID: "task"}))
	require.NoError(t, repo.UpsertExecutorRunning(ctx, &models.ExecutorRunning{
		SessionID: "session", TaskID: "task", AgentExecutionID: "execution", Runtime: executor.NameStandalone,
		Status: models.ExecutorRunningStatusRunning, Metadata: map[string]interface{}{metadataAgentctlProducerID: "producer"},
	}))
	var dispatched *ExecutorInstance
	backend := &dispatchProbeExecutor{MockExecutor: &MockExecutor{name: executor.NameStandalone}}
	backend.onStop = func(instance *ExecutorInstance) {
		dispatched = instance
		row, err := repo.GetExecutorRunningBySessionID(context.Background(), "session")
		require.NoError(t, err)
		attempt, err := loadExecutionTeardown(row)
		require.NoError(t, err)
		require.NotNil(t, attempt, "the stop was dispatched before its attempt was durable")
		require.Equal(t, instance.teardownRequest, attempt.disposalRequest())

		correlation := &RecoveryCorrelationResult{Winners: map[string]*agentctl.InstanceInfo{
			"session": {ID: "execution", SessionID: "session", Status: "running"},
		}}
		guardStandaloneRecoveryCandidates(correlation, map[string]*models.ExecutorRunning{"session": row}, nil)
		require.Empty(t, correlation.Winners, "a restarted backend could adopt the owner being deleted")
	}
	manager, _ := newRuntimeSelectionManager(t, backend)
	manager.SetExecutorRunningWriter(repo)
	var dead string
	manager.backgroundWorkProducerDisposed = func(_ context.Context, _, producer string) error {
		dead = producer
		return nil
	}
	session, err := repo.GetTaskSession(ctx, "session")
	require.NoError(t, err)
	ctx = WithSessionDeletionIdentity(ctx, session)

	require.ErrorIs(t, manager.StopAgentWithReason(ctx, "execution", StopReasonSessionDeleted, true), ErrExecutionTeardownClosing)
	require.NotNil(t, dispatched)
	require.NoError(t, dispatched.producerDisposed(ctx, "session", types.TeardownResult{
		InstanceID: "execution", TeardownRequest: dispatched.teardownRequest, State: types.TeardownDisposed, Reaped: true,
	}))
	require.Equal(t, "producer", dead)
	row, err := repo.GetExecutorRunningBySessionID(ctx, "session")
	require.NoError(t, err)
	attempt, err := loadExecutionTeardown(row)
	require.NoError(t, err)
	require.True(t, attempt != nil && attempt.Disposed, "the receipt did not complete the exact attempt")
}

// An instance whose disposal is stopping or closing exposes only the process
// ledger, which may not list the instance-level attempt. Its status alone must
// keep it out of adoption.
func TestRetainedTeardownCandidateRejectsStoppingAndClosingInstances(t *testing.T) {
	for _, status := range []string{"stopping", "closing"} {
		require.ErrorIs(t, checkRetainedTeardownCandidate(&agentctl.InstanceInfo{ID: "execution", Status: status}),
			ErrExecutionTeardownClosing, status)
	}
	require.NoError(t, checkRetainedTeardownCandidate(&agentctl.InstanceInfo{ID: "execution", Status: "running"}))
}
