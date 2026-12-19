package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/outbox"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
)

const maxJobErrorMessageLength = 4096

type terminalJobSnapshot struct {
	ID                    string
	WorkflowID            string
	UserID                string
	StartedAt             sql.NullTime
	CompletedAt           time.Time
	PendingCapturedLogs   uint64
	LastAttemptLogs       uint64
	LastAttemptDurationMs uint64
	// ClaimedWorkflowGeneration is the workflow generation the job was
	// claimed under; terminal workflow events carry it so lifecycle effects
	// can be fenced against a workflow that changed since the claim.
	ClaimedWorkflowGeneration sql.NullInt64
}

// ClaimJob atomically claims a queued job for execution.
func (r *Repository) ClaimJob(
	ctx context.Context,
	jobID,
	workflowID,
	workerID,
	processInstanceID,
	commandID string,
	leaseDuration time.Duration,
	dispatchAttempt int32,
) (claimed *jobsmodel.ClaimedJob, ok bool, reason string, err error) {
	ctx, span := r.tp.Start(
		ctx,
		"Repository.ClaimJob",
	)
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return nil, false, "", err
	}
	workflowID, err = commandidempotency.CanonicalUUID(workflowID, "workflow ID")
	if err != nil {
		return nil, false, "", err
	}
	processInstanceID, err = commandidempotency.CanonicalUUID(processInstanceID, "process instance ID")
	if err != nil {
		return nil, false, "", err
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return nil, false, "", r.mapJobLeaseWriteError(err, "start claim transaction")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)

	// A separate statement gives the admission query a fresh snapshot after a
	// competing reservation/closure releases the workflow lock.
	var lockedWorkflow string
	lockErr := tx.QueryRow(ctx, "SELECT id::text FROM workflows WHERE id=$1 FOR UPDATE", workflowID).Scan(&lockedWorkflow)
	if lockErr != nil && !errors.Is(lockErr, pgx.ErrNoRows) {
		return nil, false, "", r.mapJobLeaseReadError(lockErr, "lock workflow before claim")
	}

	// These command fields contain only strings and integers.
	//nolint:errcheck // The concrete input cannot produce a recoverable encoding error.
	requestHash, _ := idempotency.HashCanonical(map[string]any{
		"job_id":                 jobID,
		"workflow_id":            workflowID,
		"worker_id":              workerID,
		"process_instance_id":    processInstanceID,
		"lease_duration_seconds": leaseSeconds(leaseDuration),
		"dispatch_attempt":       dispatchAttempt,
	})
	scope := commandidempotency.WorkerScope(processInstanceID)
	reservation, err := commandidempotency.Reserve(ctx, tx, scope, commandidempotency.OperationJobClaim, commandID, requestHash)
	if err != nil {
		return nil, false, "", err
	}
	if reservation.Replay {
		return r.replayJobClaim(ctx, tx, reservation.Response, jobID, workerID, processInstanceID, dispatchAttempt)
	}

	leaseToken := fmt.Sprintf("%s:%s", workerID, uuid.NewString())
	query := claimJobQuery()
	claimed = &jobsmodel.ClaimedJob{}
	err = tx.QueryRow(
		ctx,
		query,
		jobID,
		workflowID,
		leaseToken,
		workerID,
		leaseSeconds(leaseDuration),
		dispatchAttempt,
		int64(r.cfg.RuntimeHeartbeatTTL.Seconds()),
		processInstanceID,
	).Scan(
		&claimed.ID,
		&claimed.WorkflowID,
		&claimed.UserID,
		&claimed.Trigger,
		&claimed.ScheduledAt,
		&claimed.DispatchAttempts,
		&claimed.Attempts,
		&claimed.LeaseToken,
		&claimed.RuntimeNodeID,
		&claimed.RuntimeEndpoint,
		&claimed.LeaseExpiresAt,
		&claimed.WorkflowGeneration,
	)
	if err == nil {
		span.SetAttributes(
			attribute.String("job_id", claimed.ID),
			attribute.String("workflow_id", claimed.WorkflowID),
			attribute.Int("attempts", int(claimed.Attempts)),
		)
		response := map[string]any{claimResultField: true, claimReasonField: "", "job": claimed}
		if completeErr := commandidempotency.Complete(
			ctx, tx, scope, commandidempotency.OperationJobClaim,
			commandID, requestHash, jobID, response, commandidempotency.ClientCommandRetention,
		); completeErr != nil {
			return nil, false, "", completeErr
		}
		if err = tx.Commit(ctx); err != nil {
			return nil, false, "", r.mapJobLeaseWriteError(err, "commit claim transaction")
		}
		return claimed, true, "", nil
	}
	if mappedErr := r.mapJobLeaseReadError(err, "claim job"); mappedErr != nil {
		if status.Code(mappedErr) != grpccodes.NotFound {
			return nil, false, "", mappedErr
		}
	}

	reason, err = r.rejectJobClaim(ctx, tx, jobID, workflowID, dispatchAttempt, scope, commandID, requestHash)
	return nil, false, reason, err
}

func claimJobQuery() string {
	blockedExpression := workflowClaimBlockedExpression("j")

	return fmt.Sprintf(`
		WITH
			workflow AS (
				SELECT
					kind,
					generation
				FROM
					%s
				WHERE
					id = $2
				FOR UPDATE
			),
			target_job AS (
				SELECT
					id
				FROM
					%s
				WHERE
					id = $1
					AND workflow_id = $2
					AND EXISTS (
						SELECT
							1
						FROM
							workflow
					)
				FOR UPDATE
			),
			selected_runtime AS (
				SELECT
					rn.id,
					rn.docker_endpoint
				FROM
					%s AS rn
				WHERE
					rn.status = 'READY'
					AND rn.last_heartbeat_at > (now() AT TIME ZONE 'utc') - ($7::int * interval '1 second')
					AND rn.running_jobs < rn.max_concurrency
					AND EXISTS (
						SELECT
							1
						FROM
							workflow
						WHERE
							kind = 'CONTAINER'
					)
					AND EXISTS (
						SELECT
							1
						FROM
							target_job
					)
				ORDER BY
					rn.running_jobs ASC,
					rn.last_heartbeat_at DESC,
					rn.id ASC
				FOR UPDATE
				LIMIT
					1
			),
			claimed AS (
				UPDATE %s AS j
				SET
					status = 'RUNNING',
					claimed_workflow_generation = (SELECT generation FROM workflow),
					attempts = attempts + 1,
					lease_token = $3,
					leased_by = $4,
					lease_process_instance_id = $8,
					lease_expires_at = (now() AT TIME ZONE 'utc') + ($5::int * interval '1 second'),
					last_heartbeat_at = now() AT TIME ZONE 'utc',
					started_at = now() AT TIME ZONE 'utc',
					last_attempt_logs_count = 0,
					last_attempt_duration_ms = 0,
					completed_at = NULL,
					terminal_reason_code = NULL,
					failure_kind = NULL,
					last_error_code = NULL,
					last_error_message = NULL,
					runtime_node_id = CASE
						WHEN (
							SELECT
								kind
							FROM
								workflow
						) = 'CONTAINER' THEN (
							SELECT
								id
							FROM
								selected_runtime
						)
						ELSE NULL
					END,
					runtime_endpoint = CASE
						WHEN (
							SELECT
								kind
							FROM
								workflow
						) = 'CONTAINER' THEN (
							SELECT
								docker_endpoint
							FROM
								selected_runtime
						)
						ELSE NULL
					END
				WHERE
					j.id = $1
					AND j.workflow_id = $2
					AND j.status = 'QUEUED'
					AND j.dispatch_attempts = $6
					AND EXISTS (
						SELECT
							1
						FROM
							workflow
					)
					AND (
						(
							SELECT
								kind
							FROM
								workflow
						) <> 'CONTAINER'
						OR EXISTS (
							SELECT
								1
							FROM
								selected_runtime
						)
					)
					AND NOT %s
				RETURNING
					id,
					workflow_id,
					user_id,
					trigger,
					scheduled_at,
					dispatch_attempts,
					attempts,
					lease_token,
					runtime_node_id,
					runtime_endpoint,
					lease_expires_at,
					claimed_workflow_generation
			),
			increment_runtime AS (
				UPDATE %s AS rn
				SET
					running_jobs = running_jobs + 1,
					updated_at = now() AT TIME ZONE 'utc'
				WHERE
					rn.id = (
						SELECT
							runtime_node_id
						FROM
							claimed
					)
				RETURNING
					rn.id
			)
		SELECT
			id,
			workflow_id,
			user_id,
			trigger,
			scheduled_at,
			dispatch_attempts,
			attempts,
			lease_token,
			runtime_node_id,
			runtime_endpoint,
			lease_expires_at,
			claimed_workflow_generation
		FROM
			claimed;
	`, postgres.TableWorkflows, postgres.TableJobs, postgres.TableRuntimeNodes, postgres.TableJobs, blockedExpression, postgres.TableRuntimeNodes)
}

