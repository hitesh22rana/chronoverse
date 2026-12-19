//nolint:testpackage // Integration tests share repository fixtures.
package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

func TestIntegrationCancelJobRefusesInvalidAndConflictingIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	if snapshot, err := repo.CancelJob(ctx, "invalid-id", "cancel-invalid", "OPERATOR_REQUEST", 0); snapshot != nil || status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid identity = %+v, %v", snapshot, err)
	}
	fixture := seedClaimedJob(ctx, t, pg, repo)
	commandID := "cancel-identity-" + fixtureTag()
	if _, err := repo.CancelJob(ctx, fixture.JobID, commandID, "OPERATOR_REQUEST", 0); err != nil {
		t.Fatalf("initial cancellation: %v", err)
	}
	before := readTerminalJobState(ctx, t, pg, fixture.JobID)
	ledger, exists := readJobCommand(ctx, t, pg, fixture.JobID, commandidempotency.OperationJobCancel, commandID)
	if !exists {
		t.Fatal("initial cancellation did not persist its identity")
	}
	if snapshot, err := repo.CancelJob(ctx, fixture.JobID, commandID, "WORKFLOW_TERMINATED", 1); snapshot != nil || status.Code(err) != codes.AlreadyExists {
		t.Fatalf("conflicting cancellation = %+v, %v", snapshot, err)
	}
	if after := readTerminalJobState(ctx, t, pg, fixture.JobID); *after != *before {
		t.Fatal("conflicting cancellation changed the canceled job")
	}
	after, exists := readJobCommand(ctx, t, pg, fixture.JobID, commandidempotency.OperationJobCancel, commandID)
	if !exists {
		t.Fatal("conflicting cancellation removed its original identity")
	}
	assertSameLedgerRow(t, after, ledger)
}

func TestIntegrationCancelJobFencesLifecycleAuthority(t *testing.T) {
	ctx := t.Context()
	repo := newTestRepository(t)
	for _, trigger := range []string{"MANUAL", "AUTOMATIC"} {
		t.Run(trigger, func(t *testing.T) {
			owner, workflow := seedUserWorkflow(ctx, t, repo.pg)
			old, err := repo.ScheduleJob(ctx, workflow, owner, time.Now().UTC().Format(time.RFC3339Nano), trigger, "old", 1)
			require.NoError(t, err)
			_, err = repo.pg.Exec(ctx, "UPDATE workflows SET terminated_at = clock_timestamp() WHERE id = $1", workflow)
			require.NoError(t, err)
			accepted, err := repo.CancelJob(ctx, old, "accepted", "WORKFLOW_TERMINATED", 1)
			require.NoError(t, err)
			require.Equal(t, "PENDING", accepted.PreviousStatus)

			_, err = repo.pg.Exec(ctx, "UPDATE workflows SET generation = 2, terminated_at = NULL WHERE id = $1", workflow)
			require.NoError(t, err)
			fresh, err := repo.ScheduleJob(ctx, workflow, owner, time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano), trigger, "fresh", 2)
			require.NoError(t, err)
			replayed, err := repo.CancelJob(ctx, old, "accepted", "WORKFLOW_TERMINATED", 1)
			require.NoError(t, err)
			require.Equal(t, accepted, replayed)
			_, err = repo.CancelJob(ctx, old, "accepted", "WORKFLOW_TERMINATED", 2)
			require.Equal(t, codes.AlreadyExists, status.Code(err))

			for _, stale := range []struct {
				reason     string
				generation int64
				want       codes.Code
			}{
				{"WORKFLOW_UPDATED", 0, codes.InvalidArgument},
				{"WORKFLOW_UPDATED", 1, codes.FailedPrecondition},
				{"WORKFLOW_TERMINATED", 1, codes.FailedPrecondition},
				{"WORKFLOW_TERMINATED", 2, codes.FailedPrecondition},
			} {
				snapshot, cancelErr := repo.CancelJob(ctx, fresh, "next", stale.reason, stale.generation)
				require.Nil(t, snapshot)
				require.Equal(t, stale.want, status.Code(cancelErr))
			}
			job, err := repo.GetJob(ctx, fresh, workflow, owner)
			require.NoError(t, err)
			require.Equal(t, "PENDING", job.JobStatus)
			snapshot, err := repo.CancelJob(ctx, fresh, "next", "WORKFLOW_UPDATED", 2)
			require.NoError(t, err)
			require.Equal(t, "PENDING", snapshot.PreviousStatus)
		})
	}
}

