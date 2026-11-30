package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/task/repository/repoerrors"
)

const (
	observationSessionID   = "session-observation"
	observationIncarnation = "incarnation-observation"
	observationStreamID    = "stream-observation"
)

func newObservationRepo(t *testing.T) *Repository {
	t.Helper()
	return newObservationRepoFor(t, "SQLite")
}

func newObservationRepoFor(t *testing.T, engine string) *Repository {
	t.Helper()
	repo := newRetentionTestRepo(t, engine)
	seedAgentDeliveryTestSession(t, repo, observationSessionID, observationIncarnation)
	return repo
}

func observationDeliveryEvent(t *testing.T, sequence int64, obs streams.WorkloadRunObservation) *models.AgentDeliveryEvent {
	t.Helper()
	obs.InspectionOnly = true
	payload, err := json.Marshal(streams.AgentEvent{Type: streams.EventTypeBackgroundWorkUpdated, BackgroundWork: &obs})
	if err != nil {
		t.Fatal(err)
	}
	return &models.AgentDeliveryEvent{
		SessionID: observationSessionID, IncarnationID: observationIncarnation, HarnessGeneration: 1,
		StreamID: observationStreamID, Sequence: sequence, EventType: streams.EventTypeBackgroundWorkUpdated,
		Payload: payload, ReceivedAt: time.Now().UTC(),
	}
}

func runningObservation(nativeSessionID string) streams.WorkloadRunObservation {
	return streams.WorkloadRunObservation{
		WorkID: "omp:job", RunID: "omp:job", Kind: streams.WorkloadKindShell, Title: "sleep 3",
		State: streams.RunStateRunning, Revision: 1, RequiresCurrentNativeSession: true,
		NativeSessionID: nativeSessionID, ProducerID: "producer-a", LaunchSubmissionID: "submission-1",
	}
}

func projectObservation(
	t *testing.T, repo *Repository, event *models.AgentDeliveryEvent, admission models.InspectionAdmission,
) (bool, *models.AgentDeliveryEffect) {
	t.Helper()
	ctx := context.Background()
	if _, err := repo.ReceiveAgentDeliveryEvent(ctx, event, event.Sequence-1); err != nil {
		t.Fatal(err)
	}
	pending, err := repo.ProjectInspectionDeliveryEvent(ctx, event, nil, admission)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence))
	if err != nil {
		t.Fatal(err)
	}
	return pending, effect
}

// The projector decides once, inside the projection transaction: an
// authorized observation gets a pending effect that records the session
// incarnation and arms the sweeper; a rejected one gets the same effect
// already completed.
func TestInspectionProjectorDisposition(t *testing.T) {
	retired := runningObservation("native-2")
	retired.ScopeRetirement = true
	retiredRunning := retired
	retired.State = streams.RunStateUnknown
	cases := []struct {
		name      string
		obs       streams.WorkloadRunObservation
		admission models.InspectionAdmission
		want      bool
	}{
		{"current native session", runningObservation("native-1"), models.InspectionAdmission{LiveNativeSessionID: "native-1"}, true},
		{"old native session", runningObservation("native-0"), models.InspectionAdmission{LiveNativeSessionID: "native-1"}, false},
		{"stale stream owner", runningObservation("native-1"), models.InspectionAdmission{LiveNativeSessionID: "native-1", StaleOwner: true}, false},
		{"retirement in allowlist", retired, models.InspectionAdmission{LiveNativeSessionID: "native-1"}, true},
		{"retirement outside allowlist", retiredRunning, models.InspectionAdmission{LiveNativeSessionID: "native-1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newObservationRepo(t)
			armed := 0
			repo.SetBackgroundWorkObservationArm(func() { armed++ })
			pending, effect := projectObservation(t, repo, observationDeliveryEvent(t, 1, tc.obs), tc.admission)
			if pending != tc.want {
				t.Fatalf("pending = %v, want %v", pending, tc.want)
			}
			wantState := models.DeliveryEffectCompleted
			if tc.want {
				wantState = models.DeliveryEffectPending
			}
			if effect.State != wantState || effect.EffectType != models.DeliveryBackgroundWorkObservationEffectType ||
				effect.IncarnationID != observationIncarnation {
				t.Fatalf("effect = %+v, want state %s with the session incarnation", effect, wantState)
			}
			if (armed == 1) != tc.want {
				t.Fatalf("sweeper armed %d times for pending=%v", armed, tc.want)
			}
		})
	}
}

