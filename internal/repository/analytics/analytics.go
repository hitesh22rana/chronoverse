package analytics

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
)

const topWorkflowsLimit = 10

// Repository provides analytics repository.
type Repository struct {
	tp   trace.Tracer
	auth *auth.Auth
	pg   *postgres.Postgres
}

// New creates a new analytics repository.
func New(auth *auth.Auth, pg *postgres.Postgres) *Repository {
	return &Repository{
		tp:   otel.Tracer(svcpkg.Info().GetName()),
		auth: auth,
		pg:   pg,
	}
}

// GetUserAnalytics retrieves analytics data for a specific user.
func (r *Repository) GetUserAnalytics(ctx context.Context, userID string) (res *analyticsmodel.GetUserAnalyticsResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetUserAnalytics")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	tx, err := r.pg.BeginTxWithOptions(ctx, &pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, analyticsRepositoryError(err, "failed to start user analytics snapshot")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)

	query := fmt.Sprintf(`
		SELECT
			COUNT(DISTINCT workflow_id) AS total_workflows,
			COALESCE(SUM(jobs_count), 0) AS total_jobs,
			COALESCE(SUM(logs_count), 0) AS total_joblogs,
			COALESCE(SUM(total_job_execution_duration_ms), 0) AS total_job_execution_duration_ms,
			COALESCE(SUM(logged_jobs_count), 0) AS total_logged_jobs,
			COALESCE(SUM(terminal_duration_ms), 0) AS total_terminal_duration_ms,
			COALESCE(SUM(terminal_logs_count), 0) AS total_terminal_logs
		FROM
			%s
		WHERE
			user_id = $1
	`, postgres.TableAnalytics)

	rows, err := tx.Query(ctx, query, userID)
	if err != nil {
		return nil, analyticsRepositoryError(err, "failed to get user analytics")
	}

	res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[analyticsmodel.GetUserAnalyticsResponse])
	if err != nil {
		if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid user ID: %v", err)
			return nil, err
		}

		err = analyticsRepositoryError(err, "failed to get user analytics")
		return nil, err
	}

	// Fall back to the workflow's kind when the analytics row has none yet,
	// so a job event processed before the workflow-created event cannot
	// strand the row in the empty-kind bucket.
	workflowKindsQuery := fmt.Sprintf(`
		SELECT
			COALESCE(NULLIF(a.kind, ''), w.kind, '') AS kind,
			COUNT(*) AS total_workflows,
			COALESCE(SUM(a.jobs_count), 0) AS total_jobs,
			COALESCE(SUM(a.logs_count), 0) AS total_joblogs,
			COALESCE(SUM(a.total_job_execution_duration_ms), 0) AS total_job_execution_duration_ms,
			COALESCE(SUM(a.logged_jobs_count), 0) AS total_logged_jobs,
			COALESCE(SUM(a.terminal_duration_ms), 0) AS total_terminal_duration_ms,
			COALESCE(SUM(a.terminal_logs_count), 0) AS total_terminal_logs
		FROM
			%s a
			LEFT JOIN %s w ON w.id = a.workflow_id
			AND w.user_id = a.user_id
		WHERE
			a.user_id = $1
		GROUP BY
			COALESCE(NULLIF(a.kind, ''), w.kind, '')
		ORDER BY
			total_jobs DESC,
			COALESCE(NULLIF(a.kind, ''), w.kind, '') ASC
	`, postgres.TableAnalytics, postgres.TableWorkflows)

	workflowKindRows, err := tx.Query(ctx, workflowKindsQuery, userID)
	if err != nil {
		return nil, analyticsRepositoryError(err, "failed to get workflow kind analytics")
	}

	res.WorkflowKinds, err = pgx.CollectRows(
		workflowKindRows,
		pgx.RowToAddrOfStructByName[analyticsmodel.WorkflowKindAnalytics],
	)
	if err != nil {
		return nil, analyticsRepositoryError(err, "failed to collect workflow kind analytics")
	}

	topWorkflowsQuery := fmt.Sprintf(`
		SELECT
			a.workflow_id,
			COALESCE(w.name, 'Deleted workflow') AS workflow_name,
			COALESCE(NULLIF(a.kind, ''), w.kind, '') AS kind,
			a.jobs_count AS total_jobs,
			a.logs_count AS total_joblogs,
			a.total_job_execution_duration_ms,
			a.logged_jobs_count AS total_logged_jobs,
			a.terminal_duration_ms AS total_terminal_duration_ms,
			a.terminal_logs_count AS total_terminal_logs
		FROM
			%s a
			LEFT JOIN %s w ON w.id = a.workflow_id
			AND w.user_id = a.user_id
		WHERE
			a.user_id = $1
			AND a.jobs_count > 0
		ORDER BY
			a.jobs_count DESC,
			a.logs_count DESC,
			a.workflow_id ASC
		LIMIT
			$2
	`, postgres.TableAnalytics, postgres.TableWorkflows)

	topWorkflowRows, err := tx.Query(ctx, topWorkflowsQuery, userID, topWorkflowsLimit)
	if err != nil {
		return nil, analyticsRepositoryError(err, "failed to get top workflow analytics")
	}

	res.TopWorkflows, err = pgx.CollectRows(
		topWorkflowRows,
		pgx.RowToAddrOfStructByName[analyticsmodel.WorkflowAnalyticsSummary],
	)
	if err != nil {
		return nil, analyticsRepositoryError(err, "failed to collect top workflow analytics")
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, analyticsRepositoryError(err, "failed to commit user analytics snapshot")
	}

	return res, nil
}

func analyticsRepositoryError(err error, operation string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, err.Error())
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, err.Error())
	}

	return status.Errorf(codes.Internal, "%s: %v", operation, err)
}

// GetWorkflowAnalytics retrieves analytics data for a specific workflow.
func (r *Repository) GetWorkflowAnalytics(
	ctx context.Context,
	userID,
	workflowID string,
) (
	res *analyticsmodel.GetWorkflowAnalyticsResponse,
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.GetWorkflowAnalytics")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	query := fmt.Sprintf(`
		SELECT
			workflow_id,
			jobs_count AS total_jobs,
			logs_count AS total_joblogs,
			total_job_execution_duration_ms,
			logged_jobs_count AS total_logged_jobs,
			terminal_duration_ms AS total_terminal_duration_ms,
			terminal_logs_count AS total_terminal_logs
		FROM
			%s
		WHERE
			user_id = $1
			AND workflow_id = $2
		LIMIT
			1
	`, postgres.TableAnalytics)

	rows, err := r.pg.Query(ctx, query, userID, workflowID)
	if err == nil {
		res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[analyticsmodel.GetWorkflowAnalyticsResponse])
	}
	if err != nil {
		if r.pg.IsNoRows(err) {
			err = status.Errorf(codes.NotFound, "no analytics found for workflow: %v", err)
			return nil, err
		} else if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid user ID or workflow ID: %v", err)
			return nil, err
		}

		err = analyticsRepositoryError(err, "failed to get workflow analytics")
		return nil, err
	}

	return res, nil
}
