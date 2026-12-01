package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/agentctl/types/streams"
	"github.com/kandev/kandev/internal/task/models"
)

const observationProducerID = "producer-a"

func producerObservation(state streams.RunState, revision int64, epoch uint64) streams.WorkloadRunObservation {
	obs := runningObservation("native-1")
	obs.State = state
	obs.Revision = revision
	obs.AttachEpoch = epoch
	obs.ProducerID = observationProducerID
	return obs
}

// applyProducerObservation applies obs the way the task service does: the
// stale or fenced judgement turns a nonterminal state into unknown or ended.
func applyProducerObservation(
	t *testing.T, repo *Repository, obs streams.WorkloadRunObservation, ref *models.BackgroundWorkObservationRef,
) *models.BackgroundWorkload {
	t.Helper()
	facts := models.InspectionWriteFacts{ProducerID: obs.ProducerID, AttachEpoch: obs.AttachEpoch, Nonterminal: !obs.State.IsTerminal()}
	work, _, err := repo.ApplyInspectionObservation(context.Background(), observationSessionID, obs.WorkID, ref, facts,
		func(existing *models.BackgroundWorkload, writeCtx models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			state := obs.State
			switch {
			case state.IsTerminal():
			case writeCtx.Fenced:
				state = streams.RunStateEnded
			case writeCtx.Stale:
				state = streams.RunStateUnknown
			}
			next := &models.BackgroundWorkload{
				ID: obs.WorkID, SessionID: observationSessionID, Kind: "shell", Title: obs.Title,
				State: string(state), Revision: 1, AdapterRevision: obs.Revision, InspectionOnly: true,
				OwnerProducerID: obs.ProducerID,
			}
			if existing != nil {
				if existing.AdapterRevision >= obs.Revision {
					return nil, nil, false
				}
				next.Revision = existing.Revision + 1
			}
			return next, nil, true
		})
	if err != nil {
		t.Fatal(err)
	}
	return work
}

func commitBoundary(t *testing.T, repo *Repository, epoch, generation uint64) bool {
	t.Helper()
	committed, err := repo.CommitBackgroundWorkAttachBoundary(context.Background(), models.BackgroundWorkAttachBoundary{
		SessionID: observationSessionID, ProducerID: observationProducerID, InstanceID: "execution-1",
		StreamID: observationStreamID, Epoch: epoch, Generation: generation,
	})
	if err != nil {
		t.Fatal(err)
	}
	return committed
}

// A nonterminal observation stamped below the committed boundary, at or
// below K while the boundary is pending, or received historically is stale
// and leaves the row unknown; a real outcome settles whatever its epoch.
func TestInspectionFreshnessBoundary(t *testing.T) {
	repo := newObservationRepo(t)
	commitBoundary(t, repo, 3, 1)
	if work := applyProducerObservation(t, repo, producerObservation(streams.RunStateRunning, 1, 2), nil); work.State != string(streams.RunStateUnknown) {
		t.Fatalf("observation below the boundary = %s, want unknown", work.State)
	}
	if work := applyProducerObservation(t, repo, producerObservation(streams.RunStateRunning, 2, 3), nil); work.State != string(streams.RunStateRunning) {
		t.Fatalf("observation at the boundary = %s, want running", work.State)
	}

	aged, err := repo.BeginBackgroundWorkProducerTransportLoss(context.Background(), observationSessionID, observationProducerID, 2)
	if err != nil || len(aged) != 1 || aged[0].State != string(streams.RunStateUnknown) {
		t.Fatalf("transport loss aged = %+v, %v; want the running row unknown", aged, err)
	}
	if work := applyProducerObservation(t, repo, producerObservation(streams.RunStateRunning, 3, 3), nil); work.State != string(streams.RunStateUnknown) {
		t.Fatalf("observation at K while pending = %s, want unknown", work.State)
	}
	if commitBoundary(t, repo, 2, 1) {
		t.Fatal("a superseded attach's late boundary commit applied")
	}
	if !commitBoundary(t, repo, 4, 3) {
		t.Fatal("the next attach's boundary did not commit")
	}
	if commitBoundary(t, repo, 3, 4) {
		t.Fatal("a later reconnect generation moved the producer's attach epoch backwards")
	}
	if work := applyProducerObservation(t, repo, producerObservation(streams.RunStateRunning, 4, 4), nil); work.State != string(streams.RunStateRunning) {
		t.Fatalf("observation under the new boundary = %s, want running", work.State)
	}
	if work := applyProducerObservation(t, repo, producerObservation(streams.RunStateCompleted, 5, 1), nil); work.State != string(streams.RunStateCompleted) {
		t.Fatalf("an old real outcome = %s, want it to settle", work.State)
	}
}