// Without a live execution the projector validates the native handle against
// the committed native binding of the event's own delivery owner, never the
// executor row that currently carries the session ID: that row may be missing
// or already rotated to a successor's handle.
func TestInspectionProjectorUsesDeliveryOwnerNativeBindingWithoutLiveExecution(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		for _, executorToken := range []string{"", "native-2"} {
			t.Run(engine+" executor token "+executorToken, func(t *testing.T) {
				testDeliveryOwnerNativeBinding(t, newObservationRepoFor(t, engine), executorToken)
			})
		}
	}
}

func testDeliveryOwnerNativeBinding(t *testing.T, repo *Repository, executorToken string) {
	if err := repo.CreateHarnessSessionGeneration(context.Background(), &models.HarnessSessionGeneration{
		SessionID: observationSessionID, IncarnationID: observationIncarnation, Generation: 1,
		NativeSessionID: "native-1", AgentType: "omp", CreationReason: "test",
	}); err != nil {
		t.Fatal(err)
	}
	if executorToken != "" {
		seedObservationExecutorToken(t, repo, executorToken)
	}
	if pending, _ := projectObservation(t, repo, observationDeliveryEvent(t, 1, runningObservation("native-1")), models.InspectionAdmission{}); !pending {
		t.Fatal("the delivery owner's matching observation was rejected")
	}
	for i, handle := range []string{"native-0", "native-2"} {
		event := observationDeliveryEvent(t, int64(i+2), runningObservation(handle))
		if pending, _ := projectObservation(t, repo, event, models.InspectionAdmission{}); pending {
			t.Fatalf("an observation on %s was authorized", handle)
		}
	}
}

func seedObservationExecutorToken(t *testing.T, repo *Repository, token string) {
	t.Helper()
	now := time.Now().UTC()
	var taskID string
	if err := repo.db.Get(&taskID, repo.db.Rebind(`SELECT task_id FROM task_sessions WHERE id = ?`), observationSessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.Exec(repo.db.Rebind(`
		INSERT INTO executors_running (id, session_id, task_id, executor_id, resume_token, created_at, updated_at)
		VALUES ('running-1', ?, ?, 'executor-1', ?, ?, ?)`), observationSessionID, taskID, token, now, now); err != nil {
		t.Fatal(err)
	}
}

// An applicator applies only a pending effect whose session incarnation is
// still current, and completes the effect in the same transaction; a second
// applicator finds it completed and writes nothing.
func TestApplyObservationEffectCompletesOnceAndChecksIncarnation(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) { testApplyObservationEffectOnce(t, newObservationRepoFor(t, engine)) })
	}
}

