//nolint:testpackage // Integration tests share package-internal helpers.
package workflows

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
	jobsrepo "github.com/hitesh22rana/chronoverse/internal/repository/jobs"
)

// quiesceFixture seeds one completed workflow and both repositories over
// the shared PostgreSQL container.
func quiesceFixture(ctx context.Context, t *testing.T, pg *postgres.Postgres, name string) (
	repo *Repository, jobs *jobsrepo.Repository, userID, workflowID string,
) {
	t.Helper()
	userID = testkit.SeedUser(ctx, t, pg, fmt.Sprintf("quiesce-%s-%s@chronoverse.test", name, fixtureTag()))
	workflowID = testkit.SeedWorkflow(ctx, t, pg, userID, "quiesce-"+name+"-"+fixtureTag())
	repo = New(&Config{FetchLimit: 20}, pg, testkit.WorkflowPayloadCipher())
	jobs = jobsrepo.New(&jobsrepo.Config{}, nil, pg, nil, nil, nil, nil)
	return repo, jobs, userID, workflowID
}

func quiescedState(ctx context.Context, t *testing.T, pg *postgres.Postgres, workflowID string) bool {
	t.Helper()
	var quiesced bool
	err := pg.QueryRow(ctx, fmt.Sprintf(
		`SELECT schedule_quiesced_at IS NOT NULL FROM %s WHERE id = $1`, postgres.TableWorkflows,
	), workflowID).Scan(&quiesced)
	if err != nil {
		t.Fatalf("read quiesced state: %v", err)
	}
	return quiesced
}

func automaticJobCount(ctx context.Context, t *testing.T, pg *postgres.Postgres, workflowID, key string) int {
	t.Helper()
	var count int
	err := pg.QueryRow(ctx, fmt.Sprintf(
		`SELECT count(*) FROM %s WHERE workflow_id = $1 AND idempotency_key = $2 AND trigger = 'AUTOMATIC'`,
		postgres.TableJobs,
	), workflowID, key).Scan(&count)
	if err != nil {
		t.Fatalf("count automatic jobs: %v", err)
	}
	return count
}

func automaticJobID(ctx context.Context, t *testing.T, pg *postgres.Postgres, workflowID, key string) string {
	t.Helper()
	var jobID string
	err := pg.QueryRow(ctx, fmt.Sprintf(`
		SELECT
			id
		FROM
			%s
		WHERE
			workflow_id = $1
			AND idempotency_key = $2
			AND trigger = 'AUTOMATIC'
	`, postgres.TableJobs), workflowID, key).Scan(&jobID)
	if err != nil {
		t.Fatalf("read automatic job: %v", err)
	}
	return jobID
}

// removeCompletedSchedulingLedgerEntry expires the completed automatic
// scheduling ledger entry for key and deletes it, as ledger cleanup
// does once the replay window lapses.
func removeCompletedSchedulingLedgerEntry(ctx context.Context, t *testing.T, pg *postgres.Postgres, workflowID, key string) {
	t.Helper()
	scope := commandidempotency.WorkflowScope(workflowID)
	operation := commandidempotency.OperationJobScheduleAutomatic
	tag, err := pg.Exec(ctx, fmt.Sprintf(`
		UPDATE %s
		SET expires_at = (clock_timestamp() AT TIME ZONE 'utc') - interval '1 hour'
		WHERE
			scope = $1
			AND operation = $2
			AND idempotency_key = $3
			AND status = 'COMPLETED'
	`, postgres.TableCommandIdempotencyKeys), scope, operation, key)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire ledger entry affected %d rows, err %v; want 1/nil", tag.RowsAffected(), err)
	}
	tag, err = pg.Exec(ctx, fmt.Sprintf(`
		DELETE FROM %s
		WHERE
			scope = $1
			AND operation = $2
			AND idempotency_key = $3
	`, postgres.TableCommandIdempotencyKeys), scope, operation, key)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("delete ledger entry affected %d rows, err %v; want 1/nil", tag.RowsAffected(), err)
	}
}

