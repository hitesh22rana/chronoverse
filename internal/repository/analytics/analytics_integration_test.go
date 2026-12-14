//nolint:testpackage // Integration tests share package-internal helpers and constructors.
package analytics

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

func TestMain(m *testing.M) {
	testkit.Run(m, testkit.WithPostgres())
}

// seedAnalytics inserts a user and two workflows with analytics rows, returning
// the user id and the second workflow's id.
func seedAnalytics(ctx context.Context, t *testing.T, pg *postgres.Postgres) (userID, workflowID string) {
	t.Helper()

	userID = testkit.SeedUser(ctx, t, pg, fmt.Sprintf("analytics-%s@chronoverse.test", uuid.NewString()))
	workflowA := testkit.SeedWorkflow(ctx, t, pg, userID, fmt.Sprintf("wf-%s-0", t.Name()))
	workflowB := testkit.SeedWorkflow(ctx, t, pg, userID, fmt.Sprintf("wf-%s-1", t.Name()))

	// workflowA: 3 jobs, 10 logs, 60ms duration.
	if _, err := pg.Exec(ctx, `
		INSERT INTO
			analytics (
				user_id,
				workflow_id,
				kind,
				total_job_execution_duration_ms,
				jobs_count,
				logs_count,
				logged_jobs_count,
				terminal_duration_ms,
				terminal_logs_count
			)
		VALUES
			($1, $2, 'CONTAINER', 60, 3, 10, 2, 45, 8)
	`, userID, workflowA); err != nil {
		t.Fatalf("seed analytics A: %v", err)
	}
	// workflowB: 1 job, 4 logs, 30ms duration.
	if _, err := pg.Exec(ctx, `
		INSERT INTO
			analytics (
				user_id,
				workflow_id,
				kind,
				total_job_execution_duration_ms,
				jobs_count,
				logs_count,
				logged_jobs_count,
				terminal_duration_ms,
				terminal_logs_count
			)
		VALUES
			($1, $2, 'HEARTBEAT', 30, 1, 4, 1, 25, 3)
	`, userID, workflowB); err != nil {
		t.Fatalf("seed analytics B: %v", err)
	}

	return userID, workflowB
}

func TestIntegrationGetUserAnalytics(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := New(nil, pg)

	userID, _ := seedAnalytics(ctx, t, pg)

	res, err := repo.GetUserAnalytics(ctx, userID)
	if err != nil {
		t.Fatalf("GetUserAnalytics: %v", err)
	}
	assertUserAnalyticsTotals(t, res)
	assertKindLoggedJobs(t, res.WorkflowKinds)

	if len(res.WorkflowKinds) != 2 {
		t.Fatalf("workflow_kinds = %d entries, want 2", len(res.WorkflowKinds))
	}
	if len(res.TopWorkflows) != 2 {
		t.Fatalf("top_workflows = %d entries, want 2", len(res.TopWorkflows))
	}
	// Top workflows are ordered by jobs_count DESC; workflow A has more jobs.
	if res.TopWorkflows[0].TotalJobs != 3 {
		t.Fatalf("top workflow[0] total_jobs = %d, want 3", res.TopWorkflows[0].TotalJobs)
	}
	if res.TopWorkflows[0].WorkflowName == "" {
		t.Fatal("top workflow[0] name is empty, want the joined workflow name")
	}
	if res.TopWorkflows[0].TotalLoggedJobs != 2 {
		t.Fatalf("top workflow[0] total_logged_jobs = %d, want 2", res.TopWorkflows[0].TotalLoggedJobs)
	}
	if res.TopWorkflows[0].TotalTerminalDurationMs != 45 || res.TopWorkflows[0].TotalTerminalLogs != 8 {
		t.Fatalf("top workflow[0] terminal = %d/%d, want 45/8", res.TopWorkflows[0].TotalTerminalDurationMs, res.TopWorkflows[0].TotalTerminalLogs)
	}

	// A user without analytics gets zeroed aggregates (COUNT over no rows).
	empty, err := repo.GetUserAnalytics(ctx, "00000000-0000-0000-0000-000000000099")
	if err != nil {
		t.Fatalf("GetUserAnalytics(empty): %v", err)
	}
	if empty.TotalWorkflows != 0 || empty.TotalJobs != 0 {
		t.Fatalf("empty analytics = %+v, want all zeros", empty)
	}
}

