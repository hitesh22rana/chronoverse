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
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(`
		UPDATE %s
		SET schedule_quiesced_at = now(), schedule_quiesced_generation = 1
		WHERE id = $1
	`, postgres.TableWorkflows), workflowID); execErr != nil {
		t.Fatalf("seed quiescence: %v", execErr)
	}

	// Clear failure: an UPDATE fault on workflows refuses the
	// quiescence clear inside the scheduling transaction, rolling the
	// whole schedule back.
	if _, execErr := pg.Exec(ctx, `
		CREATE OR REPLACE FUNCTION cv_test_fail_statement() RETURNS trigger
		LANGUAGE plpgsql AS $body$
		BEGIN
			RAISE EXCEPTION 'injected statement failure on %', TG_TABLE_NAME;
		END;
		$body$
	`); execErr != nil {
		t.Fatalf("create fault function: %v", execErr)
	}
	triggerName := "cv_test_" + fixtureTag()
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s
		BEFORE UPDATE ON %s
		FOR EACH ROW EXECUTE FUNCTION cv_test_fail_statement()
	`, triggerName, postgres.TableWorkflows)); execErr != nil {
		t.Fatalf("install fault trigger: %v", execErr)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cleanupCancel()
		if _, execErr := pg.Exec(cleanupCtx, fmt.Sprintf(
			`DROP TRIGGER IF EXISTS %s ON %s`, triggerName, postgres.TableWorkflows,
		)); execErr != nil {
			t.Errorf("drop fault trigger: %v", execErr)
		}
	})
	if _, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "clear-fault:automatic-job", 1); err == nil {
		t.Fatal("ScheduleJob succeeded despite quiescence-clear fault")
	}
	if count := countWorkflowJobs(ctx, t, pg, workflowID); count != 0 {
		t.Fatalf("jobs after clear fault = %d, want rollback to none", count)
	}
}

// TestIntegrationScheduleJobReplayPreservesQuiescence is the regression
// test for an old retry hiding a stopped schedule: schedule a job,
// record quiescence (its successor could not be scheduled), then replay
// the original request through both the ledger-replay path and, after
// expiring the idempotency record, the existing-job upsert path.
// Neither replay creates a job, so neither may clear quiescence. A
// fresh automatic job still clears it.
func TestIntegrationScheduleJobReplayPreservesQuiescence(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	userID, workflowID := seedIsolatedWorkflow(ctx, t, pg)
	const key = "replay-preserves:automatic-job"

	jobID, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1)
	if err != nil || jobID == "" {
		t.Fatalf("ScheduleJob = %q, %v; want accepted job", jobID, err)
	}
	seedQuiescence := func() {
		t.Helper()
		if _, execErr := pg.Exec(ctx, fmt.Sprintf(`
			UPDATE %s
			SET schedule_quiesced_at = now(), schedule_quiesced_generation = 1
			WHERE id = $1
		`, postgres.TableWorkflows), workflowID); execErr != nil {
			t.Fatalf("seed quiescence: %v", execErr)
		}
	}
	quiesced := func() bool {
		t.Helper()
		var at *time.Time
		if scanErr := pg.QueryRow(ctx, fmt.Sprintf(
			`SELECT schedule_quiesced_at FROM %s WHERE id = $1`, postgres.TableWorkflows,
		), workflowID).Scan(&at); scanErr != nil {
			t.Fatalf("read quiescence: %v", scanErr)
		}
		return at != nil
	}

	// Ledger replay of the original request.
	seedQuiescence()
	replayedID, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1)
	if err != nil || replayedID != jobID {
		t.Fatalf("ledger replay = %q, %v; want original job %q", replayedID, err, jobID)
	}
	if !quiesced() {
		t.Fatal("ledger replay cleared recorded quiescence")
	}

	// Expire the idempotency record so the replay takes the
	// existing-job upsert path instead.
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(`
		UPDATE %s
		SET expires_at = (clock_timestamp() AT TIME ZONE 'utc') - interval '1 hour'
		WHERE idempotency_key = $1
	`, postgres.TableCommandIdempotencyKeys), key); execErr != nil {
		t.Fatalf("expire idempotency record: %v", execErr)
	}
	replayedID, err = repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1)
	if err != nil || replayedID != jobID {
		t.Fatalf("upsert replay = %q, %v; want original job %q", replayedID, err, jobID)
	}
	if !quiesced() {
		t.Fatal("existing-job upsert replay cleared recorded quiescence")
	}
	if count := countWorkflowJobs(ctx, t, pg, workflowID); count != 1 {
		t.Fatalf("jobs after replays = %d, want still 1", count)
	}

	// A fresh automatic job re-establishes scheduling and clears.
	freshAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := repo.ScheduleJob(ctx, workflowID, userID, freshAt, "AUTOMATIC", "fresh:automatic-job", 1); err != nil {
		t.Fatalf("fresh ScheduleJob: %v", err)
	}
	if quiesced() {
		t.Fatal("fresh automatic job did not clear recorded quiescence")
	}
}

// TestIntegrationAutomaticSlotIsGenerationScoped is the regression test
// for a canceled prior-generation job blocking its replacement: an
// overlapping edit, rebuild or terminate/reactivate bumps the
// generation, and the new generation must be able to schedule the same
// instant the canceled job held.
func TestIntegrationAutomaticSlotIsGenerationScoped(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	userID, workflowID := seedIsolatedWorkflow(ctx, t, pg)

	firstID, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "gen1:automatic-job", 1)
	if err != nil || firstID == "" {
		t.Fatalf("generation 1 ScheduleJob = %q, %v", firstID, err)
	}
	// Cancel the prior-generation job and bump the generation, as an
	// overlapping edit / rebuild / terminate+reactivate does.
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET status = 'CANCELED' WHERE id = $1`, postgres.TableJobs,
	), firstID); execErr != nil {
		t.Fatalf("cancel prior job: %v", execErr)
	}
	if _, execErr := pg.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET generation = 2 WHERE id = $1`, postgres.TableWorkflows,
	), workflowID); execErr != nil {
		t.Fatalf("bump generation: %v", execErr)
	}
	secondID, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "gen2:automatic-job", 2)
	if err != nil || secondID == "" || secondID == firstID {
		t.Fatalf("generation 2 same-instant ScheduleJob = %q, %v; want fresh job", secondID, err)
	}
	// Same generation, same instant, different identity still conflicts.
	if _, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", "gen2-dupe:automatic-job", 2); err == nil {
		t.Fatal("same-generation duplicate slot succeeded, want conflict")
	}
}