// automaticSchedulingIdentities returns the deterministic scheduling
// identity each automatic path (build, reschedule, executor successor)
// derives for generation 1.
func automaticSchedulingIdentities() map[string]func(workflowID string) string {
	return map[string]func(workflowID string) string{
		"build": func(workflowID string) string {
			return idempotency.AutomaticScheduleEventKey("workflow:" + workflowID + ":BUILD:1")
		},
		"reschedule": func(workflowID string) string {
			return idempotency.AutomaticScheduleEventKey("workflow:" + workflowID + ":RESCHEDULE:1")
		},
		"executor": func(string) string {
			return idempotency.AutomaticScheduleEventKey("job:" + uuid.Must(uuid.NewV7()).String())
		},
	}
}

// TestIntegrationQuiescenceReplaySafeAcrossPaths proves an accepted
// automatic scheduling identity can never be quiesced by a redelivery
// that recomputes no occurrence under changed timezone rules — for the
// build, reschedule and executor successor identities alike — and that
// scheduling after genuine quiescence clears it atomically.
func TestIntegrationQuiescenceReplaySafeAcrossPaths(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)

	for name, identity := range automaticSchedulingIdentities() {
		t.Run(name, func(t *testing.T) {
			repo, jobs, userID, workflowID := quiesceFixture(ctx, t, pg, name)
			key := identity(workflowID)
			if _, err := jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1); err != nil {
				t.Fatalf("ScheduleJob: %v", err)
			}
			// Redelivery under rules with no occurrence: quiescence must
			// not be recorded over the accepted job.
			applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key)
			if err != nil || applied {
				t.Fatalf("quiesce accepted identity applied=%v err=%v, want false/nil", applied, err)
			}
			if quiescedState(ctx, t, pg, workflowID) {
				t.Fatal("workflow quiesced despite pending accepted job")
			}
			if count := automaticJobCount(ctx, t, pg, workflowID, key); count != 1 {
				t.Fatalf("automatic jobs = %d, want the accepted job preserved", count)
			}
		})
	}

	t.Run("schedule after quiescence clears atomically", func(t *testing.T) {
		repo, jobs, userID, workflowID := quiesceFixture(ctx, t, pg, "recover")
		key := idempotency.AutomaticScheduleEventKey("workflow:" + workflowID + ":RESCHEDULE:1")
		applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key)
		if err != nil || !applied {
			t.Fatalf("genuine quiesce applied=%v err=%v, want true/nil", applied, err)
		}
		if !quiescedState(ctx, t, pg, workflowID) {
			t.Fatal("quiescence not recorded")
		}
		if _, err := jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1); err != nil {
			t.Fatalf("ScheduleJob after quiescence: %v", err)
		}
		if quiescedState(ctx, t, pg, workflowID) {
			t.Fatal("quiescence not cleared by scheduling transaction")
		}
		// Replay of the same command also leaves state live.
		if _, err := jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1); err != nil {
			t.Fatalf("ScheduleJob replay: %v", err)
		}
		if quiescedState(ctx, t, pg, workflowID) {
			t.Fatal("quiescence reappeared after replay")
		}
	})
}

