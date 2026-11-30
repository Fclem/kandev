package sqlite

import (
	"context"
	"testing"

	"github.com/kandev/kandev/internal/task/models"
)

// The sweeper applies an inspection effect from its retained payload, which
// never carries the callback-resolved origin, and may win before the live
// callback runs. The same-epoch origin validated at admission is persisted
// with the effect, so the sweeper's write fills it even with no settled
// launch submission, and the losing live callback has nothing left to do.
func TestSweeperAppliesAdmissionOriginPersistedWithEffect(t *testing.T) {
	repo := newObservationRepo(t)
	ctx := context.Background()
	event := observationDeliveryEvent(t, 1, runningObservation("native-1"))
	projectObservation(t, repo, event, models.InspectionAdmission{
		LiveNativeSessionID: "native-1", LiveOriginTurnID: "turn-launch",
	})
	ref := &models.BackgroundWorkObservationRef{StreamID: event.StreamID, Sequence: event.Sequence}
	facts := models.InspectionWriteFacts{ProducerID: observationProducerID}
	decide := func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
		return &models.BackgroundWorkload{
			ID: "omp:job", SessionID: observationSessionID, Kind: "shell", Title: "sleep 3", State: "running",
			Revision: 1, AdapterRevision: 1, InspectionOnly: true, OriginSubmissionID: "submission-unsettled",
		}, nil, true
	}

	swept, changed, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide)
	if err != nil || !changed || swept == nil {
		t.Fatalf("sweeper apply = %+v, %v, %v", swept, changed, err)
	}
	if swept.OriginTurnID != "turn-launch" {
		t.Fatalf("sweeper-applied origin = %q, want the admission-time same-epoch origin", swept.OriginTurnID)
	}
	live, changed, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide)
	if err != nil || changed || live != nil {
		t.Fatalf("live callback after the sweep = %+v, %v, %v; want a no-op", live, changed, err)
	}
}
