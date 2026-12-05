package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agent/executor"
	"github.com/kandev/kandev/internal/agentctl/types"
	"github.com/kandev/kandev/internal/task/models"
	v1 "github.com/kandev/kandev/pkg/api/v1"
	"github.com/stretchr/testify/require"
)

func TestIdleActivityRecoveryKeepsPromptAndOwnershipFences(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalidate func(*AgentExecution)
	}{
		{"active prompt", func(e *AgentExecution) { e.dispatchedPromptPending.Store(true) }},
		{"running turn", func(e *AgentExecution) { e.Status = v1.AgentStatusRunning }},
		{"successor prompt", func(e *AgentExecution) { e.promptGeneration++ }},
		{"new activity", func(e *AgentExecution) { e.markAgentActivity() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, e, backend, identity := newIdleActivitySuspensionFixture(t)
			tc.invalidate(e)
			require.ErrorIs(t, mgr.SuspendIdle(t.Context(), identity), ErrIdleSuspensionRejected)
			require.Empty(t, backend.stoppedID, "the runtime must remain untouched behind an invalidated fence")
			e.dispatchedPromptPending.Store(false)
			e.Status = v1.AgentStatusReady
			identity.PromptGeneration = e.promptGenerationSnapshot()
			identity.ActivityEpoch = e.promptActivityEpochSnapshot()
			require.NoError(t, mgr.SuspendIdle(t.Context(), identity), "positive control: the settled current owner can suspend")
			require.Equal(t, e.ID, backend.stoppedID)
		})
	}
}

func newIdleActivitySuspensionFixture(t *testing.T) (*Manager, *AgentExecution, *runOwnerRecoveryExecutor, IdleSuspensionIdentity) {
	t.Helper()
	ctx := t.Context()
	repo := newSettingsSourceRecoveryRepository(t, "task", "session")
	workspace, err := repo.GetWorkspace(ctx, "workspace-task")
	require.NoError(t, err)
	workspace.ACPIdleSuspensionEnabled = true
	require.NoError(t, repo.UpdateWorkspace(ctx, workspace))
	workspace, err = repo.GetWorkspace(ctx, workspace.ID)
	require.NoError(t, err)
	mgr := newTestManager(t)
	mgr.SetExecutorRunningWriter(repo)
	backend := &runOwnerRecoveryExecutor{MockExecutor: MockExecutor{name: executor.NameStandalone}}
	mgr.executorRegistry = NewExecutorRegistry(mgr.logger)
	mgr.executorRegistry.Register(backend)
	e := createTestExecution("execution", "task", "session")
	e.RuntimeName, e.Status, e.standaloneInstanceID = executor.NameStandalone, v1.AgentStatusReady, e.ID
	e.promptGeneration, e.promptActivityEpoch = 3, 5
	require.NoError(t, mgr.executionStore.Add(e))
	require.NoError(t, mgr.persistExecutorRunningResult(ctx, e))
	row, err := repo.GetExecutorRunningBySessionID(ctx, e.SessionID)
	require.NoError(t, err)
	row.ResumeToken = "preserved-conversation"
	require.NoError(t, repo.UpsertExecutorRunning(ctx, row))
	return mgr, e, backend, IdleSuspensionIdentity{ExecutionID: e.ID, SessionID: e.SessionID,
		WorkspaceID: workspace.ID, PolicyUpdatedAt: workspace.UpdatedAt, PromptGeneration: 3, ActivityEpoch: 5}
}

func TestGuardedNonDockerIdleResumeRequiresCompletedSuspension(t *testing.T) {
	mgr, e, _, identity := newIdleActivitySuspensionFixture(t)
	ctx := t.Context()
	store := mgr.runningWriter.(idleSuspensionInventory)
	e.teardownAttempt.Store(&executionTeardownAttempt{
		Request: types.TeardownRequest{AttemptID: "idle-stop", ProducerID: "child", Intent: types.TeardownRetained},
		Reason:  StopReasonIdleSuspension, HardDeadline: time.Now().Add(time.Minute), IdleSuspension: &identity,
		Confirmed: true,
	})
	require.NoError(t, mgr.persistExecutorRunningResult(ctx, e))
	require.NoError(t, store.CompareAndSetExecutorRunningIdleSuspension(ctx, e.SessionID, e.ID, time.Time{},
		models.ExecutorIdleSuspensionNone, models.ExecutorIdleSuspensionInProgress))
	require.ErrorIs(t, mgr.ensureDurableExecutionSelectionCompatible(ctx, e.SessionID, "", "", true), ErrExecutionTeardownClosing)

	require.NoError(t, store.CompareAndSetExecutorRunningIdleSuspension(ctx, e.SessionID, e.ID, time.Time{},
		models.ExecutorIdleSuspensionInProgress, models.ExecutorIdleSuspensionSuspended))
	require.NoError(t, mgr.ensureDurableExecutionSelectionCompatible(ctx, e.SessionID, "", "", true))
}