func deferBlockedJobQuery() string {
	return fmt.Sprintf(`
		UPDATE %s AS j
		SET
			status = 'PENDING',
			queued_at = NULL,
			next_attempt_at = (clock_timestamp() AT TIME ZONE 'utc') + interval '30 seconds'
		WHERE
			j.id = $1
			AND j.status = 'QUEUED'
			AND %s;
	`, postgres.TableJobs, workflowClaimBlockedExpression("j"))
}

func workflowClaimBlockedExpression(jobAlias string) string {
	return fmt.Sprintf(`(
								workflow_container_blocked(%[3]s.workflow_id) OR
		EXISTS (
			SELECT 1
			FROM %[1]s AS active
			WHERE active.workflow_id = %[3]s.workflow_id
			  AND active.id <> %[3]s.id
			  AND active.status = 'RUNNING'
		)
		OR EXISTS (
			SELECT 1
			FROM %[2]s AS blocker
			WHERE blocker.workflow_id = %[3]s.workflow_id
			  AND blocker.id <> %[3]s.id
			  AND blocker.status IN ('PENDING', 'QUEUED', 'RUNNING')
			  AND (
				blocker.scheduled_at < %[3]s.scheduled_at
				OR (blocker.scheduled_at = %[3]s.scheduled_at AND blocker.created_at < %[3]s.created_at)
				OR (
					blocker.scheduled_at = %[3]s.scheduled_at
					AND blocker.created_at = %[3]s.created_at
					AND blocker.id < %[3]s.id
				)
			  )
		)
	)`, postgres.TableJobs, postgres.TableJobs, jobAlias)
}

// GetReadyRuntimeNode returns a fresh READY runtime node for Docker data plane work.
func (r *Repository) GetReadyRuntimeNode(ctx context.Context) (node *jobsmodel.RuntimeNode, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetReadyRuntimeNode")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	query := getReadyRuntimeNodeQuery()

	node = &jobsmodel.RuntimeNode{}
	err = r.pg.QueryRow(ctx, query, int64(r.cfg.RuntimeHeartbeatTTL.Seconds())).Scan(
		&node.RuntimeNodeID,
		&node.RuntimeEndpoint,
	)
	if err == nil {
		span.SetAttributes(
			attribute.String("runtime_node_id", node.RuntimeNodeID),
			attribute.String("runtime_endpoint", node.RuntimeEndpoint),
		)
		return node, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(grpccodes.Unavailable, "no healthy runtime node is available")
	}

	return nil, r.mapJobLeaseReadError(err, "get ready runtime node")
}

func getReadyRuntimeNodeQuery() string {
	return fmt.Sprintf(`
		SELECT
			id,
			docker_endpoint
		FROM
			%s
		WHERE
			status = 'READY'
			AND last_heartbeat_at > (now() AT TIME ZONE 'utc') - ($1::int * interval '1 second')
		ORDER BY
			running_jobs ASC,
			last_heartbeat_at DESC,
			id ASC
		LIMIT
			1;
	`, postgres.TableRuntimeNodes)
}

// ListReadyRuntimeNodes returns every fresh READY runtime node. Dumb list only:
// filtering, fanout caps, and warmed-node skips are the caller's job.
func (r *Repository) ListReadyRuntimeNodes(ctx context.Context) (nodes []*jobsmodel.RuntimeNode, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.ListReadyRuntimeNodes")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	rows, err := r.pg.Query(ctx, listReadyRuntimeNodesQuery(), int64(r.cfg.RuntimeHeartbeatTTL.Seconds()))
	if err != nil {
		return nil, r.mapJobLeaseReadError(err, "list ready runtime nodes")
	}
	defer rows.Close()

	for rows.Next() {
		node := &jobsmodel.RuntimeNode{}
		if err := rows.Scan(&node.RuntimeNodeID, &node.RuntimeEndpoint); err != nil {
			return nil, r.mapJobLeaseReadError(err, "list ready runtime nodes")
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, r.mapJobLeaseReadError(err, "list ready runtime nodes")
	}

	return nodes, nil
}

func listReadyRuntimeNodesQuery() string {
	// Still every node (no LIMIT/filtering); ordered like claim preference so a
	// capped prefetch prefix covers the most likely claim targets.
	return fmt.Sprintf(`
		SELECT
			id,
			docker_endpoint
		FROM
			%s
		WHERE
			status = 'READY'
			AND last_heartbeat_at > (now() AT TIME ZONE 'utc') - ($1::int * interval '1 second')
		ORDER BY
			running_jobs ASC,
			last_heartbeat_at DESC,
			id ASC;
	`, postgres.TableRuntimeNodes)
}

// RenewJobLease renews a running job lease.
func (r *Repository) RenewJobLease(
	ctx context.Context,
	jobID,
	leaseToken string,
	leaseDuration time.Duration,
	workflowGeneration int64,
) (
	expiresAt time.Time,
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.RenewJobLease")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	query := renewJobLeaseQuery()
	if err = r.pg.QueryRow(ctx, query, jobID, leaseToken, leaseSeconds(leaseDuration), workflowGeneration).Scan(&expiresAt); err != nil {
		if r.pg.IsNoRows(err) {
			return time.Time{}, status.Error(grpccodes.FailedPrecondition, "renew job lease: job lease not held")
		}
		return time.Time{}, r.mapJobLeaseWriteError(err, "renew job lease")
	}
	return expiresAt, nil
}

func renewJobLeaseQuery() string {
	// Rebases lock the workflow before the job, as CancelJob does. Ordinary
	// heartbeats need only the job. Sample the clock after both possible waits.
	return fmt.Sprintf(`
		WITH
			locked_job AS MATERIALIZED (
				SELECT
					j.id,
					j.lease_expires_at
				FROM
					%s AS j
				WHERE
					j.id = $1
					AND j.lease_token = $2
					AND j.status = 'RUNNING'
					AND (
						$4::bigint = 0
						OR (
							j.trigger = 'MANUAL'
							AND EXISTS (
								SELECT
									1
								FROM
									%s AS w
								WHERE
									w.id = j.workflow_id
									AND w.generation = $4
									AND w.terminated_at IS NULL
									AND w.build_status = 'COMPLETED'
								FOR UPDATE OF w
							)
						)
					)
				FOR UPDATE OF j
			),
			renewal AS (
				SELECT
					id,
					lease_expires_at,
					clock_timestamp() AT TIME ZONE 'utc' AS renewed_at
				FROM
					locked_job
			)
		UPDATE %s AS job
		SET
			lease_expires_at = renewal.renewed_at + ($3::int * interval '1 second'),
			last_heartbeat_at = renewal.renewed_at,
			claimed_workflow_generation = CASE
				WHEN $4 > 0 THEN $4
				ELSE claimed_workflow_generation
			END
		FROM
			renewal
		WHERE
			job.id = renewal.id
			AND job.lease_token = $2
			AND job.status = 'RUNNING'
			AND renewal.lease_expires_at > renewal.renewed_at
		RETURNING
			job.lease_expires_at;
	`, postgres.TableJobs, postgres.TableWorkflows, postgres.TableJobs)
}

// AttachJobContainer attaches a Docker container ID to a running claimed job.
func (r *Repository) AttachJobContainer(ctx context.Context, jobID, leaseToken, containerID, runtimeNodeID, commandID string) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.AttachJobContainer")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, runtimeNodeID, err = normalizeAttachJobContainerIdentity(jobID, runtimeNodeID)
	if err != nil {
		return err
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return r.mapJobLeaseWriteError(err, "start attach-container transaction")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)
	if lockErr := r.lockJobWorkflow(ctx, tx, jobID); lockErr != nil {
		return lockErr
	}
	requestHash, replay, err := reserveJobCommand(ctx, tx, jobID, commandidempotency.OperationJobAttachContainer, commandID, map[string]any{
		leaseTokenField: leaseToken, "container_id": containerID, "runtime_node_id": runtimeNodeID,
	})
	if err != nil {
		return err
	}
	if replay {
		return tx.Commit(ctx)
	}

	query := fmt.Sprintf(`
		UPDATE %s
		SET
			container_id = $3
		WHERE
			id = $1
			AND lease_token = $2
			AND status = 'RUNNING'
			AND lease_expires_at > (clock_timestamp() AT TIME ZONE 'utc')
			AND (
				container_id IS NULL
				OR container_id = $3
			)
			AND COALESCE(runtime_node_id, '') = $4
			AND EXISTS (
				SELECT
					1
				FROM
					container_creation_intents i
					JOIN container_materializations m ON m.intent_id = i.id
				WHERE
					i.job_id = $1
					AND i.attempt = jobs.attempts
					AND i.container_id = $3
					AND m.container_id = $3
					AND i.closed_at IS NULL
					AND i.process_instance_id = jobs.lease_process_instance_id
					AND i.original_lease_hash = encode(
						sha256(convert_to(jobs.lease_token, 'UTF8')),
						'hex'
					)
					AND i.runtime_node_id = jobs.runtime_node_id
					AND i.runtime_endpoint = jobs.runtime_endpoint
					AND i.workflow_generation = (
						SELECT
							generation
						FROM
							workflows
						WHERE
							id = jobs.workflow_id
					)
			);
	`, postgres.TableJobs)

	ct, err := tx.Exec(ctx, query, jobID, leaseToken, containerID, runtimeNodeID)
	if err != nil {
		return r.mapJobLeaseWriteError(err, "attach job container")
	}
	if ct.RowsAffected() == 0 {
		return status.Error(grpccodes.FailedPrecondition, "attach job container: job lease not held")
	}
	if completeErr := completeJobCommand(ctx, tx, jobID, commandidempotency.OperationJobAttachContainer, commandID, requestHash); completeErr != nil {
		return completeErr
	}
	return tx.Commit(ctx)
}

