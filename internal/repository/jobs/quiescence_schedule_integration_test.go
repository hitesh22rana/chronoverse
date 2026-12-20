//nolint:testpackage // Integration tests share package-internal helpers.
package jobs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

// TestIntegrationScheduleJobAutomaticQuiescenceLockFaults covers the
// workflow-row lock and quiescence-clear branches of automatic
// scheduling: missing workflow, lock timeout, and clear failure.
func TestIntegrationScheduleJobAutomaticQuiescenceLockFaults(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	userID, workflowID := seedIsolatedWorkflow(ctx, t, pg)

	// Missing workflow: the lock read finds no row and the insert guard
	// reports the refusal.
	missingID := uuid.Must(uuid.NewV7()).String()
	if _, err := repo.ScheduleJob(ctx, missingID, userID, scheduledAt, "AUTOMATIC", "missing:automatic-job", 1); err == nil {
		t.Fatal("ScheduleJob for missing workflow succeeded, want refusal")
	}

	// Workflow row locked by another transaction: scheduling times out
	// on the lock instead of racing quiescence recording.
	lockTx, err := pg.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	if _, execErr := lockTx.Exec(ctx, fmt.Sprintf(
		`SELECT id FROM %s WHERE id = $1 FOR UPDATE`, postgres.TableWorkflows,
	), workflowID); execErr != nil {
		t.Fatalf("lock workflow row: %v", execErr)
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, err = repo.ScheduleJob(timeoutCtx, workflowID, userID, scheduledAt, "AUTOMATIC", "locked:automatic-job", 1)
	cancel()
	if err == nil {
		t.Fatal("ScheduleJob succeeded despite held workflow lock")
	}
	if rollbackErr := lockTx.Rollback(ctx); rollbackErr != nil {
		t.Fatalf("rollback lock tx: %v", rollbackErr)
	}

	// Record quiescence so the clear update touches the row.
	if _, err := pg.Exec(ctx, fmt.Sprintf(`
		UPDATE %s
		SET schedule_quiesced_at = now(), schedule_quiesced_generation = 1
		WHERE id = $1
	`, postgres.TableWorkflows), workflowID); err != nil {
		t.Fatalf("seed quiescence: %v", err)
	}

	// Clear failure: an UPDATE fault on workflows refuses the
	// quiescence clear inside the scheduling transaction, rolling the
	// whole schedule back.
	if _, err := pg.Exec(ctx, `
		CREATE OR REPLACE FUNCTION cv_test_fail_statement() RETURNS trigger
		LANGUAGE plpgsql AS $body$
		BEGIN
			RAISE EXCEPTION 'injected statement failure on %', TG_TABLE_NAME;
		END;
		$body$
	`); err != nil {
		t.Fatalf("create fault function: %v", err)
	}
	triggerName := "cv_test_" + fixtureTag()
	if _, err := pg.Exec(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s
		BEFORE UPDATE ON %s
		FOR EACH ROW EXECUTE FUNCTION cv_test_fail_statement()
	`, triggerName, postgres.TableWorkflows)); err != nil {
		t.Fatalf("install fault trigger: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()
		if _, err := pg.Exec(cleanupCtx, fmt.Sprintf(
			`DROP TRIGGER IF EXISTS %s ON %s`, triggerName, postgres.TableWorkflows,
		)); err != nil {
			t.Errorf("drop fault trigger: %v", err)
		}
	})
	if _, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "clear-fault:automatic-job", 1); err == nil {
		t.Fatal("ScheduleJob succeeded despite quiescence-clear fault")
	}
	if count := countWorkflowJobs(ctx, t, pg, workflowID); count != 0 {
		t.Fatalf("jobs after clear fault = %d, want rollback to none", count)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf(
		`DROP TRIGGER IF EXISTS %s ON %s`, triggerName, postgres.TableWorkflows,
	)); err != nil {
		t.Fatalf("drop fault trigger: %v", err)
	}

	// Replay clear failure: an accepted automatic schedule replayed
	// under the same fault must surface the clear error, not replay.
	jobID, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "replay-clear-fault:automatic-job", 1)
	if err != nil || jobID == "" {
		t.Fatalf("ScheduleJob = %q, %v; want accepted job", jobID, err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf(`
		UPDATE %s
		SET schedule_quiesced_at = now(), schedule_quiesced_generation = 1
		WHERE id = $1
	`, postgres.TableWorkflows), workflowID); err != nil {
		t.Fatalf("reseed quiescence: %v", err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s
		BEFORE UPDATE ON %s
		FOR EACH ROW EXECUTE FUNCTION cv_test_fail_statement()
	`, triggerName, postgres.TableWorkflows)); err != nil {
		t.Fatalf("reinstall fault trigger: %v", err)
	}
	if _, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "replay-clear-fault:automatic-job", 1); err == nil {
		t.Fatal("ScheduleJob replay succeeded despite quiescence-clear fault")
	}
}