func testApplyObservationEffectOnce(t *testing.T, repo *Repository) {
	ctx := context.Background()
	event := observationDeliveryEvent(t, 1, runningObservation("native-1"))
	projectObservation(t, repo, event, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
	ref := &models.BackgroundWorkObservationRef{StreamID: event.StreamID, Sequence: event.Sequence}
	decide := func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
		return &models.BackgroundWorkload{
			ID: "omp:job", SessionID: observationSessionID, Kind: "shell", Title: "sleep 3", State: "running",
			Revision: 1, AdapterRevision: 1, InspectionOnly: true,
		}, nil, true
	}
	facts := models.InspectionWriteFacts{ProducerID: observationProducerID}
	work, changed, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide)
	if err != nil || work == nil || !changed {
		t.Fatalf("first apply = %+v, %v, %v; want the row written", work, changed, err)
	}
	// Keep this committed row while the textual session ID changes incarnation.
	published := work
	authorized, err := repo.GetTaskSession(ctx, observationSessionID)
	if err != nil || authorized == nil {
		t.Fatalf("session for authorization = %+v, %v", authorized, err)
	}
	if work, _, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide); err != nil || work != nil {
		t.Fatalf("second apply = %+v, %v; want a no-op on the completed effect", work, err)
	}

	reincarnated := observationDeliveryEvent(t, 2, runningObservation("native-1"))
	projectObservation(t, repo, reincarnated, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
	seedAgentDeliveryTestSession(t, repo, observationSessionID, "incarnation-b")
	if published.QueueIncarnationID != observationIncarnation {
		t.Fatalf("delayed publication incarnation = %q, want %q", published.QueueIncarnationID, observationIncarnation)
	}
	for _, id := range []string{"", "omp:job"} {
		snapshot, err := repo.ReadBackgroundWorkSnapshot(ctx, authorized, id, true)
		if !errors.Is(err, repoerrors.ErrTaskNotFound) || len(snapshot.Workloads) != 0 || snapshot.QueueIncarnationID != "" {
			t.Fatalf("read authorized under previous incarnation = %+v, %v", snapshot, err)
		}
	}
	ref = &models.BackgroundWorkObservationRef{StreamID: reincarnated.StreamID, Sequence: reincarnated.Sequence}
	if work, _, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide); err != nil || work != nil {
		t.Fatalf("apply after reincarnation = %+v, %v; want a no-op", work, err)
	}
	effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(ref.StreamID, ref.Sequence))
	if err != nil || effect.State != models.DeliveryEffectCompleted {
		t.Fatalf("effect after reincarnation = %+v, %v; want completed as a no-op", effect, err)
	}
	if pending, err := repo.ListPendingBackgroundWorkObservations(ctx, models.BackgroundWorkObservationRef{}, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %+v, %v; want none", pending, err)
	}
}

func TestBackgroundWorkPendingEffectCannotFollowProductionSessionReuse(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			testBackgroundWorkPendingEffectAcrossDeletion(t, newObservationRepoFor(t, engine))
		})
	}
}

func testBackgroundWorkPendingEffectAcrossDeletion(t *testing.T, repo *Repository) {
	t.Helper()
	ctx := t.Context()
	original, err := repo.GetTaskSession(ctx, observationSessionID)
	if err != nil {
		t.Fatal(err)
	}
	event := observationDeliveryEvent(t, 1, runningObservation("native-1"))
	projectObservation(t, repo, event, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
	captured, err := repo.ListPendingBackgroundWorkObservations(ctx, models.BackgroundWorkObservationRef{}, 10)
	if err != nil || len(captured) != 1 {
		t.Fatalf("captured pending effects = %+v, %v", captured, err)
	}
	if err := repo.InstallBackgroundWorkOwnerFence(ctx, original.ID, observationProducerID); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteTaskSession(ctx, original); err != nil {
		t.Fatal(err)
	}
	replacement := &models.TaskSession{ID: original.ID, TaskID: original.TaskID}
	if err := repo.CreateTaskSession(ctx, replacement); !errors.Is(err, repoerrors.ErrAgentDeliveryIdentityRetiring) {
		t.Fatalf("session creation before retirement = %v", err)
	}
	purgeDeliveryRetirementJobs(t, repo)
	if err := repo.CreateTaskSession(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if replacement.QueueIncarnationID == original.QueueIncarnationID {
		t.Fatal("new session reused the retired incarnation")
	}
	decide := func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
		t.Fatal("applicator reached a row reducer after its session incarnation retired")
		return nil, nil, false
	}
	facts := models.InspectionWriteFacts{ProducerID: observationProducerID}
	work, _, err := repo.ApplyInspectionObservation(ctx, replacement.ID, "omp:job", &captured[0].Ref, facts, decide)
	if err != nil || work != nil {
		t.Fatalf("delayed observation applied after reuse: %+v, %v", work, err)
	}
	snapshot, err := repo.ReadBackgroundWorkSnapshot(ctx, replacement, "", false)
	if err != nil || len(snapshot.Workloads) != 0 || snapshot.QueueIncarnationID != replacement.QueueIncarnationID {
		t.Fatalf("replacement snapshot = %+v, %v", snapshot, err)
	}
}

// A row launched by a submission gets its origin turn once the submission
// settles: at write time if already settled, or by the later fill.
func TestFillBackgroundWorkOriginsFromSettledSubmission(t *testing.T) {
	repo := newObservationRepo(t)
	ctx := context.Background()
	work := &models.BackgroundWorkload{
		ID: "omp:job", SessionID: observationSessionID, Kind: "shell", Title: "sleep 3", State: "running",
		Revision: 3, AdapterRevision: 1, InspectionOnly: true, OriginSubmissionID: "submission-1",
	}
	if _, _, err := repo.ApplyInspectionObservation(ctx, observationSessionID, work.ID, nil, models.InspectionWriteFacts{},
		func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			return work, nil, true
		},
	); err != nil {
		t.Fatal(err)
	}
	if filled, err := repo.FillBackgroundWorkOrigins(ctx, observationSessionID); err != nil || len(filled) != 0 {
		t.Fatalf("fill before settlement = %+v, %v; want nothing", filled, err)
	}
	now := time.Now().UTC()
	if _, err := repo.db.Exec(repo.db.Rebind(`
		INSERT INTO agent_delivery_submissions (id, session_id, incarnation_id, harness_generation, owner_generation,
			payload_hash, state, payload, created_at, updated_at, terminal_turn_id)
		VALUES ('submission-1', ?, ?, 1, 1, 'hash', 'completed', '{}', ?, ?, 'turn-7')`),
		observationSessionID, observationIncarnation, now, now); err != nil {
		t.Fatal(err)
	}
	filled, err := repo.FillBackgroundWorkOrigins(ctx, observationSessionID)
	if err != nil || len(filled) != 1 || filled[0].OriginTurnID != "turn-7" || filled[0].Revision != 4 {
		t.Fatalf("fill after settlement = %+v, %v; want origin turn-7 at revision 4", filled, err)
	}
	if sessions, err := repo.ListSessionsWithUnresolvedBackgroundWorkOrigins(ctx, 10); err != nil || len(sessions) != 0 {
		t.Fatalf("unresolved sessions = %v, %v; want none", sessions, err)
	}
}