func TestIntegrationCancelJobMissingLifecycleTargetRollsBackReservation(t *testing.T) {
	ctx := t.Context()
	repo := newTestRepository(t)
	jobID := uuid.NewString()
	const command = "missing-lifecycle-target"

	snapshot, err := repo.CancelJob(ctx, jobID, command, "WORKFLOW_UPDATED", 1)
	require.Nil(t, snapshot)
	require.Equal(t, codes.NotFound, status.Code(err))
	_, exists := readJobCommand(ctx, t, repo.pg, jobID, commandidempotency.OperationJobCancel, command)
	require.False(t, exists)
}

func TestIntegrationCancelJobAuthorityQueryCancellationRollsBackReservation(t *testing.T) {
	repo := newCommitCancellationRepository(t)
	owner, workflow := seedUserWorkflow(t.Context(), t, repo.pg)
	jobID, err := repo.ScheduleJob(t.Context(), workflow, owner, time.Now().UTC().Format(time.RFC3339Nano), "MANUAL", "authority", 1)
	require.NoError(t, err)

	const command = "interrupted-authority"
	ctx, target := cancelAtQueryContext(t, "SELECT", "SELECT (w.generation = $2")
	snapshot, err := repo.CancelJob(ctx, jobID, command, "WORKFLOW_UPDATED", 1)
	require.True(t, target.fired.Load())
	require.Nil(t, snapshot)
	require.Equal(t, codes.Canceled, status.Code(err))

	job, err := repo.GetJob(t.Context(), jobID, workflow, owner)
	require.NoError(t, err)
	require.Equal(t, "PENDING", job.JobStatus)
	_, exists := readJobCommand(t.Context(), t, repo.pg, jobID, commandidempotency.OperationJobCancel, command)
	require.False(t, exists)

	snapshot, err = repo.CancelJob(t.Context(), jobID, command, "WORKFLOW_UPDATED", 1)
	require.NoError(t, err)
	require.Equal(t, "PENDING", snapshot.PreviousStatus)
}

func TestIntegrationCancelJobPreservesAuthorityOverEarlierClaims(t *testing.T) {
	ctx := t.Context()
	repo := newTestRepository(t)
	for _, trigger := range []string{"MANUAL", "AUTOMATIC"} {
		for _, previousStatus := range []string{"RUNNING", "PENDING", "QUEUED"} {
			t.Run(trigger+"/"+previousStatus, func(t *testing.T) {
				owner, workflow := seedUserWorkflow(ctx, t, repo.pg)
				seedReadyRuntimeNode(ctx, t, repo.pg, trigger+"-"+previousStatus)
				claim := func(key string, generation int64) (string, string) {
					t.Helper()
					job, err := repo.ScheduleJob(ctx, workflow, owner, time.Now().UTC().Format(time.RFC3339Nano), trigger, key, generation)
					require.NoError(t, err)
					queueJob(ctx, t, repo.pg, job)
					claimed, granted, reason, err := repo.ClaimJob(ctx, job, workflow, "worker",
						"00000000-0000-4000-8000-000000000001", trigger+"-"+previousStatus+"-"+key, time.Minute, 1)
					require.NoError(t, err)
					require.True(t, granted, reason)
					return job, claimed.LeaseToken
				}
				release := func(jobID, lease string) {
					t.Helper()
					next := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
					require.NoError(t, repo.ReleaseJobForRetry(ctx, jobID, lease, next, "Unavailable", "runtime down", "release", 0))
				}

				old, oldLease := claim("old", 1)
				// Seed a pending or queued retry before revival. Releasing an
				// obsolete automatic job after revival now cancels it immediately.
				if previousStatus != "RUNNING" {
					release(old, oldLease)
				}
				if previousStatus == "QUEUED" {
					queueJob(ctx, t, repo.pg, old)
				}
				_, err := repo.pg.Exec(ctx, "UPDATE workflows SET terminated_at = clock_timestamp() WHERE id = $1", workflow)
				require.NoError(t, err)
				_, err = repo.pg.Exec(ctx, "UPDATE workflows SET generation = 2, terminated_at = NULL WHERE id = $1", workflow)
				require.NoError(t, err)

				canceled, err := repo.CancelJob(ctx, old, "terminate", "WORKFLOW_TERMINATED", 1)
				require.NoError(t, err)
				require.Equal(t, previousStatus, canceled.PreviousStatus)
				oldState, err := repo.GetJob(ctx, old, workflow, owner)
				require.NoError(t, err)
				require.Equal(t, "CANCELED", oldState.JobStatus)
				require.Equal(t, "WORKFLOW_TERMINATED", oldState.TerminalReasonCode.String)

				fresh, freshLease := claim("fresh", 2)
				_, err = repo.CancelJob(ctx, fresh, "terminate", "WORKFLOW_TERMINATED", 1)
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				freshState, err := repo.GetJob(ctx, fresh, workflow, owner)
				require.NoError(t, err)
				require.Equal(t, "RUNNING", freshState.JobStatus)

				release(fresh, freshLease)
				_, err = repo.CancelJob(ctx, fresh, "terminate", "WORKFLOW_TERMINATED", 1)
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				freshState, err = repo.GetJob(ctx, fresh, workflow, owner)
				require.NoError(t, err)
				require.Equal(t, "PENDING", freshState.JobStatus)
			})
		}
	}
}