// A historical nonterminal observation is stale whatever its epoch.
func TestHistoricalObservationIsStale(t *testing.T) {
	repo := newObservationRepo(t)
	commitBoundary(t, repo, 3, 1)
	obs := producerObservation(streams.RunStateRunning, 1, 9)
	event := observationDeliveryEvent(t, 1, obs)
	projectObservation(t, repo, event, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
	ref := &models.BackgroundWorkObservationRef{StreamID: event.StreamID, Sequence: event.Sequence}
	if work := applyProducerObservation(t, repo, obs, ref); work == nil || work.State != string(streams.RunStateUnknown) {
		t.Fatalf("historical observation = %+v, want an unknown row", work)
	}
}

// The death fence is durable and final: a fenced producer's nonterminal
// observation is stored as ended, its open rows settle page by page, and a
// successor's rows are never touched.
func TestOwnerFenceAndProducerSettlement(t *testing.T) {
	repo := newObservationRepo(t)
	ctx := context.Background()
	commitBoundary(t, repo, 1, 1)
	applyProducerObservation(t, repo, producerObservation(streams.RunStateRunning, 1, 1), nil)
	successor := producerObservation(streams.RunStateRunning, 1, 1)
	successor.WorkID, successor.ProducerID = "omp:successor", "producer-b"
	if committed, err := repo.CommitBackgroundWorkAttachBoundary(ctx, models.BackgroundWorkAttachBoundary{
		SessionID: observationSessionID, ProducerID: successor.ProducerID, InstanceID: "execution-b",
		StreamID: observationStreamID, Epoch: 1, Generation: 2,
	}); err != nil || !committed {
		t.Fatalf("successor boundary: committed=%v, err=%v", committed, err)
	}
	applyProducerObservation(t, repo, successor, nil)

	if err := repo.InstallBackgroundWorkOwnerFence(ctx, observationSessionID, observationProducerID); err != nil {
		t.Fatal(err)
	}
	fence, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkOwnerSettledEffectKey(observationProducerID, observationStreamID))
	if err != nil || fence == nil || fence.Sequence != 0 {
		t.Fatalf("owner_settled effect = %+v, %v; want it at sequence 0", fence, err)
	}
	if commitBoundary(t, repo, 2, 2) {
		t.Fatal("an attach boundary revived a fenced producer")
	}
	late := producerObservation(streams.RunStateRunning, 2, 2)
	late.WorkID = "omp:late"
	if work := applyProducerObservation(t, repo, late, nil); work.State != string(streams.RunStateEnded) {
		t.Fatalf("fenced nonterminal observation = %s, want ended", work.State)
	}

	settled, more, err := repo.SettleBackgroundWorkProducerPage(ctx, observationSessionID, observationProducerID, time.Now().UTC())
	if err != nil || more || len(settled) != 1 || settled[0].ID != "omp:job" || settled[0].State != string(streams.RunStateEnded) {
		t.Fatalf("settled = %+v, more %v, %v; want only the dead producer's open row ended", settled, more, err)
	}
	other, err := repo.GetBackgroundWorkload(ctx, observationSessionID, "omp:successor")
	if err != nil || other.State != string(streams.RunStateRunning) {
		t.Fatalf("successor row = %+v, %v; want it untouched", other, err)
	}
	candidates, err := repo.ListBackgroundWorkProducerCandidates(ctx)
	if err != nil || len(candidates) != 1 || candidates[0].ProducerID != "producer-b" {
		t.Fatalf("candidates = %+v, %v; want only the successor", candidates, err)
	}
}

func TestProducerFenceSettlesPendingOwnerAcrossStreams(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) { testProducerFenceSettlesPendingOwner(t, engine) })
	}
}

func TestTransportLossFencesLateFirstAttach(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			repo := newObservationRepoFor(t, engine)
			ctx := t.Context()
			if _, err := repo.BeginBackgroundWorkProducerTransportLoss(ctx, observationSessionID, observationProducerID, 2); err != nil {
				t.Fatal(err)
			}
			if commitBoundary(t, repo, 4, 1) {
				t.Fatal("late first attach made the superseded epoch fresh")
			}
			if !commitBoundary(t, repo, 5, 2) {
				t.Fatal("the current attach could not establish freshness")
			}
		})
	}
}