func TestIntegrationGetWorkflowAnalytics(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := New(nil, pg)

	userID, workflowID := seedAnalytics(ctx, t, pg)

	res, err := repo.GetWorkflowAnalytics(ctx, userID, workflowID)
	if err != nil {
		t.Fatalf("GetWorkflowAnalytics: %v", err)
	}
	if res.TotalJobs != 1 {
		t.Fatalf("total_jobs = %d, want 1", res.TotalJobs)
	}
	if res.TotalJoblogs != 4 {
		t.Fatalf("total_joblogs = %d, want 4", res.TotalJoblogs)
	}
	if res.TotalJobExecutionDurationMs != 30 {
		t.Fatalf("total_job_execution_duration_ms = %d, want 30", res.TotalJobExecutionDurationMs)
	}
	if res.TotalLoggedJobs != 1 {
		t.Fatalf("total_logged_jobs = %d, want 1", res.TotalLoggedJobs)
	}
	if res.TotalTerminalDurationMs != 25 || res.TotalTerminalLogs != 3 {
		t.Fatalf("terminal = %d/%d, want 25/3", res.TotalTerminalDurationMs, res.TotalTerminalLogs)
	}

	// Unknown workflow is not found.
	if _, err := repo.GetWorkflowAnalytics(ctx, userID, "00000000-0000-0000-0000-0000000000aa"); status.Code(err) != codes.NotFound {
		t.Fatalf("GetWorkflowAnalytics(unknown) code = %v, want %v (err: %v)", status.Code(err), codes.NotFound, err)
	}
}

func assertUserAnalyticsTotals(t *testing.T, res *analyticsmodel.GetUserAnalyticsResponse) {
	t.Helper()

	if res.TotalWorkflows != 2 {
		t.Fatalf("total_workflows = %d, want 2", res.TotalWorkflows)
	}
	if res.TotalJobs != 4 {
		t.Fatalf("total_jobs = %d, want 4", res.TotalJobs)
	}
	if res.TotalJoblogs != 14 {
		t.Fatalf("total_joblogs = %d, want 14", res.TotalJoblogs)
	}
	if res.TotalJobExecutionDurationMs != 90 {
		t.Fatalf("total_job_execution_duration_ms = %d, want 90", res.TotalJobExecutionDurationMs)
	}
	if res.TotalLoggedJobs != 3 {
		t.Fatalf("total_logged_jobs = %d, want 3", res.TotalLoggedJobs)
	}
	if res.TotalTerminalDurationMs != 70 {
		t.Fatalf("total_terminal_duration_ms = %d, want 70", res.TotalTerminalDurationMs)
	}
	if res.TotalTerminalLogs != 11 {
		t.Fatalf("total_terminal_logs = %d, want 11", res.TotalTerminalLogs)
	}
}

func assertKindLoggedJobs(t *testing.T, kinds []*analyticsmodel.WorkflowKindAnalytics) {
	t.Helper()
	want := map[string]uint64{"CONTAINER": 2, "HEARTBEAT": 1}
	wantTerminalDuration := map[string]uint64{"CONTAINER": 45, "HEARTBEAT": 25}
	wantTerminalLogs := map[string]uint64{"CONTAINER": 8, "HEARTBEAT": 3}
	for _, kind := range kinds {
		if kind.TotalLoggedJobs != want[kind.Kind] {
			t.Fatalf("kind %s total_logged_jobs = %d, want %d", kind.Kind, kind.TotalLoggedJobs, want[kind.Kind])
		}
		if kind.TotalTerminalDurationMs != wantTerminalDuration[kind.Kind] || kind.TotalTerminalLogs != wantTerminalLogs[kind.Kind] {
			t.Fatalf("kind %s terminal = %d/%d, want %d/%d", kind.Kind, kind.TotalTerminalDurationMs, kind.TotalTerminalLogs, wantTerminalDuration[kind.Kind], wantTerminalLogs[kind.Kind])
		}
	}
}