// TestIntegrationQuiescenceSuppressedByPersistedJobAfterLedgerRemoval
// proves the persisted automatic job row alone suppresses quiescence
// once the completed scheduling ledger entry is gone. The ledger replay
// window is finite: expiry plus cleanup physically deletes the entry,
// while the job row outlives it. A redelivery of the same scheduling
// identity that then recomputes no occurrence must still not quiesce
// the workflow, for the build, reschedule and executor successor
// identities alike. Expiring the entry without deleting it would not
// isolate this branch, because the accepted check matches a completed
// ledger row regardless of its expiry.
func TestIntegrationQuiescenceSuppressedByPersistedJobAfterLedgerRemoval(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)

	for name, identity := range automaticSchedulingIdentities() {
		t.Run(name, func(t *testing.T) {
			repo, jobs, userID, workflowID := quiesceFixture(ctx, t, pg, "persisted-"+name)
			key := identity(workflowID)
			jobID, err := jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1)
			if err != nil || jobID == "" {
				t.Fatalf("ScheduleJob = %q, %v; want accepted job", jobID, err)
			}

			// Expire and delete the completed scheduling ledger entry,
			// leaving only the persisted automatic job as evidence the
			// identity was accepted.
			removeCompletedSchedulingLedgerEntry(ctx, t, pg, workflowID, key)

			// Redelivery under rules with no occurrence: the persisted
			// job alone must suppress quiescence.
			applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key)
			if err != nil || applied {
				t.Fatalf("quiesce persisted-job identity applied=%v err=%v, want false/nil", applied, err)
			}
			if quiescedState(ctx, t, pg, workflowID) {
				t.Fatal("workflow quiesced despite persisted accepted job")
			}
			if count := automaticJobCount(ctx, t, pg, workflowID, key); count != 1 {
				t.Fatalf("automatic jobs = %d, want the accepted job preserved", count)
			}
			if persistedID := automaticJobID(ctx, t, pg, workflowID, key); persistedID != jobID {
				t.Fatalf("persisted job = %q, want accepted job %q", persistedID, jobID)
			}

			// Negative control: with the job row also removed, nothing
			// evidences acceptance and the same call records
			// quiescence, proving the suppression above came from the
			// persisted job rather than fencing or fixture state.
			tag, err := pg.Exec(ctx, fmt.Sprintf(
				`DELETE FROM %s WHERE id = $1`, postgres.TableJobs,
			), jobID)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("delete persisted job affected %d rows, err %v; want 1/nil", tag.RowsAffected(), err)
			}
			applied, err = repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key)
			if err != nil || !applied {
				t.Fatalf("quiesce without evidence applied=%v err=%v, want true/nil", applied, err)
			}
			if !quiescedState(ctx, t, pg, workflowID) {
				t.Fatal("quiescence not recorded once acceptance evidence removed")
			}
		})
	}
}

// waitForWorkflowRowWaiters waits until a backend is blocked on a
// workflow-row lock while running a statement matching pattern. Observing
// the waiter in pg_stat_activity is what makes the lock-acquisition order
// in TestIntegrationQuiescenceConcurrentWithSchedule deterministic: the
// operation started first is provably queued first on the row lock the
// test holds, so it acquires the lock first once the test releases it.
func waitForWorkflowRowWaiters(ctx context.Context, t *testing.T, pg *postgres.Postgres, pattern string) {
	t.Helper()
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blockedStatementTimeout)
	defer cancel()
	for {
		var waiting int
		if err := pg.QueryRow(probeCtx, `
			SELECT
				count(*)
			FROM
				pg_stat_activity
			WHERE
				datname = current_database()
				AND pid <> pg_backend_pid()
				AND state = 'active'
				AND wait_event_type = 'Lock'
				AND regexp_replace(query, '\s+', ' ', 'g') LIKE $1
		`, pattern).Scan(&waiting); err != nil {
			t.Fatalf("probe for backends blocked in %q: %v", pattern, err)
		}
		if waiting > 0 {
			return
		}
		select {
		case <-probeCtx.Done():
			t.Fatalf("no backend blocked in %q within %s", pattern, blockedStatementTimeout)
		case <-time.After(blockedStatementPoll):
		}
	}
}