func normalizeAttachJobContainerIdentity(jobID, rawRuntimeNodeID string) (canonicalJobID, runtimeNodeID string, err error) {
	canonicalJobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return "", "", err
	}
	if rawRuntimeNodeID == "" {
		return "", "", status.Error(grpccodes.InvalidArgument, "runtime node ID is required")
	}

	// Runtime node IDs are stable opaque deployment identities backed by TEXT
	// columns (for example, "local-docker"), not UUID command identities.
	return canonicalJobID, rawRuntimeNodeID, nil
}

// CompleteJob completes a running claimed job.
func (r *Repository) CompleteJob(ctx context.Context, jobID, leaseToken, commandID string, capturedLogs uint64) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.CompleteJob")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return err
	}
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return r.mapJobLeaseWriteError(err, "start complete job transaction")
	}
	//nolint:errcheck // Successful paths commit; failed paths retain their original error.
	defer tx.Rollback(ctx)
	if lockErr := r.lockJobWorkflow(ctx, tx, jobID); lockErr != nil {
		return lockErr
	}
	requestHash, replay, err := reserveJobCommand(ctx, tx, jobID, commandidempotency.OperationJobComplete, commandID, map[string]any{capturedLogsField: capturedLogs, leaseTokenField: leaseToken})
	if err != nil {
		return err
	}
	if replay {
		return tx.Commit(ctx)
	}

	query := fmt.Sprintf(`
		UPDATE %s
		SET
			status = 'COMPLETED',
			pending_captured_logs = 0,
			completed_at = now() AT TIME ZONE 'utc',
			lease_token = NULL,
			leased_by = NULL,
			lease_process_instance_id = NULL,
			lease_expires_at = NULL,
			last_heartbeat_at = NULL
		WHERE
			id = $1
			AND lease_token = $2
			AND status = 'RUNNING'
		RETURNING
			id,
			workflow_id,
			user_id,
			started_at,
			completed_at,
			OLD.pending_captured_logs,
			claimed_workflow_generation;
	`, postgres.TableJobs)

	snapshot, err := r.scanTerminalJobSnapshot(ctx, tx, query, "complete job", jobID, leaseToken)
	if err != nil {
		return err
	}

	if outboxErr := r.insertTerminalJobOutboxEvents(ctx, tx, snapshot, capturedLogs, workflowsmodel.ActionJobCompleted, "", "", ""); outboxErr != nil {
		return outboxErr
	}
	if completeErr := completeJobCommand(ctx, tx, jobID, commandidempotency.OperationJobComplete, commandID, requestHash); completeErr != nil {
		return completeErr
	}

	if err := tx.Commit(ctx); err != nil {
		return r.mapJobLeaseWriteError(err, "commit complete job transaction")
	}

	return nil
}

// FailJob marks a running claimed job as failed.
func (r *Repository) FailJob(
	ctx context.Context,
	jobID,
	leaseToken,
	failureKind,
	errorCode,
	errorMessage,
	terminalReasonCode,
	commandID string,
	capturedLogs uint64,
) (
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.FailJob")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return err
	}
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return r.mapJobLeaseWriteError(err, "start fail job transaction")
	}
	//nolint:errcheck // Successful paths commit; failed paths retain their original error.
	defer tx.Rollback(ctx)
	if lockErr := r.lockJobWorkflow(ctx, tx, jobID); lockErr != nil {
		return lockErr
	}
	requestHash, replay, err := reserveJobCommand(ctx, tx, jobID, commandidempotency.OperationJobFail, commandID, map[string]any{
		capturedLogsField: capturedLogs, leaseTokenField: leaseToken, "failure_kind": failureKind, "error_code": errorCode,
		"error_message": truncateJobError(errorMessage), terminalReasonCodeField: terminalReasonCode,
	})
	if err != nil {
		return err
	}
	if replay {
		return tx.Commit(ctx)
	}

	// Termination or supersession committed after the claim wins over
	// failure settlement for system failures, mirroring ReleaseJobForRetry:
	// unexecuted work settles CANCELED with WORKFLOW_TERMINATED or
	// WORKFLOW_UPDATED instead of FAILED. An executed user workload failure
	// keeps its FAILED record, diagnostics and failure event, symmetric with
	// CompleteJob preserving a racing success.
	reason, termErr := r.workflowCancellationReason(ctx, tx, jobID)
	if termErr != nil {
		return termErr
	}
	if reason != "" && failureKind == jobsmodel.FailureKindSystem.ToString() {
		return r.cancelFailedAttempt(ctx, tx, jobID, leaseToken, commandID, requestHash, capturedLogs, reason)
	}

	query := fmt.Sprintf(`
		UPDATE %s
		SET
			status = 'FAILED',
			pending_captured_logs = 0,
			completed_at = now() AT TIME ZONE 'utc',
			lease_token = NULL,
			leased_by = NULL,
			lease_process_instance_id = NULL,
			lease_expires_at = NULL,
			last_heartbeat_at = NULL,
			failure_kind = $3,
			last_error_code = $4,
			last_error_message = $5,
			terminal_reason_code = $6
		WHERE
			id = $1
			AND lease_token = $2
			AND status = 'RUNNING'
		RETURNING
			id,
			workflow_id,
			user_id,
			started_at,
			completed_at,
			OLD.pending_captured_logs,
			claimed_workflow_generation;
	`, postgres.TableJobs)

	truncatedMessage := truncateJobError(errorMessage)
	snapshot, err := r.scanTerminalJobSnapshot(ctx, tx, query, "fail job", jobID, leaseToken, failureKind, errorCode, truncatedMessage, terminalReasonCode)
	if err != nil {
		return err
	}

	if outboxErr := r.insertTerminalJobOutboxEvents(ctx, tx, snapshot, capturedLogs, workflowsmodel.ActionJobFailed, failureKind, errorCode, truncatedMessage); outboxErr != nil {
		return outboxErr
	}
	if completeErr := completeJobCommand(ctx, tx, jobID, commandidempotency.OperationJobFail, commandID, requestHash); completeErr != nil {
		return completeErr
	}

	if err := tx.Commit(ctx); err != nil {
		return r.mapJobLeaseWriteError(err, "commit fail job transaction")
	}

	return nil
}

