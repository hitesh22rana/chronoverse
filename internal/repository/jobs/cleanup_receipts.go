package jobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
)

func validateCleanupIdentity(identity jobsmodel.CleanupIdentity) error {
	if identity.JobID == "" || identity.ContainerID == "" || identity.RuntimeInstance == "" || identity.IntentID == "" {
		return status.Error(codes.InvalidArgument, "job, container, runtime instance and intent are required")
	}
	return nil
}

// GetContainerCleanupReceipt reads proof for one immutable daemon/container identity.
func (r *Repository) GetContainerCleanupReceipt(ctx context.Context, identity jobsmodel.CleanupIdentity) (bool, error) {
	err := validateCleanupIdentity(identity)
	if err != nil {
		return false, err
	}
	var completed bool
	err = r.pg.QueryRow(ctx, `
		SELECT
			EXISTS (
				SELECT
					1
				FROM
					container_cleanup_receipts
				WHERE
					job_id = $1
					AND container_id = $2
					AND runtime_instance = $3
					AND intent_id = $4
			)
	`, identity.JobID, identity.ContainerID, identity.RuntimeInstance, identity.IntentID).Scan(&completed)
	return completed, r.mapJobLeaseReadError(err, "get container cleanup receipt")
}

// RecordContainerCleanupReceipt releases only the capacity held for the verified identity.
func (r *Repository) RecordContainerCleanupReceipt(ctx context.Context, identity jobsmodel.CleanupIdentity, capturedLogs uint64) error {
	err := validateCleanupIdentity(identity)
	if err != nil {
		return err
	}
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // Rollback is a no-op after commit.
	currentAttempt, canceled, started, err := r.lockCleanupAttempt(ctx, tx, identity, capturedLogs)
	if err != nil {
		return err
	}

	// Serialize receipt proof with Start reservation before either can install or release a hold.
	var node string
	var attempt attemptAnalytics
	var retained bool
	err = tx.QueryRow(ctx, `
		SELECT
			i.runtime_node_id,
			i.user_id,
			i.workflow_id,
			i.attempt,
			i.log_retention AND i.container_id IS NOT DISTINCT FROM m.container_id
		FROM
			container_creation_intents i
			JOIN container_materializations m ON m.intent_id = i.id
		WHERE
			i.id = $1
			AND i.job_id = $2
			AND m.container_id = $3
			AND m.runtime_instance = $4
			AND i.runtime_instance = $4
		FOR UPDATE OF
			i
	`, identity.IntentID, identity.JobID, identity.ContainerID, identity.RuntimeInstance).Scan(
		&node, &attempt.UserID, &attempt.WorkflowID, &attempt.Number, &retained,
	)
	if err != nil {
		return r.mapJobLeaseReadError(err, "validate cleanup provenance")
	}
	var firstReceipt bool
	err = tx.QueryRow(ctx, `
		INSERT INTO
			container_cleanup_receipts AS receipt (job_id, container_id, runtime_instance, intent_id)
		VALUES
			($1, $2, $3, $4)
		ON CONFLICT (job_id, container_id, runtime_instance) DO UPDATE
		SET
			intent_id = receipt.intent_id
		WHERE
			receipt.intent_id = EXCLUDED.intent_id
		RETURNING
			OLD.job_id IS NULL
	`, identity.JobID, identity.ContainerID, identity.RuntimeInstance, identity.IntentID).Scan(&firstReceipt)
	if err != nil {
		return err
	}
	// A competing worker may have confirmed absence without seeing any logs.
	// Accept its proof and the executor's count in either order.
	if retained && currentAttempt == attempt.Number {
		// Logs recovered after a started job was canceled credit it as a
		// logged job and join its terminal logs in the processor; the
		// terminal event already settled without them.
		if logErr := attempt.recordCleanupLogs(ctx, tx, identity.JobID, canceled, started, capturedLogs); logErr != nil {
			return logErr
		}
	}
	// A repeated receipt can repair an outstanding cleanup marker. Pruning
	// requires both the physical proof and a completed outbox event.
	_, err = tx.Exec(ctx, `
		UPDATE outbox_events
		SET
			cleanup_state = 'COMPLETED',
			cleanup_token = NULL,
			cleanup_lease_until = NULL,
			cleanup_next_attempt_at = NULL
		WHERE
			topic = 'workflows'
			AND event_key = $1
			AND cleanup_state <> 'COMPLETED'
	`, cleanupEventKey(identity.JobID, identity.ContainerID, identity.RuntimeInstance))
	if err != nil {
		return err
	}
	if !firstReceipt {
		return tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, "SELECT id FROM runtime_nodes WHERE id=$1 FOR UPDATE", node); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `
		UPDATE runtime_capacity_holds
		SET
			released_at = COALESCE(released_at, clock_timestamp() AT TIME ZONE 'utc')
		WHERE
			intent_id = $1
			AND container_id = $2
			AND runtime_instance = $3
	`, identity.IntentID, identity.ContainerID, identity.RuntimeInstance); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "SELECT reconcile_runtime_capacity($1)", node); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Lock the job before the intent, as settlement does. Intent attempt numbers
// start at one. Zero skips analytics while still allowing physical cleanup
// after deletion or settlement, or when the worker has no count to report.
func (r *Repository) lockCleanupAttempt(
	ctx context.Context,
	tx pgx.Tx,
	identity jobsmodel.CleanupIdentity,
	count uint64,
) (number int32, canceled, started bool, err error) {
	if count == 0 {
		return 0, false, false, nil
	}
	err = tx.QueryRow(ctx, `
		SELECT
			attempts,
			status = 'CANCELED',
			started_at IS NOT NULL
		FROM
			jobs
		WHERE
			id = $1
			AND container_id = $2
			AND status IN ('RUNNING', 'CANCELED')
			AND NOT canceled_logs_reported
		FOR UPDATE
	`, identity.JobID, identity.ContainerID).Scan(&number, &canceled, &started)
	if r.pg.IsNoRows(err) {
		return 0, false, false, nil
	}
	return number, canceled, started, r.mapJobLeaseReadError(err, "lock cleanup attempt")
}

// Cancellation already settled the job. Otherwise keep the count until an
// authorized transition consumes it, even if a new lease must finish recovery.
func (a attemptAnalytics) recordCleanupLogs(ctx context.Context, tx pgx.Tx, jobID string, canceled, started bool, count uint64) error {
	if canceled {
		if err := a.insertLogs(ctx, tx, jobID, count, 0, started); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE jobs SET canceled_logs_reported = TRUE WHERE id = $1", jobID)
		return err
	}
	// All reports describe the same attempt. Only a larger observation
	// improves the saved count, so repeated or shorter reports need no write.
	_, err := tx.Exec(ctx, `
		UPDATE jobs
		SET pending_captured_logs = $2
		WHERE id = $1 AND pending_captured_logs < $2
	`, jobID, count)
	return err
}

// Keep this format aligned with enqueue_intent_container_cleanup in 000008_outbox.up.sql.
func cleanupEventKey(jobID, containerID, instance string) string {
	return "job:" + jobID + ":container:" + containerID + ":runtime:" + instance + ":cleanup"
}
