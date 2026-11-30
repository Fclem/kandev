package sqlite

import (
	"context"
	"testing"

	"github.com/kandev/kandev/internal/task/models"
)

// The sweeper applies an inspection effect from its frozen payload, which
// lacks the callback-only origin, before the live callback runs. The live
// callback then finds the effect completed: with no settled launch
// submission, it still fills the same-epoch origin it resolved, once, and
// only while the effect's session incarnation is current.
func TestLiveOriginEnrichesEffectCompletedBySweeper(t *testing.T) {
	for _, reincarnated := range []bool{false, true} {
		name := "current incarnation"
		if reincarnated {
			name = "session reincarnated"
		}
		t.Run(name, func(t *testing.T) {
			repo := newObservationRepo(t)
			ctx := context.Background()
			event := observationDeliveryEvent(t, 1, runningObservation("native-1"))
			projectObservation(t, repo, event, models.InspectionAdmission{LiveNativeSessionID: "native-1"})
			ref := &models.BackgroundWorkObservationRef{StreamID: event.StreamID, Sequence: event.Sequence}
			facts := models.InspectionWriteFacts{ProducerID: observationProducerID}
			decide := func(*models.BackgroundWorkload, models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
				return &models.BackgroundWorkload{
					ID: "omp:job", SessionID: observationSessionID, Kind: "shell", Title: "sleep 3", State: "running",
					Revision: 1, AdapterRevision: 1, InspectionOnly: true, OriginSubmissionID: "submission-unsettled",
				}, nil, true
			}
			swept, _, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide)
			if err != nil || swept == nil || swept.OriginTurnID != "" {
				t.Fatalf("sweeper apply = %+v, %v", swept, err)
			}
			if reincarnated {
				seedAgentDeliveryTestSession(t, repo, observationSessionID, "incarnation-b")
			}

			facts.LiveOriginTurnID = "turn-launch"
			live, changed, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide)
			if err != nil {
				t.Fatal(err)
			}
			if reincarnated {
				if live != nil || changed {
					t.Fatalf("enrichment crossed a session reincarnation: %+v", live)
				}
				return
			}
			if live == nil || !changed || live.OriginTurnID != "turn-launch" || live.Revision <= swept.Revision {
				t.Fatalf("live callback after the sweep = %+v, %v; want the origin filled at a new revision", live, changed)
			}
			again, changed, err := repo.ApplyInspectionObservation(ctx, observationSessionID, "omp:job", ref, facts, decide)
			if err != nil || changed || again != nil {
				t.Fatalf("second enrichment = %+v, %v, %v; want a no-op", again, changed, err)
			}
		})
	}
}
