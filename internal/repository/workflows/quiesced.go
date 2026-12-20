package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	otelcodes "go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
)

// SetWorkflowScheduleQuiesced records or clears server-owned automatic
// scheduling quiescence for one generation and reports whether the
// requested state is recorded for that generation (applied).
//
// Generation-fenced: a stale generation, a terminated workflow or a
// non-completed build is a no-op (applied=false), so a late worker can
// never mark or clear a newer schedule — and must not alert for a
// transition that was rejected. Recording is idempotent for the same
// generation (the first timestamp stands).
//
// Replay-safe: recording takes the workflow row lock first — the same
// lock automatic ScheduleJob holds for its whole transaction — then
// checks whether schedulingKey was already accepted (a completed
// automatic-schedule ledger command or the automatic job itself). An
// accepted identity is never quiesced by a redelivery that recomputes
// no occurrence under changed timezone rules; applied=false. The two
// outcomes are mutually exclusive for one scheduling identity.
func (r *Repository) SetWorkflowScheduleQuiesced(
	ctx context.Context,
	workflowID, userID string,
	generation int64,
	quiesced bool,
	schedulingKey string,
) (applied bool, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.SetWorkflowScheduleQuiesced")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	if generation < 1 {
		return false, status.Error(codes.InvalidArgument, "workflow generation must be at least 1")
	}
	workflowID, userID, err = commandidempotency.CanonicalWorkflowIdentity(workflowID, userID)
	if err != nil {
		return false, err
	}
	if quiesced {
		schedulingKey, err = commandidempotency.NormalizeKey(schedulingKey)
		if err != nil {
			return false, err
		}
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return false, mapWorkflowWriteError(err, "failed to start quiescence transaction")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)

	fenced, err := lockWorkflowForQuiescence(ctx, tx, workflowID, userID, generation)
	if err != nil {
		return false, err
	}
	if fenced {
		return false, nil
	}

	if quiesced {
		accepted, acceptedErr := automaticScheduleAccepted(ctx, tx, workflowID, schedulingKey)
		if acceptedErr != nil {
			return false, acceptedErr
		}
		if accepted {
			return false, nil
		}
	}

	updateQuery := fmt.Sprintf(`
		UPDATE %s
		SET
			schedule_quiesced_at = CASE
				WHEN $4 THEN COALESCE(
					CASE WHEN schedule_quiesced_generation = $3 THEN schedule_quiesced_at END,
					now() AT TIME ZONE 'utc'
				)
				ELSE NULL
			END,
			schedule_quiesced_generation = CASE WHEN $4 THEN $3 ELSE NULL END
		WHERE
			id = $1
			AND user_id = $2;
	`, postgres.TableWorkflows)
	if _, err := tx.Exec(ctx, updateQuery, workflowID, userID, generation, quiesced); err != nil {
		return false, mapWorkflowWriteError(err, "failed to update workflow schedule quiescence")
	}
	if err := tx.Commit(ctx); err != nil {
		return false, mapWorkflowWriteError(err, "failed to commit workflow schedule quiescence")
	}
	return true, nil
}

// automaticScheduleAccepted reports whether the deterministic automatic
// scheduling identity already produced its job: either the completed
// command-ledger record or the automatic job row itself (which outlives
// the ledger replay window). Caller must hold the workflow row lock so a
// concurrent ScheduleJob transaction cannot commit between this check
// and the quiescence write.
func automaticScheduleAccepted(
	ctx context.Context,
	tx pgx.Tx,
	workflowID, schedulingKey string,
) (bool, error) {
	query := fmt.Sprintf(`
		SELECT
			EXISTS (
				SELECT
					1
				FROM
					%s
				WHERE
					scope = $1
					AND operation = $2
					AND idempotency_key = $3
					AND status = 'COMPLETED'
			)
			OR EXISTS (
				SELECT
					1
				FROM
					%s
				WHERE
					workflow_id = $4
					AND idempotency_key = $3
					AND trigger = 'AUTOMATIC'
			);
	`, postgres.TableCommandIdempotencyKeys, postgres.TableJobs)
	var accepted bool
	err := tx.QueryRow(
		ctx, query,
		commandidempotency.WorkflowScope(workflowID),
		commandidempotency.OperationJobScheduleAutomatic,
		schedulingKey,
		workflowID,
	).Scan(&accepted)
	if err != nil {
		return false, mapWorkflowWriteError(err, "failed to check accepted automatic schedule")
	}
	return accepted, nil
}

// lockWorkflowForQuiescence takes the workflow row lock and reports
// whether the request is fenced (stale generation, terminated, or
// non-completed build). A missing workflow is NotFound.
func lockWorkflowForQuiescence(
	ctx context.Context,
	tx pgx.Tx,
	workflowID, userID string,
	generation int64,
) (bool, error) {
	var (
		currentGeneration int64
		terminatedAt      sql.NullTime
		buildStatus       string
	)
	lockQuery := fmt.Sprintf(`
		SELECT
			generation,
			terminated_at,
			build_status
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		FOR UPDATE;
	`, postgres.TableWorkflows)
	err := tx.QueryRow(ctx, lockQuery, workflowID, userID).Scan(
		&currentGeneration, &terminatedAt, &buildStatus,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, status.Error(codes.NotFound, "workflow not found")
	}
	if err != nil {
		return false, mapWorkflowWriteError(err, "failed to lock workflow for schedule quiescence")
	}
	return currentGeneration != generation || terminatedAt.Valid || buildStatus != "COMPLETED", nil
}