// cancelFailedAttempt settles a FailJob command for a job whose workflow was
// terminated or superseded after the claim: the attempt settles terminally as
// canceled (analytics only, mirroring the terminated/superseded release path)
// and the original failure command completes so its replay cannot repeat the
// cancellation.
func (r *Repository) cancelFailedAttempt(
	ctx context.Context, tx pgx.Tx, jobID, leaseToken, commandID, requestHash string,
	capturedLogs uint64, reason terminalreason.Code,
) error {
	row := tx.QueryRow(ctx, cancelObsoleteAttemptQuery(), jobID, leaseToken, capturedLogs > 0, reason.String())
	if settleErr := r.settleTerminalAttempt(ctx, tx, row, "fail job", capturedLogs, false); settleErr != nil {
		return settleErr
	}
	if completeErr := completeJobCommand(ctx, tx, jobID, commandidempotency.OperationJobFail, commandID, requestHash); completeErr != nil {
		return completeErr
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return r.mapJobLeaseWriteError(commitErr, "commit fail job transaction")
	}
	return nil
}

// CancelClaimedJob marks a running claimed job as canceled.
func (r *Repository) CancelClaimedJob(ctx context.Context, jobID, leaseToken, terminalReasonCode, commandID string) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.CancelClaimedJob")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return err
	}
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return r.mapJobLeaseWriteError(err, "start cancel claimed job transaction")
	}
	//nolint:errcheck // Successful paths commit; failed paths retain their original error.
	defer tx.Rollback(ctx)
	if lockErr := r.lockJobWorkflow(ctx, tx, jobID); lockErr != nil {
		return lockErr
	}
	requestHash, replay, err := reserveJobCommand(ctx, tx, jobID, commandidempotency.OperationJobCancelClaimed, commandID, map[string]any{
		leaseTokenField: leaseToken, terminalReasonCodeField: terminalReasonCode,
	})
	if err != nil {
		return err
	}
	if replay {
		return tx.Commit(ctx)
	}

	query := fmt.Sprintf(`
		UPDATE %s
		SET
			status = 'CANCELED',
			canceled_logs_reported = pending_captured_logs > 0,
			pending_captured_logs = 0,
			completed_at = now() AT TIME ZONE 'utc',
			lease_token = NULL,
			leased_by = NULL,
			lease_process_instance_id = NULL,
			lease_expires_at = NULL,
			last_heartbeat_at = NULL,
			terminal_reason_code = $3
		WHERE
			id = $1
			AND lease_token = $2
			AND status = 'RUNNING'
		RETURNING
			id, workflow_id, user_id, attempts, OLD.started_at,
			completed_at, OLD.pending_captured_logs, last_attempt_logs_count, last_attempt_duration_ms;
	`, postgres.TableJobs)
	row := tx.QueryRow(ctx, query, jobID, leaseToken, terminalReasonCode)
	// The job started, so cancellation finishes a counted terminal job.
	if logErr := r.settleTerminalAttempt(ctx, tx, row, "cancel claimed job", 0, false); logErr != nil {
		return logErr
	}
	if completeErr := completeJobCommand(ctx, tx, jobID, commandidempotency.OperationJobCancelClaimed, commandID, requestHash); completeErr != nil {
		return completeErr
	}
	if err := tx.Commit(ctx); err != nil {
		return r.mapJobLeaseWriteError(err, "commit cancel claimed job transaction")
	}
	return nil
}

// ReleaseJobForRetry releases a running claimed job back to pending for a later retry.
// If the owning workflow terminated concurrently, the job is moved to CANCELED
// with WORKFLOW_TERMINATED instead of PENDING so scheduler never resurrects it.
func (r *Repository) ReleaseJobForRetry(
	ctx context.Context,
	jobID,
	leaseToken,
	nextAttemptAt,
	errorCode,
	errorMessage,
	commandID string,
	capturedLogs uint64,
) (
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.ReleaseJobForRetry")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return err
	}
	nextAttemptAtTime, err := parseTime(nextAttemptAt)
	if err != nil {
		return status.Errorf(grpccodes.InvalidArgument, "invalid next_attempt_at time format: %v", err)
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return r.mapJobLeaseWriteError(err, "start release job for retry transaction")
	}
	//nolint:errcheck // Successful paths commit; failed paths retain their original error.
	defer tx.Rollback(ctx)
	if lockErr := r.lockJobWorkflow(ctx, tx, jobID); lockErr != nil {
		return lockErr
	}
	// Hashing the normalized instant rather than the supplied text keeps one retry one
	// request: the stored next_attempt_at is UTC either way, so two spellings of the same
	// instant must not reserve two command identities or reject the second as a mismatch.
	requestHash, replay, err := reserveJobCommand(ctx, tx, jobID, commandidempotency.OperationJobReleaseForRetry, commandID, map[string]any{
		capturedLogsField: capturedLogs, leaseTokenField: leaseToken, "next_attempt_at": nextAttemptAtTime, "error_code": errorCode, "error_message": truncateJobError(errorMessage),
	})
	if err != nil {
		return err
	}
	if replay {
		return tx.Commit(ctx)
	}

	reason, termErr := r.workflowCancellationReason(ctx, tx, jobID)
	if termErr != nil {
		return termErr
	}
	var row pgx.Row
	if reason != "" {
		row = tx.QueryRow(ctx, cancelObsoleteAttemptQuery(), jobID, leaseToken, capturedLogs > 0, reason.String())
	} else {
		row = tx.QueryRow(ctx, releaseJobForRetryQuery(), jobID, leaseToken, nextAttemptAtTime,
			jobsmodel.FailureKindSystem.ToString(), errorCode, truncateJobError(errorMessage), capturedLogs)
	}
	if logErr := r.settleReleaseAttempt(ctx, tx, row, jobID, reason != "", capturedLogs); logErr != nil {
		return logErr
	}
	if completeErr := completeJobCommand(ctx, tx, jobID, commandidempotency.OperationJobReleaseForRetry, commandID, requestHash); completeErr != nil {
		return completeErr
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return r.mapJobLeaseWriteError(commitErr, "commit release job for retry transaction")
	}
	return nil
}