// TestIntegrationQuiescenceConcurrentWithSchedule forces both
// lock-acquisition orders between quiescence recording and automatic
// scheduling for the same identity. The test holds the workflow row lock,
// queues the two operations behind it in a known order (observed via
// pg_stat_activity), then releases: PostgreSQL grants the row lock to the
// first waiter, so each subtest exercises exactly one order. Either way
// the outcome is the accepted job with live state, never quiesced with a
// pending job; only the quiescence applied result differs by order.
func TestIntegrationQuiescenceConcurrentWithSchedule(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)

	// The two lock statements, whitespace-normalised as pg_stat_activity
	// reports them, so each waiter is identified by its own operation.
	const (
		scheduleLockPattern = "%SELECT id FROM workflows WHERE id = $1 AND user_id = $2 FOR UPDATE%"
		quiesceLockPattern  = "%SELECT generation, terminated_at, build_status FROM workflows WHERE id = $1 AND user_id = $2 FOR UPDATE%"
	)

	orders := []struct {
		name          string
		scheduleFirst bool
		wantApplied   bool
	}{
		{name: "scheduling first", scheduleFirst: true, wantApplied: false},
		{name: "quiescence first", scheduleFirst: false, wantApplied: true},
	}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			repo, jobs, userID, workflowID := quiesceFixture(ctx, t, pg, strings.ReplaceAll(order.name, " ", "-"))
			key := idempotency.AutomaticScheduleEventKey("workflow:" + workflowID + ":RESCHEDULE:1")

			// Hold the workflow row so both operations queue behind the
			// test in the order they are started.
			lockTx, err := pg.BeginTx(ctx)
			if err != nil {
				t.Fatalf("begin lock tx: %v", err)
			}
			//nolint:errcheck // Rollback is a no-op once released explicitly.
			defer lockTx.Rollback(ctx)
			if _, execErr := lockTx.Exec(ctx, fmt.Sprintf(
				`SELECT id FROM %s WHERE id = $1 FOR UPDATE`, postgres.TableWorkflows,
			), workflowID); execErr != nil {
				t.Fatalf("lock workflow row: %v", execErr)
			}

			type scheduleResult struct{ err error }
			type quiesceResult struct {
				applied bool
				err     error
			}
			scheduleDone := make(chan scheduleResult, 1)
			quiesceDone := make(chan quiesceResult, 1)
			startSchedule := func() {
				go func() {
					_, scheduleErr := jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1)
					scheduleDone <- scheduleResult{err: scheduleErr}
				}()
			}
			startQuiesce := func() {
				go func() {
					applied, quiesceErr := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key)
					quiesceDone <- quiesceResult{applied: applied, err: quiesceErr}
				}()
			}
			if order.scheduleFirst {
				startSchedule()
				waitForWorkflowRowWaiters(ctx, t, pg, scheduleLockPattern)
				startQuiesce()
				waitForWorkflowRowWaiters(ctx, t, pg, quiesceLockPattern)
			} else {
				startQuiesce()
				waitForWorkflowRowWaiters(ctx, t, pg, quiesceLockPattern)
				startSchedule()
				waitForWorkflowRowWaiters(ctx, t, pg, scheduleLockPattern)
			}
			// Both operations are queued behind the test in the intended
			// order; releasing the row lets the first waiter run first.
			if rollbackErr := lockTx.Rollback(ctx); rollbackErr != nil {
				t.Fatalf("release workflow row: %v", rollbackErr)
			}

			schedule := <-scheduleDone
			quiesce := <-quiesceDone
			if schedule.err != nil || quiesce.err != nil {
				t.Fatalf("errors = %v / %v, want both nil", schedule.err, quiesce.err)
			}
			if quiesce.applied != order.wantApplied {
				t.Fatalf("quiescence applied = %v, want %v when %s", quiesce.applied, order.wantApplied, order.name)
			}
			if quiescedState(ctx, t, pg, workflowID) {
				t.Fatal("quiesced despite accepted job")
			}
			if count := automaticJobCount(ctx, t, pg, workflowID, key); count != 1 {
				t.Fatalf("automatic jobs = %d, want 1", count)
			}
		})
	}
}

// TestIntegrationQuiescenceValidationAndFencing covers malformed
// identity, empty scheduling key, terminated and non-completed fencing,
// and the paired-column CHECK constraint.
func TestIntegrationQuiescenceValidationAndFencing(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo, _, userID, workflowID := quiesceFixture(ctx, t, pg, "fencing")
	key := "fencing:automatic-job"

	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, "not-a-uuid", userID, 1, key); applied || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed workflow applied=%v code=%s, want false/InvalidArgument", applied, status.Code(err))
	}
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, "  "); applied || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty key applied=%v code=%s, want false/InvalidArgument", applied, status.Code(err))
	}

	// Terminated workflows are fenced.
	if _, err := pg.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET terminated_at = now() WHERE id = $1`, postgres.TableWorkflows,
	), workflowID); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key); applied || err != nil {
		t.Fatalf("terminated applied=%v err=%v, want false/nil", applied, err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET terminated_at = NULL, build_status = 'QUEUED' WHERE id = $1`, postgres.TableWorkflows,
	), workflowID); err != nil {
		t.Fatalf("uncomplete build: %v", err)
	}
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key); applied || err != nil {
		t.Fatalf("non-completed applied=%v err=%v, want false/nil", applied, err)
	}
	if quiescedState(ctx, t, pg, workflowID) {
		t.Fatal("fenced writes recorded quiescence")
	}

	// The paired CHECK rejects either incomplete combination.
	for _, set := range []string{
		"schedule_quiesced_at = now(), schedule_quiesced_generation = NULL",
		"schedule_quiesced_at = NULL, schedule_quiesced_generation = 1",
		"schedule_quiesced_at = now(), schedule_quiesced_generation = 0",
	} {
		if _, err := pg.Exec(ctx, fmt.Sprintf(
			`UPDATE %s SET %s WHERE id = $1`, postgres.TableWorkflows, set,
		), workflowID); err == nil {
			t.Fatalf("CHECK accepted incomplete quiescence marker: %s", set)
		}
	}
}

