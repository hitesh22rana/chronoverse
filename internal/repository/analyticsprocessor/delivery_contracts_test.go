//nolint:testpackage // Exercises internal event dispatch and SQL delivery contracts.
package analyticsprocessor

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

func TestIntegrationAnalyticsDeliveryContracts(t *testing.T) {
	for _, kind := range []analyticsmodel.EventType{analyticsmodel.EventTypeJobs, analyticsmodel.EventTypeWorkflows} {
		t.Run(string(kind), func(t *testing.T) {
			pg := testkit.Postgres(t)
			repo := &Repository{pg: pg, tp: otel.Tracer("analytics-delivery-test")}
			user := testkit.SeedUser(t.Context(), t, pg, fmt.Sprintf("delivery-%s@chronoverse.test", t.Name()))
			workflow := uuid.NewString()
			event := &analyticsmodel.AnalyticEvent{UserID: user, WorkflowID: workflow, EventType: kind}
			process := repo.processJobsEvent
			payload, changed := `{"job_execution_duration_ms":11,"logs_count":7}`, `{"job_execution_duration_ms":90}`
			switch kind {
			case analyticsmodel.EventTypeJobs:
				// Jobs use the initial processor and payload.
			case analyticsmodel.EventTypeWorkflows:
				process = repo.processWorkflowsEvent
				payload, changed = `{"kind":"CONTAINER"}`, `{"kind":"HEARTBEAT"}`
			}
			for _, data := range []json.RawMessage{nil, json.RawMessage(`{"bad":`), json.RawMessage(`[]`)} {
				event.Data = data
				if err := process(t.Context(), event); status.Code(err) != codes.InvalidArgument {
					t.Fatalf("invalid data %s: %v", data, err)
				}
			}
			assertAnalyticsState(t, repo, user, workflow, "", 0, 0, 0, 0, false)
			event.Data = json.RawMessage(payload)
			if err := process(t.Context(), event); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("missing event key: %v", err)
			}
			assertAnalyticsState(t, repo, user, workflow, "", 0, 0, 0, 0, false)
			// A keyed duplicate with a conflicting payload is ignored by event identity.
			event.EventKey = uuid.NewString()
			if err := process(t.Context(), event); err != nil {
				t.Fatal(err)
			}
			event.Data = json.RawMessage(changed)
			if err := process(t.Context(), event); err != nil {
				t.Fatal(err)
			}
			wantKind, jobs, logs, duration, loggedJobs := "", int64(0), int64(0), int64(0), int64(0)
			switch kind {
			case analyticsmodel.EventTypeJobs:
				jobs, logs, duration, loggedJobs = 1, 7, 11, 1
			case analyticsmodel.EventTypeWorkflows:
				wantKind = "CONTAINER"
			}
			assertAnalyticsState(t, repo, user, workflow, wantKind, jobs, logs, duration, loggedJobs, true)
			assertAnalyticsLedgerCount(t, repo, event.EventKey, 1)
			assertAnalyticsFailureRetry(t, repo, event, process, user, payload, wantKind)
		})
	}
}

func assertAnalyticsState(
	t *testing.T,
	repo *Repository,
	user,
	workflow,
	wantKind string,
	wantJobs,
	wantLogs,
	wantDuration,
	wantLoggedJobs int64,
	exists bool,
) {
	t.Helper()
	var count int
	if err := repo.pg.QueryRow(t.Context(), `SELECT count(*) FROM analytics WHERE user_id=$1 AND workflow_id=$2`, user, workflow).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if !exists {
		if count != 0 {
			t.Fatalf("unexpected analytics rows: %d", count)
		}
		return
	}
	var kind string
	var jobs, logs, duration, loggedJobs int64
	query := `
		SELECT
			kind,
			jobs_count,
			logs_count,
			total_job_execution_duration_ms,
			logged_jobs_count
		FROM
			analytics
		WHERE
			user_id = $1
			AND workflow_id = $2
	`
	if err := repo.pg.QueryRow(t.Context(), query, user, workflow).Scan(&kind, &jobs, &logs, &duration, &loggedJobs); err != nil {
		t.Fatal(err)
	}
	if count != 1 || kind != wantKind || jobs != wantJobs || logs != wantLogs || duration != wantDuration || loggedJobs != wantLoggedJobs {
		t.Fatalf("state=(%d,%q,%d,%d,%d,%d), want (1,%q,%d,%d,%d,%d)", count, kind, jobs, logs, duration, loggedJobs, wantKind, wantJobs, wantLogs, wantDuration, wantLoggedJobs)
	}
}