// RecoverExpiredJobLeases atomically claims running jobs with expired leases for recovery.
func (r *Repository) RecoverExpiredJobLeases(
	ctx context.Context,
	batchSize int32,
	workerID,
	processInstanceID,
	commandID string,
	leaseDuration time.Duration,
) (jobs []*jobsmodel.ExpiredJobLease, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.RecoverExpiredJobLeases")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	processInstanceID, err = commandidempotency.CanonicalUUID(processInstanceID, "process instance ID")
	if err != nil {
		return nil, err
	}

	if batchSize <= 0 {
		batchSize = 100
	}
	if workerID == "" {
		workerID = "execution-worker-recovery"
	}
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return nil, r.mapJobLeaseWriteError(err, "start recover leases transaction")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)
	// These command fields contain only strings and integers.
	//nolint:errcheck // The concrete input cannot produce a recoverable encoding error.
	requestHash, _ := idempotency.HashCanonical(map[string]any{
		"batch_size": batchSize, "worker_id": workerID, "process_instance_id": processInstanceID,
		"lease_duration_seconds": leaseSeconds(leaseDuration),
	})
	scope := commandidempotency.WorkerScope(processInstanceID)
	reservation, err := commandidempotency.Reserve(ctx, tx, scope, commandidempotency.OperationJobRecoverExpiredLeases, commandID, requestHash)
	if err != nil {
		return nil, err
	}
	if reservation.Replay {
		return r.replayExpiredJobRecovery(ctx, tx, reservation.Response, workerID, processInstanceID, leaseDuration)
	}

	leaseToken := fmt.Sprintf("%s:%s", workerID, uuid.NewString())
	query := recoverExpiredJobLeasesQuery()

	rows, err := tx.Query(ctx, query, batchSize, leaseToken, workerID, leaseSeconds(leaseDuration), int64(r.cfg.RuntimeHeartbeatTTL.Seconds()), int64(r.cfg.RuntimeLostAfter.Seconds()), processInstanceID)
	if err != nil {
		if mappedErr := r.mapJobLeaseReadError(err, "recover expired job leases"); mappedErr != nil {
			return nil, mappedErr
		}
	}

	return r.completeExpiredRecovery(ctx, tx, scope, commandID, requestHash, rows)
}

type recoveryReplayIdentity struct {
	ID         string `json:"id"`
	LeaseToken string `json:"lease_token"`
}

func (r *Repository) renewRecoveryReplay(
	ctx context.Context,
	tx pgx.Tx,
	stored []*jobsmodel.ExpiredJobLease,
	workerID, processInstanceID string,
	leaseDuration time.Duration,
) ([]*jobsmodel.ExpiredJobLease, error) {
	if len(stored) == 0 {
		return stored, nil
	}
	identities := recoveryReplayIdentities(stored)
	// Recovery identities contain only strings.
	//nolint:errcheck // The concrete input cannot produce a recoverable encoding error.
	encoded, _ := json.Marshal(identities)

	rows, err := tx.Query(
		ctx,
		renewRecoveryReplayQuery(),
		string(encoded),
		workerID,
		processInstanceID,
		leaseSeconds(leaseDuration),
	)
	if err != nil {
		return nil, r.mapJobLeaseWriteError(err, "renew recovery replay")
	}
	return collectRenewedRecoveryJobs(rows, stored)
}

func validateClaimReplayQuery() string {
	return fmt.Sprintf(`
		SELECT
			job.lease_expires_at
		FROM
			%s AS job
		WHERE
			job.id = $1
			AND job.status = 'RUNNING'
			AND job.lease_token = $2
			AND job.leased_by = $3
			AND job.lease_process_instance_id = $4
			AND job.dispatch_attempts = $5
			AND job.lease_expires_at > clock_timestamp() AT TIME ZONE 'utc';
	`, postgres.TableJobs)
}

func renewRecoveryReplayQuery() string {
	return fmt.Sprintf(`
		WITH
			requested AS (
				SELECT
					id,
					lease_token
				FROM
					jsonb_to_recordset($1::jsonb) AS identity (id UUID, lease_token TEXT)
			),
			renewal AS (
				SELECT
					clock_timestamp() AT TIME ZONE 'utc' AS renewed_at
			)
		UPDATE %s AS job
		SET
			lease_expires_at = renewal.renewed_at + ($4::int * interval '1 second'),
			last_heartbeat_at = renewal.renewed_at
		FROM
			requested,
			renewal
		WHERE
			job.id = requested.id
			AND job.lease_token = requested.lease_token
			AND job.leased_by = $2
			AND job.lease_process_instance_id = $3
			AND job.status = 'RUNNING'
			AND job.lease_expires_at > renewal.renewed_at
		RETURNING
			job.id::text;
	`, postgres.TableJobs)
}

func releaseJobForRetryQuery() string {
	return fmt.Sprintf(`
		UPDATE %s
		SET
			status = 'PENDING',
			pending_captured_logs = 0,
			last_attempt_logs_count = GREATEST($7, pending_captured_logs),
			last_attempt_duration_ms = GREATEST(
				0,
				COALESCE(
					FLOOR(EXTRACT(EPOCH FROM ((now() AT TIME ZONE 'utc') - started_at)) * 1000)::bigint,
					0
				)
			),
			queued_at = NULL,
			container_id = NULL,
			runtime_node_id = NULL,
			runtime_endpoint = NULL,
			started_at = NULL,
			completed_at = NULL,
			lease_token = NULL,
			leased_by = NULL,
			lease_process_instance_id = NULL,
			lease_expires_at = NULL,
			last_heartbeat_at = NULL,
			terminal_reason_code = NULL,
			next_attempt_at = $3,
			failure_kind = $4,
			last_error_code = $5,
			last_error_message = $6
		WHERE
			id = $1
			AND lease_token = $2
			AND status = 'RUNNING'
		RETURNING
			id, workflow_id, user_id, attempts, OLD.started_at,
			(now() AT TIME ZONE 'utc'), OLD.pending_captured_logs, last_attempt_logs_count, last_attempt_duration_ms;
	`, postgres.TableJobs)
}

// The workflow lock held by both settlement commands serializes this decision
// with updates and termination. Only automatic jobs have a pinned schedule.
func (r *Repository) workflowCancellationReason(ctx context.Context, tx pgx.Tx, jobID string) (terminalreason.Code, error) {
	query := fmt.Sprintf(`
		SELECT
			w.terminated_at IS NOT NULL,
			j.trigger = 'AUTOMATIC' AND COALESCE(j.workflow_generation > 0 AND j.workflow_generation <> w.generation, FALSE)
		FROM
			%s AS w
			JOIN %s AS j ON j.workflow_id = w.id
		WHERE
			j.id = $1
		LIMIT
			1
		FOR UPDATE OF
			w;
	`, postgres.TableWorkflows, postgres.TableJobs)
	var terminated, superseded bool
	if err := tx.QueryRow(ctx, query, jobID).Scan(&terminated, &superseded); err != nil {
		if r.pg.IsNoRows(err) {
			return "", nil
		}
		return "", r.mapJobLeaseReadError(err, "check workflow lifecycle")
	}
	if terminated {
		return terminalreason.WorkflowTerminated, nil
	}
	if superseded {
		return terminalreason.WorkflowUpdated, nil
	}
	return "", nil
}

func cancelObsoleteAttemptQuery() string {
	return fmt.Sprintf(`
		UPDATE %s
		SET
			status = 'CANCELED',
			canceled_logs_reported = pending_captured_logs > 0 OR $3,
			pending_captured_logs = 0,
			completed_at = now() AT TIME ZONE 'utc',
			lease_token = NULL,
			leased_by = NULL,
			lease_process_instance_id = NULL,
			lease_expires_at = NULL,
			last_heartbeat_at = NULL,
			terminal_reason_code = $4
		WHERE
			id = $1
			AND lease_token = $2
			AND status = 'RUNNING'
		RETURNING
			id, workflow_id, user_id, attempts, OLD.started_at,
			completed_at, OLD.pending_captured_logs, last_attempt_logs_count, last_attempt_duration_ms;
	`, postgres.TableJobs)
}

func reserveJobCommand(
	ctx context.Context,
	tx pgx.Tx,
	jobID, operation, commandID string,
	fields map[string]any,
) (requestHash string, replay bool, err error) {
	fields["job_id"] = jobID
	requestHash, err = idempotency.HashCanonical(fields)
	if err != nil {
		return "", false, status.Errorf(grpccodes.Internal, "failed to hash %s command: %v", operation, err)
	}
	reservation, err := commandidempotency.Reserve(ctx, tx, commandidempotency.JobScope(jobID), operation, commandID, requestHash)
	if err != nil {
		return "", false, err
	}
	return requestHash, reservation.Replay, nil
}

