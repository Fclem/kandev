package sqlite

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kandev/kandev/internal/db"
	"github.com/kandev/kandev/internal/task/models"
	"github.com/kandev/kandev/internal/testutil"
)

// TestPostgresBackgroundWorkInspectionColumnsAndApply upgrades an old-shape
// table, replays the migrations, and applies an inspection row through the
// background-work transaction on PostgreSQL.
func TestPostgresBackgroundWorkInspectionColumnsAndApply(t *testing.T) {
	database := testutil.OpenIsolatedPostgres(t, testutil.PostgresDSNFromEnv(t))
	if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS kandev_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatalf("create kandev_meta: %v", err)
	}
	// The PostgreSQL schema always stored output_truncated as BOOLEAN.
	legacy := strings.Replace(legacyBackgroundWorkTable,
		"output_truncated INTEGER NOT NULL DEFAULT 0", "output_truncated BOOLEAN NOT NULL DEFAULT FALSE", 1)
	if _, err := database.Exec(legacy); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	repo, err := NewWithDB(database, database, nil)
	if err != nil {
		t.Fatalf("NewWithDB on postgres: %v", err)
	}
	if err := repo.runMigrations(context.Background()); err != nil {
		t.Fatalf("replay migrations: %v", err)
	}
	for _, column := range []string{"adapter_revision", "origin_submission_id", "inspection_only", "owner_producer_id"} {
		exists, err := db.ColumnExists(database, "task_session_background_work", column)
		if err != nil || !exists {
			t.Fatalf("%s column missing on postgres: exists=%v err=%v", column, exists, err)
		}
	}

	ctx := context.Background()
	wsID, taskID, sessionID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	if err := repo.CreateWorkspace(ctx, &models.Workspace{ID: wsID, Name: "WS"}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if err := repo.CreateTask(ctx, &models.Task{ID: taskID, WorkspaceID: wsID, Title: "Task"}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := repo.CreateTaskSession(ctx, &models.TaskSession{ID: sessionID, TaskID: taskID}); err != nil {
		t.Fatalf("CreateTaskSession: %v", err)
	}
	row := &models.BackgroundWorkload{
		ID: "omp:job", TaskID: taskID, SessionID: sessionID, Kind: "shell", Title: "sleep 3",
		State: "running", Revision: 1, AdapterRevision: 1, InspectionOnly: true,
		OwnerProducerID: "producer-a", OriginSubmissionID: "submission-1",
	}
	stored, changed, err := repo.ApplyInspectionObservation(ctx, sessionID, row.ID, nil, models.InspectionWriteFacts{},
		func(existing *models.BackgroundWorkload, _ models.InspectionWriteContext) (*models.BackgroundWorkload, *models.BackgroundRun, bool) {
			if existing != nil {
				t.Fatalf("existing = %+v, want none", existing)
			}
			return row, &models.BackgroundRun{ID: row.ID, WorkloadID: row.ID, SessionID: sessionID, State: "running"}, true
		})
	if err != nil || !changed || stored == nil {
		t.Fatalf("ApplyInspectionObservation = %+v, %v, %v", stored, changed, err)
	}
	got, err := repo.GetBackgroundWorkload(ctx, sessionID, row.ID)
	if err != nil || got == nil || !got.InspectionOnly || got.AdapterRevision != 1 || got.OwnerProducerID != "producer-a" {
		t.Fatalf("stored row = %+v, err %v", got, err)
	}
	open, err := repo.SessionHasOpenCancellableBackgroundWork(ctx, sessionID)
	if err != nil || open {
		t.Fatalf("SessionHasOpenCancellableBackgroundWork = %v, %v; want false for an inspection-only row", open, err)
	}
}
