package lifecycle

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agentctl "github.com/kandev/kandev/internal/agent/runtime/agentctl"
	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/events"
	"github.com/kandev/kandev/internal/events/bus"
	"github.com/kandev/kandev/internal/task/models"
	tasksqlite "github.com/kandev/kandev/internal/task/repository/sqlite"
	v1 "github.com/kandev/kandev/pkg/api/v1"
)

// @covers AC-AGENTS-BACKGROUND-WORK-012.6
func TestLegacyInspectionCommitSerializesWithNativeReset(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo, _ := runOwnerTestRepository(t)
	seedLaunchProducerSession(t, repo, &models.ExecutorRunning{TaskID: "task-1", SessionID: "session-1"})
	admitted, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	delivery := &pausedLegacyInspectionAdmission{Repository: repo, admitted: admitted, resume: resume}
	mgr := newTestManager(t)
	mock := newRestartMockAgentctlServer(t, false, false)
	mock.modelState = restartDefaultModelState()
	resetRequest := make(chan struct{})
	mock.onReset = func() { close(resetRequest) }
	client := createTestClient(t, mock.server.URL)
	t.Cleanup(client.Close)
	require.NoError(t, client.StreamUpdates(ctx, func(agentctl.AgentEvent) {}, nil, nil))
	execution := &AgentExecution{
		ID: "exec-legacy-reset", TaskID: "task-1", SessionID: "session-1", AgentProfileID: "profile-1",
		ACPSessionID: "native-a", AgentCommand: "auggie --model test", Status: v1.AgentStatusRunning,
		WorkspacePath: "/workspace", sessionInitialized: true, agentctl: client,
		promptDoneCh: make(chan PromptCompletionSignal, 1), DeliveryIncarnationID: "incarnation",
	}
	require.NoError(t, mgr.executionStore.Add(execution))
	mgr.SetLegacyInspectionRecorder(func(ctx context.Context, obs streams.WorkloadRunObservation, taskID, sessionID string) (streams.WorkloadRunObservation, error) {
		return recordLegacyInspectionFixture(ctx, repo, obs, taskID, sessionID)
	})

	event := legacyNativeInspection("native-a", "omp:existing", streams.RunStateRunning, 1, false)
	projected := make(chan error, 1)
	go func() {
		projected <- mgr.streamManager.processPreparedAgentEvent(ctx, execution, client, delivery, event, 0)
	}()
	select {
	case <-admitted:
	case <-ctx.Done():
		t.Fatal("legacy inspection did not reach admission")
	}
	reset := make(chan error, 1)
	go func() { reset <- mgr.ResetAgentContext(ctx, execution.ID) }()
	select {
	case <-resetRequest:
	case <-ctx.Done():
		t.Fatal("reset did not reach the native peer")
	}
	select {
	case err := <-reset:
		require.NoError(t, err)
		t.Error("reset committed before the admitted legacy workload write")
		reset <- nil
	case <-time.After(time.Second):
	}
	release()
	require.NoError(t, <-projected)
	require.NoError(t, <-reset)
	assertLegacyInspectionAfterReset(t, mgr, execution, repo)
}

