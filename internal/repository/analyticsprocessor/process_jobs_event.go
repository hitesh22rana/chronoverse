package analyticsprocessor

import (
	"context"
	"encoding/json"
	"fmt"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
)

// processJobsEvent processes jobs events and updates the analytics database.
func (r *Repository) processJobsEvent(ctx context.Context, event *analyticsmodel.AnalyticEvent) error {
	logger := loggerpkg.FromContext(ctx)

	if event.Data == nil {
		return status.Error(codes.InvalidArgument, "missing event data for jobs event")
	}

	var data analyticsmodel.EventTypeJobsData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return status.Error(codes.InvalidArgument, "invalid jobs event data format")
	}

	if event.EventKey == "" {
		return status.Error(codes.InvalidArgument, "analytics event key is required")
	}

	// Logs-only events are finished attempts (retries, post-cancel cleanup):
	// their logs and duration accumulate, but they do not finish a job.
	// CountLoggedJob credits a logged job whose lines settled on an earlier
	// event (cleanup recovery after the terminal event, or the final
	// released attempt of a job canceled between attempts), exactly once
	// per deterministic event key.
	//
	// Terminal-scoped aggregates only ever add a job's final attempt: a
	// terminal event carries those values in its terminal fields, cleanup
	// recovery after the terminal event adds its late lines as terminal
	// logs, and a plain retry logs-only event adds nothing (its attempt
	// joins the aggregates only if a later terminal event carries it).
	jobs := 1
	loggedJobs := 0
	var terminalDurationMs, terminalLogsCount uint64
	if data.LogsOnly {
		jobs = 0
		if data.CountLoggedJob {
			terminalLogsCount = data.LogsCount
		}
	} else {
		terminalDurationMs, terminalLogsCount = data.TerminalDurationMs, data.TerminalLogsCount
	}
	if data.CountLoggedJob || (!data.LogsOnly && (data.LogsCount > 0 || data.TerminalLogsCount > 0)) {
		loggedJobs = 1
	}

	query := fmt.Sprintf(`
		WITH
			processed AS (
				INSERT INTO
					%s (consumer, event_key)
				VALUES
					($1, $2)
				ON CONFLICT DO NOTHING
				RETURNING
					event_key
			)
		INSERT INTO
			%s (
				user_id,
				workflow_id,
				jobs_count,
				logs_count,
				total_job_execution_duration_ms,
				logged_jobs_count,
				terminal_duration_ms,
				terminal_logs_count
			)
		SELECT
			$3,
			$4,
			$5,
			$6,
			$7,
			$8,
			$9,
			$10
		WHERE
			EXISTS (
				SELECT
					1
				FROM
					processed
			)
		ON CONFLICT (user_id, workflow_id) DO UPDATE
		SET
			jobs_count = %s.jobs_count + EXCLUDED.jobs_count,
			logs_count = %s.logs_count + EXCLUDED.logs_count,
			total_job_execution_duration_ms = %s.total_job_execution_duration_ms
				+ EXCLUDED.total_job_execution_duration_ms,
			logged_jobs_count = %s.logged_jobs_count + EXCLUDED.logged_jobs_count,
			terminal_duration_ms = %s.terminal_duration_ms + EXCLUDED.terminal_duration_ms,
			terminal_logs_count = %s.terminal_logs_count + EXCLUDED.terminal_logs_count
	`,
		postgres.TableProcessedEvents,
		postgres.TableAnalytics, postgres.TableAnalytics, postgres.TableAnalytics,
		postgres.TableAnalytics, postgres.TableAnalytics, postgres.TableAnalytics, postgres.TableAnalytics,
	)

	_, err := r.pg.Exec(ctx, query,
		"analytics-processor", event.EventKey, event.UserID, event.WorkflowID,
		jobs, data.LogsCount, data.JobExecutionDurationMs, loggedJobs, terminalDurationMs, terminalLogsCount,
	)
	if err != nil {
		return status.Error(codes.Internal, "failed to insert/update jobs analytics")
	}

	logger.Info("successfully processed jobs event",
		zap.String("user_id", event.UserID),
		zap.String("workflow_id", event.WorkflowID),
		zap.Uint64("logs_count", data.LogsCount),
		zap.Uint64("job_execution_duration_ms", data.JobExecutionDurationMs),
		zap.Int("logged_jobs", loggedJobs),
	)

	return nil
}