func completeJobCommand(ctx context.Context, tx pgx.Tx, jobID, operation, commandID, requestHash string) error {
	return commandidempotency.Complete(
		ctx,
		tx,
		commandidempotency.JobScope(jobID),
		operation,
		commandID,
		requestHash,
		jobID,
		struct{}{},
		commandidempotency.ClientCommandRetention,
	)
}

func recoverExpiredJobLeasesQuery() string {
	return fmt.Sprintf(`
		WITH
			expired AS (
				SELECT
					j.id
				FROM
					%s AS j
					LEFT JOIN %s AS rn ON rn.id = j.runtime_node_id
				WHERE
					j.status = 'RUNNING'
					AND j.lease_token IS NOT NULL
					AND j.lease_expires_at IS NOT NULL
					AND j.lease_expires_at < (now() AT TIME ZONE 'utc')
					AND (
						j.runtime_node_id IS NULL
						OR rn.id IS NULL
						OR rn.status IN ('UNHEALTHY', 'DRAINING')
						OR (
							rn.status = 'READY'
							AND rn.last_heartbeat_at > (now() AT TIME ZONE 'utc') - ($5::int * interval '1 second')
						)
						OR rn.last_heartbeat_at <= (now() AT TIME ZONE 'utc') - ($6::int * interval '1 second')
					)
				ORDER BY
					j.lease_expires_at ASC,
					j.id ASC
				FOR UPDATE OF
					j SKIP LOCKED
				LIMIT
					$1
			)
		UPDATE %s AS j
		SET
			lease_token = $2,
			leased_by = $3,
			lease_process_instance_id = $7,
			lease_expires_at = (now() AT TIME ZONE 'utc') + ($4::int * interval '1 second'),
			last_heartbeat_at = now() AT TIME ZONE 'utc'
		FROM
			expired
			JOIN %s AS w ON w.id = (
				SELECT
					workflow_id
				FROM
					%s
				WHERE
					id = expired.id
			)
			LEFT JOIN %s AS rn ON rn.id = (
				SELECT
					runtime_node_id
				FROM
					%s
				WHERE
					id = expired.id
			)
		WHERE
			j.id = expired.id
		RETURNING
			j.id,
			j.workflow_id,
			j.user_id,
			j.container_id,
			j.lease_token,
			j.leased_by,
			j.trigger,
			j.scheduled_at,
			j.attempts,
			w.log_retention,
			j.runtime_node_id,
			COALESCE(
				NULLIF(j.runtime_endpoint, ''),
				rn.docker_endpoint
			) AS runtime_endpoint,
			-- DRAINING stops new claims but may still allow owner-aware Docker cleanup.
			-- Only missing, unhealthy, or lost runtimes are treated as unavailable.
			(
				j.runtime_node_id IS NOT NULL
				AND (
					rn.id IS NULL
					OR rn.status = 'UNHEALTHY'
					OR rn.last_heartbeat_at <= (now() AT TIME ZONE 'utc') - ($6::int * interval '1 second')
				)
			) AS runtime_unavailable;
	`, postgres.TableJobs, postgres.TableRuntimeNodes, postgres.TableJobs, postgres.TableWorkflows, postgres.TableJobs, postgres.TableRuntimeNodes, postgres.TableJobs)
}

func queuedContainerJobMissingRuntimeQuery() string {
	return fmt.Sprintf(`
		SELECT
			EXISTS (
				SELECT
					1
				FROM
					%s AS j
					JOIN %s AS w ON w.id = j.workflow_id
				WHERE
					j.id = $1
					AND j.workflow_id = $2
					AND j.status = 'QUEUED'
					AND j.dispatch_attempts = $3
					AND w.kind = 'CONTAINER'
					AND NOT EXISTS (
						SELECT
							1
						FROM
							%s AS rn
						WHERE
							rn.status = 'READY'
							AND rn.last_heartbeat_at > (now() AT TIME ZONE 'utc') - ($4::int * interval '1 second')
							AND rn.running_jobs < rn.max_concurrency
					)
			);
	`, postgres.TableJobs, postgres.TableWorkflows, postgres.TableRuntimeNodes)
}

func (r *Repository) scanTerminalJobSnapshot(
	ctx context.Context,
	tx pgx.Tx,
	query, operation string,
	args ...any,
) (*terminalJobSnapshot, error) {
	snapshot := &terminalJobSnapshot{}
	err := tx.QueryRow(ctx, query, args...).Scan(
		&snapshot.ID,
		&snapshot.WorkflowID,
		&snapshot.UserID,
		&snapshot.StartedAt,
		&snapshot.CompletedAt,
		&snapshot.PendingCapturedLogs,
		&snapshot.ClaimedWorkflowGeneration,
	)
	if err == nil {
		return snapshot, nil
	}
	if r.pg.IsNoRows(err) {
		return nil, status.Errorf(grpccodes.FailedPrecondition, "%s: job lease not held", operation)
	}

	return nil, r.mapJobLeaseWriteError(err, operation)
}

func (r *Repository) insertTerminalJobOutboxEvents(
	ctx context.Context,
	tx pgx.Tx,
	job *terminalJobSnapshot,
	capturedLogs uint64,
	action workflowsmodel.Action,
	failureKind,
	errorCode,
	errorMessage string,
) error {
	if err := insertTerminalJobAnalytics(ctx, tx, job, capturedLogs, false); err != nil {
		return err
	}

	event := &workflowsmodel.WorkflowEvent{
		EventKey:     idempotency.JobWorkflowEventKey(job.ID, action.ToString()),
		ID:           job.WorkflowID,
		UserID:       job.UserID,
		Action:       action,
		JobID:        job.ID,
		Generation:   job.ClaimedWorkflowGeneration.Int64,
		FailureKind:  failureKind,
		ErrorCode:    errorCode,
		ErrorMessage: errorMessage,
	}
	return outbox.InsertTx(ctx, tx, &outbox.Event{
		Topic:    kafka.TopicWorkflows,
		KafkaKey: job.WorkflowID,
		EventKey: event.EventKey,
		Payload:  event,
	})
}

// insertTerminalJobAnalytics records the single terminal analytics event for
// a job: completion, failure, or cancellation after it started running.
// useLastAttempt marks a between-attempts cancellation: the final attempt
// already settled logs-only at release, so its persisted logs and duration
// carry the terminal-scoped aggregates (and credit the job as logged when
// it captured lines) while this event adds no all-attempts totals again.
func insertTerminalJobAnalytics(ctx context.Context, tx pgx.Tx, job *terminalJobSnapshot, capturedLogs uint64, useLastAttempt bool) error {
	durationMs := job.executionDurationMs()
	logsCount := max(capturedLogs, job.PendingCapturedLogs)
	terminalDurationMs, terminalLogsCount := durationMs, logsCount
	if useLastAttempt {
		// The released attempt settled its duration logs-only; never settle
		// it again here even if a stale started_at survived.
		durationMs = 0
		terminalDurationMs, terminalLogsCount = job.LastAttemptDurationMs, job.LastAttemptLogs
	}
	data := analyticsmodel.EventTypeJobsData{
		JobExecutionDurationMs: durationMs,
		LogsCount:              logsCount,
		CountLoggedJob:         useLastAttempt && job.LastAttemptLogs > 0,
		TerminalDurationMs:     terminalDurationMs,
		TerminalLogsCount:      terminalLogsCount,
	}
	return insertJobAnalytics(ctx, tx, idempotency.JobCompletedAnalyticsEventKey(job.ID), job.UserID, job.WorkflowID, data)
}

func insertJobAnalytics(ctx context.Context, tx pgx.Tx, key, userID, workflowID string, data analyticsmodel.EventTypeJobsData) error {
	return outbox.InsertTx(ctx, tx, &outbox.Event{
		Topic: kafka.TopicAnalytics, KafkaKey: workflowID, EventKey: key,
		Payload: &analyticsmodel.Envelope[analyticsmodel.EventTypeJobsData]{
			EventKey: key, UserID: userID, WorkflowID: workflowID, EventType: analyticsmodel.EventTypeJobs, Data: data,
		},
	})
}

