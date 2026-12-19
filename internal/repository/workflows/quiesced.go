package workflows

import (
	"context"
	"fmt"

	otelcodes "go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
)

// SetWorkflowScheduleQuiesced records or clears server-owned automatic
// scheduling quiescence for one generation. Generation-fenced: a stale
// generation, a terminated workflow or a non-completed build is a no-op,
// so a late worker can never mark or clear a newer schedule. Recording is
// idempotent for the same generation (the first timestamp stands).
func (r *Repository) SetWorkflowScheduleQuiesced(
	ctx context.Context,
	workflowID, userID string,
	generation int64,
	quiesced bool,
) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.SetWorkflowScheduleQuiesced")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	if generation < 1 {
		return status.Error(codes.InvalidArgument, "workflow generation must be at least 1")
	}
	workflowID, userID, err = commandidempotency.CanonicalWorkflowIdentity(workflowID, userID)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`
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
			AND user_id = $2
			AND generation = $3
			AND terminated_at IS NULL
			AND build_status = 'COMPLETED';
	`, postgres.TableWorkflows)
	ct, err := r.pg.Exec(ctx, query, workflowID, userID, generation, quiesced)
	if err != nil {
		return mapWorkflowWriteError(err, "failed to update workflow schedule quiescence")
	}
	if ct.RowsAffected() == 1 {
		return nil
	}
	// Fenced no-op vs missing workflow: only the latter is an error.
	var exists bool
	existsQuery := fmt.Sprintf(
		`SELECT EXISTS (SELECT 1 FROM %s WHERE id = $1 AND user_id = $2);`,
		postgres.TableWorkflows,
	)
	if err := r.pg.QueryRow(ctx, existsQuery, workflowID, userID).Scan(&exists); err != nil {
		return mapWorkflowWriteError(err, "failed to check workflow existence")
	}
	if !exists {
		return status.Error(codes.NotFound, "workflow not found")
	}
	return nil
}