// TestIntegrationQuiescenceFaults covers the database-failure branches:
// transaction start, row lock, accepted-identity check, update and
// commit.
func TestIntegrationQuiescenceFaults(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo, _, userID, workflowID := quiesceFixture(ctx, t, pg, "faults")
	key := "faults:automatic-job"

	// Canceled context fails transaction start.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if applied, err := repo.SetWorkflowScheduleQuiesced(canceled, workflowID, userID, 1, key); applied || err == nil {
		t.Fatalf("canceled applied=%v err=%v, want false/error", applied, err)
	}

	// Row lock held by another transaction: the lock read times out.
	lockTx, err := pg.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	if _, execErr := lockTx.Exec(ctx, fmt.Sprintf(
		`SELECT id FROM %s WHERE id = $1 FOR UPDATE`, postgres.TableWorkflows,
	), workflowID); execErr != nil {
		t.Fatalf("lock workflow row: %v", execErr)
	}
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	applied, err := repo.SetWorkflowScheduleQuiesced(timeoutCtx, workflowID, userID, 1, key)
	timeoutCancel()
	if applied || err == nil {
		t.Fatalf("lock timeout applied=%v err=%v, want false/error", applied, err)
	}
	if rollbackErr := lockTx.Rollback(ctx); rollbackErr != nil {
		t.Fatalf("rollback lock tx: %v", rollbackErr)
	}

	// Ledger table locked: the accepted-identity check times out after
	// the workflow row lock is taken.
	ledgerTx, err := pg.BeginTx(ctx)
	if err != nil {
		t.Fatalf("begin ledger tx: %v", err)
	}
	if _, execErr := ledgerTx.Exec(ctx, fmt.Sprintf(
		`LOCK TABLE %s IN ACCESS EXCLUSIVE MODE`, postgres.TableCommandIdempotencyKeys,
	)); execErr != nil {
		t.Fatalf("lock ledger: %v", execErr)
	}
	timeoutCtx, timeoutCancel = context.WithTimeout(ctx, 200*time.Millisecond)
	applied, err = repo.SetWorkflowScheduleQuiesced(timeoutCtx, workflowID, userID, 1, key)
	timeoutCancel()
	if applied || err == nil {
		t.Fatalf("accepted-check timeout applied=%v err=%v, want false/error", applied, err)
	}
	if err := ledgerTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback ledger tx: %v", err)
	}

	// Immediate UPDATE fault: the write itself fails.
	faultTrigger(ctx, t, pg, "UPDATE", false)
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, key); applied || err == nil {
		t.Fatalf("update fault applied=%v err=%v, want false/error", applied, err)
	}
}

// TestIntegrationQuiescenceCommitFault covers the commit-failure branch
// via a deferred UPDATE trigger.
func TestIntegrationQuiescenceCommitFault(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo, _, userID, workflowID := quiesceFixture(ctx, t, pg, "commit-fault")
	faultTrigger(ctx, t, pg, "UPDATE", true)
	applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, "commit-fault:automatic-job")
	if applied || err == nil {
		t.Fatalf("commit fault applied=%v err=%v, want false/error", applied, err)
	}
	if quiescedState(ctx, t, pg, workflowID) {
		t.Fatal("quiescence recorded despite commit failure")
	}
}