type attemptAnalytics struct {
	UserID     string
	WorkflowID string
	Number     int32
}

// scanJobSettlement scans the shared settlement RETURNING shape: job,
// workflow, user, attempts, started_at, ended_at, pending captured logs,
// last released attempt's settled logs and duration.
func scanJobSettlement(row pgx.Row) (*terminalJobSnapshot, attemptAnalytics, error) {
	snapshot := &terminalJobSnapshot{}
	var attempt attemptAnalytics
	if err := row.Scan(
		&snapshot.ID, &snapshot.WorkflowID, &snapshot.UserID, &attempt.Number, &snapshot.StartedAt,
		&snapshot.CompletedAt, &snapshot.PendingCapturedLogs, &snapshot.LastAttemptLogs, &snapshot.LastAttemptDurationMs,
	); err != nil {
		return nil, attemptAnalytics{}, err
	}
	attempt.UserID = snapshot.UserID
	attempt.WorkflowID = snapshot.WorkflowID
	return snapshot, attempt, nil
}

// settleTerminalAttempt records the terminal analytics event for a job that
// started and then finished without completing or failing (cancellation).
func (r *Repository) settleTerminalAttempt(ctx context.Context, tx pgx.Tx, row pgx.Row, operation string, capturedLogs uint64, useLastAttempt bool) error {
	snapshot, _, err := scanJobSettlement(row)
	if r.pg.IsNoRows(err) {
		return status.Errorf(grpccodes.FailedPrecondition, "%s: job lease not held", operation)
	}
	if err != nil {
		return r.mapJobLeaseWriteError(err, operation)
	}
	return insertTerminalJobAnalytics(ctx, tx, snapshot, capturedLogs, useLastAttempt)
}

// settleReleaseAttempt settles a retry release: an obsolete job turns
// the release into a terminal cancellation, otherwise the finished attempt
// settles logs-only and the job stays countable by its later terminal event.
func (r *Repository) settleReleaseAttempt(ctx context.Context, tx pgx.Tx, row pgx.Row, jobID string, canceled bool, capturedLogs uint64) error {
	if canceled {
		return r.settleTerminalAttempt(ctx, tx, row, "release job for retry", capturedLogs, false)
	}
	return r.settleAttemptLogs(ctx, tx, row, jobID, "release job for retry", capturedLogs)
}

// settleJobCancellation settles analytics for a canceled job: one that
// started finishes as a counted terminal job, whether it is canceled while
// running or between attempts (PENDING/QUEUED after a retry release, where
// attempts > 0 but started_at was cleared, so the terminal event settles no
// all-attempts duration twice — the released attempt already settled it
// logs-only — and instead carries its persisted logs and duration for the
// terminal-scoped aggregates). One canceled before starting settles
// logs-only (its pending count, if any).
func (r *Repository) settleJobCancellation(ctx context.Context, tx pgx.Tx, row pgx.Row, jobID, previousStatus string, attempts int32) error {
	if previousStatus == jobsmodel.JobStatusRunning.ToString() {
		return r.settleTerminalAttempt(ctx, tx, row, "cancel job", 0, false)
	}
	if attempts > 0 {
		// Between attempts: the final released attempt's logs already settled
		// without credit, so credit them on this terminal event (no
		// all-attempts recount) and carry its persisted logs/duration in the
		// terminal fields.
		return r.settleTerminalAttempt(ctx, tx, row, "cancel job", 0, true)
	}
	return r.settleAttemptLogs(ctx, tx, row, jobID, "cancel job", 0)
}

// Both sources describe the same stream. Keep the larger observation if the
// cleanup replay and the direct report saw different prefixes.
func (r *Repository) settleAttemptLogs(ctx context.Context, tx pgx.Tx, row pgx.Row, jobID, operation string, capturedLogs uint64) error {
	snapshot, attempt, err := scanJobSettlement(row)
	if r.pg.IsNoRows(err) {
		return status.Errorf(grpccodes.FailedPrecondition, "%s: job lease not held", operation)
	}
	if err != nil {
		return r.mapJobLeaseWriteError(err, operation)
	}
	return attempt.insertLogs(ctx, tx, jobID, max(capturedLogs, snapshot.PendingCapturedLogs), snapshot.executionDurationMs(), false)
}

// One key per attempt across release, pre-start cancellation, and
// post-cancellation cleanup recovery, without incrementing jobs_count.
// Plain logs-only events advance only the all-attempts logs/duration; a
// credited cleanup recovery (zero added duration) also credits the logged
// job and its lines join terminal logs in the processor.
func (a attemptAnalytics) insertLogs(ctx context.Context, tx pgx.Tx, jobID string, count, durationMs uint64, creditLoggedJob bool) error {
	if count == 0 && durationMs == 0 {
		return nil
	}
	key := idempotency.JobAttemptLogsEventKey(jobID, a.Number)
	data := analyticsmodel.EventTypeJobsData{
		LogsCount: count, LogsOnly: true, CountLoggedJob: creditLoggedJob, JobExecutionDurationMs: durationMs,
	}
	return insertJobAnalytics(ctx, tx, key, a.UserID, a.WorkflowID, data)
}

func (j *terminalJobSnapshot) executionDurationMs() uint64 {
	if j == nil || !j.StartedAt.Valid {
		return 0
	}
	milliseconds := j.CompletedAt.Sub(j.StartedAt.Time).Milliseconds()
	if milliseconds < 0 {
		return 0
	}
	return uint64(milliseconds)
}

func (r *Repository) mapJobLeaseReadError(err error, operation string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(grpccodes.DeadlineExceeded, err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(grpccodes.Canceled, err.Error())
	}
	if r.pg.IsNoRows(err) {
		return status.Errorf(grpccodes.NotFound, "%s: job not found", operation)
	}
	if r.pg.IsInvalidTextRepresentation(err) {
		return status.Errorf(grpccodes.InvalidArgument, "%s: invalid job ID: %v", operation, err)
	}

	return status.Errorf(grpccodes.Internal, "%s: %v", operation, err)
}

func (r *Repository) mapJobLeaseWriteError(err error, operation string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(grpccodes.DeadlineExceeded, err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(grpccodes.Canceled, err.Error())
	}
	if r.pg.IsInvalidTextRepresentation(err) {
		return status.Errorf(grpccodes.InvalidArgument, "%s: invalid job ID: %v", operation, err)
	}

	return status.Errorf(grpccodes.Internal, "%s: %v", operation, err)
}

func leaseSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 1
	}

	seconds := int64(d.Seconds())
	if seconds < 1 {
		return 1
	}

	return seconds
}

// truncateJobError truncates the error message to maxJobErrorMessageLength
// bytes. The result is always valid UTF-8: a partial multi-byte rune at the
// truncation boundary is trimmed and any invalid byte sequences (e.g. raw
// container stderr) are dropped, since Postgres TEXT columns reject invalid
// UTF-8.
func truncateJobError(message string) string {
	message = strings.ToValidUTF8(message, "")
	if len(message) <= maxJobErrorMessageLength {
		return message
	}

	truncated := message[:maxJobErrorMessageLength]
	for truncated != "" {
		r, size := utf8.DecodeLastRuneInString(truncated)
		if r != utf8.RuneError || size > 1 {
			break
		}
		truncated = truncated[:len(truncated)-1]
	}

	return truncated
}

