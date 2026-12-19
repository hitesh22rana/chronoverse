//nolint:testpackage // Reuses repository fixtures to verify durable claim authority.
package jobs

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

// seedIsolatedRuntimeNode registers a READY runtime node under a fixture-unique
// identity and removes it afterwards, matching seedPublicQueuedClaim. Nodes are
// pooled: the claim query picks any READY node within the heartbeat TTL, so a
// node left behind would keep competing with later fixtures for claims they
// expect to land on their own node. jobs.runtime_node_id references the node, so
// the fixture's own jobs release the reference before the row is deleted.
func seedIsolatedRuntimeNode(ctx context.Context, t *testing.T, pg *postgres.Postgres) {
	t.Helper()

	nodeID := seedReadyRuntimeNode(ctx, t, pg, "claim-authority-"+fixtureTag())
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, err := pg.Exec(cleanupCtx, `UPDATE jobs SET runtime_node_id = NULL WHERE runtime_node_id = $1`, nodeID); err != nil {
			t.Errorf("release claim authority fixture jobs: %v", err)
			return
		}
		if _, err := pg.Exec(cleanupCtx, `DELETE FROM runtime_nodes WHERE id = $1`, nodeID); err != nil {
			t.Errorf("delete claim authority fixture node: %v", err)
		}
	})
}

//nolint:gocyclo // Each authority mutation shares the same replay assertions.
func TestIntegrationClaimReplayPreservesExactAuthority(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	userID, workflowID := seedUserWorkflow(ctx, t, pg)
	jobID, err := repo.ScheduleJob(ctx, workflowID, userID, time.Now().UTC().Format(time.RFC3339Nano), "MANUAL", "schedule-"+fixtureTag(), 1)
	if err != nil {
		t.Fatal(err)
	}
	queueJob(ctx, t, pg, jobID)
	seedIsolatedRuntimeNode(ctx, t, pg)
	process, command := uuid.NewString(), "claim-"+fixtureTag()
	first, ok, reason, err := repo.ClaimJob(ctx, jobID, workflowID, "worker", process, command, time.Minute, 1)
	if err != nil || !ok {
		t.Fatalf("first claim = %+v, %t, %q, %v", first, ok, reason, err)
	}
	// The claim records the workflow generation under its row lock, which is
	// the authority manual execution fences on.
	var workflowGeneration int64
	if readErr := pg.QueryRow(ctx, `SELECT generation FROM workflows WHERE id=$1`, workflowID).Scan(&workflowGeneration); readErr != nil {
		t.Fatal(readErr)
	}
	if first.WorkflowGeneration != workflowGeneration {
		t.Fatalf("claimed generation = %d, want the workflow generation %d", first.WorkflowGeneration, workflowGeneration)
	}
	replay, ok, reason, err := repo.ClaimJob(ctx, jobID, workflowID, "worker", process, command, time.Minute, 1)
	if err != nil || !ok || !reflect.DeepEqual(first, replay) {
		t.Fatalf("replay = %+v, %t, %q, %v; first %+v", replay, ok, reason, err, first)
	}
	var attempts int32
	if err := pg.QueryRow(ctx, `SELECT attempts FROM jobs WHERE id=$1`, jobID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("replay incremented execution attempts to %d", attempts)
	}

	changes := []struct {
		name, assignment string
		value            any
	}{
		{"lease token", "lease_token", first.LeaseToken + "-replaced"},
		{"worker", "leased_by", "different-worker"},
		{"process", "lease_process_instance_id", uuid.NewString()},
		{"generation", "dispatch_attempts", int32(2)},
		{"expired", "lease_expires_at", time.Now().UTC().Add(-time.Minute)},
		{"terminal", "status", "COMPLETED"},
	}
	for _, tc := range changes {
		t.Run(tc.name, func(t *testing.T) {
			// Restore every authority column except the one under test. The lease is
			// pushed past the replay clock so a slow run cannot reject the replay on
			// expiry alone and pass without exercising this mutation.
			if _, err := pg.Exec(ctx, `
				UPDATE jobs
				SET
					lease_token = $2,
					leased_by = $3,
					lease_process_instance_id = $4,
					dispatch_attempts = 1,
					lease_expires_at = (now() AT TIME ZONE 'utc') + interval '5 minutes',
					status = 'RUNNING'
				WHERE
					id = $1
			`, jobID, first.LeaseToken, "worker", process); err != nil {
				t.Fatal(err)
			}
			if _, err := pg.Exec(ctx, `UPDATE jobs SET `+tc.assignment+`=$2 WHERE id=$1`, jobID, tc.value); err != nil {
				t.Fatal(err)
			}
			got, ok, reason, err := repo.ClaimJob(ctx, jobID, workflowID, "worker", process, command, time.Minute, 1)
			if err != nil || ok || got != nil || reason != staleClaimReason {
				t.Fatalf("stale replay = %+v, %t, %q, %v", got, ok, reason, err)
			}
		})
	}
}

func TestIntegrationClaimRejectionReplayKeepsOriginalReason(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	userID, workflowID := seedUserWorkflow(ctx, t, pg)
	jobID, err := repo.ScheduleJob(ctx, workflowID, userID, time.Now().UTC().Format(time.RFC3339Nano), "MANUAL", "schedule-"+fixtureTag(), 1)
	if err != nil {
		t.Fatal(err)
	}
	queueJob(ctx, t, pg, jobID)
	seedIsolatedRuntimeNode(ctx, t, pg)
	process, command := uuid.NewString(), "claim-"+fixtureTag()
	got, ok, reason, err := repo.ClaimJob(ctx, jobID, workflowID, "worker", process, command, time.Minute, 2)
	if err != nil || got != nil || ok || reason != "dispatch attempt mismatch: current 1" {
		t.Fatalf("rejection = %+v, %t, %q, %v", got, ok, reason, err)
	}
	if _, updateErr := pg.Exec(ctx, `UPDATE jobs SET dispatch_attempts=2 WHERE id=$1`, jobID); updateErr != nil {
		t.Fatal(updateErr)
	}
	got, ok, replayedReason, err := repo.ClaimJob(ctx, jobID, workflowID, "worker", process, command, time.Minute, 2)
	if err != nil || got != nil || ok || replayedReason != reason {
		t.Fatalf("negative replay = %+v, %t, %q, %v", got, ok, replayedReason, err)
	}
	var jobStatus string
	var attempts int32
	if err := pg.QueryRow(ctx, `SELECT status, attempts FROM jobs WHERE id=$1`, jobID).Scan(&jobStatus, &attempts); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "QUEUED" || attempts != 0 {
		t.Fatalf("negative replay mutated job: %s, attempts %d", jobStatus, attempts)
	}
}