func TestRestartedIdleSuspensionUsesPersistedDisposal(t *testing.T) {
	t.Run("closing", func(t *testing.T) { testRestartedIdleSuspension(t, types.TeardownTerminal, false) })
	t.Run("disposed", func(t *testing.T) { testRestartedIdleSuspension(t, types.TeardownTerminal, true) })
	t.Run("retained Docker", func(t *testing.T) { testRestartedIdleSuspension(t, types.TeardownRetained, true) })
}

func testRestartedIdleSuspension(t *testing.T, intent types.TeardownIntent, confirmed bool) {
	mgr, e, backend, identity := newIdleActivitySuspensionFixture(t)
	if intent == types.TeardownRetained {
		e.RuntimeName, e.ContainerID = executor.NameDocker, "retained-container"
	}
	ctx := t.Context()
	store := mgr.runningWriter.(idleSuspensionInventory)
	row, err := store.GetExecutorRunningBySessionID(ctx, e.SessionID)
	require.NoError(t, err)
	claimed, err := store.ClaimExecutorRunningIdleSuspension(
		ctx, e.SessionID, e.ID, row.UpdatedAt, identity.WorkspaceID, identity.PolicyUpdatedAt,
	)
	require.NoError(t, err)
	require.True(t, claimed)
	var incarnation string
	if intent == types.TeardownRetained {
		session, err := mgr.runningWriter.(interface {
			GetTaskSession(context.Context, string) (*models.TaskSession, error)
		}).GetTaskSession(ctx, e.SessionID)
		require.NoError(t, err)
		incarnation = session.QueueIncarnationID
		e.setMetadataValue(metadataAgentctlProducerID, "original-child")
	}
	e.teardownAttempt.Store(&executionTeardownAttempt{
		Request: types.TeardownRequest{AttemptID: "idle-stop", ProducerID: "original-child", Intent: intent},
		Reason:  StopReasonIdleSuspension, HardDeadline: time.Now().Add(time.Minute), IdleSuspension: &identity,
		Confirmed: confirmed, Disposed: confirmed && intent == types.TeardownTerminal,
		ControlIncarnationID: incarnation,
	})
	require.NoError(t, mgr.persistExecutorRunningResult(ctx, e))
	mgr.executionStore.Remove(e.ID)
	// Policy was checked before the original stop was admitted. A later policy
	// edit must not discard the admitted teardown or resurrect a disposed owner.
	identity.PolicyUpdatedAt = identity.PolicyUpdatedAt.Add(time.Minute)
	identity.RequireCurrentPolicy = true
	err = mgr.SuspendIdle(ctx, identity)
	current, readErr := store.GetExecutorRunningBySessionID(ctx, e.SessionID)
	require.NoError(t, readErr)
	require.Equal(t, "preserved-conversation", current.ResumeToken)
	require.Empty(t, backend.stoppedID, "never issue a separate stop for an admitted guarded attempt")
	if confirmed {
		require.NoError(t, err)
		require.Equal(t, models.ExecutorIdleSuspensionSuspended, current.IdleSuspensionState)
		if intent == types.TeardownRetained {
			require.Equal(t, e.ContainerID, current.ContainerID)
			require.NoError(t, mgr.ensureDurableExecutionSelectionCompatible(ctx, e.SessionID, "", "", false))
			mgr.executorRegistry.Register(&MockExecutor{name: executor.NameDocker})
			closing, err := mgr.startupDockerTeardownRecords(ctx)
			require.NoError(t, err)
			require.Empty(t, closing, "a completed retained idle stop must not restore a teardown fence at the next startup")
		}
		return
	}
	require.ErrorIs(t, err, ErrExecutionTeardownClosing)
	require.Equal(t, models.ExecutorIdleSuspensionInProgress, current.IdleSuspensionState)
}