// replayJobClaim validates the stored lease before returning an idempotent claim result.
func (r *Repository) replayJobClaim(
	ctx context.Context,
	tx pgx.Tx,
	response []byte,
	jobID, workerID, processInstanceID string,
	dispatchAttempt int32,
) (_ *jobsmodel.ClaimedJob, _ bool, _ string, err error) {
	var stored struct {
		Claimed bool                  `json:"claimed"`
		Reason  string                `json:"reason"`
		Job     *jobsmodel.ClaimedJob `json:"job,omitempty"`
	}
	if err = json.Unmarshal(response, &stored); err != nil {
		return nil, false, "", status.Errorf(grpccodes.Internal, "failed to decode claim replay: %v", err)
	}
	if !stored.Claimed || stored.Job == nil {
		if err = tx.Commit(ctx); err != nil {
			return nil, false, "", r.mapJobLeaseWriteError(err, "commit negative claim replay")
		}
		return nil, false, stored.Reason, nil
	}
	query := validateClaimReplayQuery()
	err = tx.QueryRow(
		ctx,
		query,
		jobID,
		stored.Job.LeaseToken,
		workerID,
		processInstanceID,
		dispatchAttempt,
	).Scan(&stored.Job.LeaseExpiresAt)
	if err != nil && !r.pg.IsNoRows(err) {
		return nil, false, "", r.mapJobLeaseReadError(err, "validate claim replay")
	}
	valid := err == nil
	if err = tx.Commit(ctx); err != nil {
		return nil, false, "", r.mapJobLeaseWriteError(err, "commit claim replay")
	}
	if !valid {
		return nil, false, "stored lease is no longer active", nil
	}
	return stored.Job, true, "", nil
}

// rejectJobClaim classifies a missed claim while holding the original transaction.
func (r *Repository) rejectJobClaim(
	ctx context.Context,
	tx pgx.Tx,
	jobID, workflowID string,
	dispatchAttempt int32,
	scope, commandID, requestHash string,
) (reason string, err error) {
	deferredQuery := deferBlockedJobQuery()
	deferredTag, err := tx.Exec(ctx, deferredQuery, jobID)
	if err != nil {
		return "", r.mapJobLeaseWriteError(err, "defer blocked job")
	}
	if deferredTag.RowsAffected() > 0 {
		reason = "job deferred behind another workflow job"
		response := map[string]any{claimResultField: false, claimReasonField: reason}
		if completeErr := commandidempotency.Complete(
			ctx, tx, scope, commandidempotency.OperationJobClaim,
			commandID, requestHash, jobID, response, commandidempotency.ClientCommandRetention,
		); completeErr != nil {
			return "", completeErr
		}
		if err = tx.Commit(ctx); err != nil {
			return "", r.mapJobLeaseWriteError(err, "commit blocked claim")
		}
		return reason, nil
	}

	var noRuntime bool
	runtimeErr := tx.QueryRow(ctx, queuedContainerJobMissingRuntimeQuery(), jobID, workflowID, dispatchAttempt, int64(r.cfg.RuntimeHeartbeatTTL.Seconds())).Scan(&noRuntime)
	if runtimeErr != nil {
		return "", r.mapJobLeaseReadError(runtimeErr, "check queued job runtime availability")
	}
	if noRuntime {
		return "", status.Error(grpccodes.Unavailable, "no healthy runtime node is available")
	}

	var jobStatus string
	var storedDispatch int32
	query := fmt.Sprintf(`SELECT status, dispatch_attempts FROM %s WHERE id = $1 AND workflow_id = $2`, postgres.TableJobs)
	if err = tx.QueryRow(ctx, query, jobID, workflowID).Scan(&jobStatus, &storedDispatch); err != nil {
		if r.pg.IsNoRows(err) {
			return "", status.Error(grpccodes.NotFound, "job not found")
		}
		return "", r.mapJobLeaseReadError(err, "read claim rejection")
	}
	if jobStatus != jobsmodel.JobStatusQueued.ToString() {
		reason = fmt.Sprintf("job status is %s", jobStatus)
	} else {
		reason = fmt.Sprintf("dispatch attempt mismatch: current %d", storedDispatch)
	}
	response := map[string]any{claimResultField: false, claimReasonField: reason}
	if completeErr := commandidempotency.Complete(
		ctx, tx, scope, commandidempotency.OperationJobClaim,
		commandID, requestHash, jobID, response, commandidempotency.ClientCommandRetention,
	); completeErr != nil {
		return "", completeErr
	}
	if err = tx.Commit(ctx); err != nil {
		return "", r.mapJobLeaseWriteError(err, "commit rejected claim")
	}
	return reason, nil
}

func (r *Repository) replayExpiredJobRecovery(
	ctx context.Context,
	tx pgx.Tx,
	response []byte,
	workerID, processInstanceID string,
	leaseDuration time.Duration,
) (jobs []*jobsmodel.ExpiredJobLease, err error) {
	if err = json.Unmarshal(response, &jobs); err != nil {
		return nil, status.Errorf(grpccodes.Internal, "failed to decode recovery replay: %v", err)
	}
	jobs, err = r.renewRecoveryReplay(ctx, tx, jobs, workerID, processInstanceID, leaseDuration)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, r.mapJobLeaseWriteError(err, "commit recovery replay")
	}
	return jobs, nil
}

func recoveryReplayIdentities(stored []*jobsmodel.ExpiredJobLease) []recoveryReplayIdentity {
	identities := make([]recoveryReplayIdentity, 0, len(stored))
	for _, job := range stored {
		if job != nil {
			identities = append(identities, recoveryReplayIdentity{ID: job.ID, LeaseToken: job.LeaseToken})
		}
	}
	return identities
}

func activeRecoveryReplayJobs(stored []*jobsmodel.ExpiredJobLease, renewedIDs []string) []*jobsmodel.ExpiredJobLease {
	renewed := make(map[string]struct{}, len(renewedIDs))
	for _, id := range renewedIDs {
		renewed[id] = struct{}{}
	}
	active := make([]*jobsmodel.ExpiredJobLease, 0, len(renewed))
	for _, job := range stored {
		if job != nil {
			if _, ok := renewed[job.ID]; ok {
				active = append(active, job)
			}
		}
	}
	return active
}

// collectRenewedRecoveryJobs decodes renewed authorities and retains their stored
// response entries in order. CollectRows closes its result set.
func collectRenewedRecoveryJobs(rows pgx.Rows, stored []*jobsmodel.ExpiredJobLease) ([]*jobsmodel.ExpiredJobLease, error) {
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		if contextStatus := status.FromContextError(err); contextStatus.Code() != grpccodes.Unknown {
			return nil, contextStatus.Err()
		}
		return nil, status.Errorf(grpccodes.Internal, "failed to collect renewed recovery replay leases: %v", err)
	}
	return activeRecoveryReplayJobs(stored, ids), nil
}

// completeExpiredRecovery consumes the recovery result and atomically completes
// its command. CollectRows closes the result set; the caller owns rollback.
func (r *Repository) completeExpiredRecovery(
	ctx context.Context,
	tx pgx.Tx,
	scope, commandID, requestHash string,
	rows pgx.Rows,
) ([]*jobsmodel.ExpiredJobLease, error) {
	jobs, err := pgx.CollectRows(rows, pgx.RowToAddrOfStructByName[jobsmodel.ExpiredJobLease])
	if err != nil {
		if contextStatus := status.FromContextError(err); contextStatus.Code() != grpccodes.Unknown {
			return nil, contextStatus.Err()
		}
		return nil, status.Errorf(grpccodes.Internal, "failed to collect expired job leases: %v", err)
	}
	if completeErr := commandidempotency.Complete(
		ctx, tx, scope, commandidempotency.OperationJobRecoverExpiredLeases,
		commandID, requestHash, "", jobs, commandidempotency.ClientCommandRetention,
	); completeErr != nil {
		return nil, completeErr
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, r.mapJobLeaseWriteError(err, "commit recovery command")
	}
	return jobs, nil
}

func (r *Repository) lockJobWorkflow(ctx context.Context, tx pgx.Tx, jobID string) error {
	var id string
	err := tx.QueryRow(ctx, `
		SELECT
			w.id::text
		FROM
			workflows w
			JOIN jobs j ON j.workflow_id = w.id
		WHERE
			j.id = $1
		FOR UPDATE OF w
	`, jobID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return r.mapJobLeaseReadError(err, "lock job workflow")
}