// A verified death can be decided before the producer's first observation
// reaches SQL. The fence must still commit, so the first authenticated
// observation inherits it and cannot leave a live workload for a dead owner.
func TestVerifiedDeathBeforeFirstReceiptFencesProducer(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			repo := newObservationRepoFor(t, engine)
			ctx := t.Context()
			if err := repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, observationSessionID, observationProducerID, "old-incarnation"); !errors.Is(err, models.ErrExecutionRotated) {
				t.Fatalf("refusal for old session incarnation: %v", err)
			}
			if producer, err := repo.GetBackgroundWorkProducer(ctx, observationSessionID, observationProducerID); err != nil || producer != nil {
				t.Fatalf("old absence installed a producer on the replacement: %+v, %v", producer, err)
			}
			if err := repo.InstallBackgroundWorkOwnerFenceForIncarnation(ctx, observationSessionID, observationProducerID, observationIncarnation); err != nil {
				t.Fatal(err)
			}
			obs := producerObservation(streams.RunStateRunning, 1, 1)
			event := observationDeliveryEvent(t, 1, obs)
			pending, _ := projectObservation(t, repo, event, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
			if !pending {
				t.Fatal("the first authenticated observation was not admitted")
			}
			fence, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkOwnerSettledEffectKey(observationProducerID, observationStreamID))
			if err != nil || fence == nil {
				t.Fatalf("first receipt did not inherit the settled producer's fence: %+v, %v", fence, err)
			}
			ref := &models.BackgroundWorkObservationRef{StreamID: event.StreamID, Sequence: event.Sequence}
			row := applyProducerObservation(t, repo, obs, ref)
			if row == nil || row.State != string(streams.RunStateEnded) {
				t.Fatalf("nonterminal observation after a verified death = %+v, want ended", row)
			}
		})
	}
}

func testProducerFenceSettlesPendingOwner(t *testing.T, engine string) {
	t.Helper()
	repo := newObservationRepoFor(t, engine)
	ctx := t.Context()
	commitBoundary(t, repo, 1, 1)
	const rollover = "second-stream"
	if ok, err := repo.CommitBackgroundWorkAttachBoundary(ctx, models.BackgroundWorkAttachBoundary{
		SessionID: observationSessionID, ProducerID: observationProducerID, InstanceID: "execution-1",
		StreamID: rollover, Epoch: 2, Generation: 2,
	}); !ok || err != nil {
		t.Fatalf("rollover boundary = %t, %v", ok, err)
	}
	admission := models.InspectionAdmission{LiveNativeSessionID: "native-1"}
	owner := producerObservation(streams.RunStateRunning, 1, 1)
	other := owner
	other.ProducerID, other.WorkID = "producer-b", "omp:successor"
	_, ownerEffect := projectObservation(t, repo, observationDeliveryEvent(t, 1, owner), admission)
	_, otherEffect := projectObservation(t, repo, observationDeliveryEvent(t, 2, other), admission)
	if err := repo.InstallBackgroundWorkOwnerFence(ctx, observationSessionID, observationProducerID); err != nil {
		t.Fatal(err)
	}
	for _, streamID := range []string{observationStreamID, rollover} {
		fence, err := repo.GetAgentDeliveryEffect(ctx, models.BackgroundWorkOwnerSettledEffectKey(owner.ProducerID, streamID))
		if err != nil || fence.Sequence != 0 || fence.IncarnationID != observationIncarnation {
			t.Fatalf("fence for %q = %+v, %v", streamID, fence, err)
		}
	}
	rows, more, err := repo.SettleBackgroundWorkProducerEffects(ctx, observationSessionID, observationProducerID,
		func(_ *models.BackgroundWorkload, obs streams.WorkloadRunObservation, taskID, sessionID string, judgement models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			if !judgement.Fenced {
				t.Fatal("producer settlement did not see its committed fence")
			}
			return &models.BackgroundWorkload{ID: obs.WorkID, TaskID: taskID, SessionID: sessionID, Kind: "shell", State: "ended"}, nil, true
		})
	if err != nil || more || len(rows) != 1 || rows[0].ID != owner.WorkID {
		t.Fatalf("settled effects = %+v / more=%t / %v; want only %s", rows, more, err, owner.WorkID)
	}
	for _, item := range []*models.AgentDeliveryEffect{ownerEffect, otherEffect} {
		want := models.DeliveryEffectPending
		if item == ownerEffect {
			want = models.DeliveryEffectCompleted
		}
		got, err := repo.GetAgentDeliveryEffect(ctx, item.EffectKey)
		if err != nil || got.State != want {
			t.Fatalf("effect %q = %+v, %v; want %s", item.EffectKey, got, err, want)
		}
	}
}

