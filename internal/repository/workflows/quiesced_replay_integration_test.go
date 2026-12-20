//nolint:testpackage // Integration tests share package-internal helpers.
package workflows

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// TestIntegrationQuiescenceReplaySafeAcrossPaths proves an accepted
// automatic scheduling identity can never be quiesced by a redelivery
// that recomputes no occurrence under changed timezone rules — for the
// build, reschedule and executor successor identities alike — and that
// scheduling after genuine quiescence clears it atomically.
func TestIntegrationQuiescenceReplaySafeAcrossPaths(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)

	identities := map[string]func(workflowID string) string{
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
	for name, identity := range identities {
		t.Run(name, func(t *testing.T) {
			repo, jobs, userID, workflowID := quiesceFixture(ctx, t, pg, name)
			key := identity(workflowID)
			if _, err := jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1); err != nil {
				t.Fatalf("ScheduleJob: %v", err)
			}
			// Redelivery under rules with no occurrence: quiescence must
			// not be recorded over the accepted job.
			applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, key)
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
		applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, key)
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

// TestIntegrationQuiescenceConcurrentWithSchedule races quiescence
// recording against automatic scheduling for the same identity: the
// outcome is always the accepted job with live state, never quiesced
// with a pending job.
func TestIntegrationQuiescenceConcurrentWithSchedule(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	scheduledAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)

	for round := range 8 {
		repo, jobs, userID, workflowID := quiesceFixture(ctx, t, pg, fmt.Sprintf("race-%d", round))
		key := idempotency.AutomaticScheduleEventKey("workflow:" + workflowID + ":RESCHEDULE:1")
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[0] = jobs.ScheduleJob(ctx, workflowID, userID, scheduledAt, "AUTOMATIC", key, 1)
		}()
		go func() {
			defer wg.Done()
			_, errs[1] = repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, key)
		}()
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d errors = %v / %v, want both nil", round, errs[0], errs[1])
		}
		if quiescedState(ctx, t, pg, workflowID) {
			t.Fatalf("round %d: quiesced despite accepted job", round)
		}
		if count := automaticJobCount(ctx, t, pg, workflowID, key); count != 1 {
			t.Fatalf("round %d: automatic jobs = %d, want 1", round, count)
		}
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

	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, "not-a-uuid", userID, 1, true, key); applied || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed workflow applied=%v code=%s, want false/InvalidArgument", applied, status.Code(err))
	}
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, "  "); applied || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty key applied=%v code=%s, want false/InvalidArgument", applied, status.Code(err))
	}

	// Terminated workflows are fenced.
	if _, err := pg.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET terminated_at = now() WHERE id = $1`, postgres.TableWorkflows,
	), workflowID); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, key); applied || err != nil {
		t.Fatalf("terminated applied=%v err=%v, want false/nil", applied, err)
	}
	if _, err := pg.Exec(ctx, fmt.Sprintf(
		`UPDATE %s SET terminated_at = NULL, build_status = 'QUEUED' WHERE id = $1`, postgres.TableWorkflows,
	), workflowID); err != nil {
		t.Fatalf("uncomplete build: %v", err)
	}
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, key); applied || err != nil {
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
	if applied, err := repo.SetWorkflowScheduleQuiesced(canceled, workflowID, userID, 1, true, key); applied || err == nil {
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
	applied, err := repo.SetWorkflowScheduleQuiesced(timeoutCtx, workflowID, userID, 1, true, key)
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
	applied, err = repo.SetWorkflowScheduleQuiesced(timeoutCtx, workflowID, userID, 1, true, key)
	timeoutCancel()
	if applied || err == nil {
		t.Fatalf("accepted-check timeout applied=%v err=%v, want false/error", applied, err)
	}
	if err := ledgerTx.Rollback(ctx); err != nil {
		t.Fatalf("rollback ledger tx: %v", err)
	}

	// Immediate UPDATE fault: the write itself fails.
	faultTrigger(ctx, t, pg, "UPDATE", false)
	if applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, key); applied || err == nil {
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
	applied, err := repo.SetWorkflowScheduleQuiesced(ctx, workflowID, userID, 1, true, "commit-fault:automatic-job")
	if applied || err == nil {
		t.Fatalf("commit fault applied=%v err=%v, want false/error", applied, err)
	}
	if quiescedState(ctx, t, pg, workflowID) {
		t.Fatal("quiescence recorded despite commit failure")
	}
}
