package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

// Inspection observations (OMP jobs) carry an adapter revision. These tests
// drive the real service and SQLite store; the frames are synthetic.

type inspectionFixture struct {
	svc       *Service
	taskID    string
	sessionID string
	workID    string
}

func newInspectionFixture(t *testing.T) *inspectionFixture {
	t.Helper()
	svc, _, repo := createTestService(t)
	ctx := context.Background()
	f := &inspectionFixture{
		svc: svc, taskID: uuid.New().String(),
		sessionID: uuid.New().String(), workID: "omp:" + uuid.New().String(),
	}
	wsID := uuid.New().String()
	require.NoError(t, repo.CreateWorkspace(ctx, &models.Workspace{ID: wsID, Name: "WS"}))
	require.NoError(t, repo.CreateTask(ctx, &models.Task{ID: f.taskID, WorkspaceID: wsID, Title: "Task"}))
	require.NoError(t, repo.CreateTaskSession(ctx, &models.TaskSession{ID: f.sessionID, TaskID: f.taskID}))
	// Observations are stamped with this attach's epoch, so they are fresh.
	_, err := repo.CommitBackgroundWorkAttachBoundary(ctx, models.BackgroundWorkAttachBoundary{
		SessionID: f.sessionID, ProducerID: "producer-a", Epoch: 1, Generation: 1,
	})
	require.NoError(t, err)
	return f
}

func (f *inspectionFixture) observe(t *testing.T, state streams.RunState, revision int64, mutate ...func(*streams.WorkloadRunObservation)) streams.WorkloadRunObservation {
	t.Helper()
	obs := streams.WorkloadRunObservation{
		WorkID: f.workID, RunID: f.workID, Kind: streams.WorkloadKindShell, Title: "sleep 3",
		State: state, SourceCallID: "call-a", Revision: revision, InspectionOnly: true,
		RequiresCurrentNativeSession: true, NativeSessionID: "native-1", ProducerID: "producer-a", AttachEpoch: 1,
		LaunchSubmissionID: "submission-1",
	}
	if state.IsTerminal() {
		finished := time.Now().UTC()
		obs.FinishedAt = &finished
	}
	for _, m := range mutate {
		m(&obs)
	}
	committed, err := f.svc.RecordBackgroundWorkloadObservationWithResult(context.Background(), obs, f.taskID, f.sessionID)
	require.NoError(t, err)
	return committed
}

func (f *inspectionFixture) row(t *testing.T) *models.BackgroundWorkload {
	t.Helper()
	row, err := f.svc.backgroundWork.GetBackgroundWorkload(context.Background(), f.sessionID, f.workID)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}

func TestInspectionOnlyObservationAppliesOnlyNewerAdapterRevisions(t *testing.T) {
	f := newInspectionFixture(t)
	f.observe(t, streams.RunStateUnknown, 2)
	first := f.row(t)
	// A delayed, older running@1 must not replace unknown@2.
	f.observe(t, streams.RunStateRunning, 1)
	row := f.row(t)
	require.Equal(t, string(streams.RunStateUnknown), row.State)
	require.Equal(t, int64(2), row.AdapterRevision)
	require.Equal(t, first.Revision, row.Revision, "a dropped observation must not advance the public revision")
	require.True(t, row.InspectionOnly)
	require.Equal(t, "producer-a", row.OwnerProducerID)
	require.Equal(t, "submission-1", row.OriginSubmissionID)
}

func TestInspectionOnlyTerminalPrecedence(t *testing.T) {
	f := newInspectionFixture(t)
	f.observe(t, streams.RunStateRunning, 1)
	// The producer's verified death fences it and settles its rows.
	ctx := context.Background()
	require.NoError(t, f.svc.backgroundWork.InstallBackgroundWorkOwnerFence(ctx, f.sessionID, "producer-a"))
	_, _, err := f.svc.backgroundWork.SettleBackgroundWorkProducerPage(ctx, f.sessionID, "producer-a", time.Now().UTC())
	require.NoError(t, err)
	require.Equal(t, string(streams.RunStateEnded), f.row(t).State)

	// A delayed real completed@2 may replace ended.
	before := f.row(t).Revision
	f.observe(t, streams.RunStateCompleted, 2, func(o *streams.WorkloadRunObservation) {
		o.Output = "done"
		o.ExitCode = new(0)
	})
	row := f.row(t)
	require.Equal(t, string(streams.RunStateCompleted), row.State)
	require.Equal(t, "done", row.Output)
	require.Greater(t, row.Revision, before)

	// Nothing replaces a real outcome, and a later unknown is ignored.
	f.observe(t, streams.RunStateUnknown, 3)
	f.observe(t, streams.RunStateFailed, 4)
	row = f.row(t)
	require.Equal(t, string(streams.RunStateCompleted), row.State)
	require.Equal(t, int64(4), row.AdapterRevision)
}

func TestInspectionOnlyEqualRevisionOnlyFillsOrigin(t *testing.T) {
	f := newInspectionFixture(t)
	f.observe(t, streams.RunStateRunning, 1)
	before := f.row(t)
	require.Empty(t, before.OriginTurnID)
	f.observe(t, streams.RunStateCompleted, 1, func(o *streams.WorkloadRunObservation) { o.OriginTurnID = "turn-1" })
	row := f.row(t)
	require.Equal(t, string(streams.RunStateRunning), row.State, "an equal revision may only fill an unset origin")
	require.Equal(t, "turn-1", row.OriginTurnID)
	require.Greater(t, row.Revision, before.Revision, "origin enrichment advances the public revision")
}

func TestInspectionOnlyTruncatedWithoutOutputKeepsFlag(t *testing.T) {
	for _, state := range []streams.RunState{streams.RunStateCompleted, streams.RunStateRunning, streams.RunStateUnknown} {
		t.Run(string(state), func(t *testing.T) {
			f := newInspectionFixture(t)
			f.observe(t, state, 1, func(o *streams.WorkloadRunObservation) { o.OutputTruncated = true })
			row := f.row(t)
			require.True(t, row.OutputTruncated, "the size fallback flag was dropped on a %s row", state)
			require.Empty(t, row.Output)
		})
	}
}

func TestInspectionOnlyRowsAreNotCancellableWork(t *testing.T) {
	f := newInspectionFixture(t)
	f.observe(t, streams.RunStateRunning, 1)
	open, err := f.svc.SessionHasOpenCancellableBackgroundWork(context.Background(), f.sessionID)
	require.NoError(t, err)
	require.False(t, open, "an inspection-only row must not make an idle cancel reconcile")

	ordinary := streams.WorkloadRunObservation{
		WorkID: "claude:" + uuid.New().String(), Kind: streams.WorkloadKindShell, Title: "x",
		State: streams.RunStateRunning, Revision: 1,
	}
	require.NoError(t, f.svc.RecordBackgroundWorkloadObservation(context.Background(), ordinary, f.taskID, f.sessionID))
	open, err = f.svc.SessionHasOpenCancellableBackgroundWork(context.Background(), f.sessionID)
	require.NoError(t, err)
	require.True(t, open, "an ordinary running workload is still cancellable work")
}