// Retention holds a background-work row while its observation effect is
// pending, and retires the row with its completed observation effect.
func TestRetentionRetiresCompletedObservationEffects(t *testing.T) {
	repo := newObservationRepo(t)
	ctx := context.Background()
	base := time.Date(2025, 4, 5, 6, 7, 8, 0, time.UTC)
	now := base
	repo.clockNow = func() time.Time { return now }
	admission := models.InspectionAdmission{LiveNativeSessionID: "native-1"}
	events := []*models.AgentDeliveryEvent{
		observationDeliveryEvent(t, 1, runningObservation("native-1")),
		observationDeliveryEvent(t, 2, runningObservation("native-0")),
	}
	for _, event := range events {
		event.ReceivedAt = base
		if _, err := repo.ReceiveAgentDeliveryEvent(ctx, event, event.Sequence); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ProjectInspectionDeliveryEvent(ctx, event, completedRetentionEventEffect(event), admission); err != nil {
			t.Fatal(err)
		}
	}
	now = base.Add(26 * time.Hour)
	retire := func() int64 {
		for range 3 {
			if _, err := repo.RunAgentDeliveryRetentionBatch(ctx, models.AgentDeliveryRetentionBatchOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		cursor, err := repo.GetAgentDeliveryCursor(ctx, observationStreamID)
		if err != nil {
			t.Fatal(err)
		}
		return cursor.RetiredSequence
	}
	if retired := retire(); retired != 0 {
		t.Fatalf("retired sequence = %d with a pending observation effect, want 0", retired)
	}
	ref := &models.BackgroundWorkObservationRef{StreamID: observationStreamID, Sequence: 1}
	if _, _, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, models.InspectionWriteFacts{ProducerID: observationProducerID},
		func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			return nil, nil, false
		},
	); err != nil {
		t.Fatal(err)
	}
	if retired := retire(); retired != 2 {
		t.Fatalf("retired sequence = %d after the effect completed, want 2", retired)
	}
	for _, event := range events {
		effect, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkObservationEffectKey(event.StreamID, event.Sequence))
		if err == nil && effect != nil {
			t.Fatalf("observation effect %d survived retirement: %+v", event.Sequence, effect)
		}
	}
}