func TestProducerDiscoveryIncludesExactPendingOnlyOwner(t *testing.T) {
	repo := newObservationRepo(t)
	commitBoundary(t, repo, 3, 1)
	obs := producerObservation(streams.RunStateRunning, 1, 9)
	obs.ProducerID = "historical-owner"
	event := observationDeliveryEvent(t, 1, obs)
	projectObservation(t, repo, event, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
	candidates, err := repo.ListBackgroundWorkProducerCandidates(t.Context())
	if err != nil || len(candidates) != 1 || candidates[0].ProducerID != obs.ProducerID {
		t.Fatalf("producers = %+v, %v; want only the producer with pending work", candidates, err)
	}
}

func TestHistoricalReceiptFillsOnlyBlankProducerIdentity(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) {
			repo := newObservationRepoFor(t, engine)
			ctx := t.Context()
			if _, err := repo.BeginBackgroundWorkProducerTransportLoss(ctx, observationSessionID, observationProducerID, 7); err != nil {
				t.Fatal(err)
			}
			obs := producerObservation(streams.RunStateRunning, 1, 19)
			first := observationDeliveryEvent(t, 1, obs)
			wrong := models.InspectionAdmission{LiveNativeSessionID: "native-1", ProducerID: "other", InstanceID: "not-authorized"}
			projectObservation(t, repo, first, wrong)
			owner, err := repo.GetBackgroundWorkProducer(ctx, observationSessionID, observationProducerID)
			if err != nil || owner == nil || owner.InstanceID != "" || owner.StreamID != "" {
				t.Fatalf("mismatched descriptor registered owner evidence: %+v, %v", owner, err)
			}
			second := observationDeliveryEvent(t, 2, obs)
			admission := models.InspectionAdmission{LiveNativeSessionID: "native-1", ProducerID: observationProducerID, InstanceID: "exact"}
			projectObservation(t, repo, second, admission)
			third := observationDeliveryEvent(t, 1, obs)
			third.StreamID = "another-stream"
			admission.InstanceID = "different-instance"
			projectObservation(t, repo, third, admission)
			owner, err = repo.GetBackgroundWorkProducer(ctx, observationSessionID, observationProducerID)
			if err != nil || owner == nil || owner.InstanceID != "exact" || owner.StreamID != observationStreamID ||
				owner.TransitionGeneration != 7 || owner.LastEpoch != 0 || owner.FreshEpoch != 0 ||
				owner.BoundaryPending != 1 || owner.SettledAt != nil {
				t.Fatalf("historical projection changed evidence beyond blank identity: %+v, %v", owner, err)
			}
		})
	}
}

// Session-wide settlement leaves OMP rows to their producer's settlement.
func TestSessionSettlementSkipsProducerRows(t *testing.T) {
	repo := newObservationRepo(t)
	ctx := t.Context()
	commitBoundary(t, repo, 1, 1)
	work := applyProducerObservation(t, repo, producerObservation(streams.RunStateRunning, 1, 1), nil)
	if err := repo.UpsertBackgroundRun(ctx, &models.BackgroundRun{
		ID: work.ID, WorkloadID: work.ID, SessionID: observationSessionID, State: "running",
	}); err != nil {
		t.Fatal(err)
	}
	settled, err := repo.SettleBackgroundWorkloads(ctx, observationSessionID, time.Now().UTC())
	if err != nil || len(settled) != 0 {
		t.Fatalf("session-wide settlement = %+v, %v; want no OMP row", settled, err)
	}
	run, err := repo.GetBackgroundRun(ctx, observationSessionID, work.ID)
	if err != nil || run.State != "running" {
		t.Fatalf("session-wide settlement changed the producer's run: %+v / %v", run, err)
	}
}