func TestIntegrationRebaseSerializesWithLifecycleCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo := newTestRepository(t)
	pg := repo.pg
	f := seedClaimedJob(ctx, t, pg, repo)
	_, err := pg.Exec(ctx, "UPDATE workflows SET generation=2 WHERE id=$1", f.WorkflowID)
	require.NoError(t, err)
	tx, err := pg.BeginTx(ctx)
	require.NoError(t, err)
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // Successful commit owns the normal path.
	// Hold exactly the locks CancelJob owns after authorizing a delayed termination.
	require.NoError(t, repo.lockJobWorkflow(ctx, tx, f.JobID))
	require.NoError(t, repo.requireCancellationGeneration(ctx, tx, f.JobID, 1, true))
	// Give the statement an expiry that will become stale during the wait.
	var originalExpiry time.Time
	require.NoError(t, pg.QueryRow(ctx, `
		UPDATE jobs
		SET lease_expires_at = (clock_timestamp() AT TIME ZONE 'utc') + interval '2 seconds'
		WHERE id = $1
		RETURNING lease_expires_at
	`, f.JobID).Scan(&originalExpiry))
	var pid int
	require.NoError(t, tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	done := make(chan error, 1)
	go func() {
		_, renewErr := repo.RenewJobLease(ctx, f.JobID, f.LeaseToken, time.Minute, 2)
		done <- renewErr
	}()
	waitForLeaseLock(ctx, t, repo, pid)
	// An ordinary heartbeat must not wait on the workflow lock.
	_, err = repo.RenewJobLease(ctx, f.JobID, f.LeaseToken, time.Minute, 0)
	require.NoError(t, err)
	// The waiting rebase must honor the extension, even after the expiry
	// visible to its original statement snapshot has passed.
	require.Eventually(t, func() bool {
		var elapsed bool
		readErr := tx.QueryRow(ctx, "SELECT (clock_timestamp() AT TIME ZONE 'utc') > $1", originalExpiry).Scan(&elapsed)
		return readErr == nil && elapsed
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, tx.Commit(ctx))
	require.NoError(t, <-done)
	// Once the rebase wins, the old termination cannot cancel the new generation.
	_, err = repo.CancelJob(ctx, f.JobID, "late-termination", "WORKFLOW_TERMINATED", 1)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = repo.RenewJobLease(ctx, f.JobID, f.LeaseToken, time.Minute, 1)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func waitForLeaseLock(ctx context.Context, t *testing.T, repo *Repository, pid int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		readErr := repo.pg.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE $1 = ANY (pg_blocking_pids(pid))
			)
		`, pid).Scan(&waiting)
		return readErr == nil && waiting
	}, 5*time.Second, 5*time.Millisecond)
}

func TestIntegrationRenewalCannotReviveLeaseExpiredWhileWaiting(t *testing.T) {
	repo := newTestRepository(t)
	for _, generation := range []int64{0, 2} {
		name := "heartbeat"
		if generation != 0 {
			name = "rebase"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			f := seedClaimedJob(ctx, t, repo.pg, repo)
			_, err := repo.pg.Exec(ctx, "UPDATE workflows SET generation=2 WHERE id=$1", f.WorkflowID)
			require.NoError(t, err)
			tx, err := repo.pg.BeginTx(ctx)
			require.NoError(t, err)
			defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // Successful commit owns the normal path.
			var pid int
			require.NoError(t, tx.QueryRow(ctx, "SELECT pg_backend_pid() FROM jobs WHERE id=$1 FOR UPDATE", f.JobID).Scan(&pid))
			done := make(chan error, 1)
			go func() {
				_, renewErr := repo.RenewJobLease(ctx, f.JobID, f.LeaseToken, time.Minute, generation)
				done <- renewErr
			}()
			waitForLeaseLock(ctx, t, repo, pid)
			// Expire the lease strictly between the start and end of the lock wait.
			_, err = tx.Exec(ctx, "UPDATE jobs SET lease_expires_at=clock_timestamp() AT TIME ZONE 'utc' WHERE id=$1", f.JobID)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			require.Equal(t, codes.FailedPrecondition, status.Code(<-done))
			var unchanged bool
			require.NoError(t, repo.pg.QueryRow(ctx, `
				SELECT claimed_workflow_generation = 1 AND lease_expires_at <= clock_timestamp() AT TIME ZONE 'utc'
				FROM jobs
				WHERE id = $1
			`, f.JobID).Scan(&unchanged))
			require.True(t, unchanged)
		})
	}
}