func TestIntegrationAnalyticsRecordDispatchContracts(t *testing.T) {
	pg := testkit.Postgres(t)
	repo := &Repository{pg: pg, tp: otel.Tracer("analytics-dispatch-test")}
	for _, data := range [][]byte{[]byte(`{`), []byte(`{"EventType":"UNKNOWN"}`)} {
		if err := repo.processRecord(t.Context(), &kgo.Record{Value: data}); err != nil {
			t.Fatalf("discarded record: %v", err)
		}
	}
	user := testkit.SeedUser(t.Context(), t, pg, "dispatch-contract@chronoverse.test")
	workflow := uuid.NewString()
	for _, kind := range []analyticsmodel.EventType{analyticsmodel.EventTypeJobs, analyticsmodel.EventTypeWorkflows} {
		data := mustAnalyticEvent(t, uuid.NewString(), user, workflow, kind, map[string]any{"job_execution_duration_ms": 4, "logs_count": 2, "kind": "CONTAINER"})
		if err := repo.processRecord(t.Context(), &kgo.Record{Value: data}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		canceledRecord := mustAnalyticEvent(t, uuid.NewString(), user, workflow, kind, map[string]any{"job_execution_duration_ms": 4, "logs_count": 2, "kind": "CONTAINER"})
		if err := repo.processRecord(ctx, &kgo.Record{Value: canceledRecord}); err == nil {
			t.Fatalf("canceled %s record succeeded", kind)
		}
	}
	assertAnalyticsState(t, repo, user, workflow, "CONTAINER", 1, 2, 4, 1, true)
}

func assertAnalyticsFailureRetry(
	t *testing.T, repo *Repository, event *analyticsmodel.AnalyticEvent,
	process func(context.Context, *analyticsmodel.AnalyticEvent) error, user, payload, wantKind string,
) {
	t.Helper()
	var ledger int
	var jobs, logs, duration int64
	// FK failure must roll back the CTE's processed-event insertion as well.
	failedKey := uuid.NewString()
	event.EventKey, event.UserID = failedKey, uuid.NewString()
	if err := process(t.Context(), event); status.Code(err) != codes.Internal {
		t.Fatalf("failed SQL key=%q: %v", failedKey, err)
	}

	if err := repo.pg.QueryRow(t.Context(), `
		SELECT
			count(*)
		FROM
			processed_events
		WHERE
			consumer = 'analytics-processor'
			AND event_key = $1
	`, failedKey).Scan(&ledger); err != nil || ledger != 0 {
		t.Fatalf("failed ledger=%d error=%v", ledger, err)
	}
	event.UserID, event.WorkflowID, event.Data = user, uuid.NewString(), json.RawMessage(payload)
	if err := process(t.Context(), event); err != nil {
		t.Fatalf("retry after SQL failure: %v", err)
	}
	switch event.EventType {
	case analyticsmodel.EventTypeJobs:
		jobs, logs, duration = 1, 7, 11
	case analyticsmodel.EventTypeWorkflows:
		jobs, logs, duration = 0, 0, 0
	}
	assertAnalyticsState(t, repo, user, event.WorkflowID, wantKind, jobs, logs, duration, jobs, true)
}

func assertAnalyticsLedgerCount(t *testing.T, repo *Repository, key string, want int) {
	t.Helper()
	var count int
	if err := repo.pg.QueryRow(t.Context(), `
		SELECT
			count(*)
		FROM
			processed_events
		WHERE
			consumer = 'analytics-processor'
			AND event_key = $1
	`, key).Scan(&count); err != nil || count != want {
		t.Fatalf("ledger=%d error=%v, want %d", count, err, want)
	}
}

func TestIntegrationCapturedLogsReplayWindow(t *testing.T) {
	ctx := t.Context()
	repo := &Repository{pg: testkit.Postgres(t)}
	user := testkit.SeedUser(ctx, t, repo.pg, "logs-"+uuid.NewString()+"@chronoverse.test")
	workflow := uuid.NewString()
	event := &analyticsmodel.AnalyticEvent{
		EventKey: uuid.NewString(), UserID: user, WorkflowID: workflow, EventType: analyticsmodel.EventTypeJobs,
		Data: json.RawMessage(`{"logs_count":100000,"job_execution_duration_ms":11}`),
	}
	for range 2 {
		if err := repo.processJobsEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	assertAnalyticsState(t, repo, user, workflow, "", 1, 100000, 11, 1, true)
	assertAnalyticsLedgerCount(t, repo, event.EventKey, 1)
	event.EventKey = uuid.NewString()
	event.Data = json.RawMessage(`{"logs_count":17,"logs_only":true}`)
	for range 2 {
		if err := repo.processJobsEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	assertAnalyticsState(t, repo, user, workflow, "", 1, 100017, 11, 1, true)
	// Logs recovered by cleanup after the terminal event credit one logged
	// job and still accumulate logs and duration (replay deduped by key).
	creditEvent := &analyticsmodel.AnalyticEvent{
		EventKey: uuid.NewString(), UserID: user, WorkflowID: workflow, EventType: analyticsmodel.EventTypeJobs,
		Data: json.RawMessage(`{"logs_count":5,"logs_only":true,"count_logged_job":true,"job_execution_duration_ms":3}`),
	}
	for range 2 {
		if err := repo.processJobsEvent(ctx, creditEvent); err != nil {
			t.Fatal(err)
		}
	}
	assertAnalyticsState(t, repo, user, workflow, "", 1, 100022, 14, 2, true)
	// A between-attempts cancellation credits the final released attempt's
	// logged job on its terminal event, whose own logs and duration are 0
	// because both already settled at release (replay deduped by key).
	terminalCreditEvent := &analyticsmodel.AnalyticEvent{
		EventKey: uuid.NewString(), UserID: user, WorkflowID: workflow, EventType: analyticsmodel.EventTypeJobs,
		Data: json.RawMessage(`{"logs_count":0,"count_logged_job":true,"job_execution_duration_ms":0}`),
	}
	for range 2 {
		if err := repo.processJobsEvent(ctx, terminalCreditEvent); err != nil {
			t.Fatal(err)
		}
	}
	assertAnalyticsState(t, repo, user, workflow, "", 2, 100022, 14, 3, true)
	if _, err := repo.pg.Exec(ctx, `UPDATE processed_events SET created_at=now()-interval '15 days' WHERE event_key=$1`, event.EventKey); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CleanupProcessedEvents(ctx, 14*24*time.Hour, 100); err != nil {
		t.Fatal(err)
	}
	if err := repo.processJobsEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	assertAnalyticsState(t, repo, user, workflow, "", 2, 100039, 14, 3, true)
}
