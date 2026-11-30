package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/kandev/kandev/internal/task/models"
)

// Origin resolution prefers the settled launch submission over the live
// same-epoch generation fallback the observation carries, and never replaces
// a stored origin.
func TestInspectionOriginPrefersSettledSubmissionAndKeepsStoredOrigin(t *testing.T) {
	for _, engine := range []string{"SQLite", "Postgres"} {
		t.Run(engine, func(t *testing.T) { testInspectionOriginPrecedence(t, newObservationRepoFor(t, engine)) })
	}
}

func testInspectionOriginPrecedence(t *testing.T, repo *Repository) {
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := repo.db.Exec(repo.db.Rebind(`
		INSERT INTO agent_delivery_submissions (id, session_id, incarnation_id, harness_generation, owner_generation,
			payload_hash, state, payload, created_at, updated_at, terminal_turn_id)
		VALUES ('submission-1', ?, ?, 1, 1, 'hash', 'completed', '{}', ?, ?, 'turn-submission')`),
		observationSessionID, observationIncarnation, now, now); err != nil {
		t.Fatal(err)
	}
	apply := func(work *models.BackgroundWorkload) *models.BackgroundWorkload {
		t.Helper()
		stored, _, err := repo.ApplyInspectionObservation(ctx, observationSessionID, work.ID, nil, models.InspectionWriteFacts{},
			func(existing *models.BackgroundWorkload, _ models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
				if existing != nil {
					next := *existing
					next.Revision++
					next.AdapterRevision++
					if next.OriginTurnID == "" {
						next.OriginTurnID = work.OriginTurnID
					}
					return &next, nil, true
				}
				return work, nil, true
			})
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}

	fresh := apply(&models.BackgroundWorkload{
		ID: "omp:fresh", SessionID: observationSessionID, Kind: "shell", Title: "sleep 3", State: "running",
		Revision: 1, AdapterRevision: 1, InspectionOnly: true, OriginSubmissionID: "submission-1",
		OriginTurnID: "turn-generation",
	})
	if fresh.OriginTurnID != "turn-submission" {
		t.Fatalf("fresh origin = %q, want the settled submission's turn", fresh.OriginTurnID)
	}

	// A row stored before the submission settled keeps its origin.
	if _, err := repo.db.Exec(repo.db.Rebind(`UPDATE agent_delivery_submissions SET terminal_turn_id = '' WHERE id = 'submission-1'`)); err != nil {
		t.Fatal(err)
	}
	stored := apply(&models.BackgroundWorkload{
		ID: "omp:stored", SessionID: observationSessionID, Kind: "shell", Title: "sleep 3", State: "running",
		Revision: 1, AdapterRevision: 1, InspectionOnly: true, OriginSubmissionID: "submission-1",
		OriginTurnID: "turn-generation",
	})
	if stored.OriginTurnID != "turn-generation" {
		t.Fatalf("unsettled origin = %q, want the generation fallback", stored.OriginTurnID)
	}
	if _, err := repo.db.Exec(repo.db.Rebind(`UPDATE agent_delivery_submissions SET terminal_turn_id = 'turn-submission' WHERE id = 'submission-1'`)); err != nil {
		t.Fatal(err)
	}
	if again := apply(&models.BackgroundWorkload{ID: "omp:stored"}); again.OriginTurnID != "turn-generation" {
		t.Fatalf("stored origin = %q, want it kept", again.OriginTurnID)
	}
}