func assertLegacyInspectionAfterReset(t *testing.T, mgr *Manager, execution *AgentExecution, repo *tasksqlite.Repository) {
	t.Helper()
	ctx := t.Context()
	work, err := repo.GetBackgroundWorkload(ctx, execution.SessionID, "omp:existing")
	require.NoError(t, err)
	require.NotNil(t, work, "same-binding observation must apply")
	require.Equal(t, string(streams.RunStateRunning), work.State)
	for _, event := range []preparedAgentEvent{
		legacyNativeInspection("native-a", "omp:stale", streams.RunStateRunning, 1, false),
		legacyNativeInspection("native-a", "omp:existing", streams.RunStateCompleted, 2, false),
		legacyNativeInspection("native-a", "omp:existing", streams.RunStateRunning, 3, true),
	} {
		require.NoError(t, mgr.streamManager.processPreparedAgentEvent(ctx, execution, nil, repo, event, 0))
	}
	stale, err := repo.GetBackgroundWorkload(ctx, execution.SessionID, "omp:stale")
	require.NoError(t, err)
	require.Nil(t, stale)
	require.NoError(t, mgr.streamManager.processPreparedAgentEvent(ctx, execution, nil, repo,
		legacyNativeInspection("reset-session-456", "omp:new-context", streams.RunStateRunning, 1, false), 0))
	require.NoError(t, mgr.streamManager.processPreparedAgentEvent(ctx, execution, nil, repo,
		legacyNativeInspection("native-a", "omp:new-context", streams.RunStateCompleted, 2, false), 0))
	successor, err := repo.GetBackgroundWorkload(ctx, execution.SessionID, "omp:new-context")
	require.NoError(t, err)
	require.Equal(t, string(streams.RunStateRunning), successor.State)

	publications := 0
	mgr.eventPublisher.eventBus.(*MockEventBus).OnPublish = func(subject string, _ *bus.Event) {
		if subject != events.BuildBackgroundWorkUpdatedSubject(execution.SessionID) {
			return
		}
		publications++
		if execution.nativeBinding.TryLock() {
			execution.nativeBinding.Unlock()
		} else {
			t.Error("workload publication held the reset binding gate")
		}
	}
	work, err = repo.GetBackgroundWorkload(ctx, execution.SessionID, "omp:existing")
	require.NoError(t, err)
	require.Equal(t, int64(1), work.AdapterRevision, "stale and unqualified retirement updates must not apply")
	require.NoError(t, mgr.streamManager.processPreparedAgentEvent(ctx, execution, nil, repo,
		legacyNativeInspection("native-a", "omp:existing", streams.RunStateUnknown, 2, true), 0))
	work, err = repo.GetBackgroundWorkload(ctx, execution.SessionID, "omp:existing")
	require.NoError(t, err)
	require.Equal(t, string(streams.RunStateUnknown), work.State, "qualified retired-scope observation must apply")
	require.Equal(t, 1, publications)
}

func legacyNativeInspection(native, workID string, state streams.RunState, revision int64, retiring bool) preparedAgentEvent {
	return preparedAgentEvent{event: agentctl.AgentEvent{
		Type: streams.EventTypeBackgroundWorkUpdated, SessionID: native,
		BackgroundWork: &streams.WorkloadRunObservation{
			WorkID: workID, Kind: streams.WorkloadKindShell, State: state, Revision: revision,
			NativeSessionID: native, InspectionOnly: true, RequiresCurrentNativeSession: true, ScopeRetirement: retiring,
		},
	}}
}

type pausedLegacyInspectionAdmission struct {
	*tasksqlite.Repository
	admitted chan<- struct{}
	resume   <-chan struct{}
}

func (r *pausedLegacyInspectionAdmission) AuthorizeInspectionObservation(ctx context.Context, sessionID string,
	obs streams.WorkloadRunObservation, admission models.InspectionAdmission,
) (bool, error) {
	ok, err := r.Repository.AuthorizeInspectionObservation(ctx, sessionID, obs, admission)
	close(r.admitted)
	select {
	case <-r.resume:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return ok, err
}

func recordLegacyInspectionFixture(ctx context.Context, repo *tasksqlite.Repository, obs streams.WorkloadRunObservation,
	taskID, sessionID string,
) (streams.WorkloadRunObservation, error) {
	work, _, err := repo.ApplyInspectionObservation(ctx, sessionID, obs.WorkID, nil,
		models.InspectionWriteFacts{QueueIncarnationID: obs.QueueIncarnationID},
		func(_ *models.BackgroundWorkload, _ models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			return &models.BackgroundWorkload{
				ID: obs.WorkID, TaskID: taskID, SessionID: sessionID, Kind: string(obs.Kind), State: string(obs.State),
				Revision: obs.Revision, AdapterRevision: obs.Revision, InspectionOnly: true,
			}, nil, true
		})
	if work == nil {
		return streams.WorkloadRunObservation{}, err
	}
	return obs, err
}
