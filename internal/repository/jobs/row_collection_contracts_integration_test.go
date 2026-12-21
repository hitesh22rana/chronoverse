//nolint:testpackage // Verifies decoding boundaries using real database driver rows.
package jobs

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
	analyticsrepo "github.com/hitesh22rana/chronoverse/internal/repository/analytics"
	workflowsrepo "github.com/hitesh22rana/chronoverse/internal/repository/workflows"
)

// These SQL responses deliberately exercise the collection helpers' input
// contracts. The production recovery queries do not return NULL identities or
// malformed schemas; no persisted job or command is modified by these tests.
func TestIntegrationRecoveryCollectionDriverFailures(t *testing.T) {
	pg := testkit.Postgres(t)
	repo := New(&Config{}, nil, pg, nil, nil, nil, nil)
	scope := commandidempotency.WorkerScope(uuid.NewString())
	projection := `
		SELECT
			'id'::text AS id,
			'workflow'::text AS workflow_id,
			'user'::text AS user_id,
			NULL::text AS container_id,
			'token'::text AS lease_token,
			NULL::text AS leased_by,
			'MANUAL'::text AS trigger,
			now() AS scheduled_at,
			1::int4 AS attempts,
			true AS log_retention,
			NULL::text AS runtime_node_id,
			NULL::text AS runtime_endpoint,
			false AS runtime_unavailable
	`
	for _, tc := range []struct {
		name, query, message string
		collect              func(*testing.T, pgx.Tx, pgx.Rows) error
	}{
		{
			name: "replay identity scan", query: `SELECT NULL::text`, message: "failed to collect renewed recovery replay leases",
			collect: func(t *testing.T, _ pgx.Tx, rows pgx.Rows) error {
				t.Helper()
				result, err := collectRenewedRecoveryJobs(rows, []*jobsmodel.ExpiredJobLease{{ID: "first", LeaseToken: "token"}})
				if result != nil {
					t.Errorf("failed collection returned identities: %v", result)
				}
				return err
			},
		},
		{
			name: "replay stream error", query: `
				SELECT
					CASE
						WHEN i = 1 THEN 'first'
						ELSE (1 / (i - i))::text
					END
				FROM
					generate_series(1, 2) AS i
			`, message: "division by zero",
			collect: func(t *testing.T, _ pgx.Tx, rows pgx.Rows) error {
				t.Helper()
				result, err := collectRenewedRecoveryJobs(rows, []*jobsmodel.ExpiredJobLease{{ID: "first", LeaseToken: "token"}})
				if result != nil {
					t.Errorf("failed stream returned partial identities: %v", result)
				}
				return err
			},
		},
		{
			name: "lease timestamp scan", query: strings.Replace(projection, "now() AS scheduled_at", "NULL::timestamptz AS scheduled_at", 1), message: "failed to collect expired job leases",
			collect: func(t *testing.T, tx pgx.Tx, rows pgx.Rows) error {
				t.Helper()
				result, err := repo.completeExpiredRecovery(t.Context(), tx, scope, "driver-contract", strings.Repeat("0", 64), rows)
				if result != nil {
					t.Errorf("failed collection returned leases: %v", result)
				}
				return err
			},
		},
		{
			name:    "lease stream error",
			query:   strings.Replace(projection, "'id'::text AS id", "CASE WHEN i=1 THEN 'first' ELSE (1/(i-i))::text END AS id", 1) + ` FROM generate_series(1,2) AS i`,
			message: "division by zero",
			collect: func(t *testing.T, tx pgx.Tx, rows pgx.Rows) error {
				t.Helper()
				result, err := repo.completeExpiredRecovery(t.Context(), tx, scope, "driver-contract", strings.Repeat("0", 64), rows)
				if result != nil {
					t.Errorf("failed stream returned partial leases: %v", result)
				}
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pg.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
					t.Errorf("rollback driver contract transaction: %v", rollbackErr)
				}
			})
			rows, err := tx.Query(t.Context(), tc.query)
			if err != nil {
				t.Fatalf("query must produce driver Rows before collection fails: %v", err)
			}
			err = tc.collect(t, tx, rows)
			if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("collection error=%v, want Internal/%q", err, tc.message)
			}
			// pgx.CollectRows owns closing its result set, including on scan errors.
			if rows.Next() {
				t.Fatal("collection left rows open")
			}
		})
	}
}

func TestIntegrationFinishCancelReplayRejectsMalformedResponse(t *testing.T) {
	pg := testkit.Postgres(t)
	for _, payload := range []string{`[`, `[]`, `{"Attempt":"not-a-number"}`} {
		t.Run(payload, func(t *testing.T) {
			tx, err := pg.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
					t.Errorf("rollback rejected cancel replay: %v", rollbackErr)
				}
			})
			result, err := finishCancelReplay(t.Context(), tx, []byte(payload))
			if result != nil || status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "failed to decode cancel replay") {
				t.Fatalf("snapshot=%+v error=%v", result, err)
			}
		})
	}
}

func TestIntegrationLogCollectionRejectsIncompatibleDriverResponse(t *testing.T) {
	ch := testkit.ClickHouse(t)
	rows, err := ch.Query(t.Context(), `SELECT 'invalid-timestamp', 'message', toUInt32(1), 'stdout', 'event'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			t.Errorf("close log driver rows: %v", closeErr)
		}
	}()
	logs, cursor, err := collectJobLogPage(rows, 2)
	if logs != nil || cursor != (jobLogsCursor{}) || status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "failed to scan logs") {
		t.Fatalf("logs=%v cursor=%+v error=%v", logs, cursor, err)
	}
}

func TestIntegrationLogCollectionRejectsStreamingServerFailure(t *testing.T) {
	ch := testkit.ClickHouse(t)
	// One-row blocks let the driver receive a valid row before the next block's
	// integer division fails. This is a real Rows.Err contract, not a schema mock.
	rows, err := ch.Query(t.Context(), `
		SELECT
			now64(9),
			toString(intDiv(1, toInt64(number) -1)),
			toUInt32(number),
			'stdout',
			toString(number)
		FROM
			numbers(2)
		SETTINGS
			max_block_size = 1,
			max_threads = 1
	`)
	if err != nil {
		t.Fatalf("query must return Rows before stream failure: %v", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && !errors.Is(closeErr, rows.Err()) {
			t.Errorf("close failed log stream: %v", closeErr)
		}
	}()
	logs, cursor, err := collectJobLogPage(rows, 2)
	if logs != nil || cursor != (jobLogsCursor{}) || status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "rows error") {
		t.Fatalf("logs=%v cursor=%+v error=%v", logs, cursor, err)
	}
	if !strings.Contains(err.Error(), "division") && !strings.Contains(err.Error(), "Division") {
		t.Fatalf("missing original server cause: %v", err)
	}
}

func TestIntegrationDatabaseOperationsPreserveRowCollectionDeadline(t *testing.T) {
	pg := testkit.Postgres(t)
	ctx := t.Context()
	repo := New(&Config{FetchLimit: 2}, nil, pg, nil, nil, nil, nil)
	userID, workflowID := seedUserWorkflow(ctx, t, pg)
	jobID, err := repo.ScheduleJob(ctx, workflowID, userID, time.Now().UTC().Format(time.RFC3339Nano), "MANUAL", "read-deadline-"+uuid.NewString(), 1)
	require.NoError(t, err)
	_, err = pg.Exec(ctx, `
		INSERT INTO analytics (user_id, workflow_id, kind, jobs_count, logs_count)
		VALUES ($1, $2, 'CONTAINER', 1, 2)
	`, userID, workflowID)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		skipRows int32
		columns  uint16 // expected result column count; create-workflow RETURNING has 19 incl. config_revision and schedule_quiesced_at
		read     func(context.Context, *Repository, *workflowsrepo.Repository) error
	}{
		{"get job", 0, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := jobs.GetJob(ctx, jobID, workflowID, userID)
			return readErr
		}},
		{"get job by ID", 0, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := jobs.GetJobByID(ctx, jobID)
			return readErr
		}},
		{"list jobs", 0, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := jobs.ListJobs(ctx, workflowID, userID, "", &jobsmodel.ListJobsFilters{})
			return readErr
		}},
		{"get workflow", 0, 0, func(ctx context.Context, _ *Repository, workflows *workflowsrepo.Repository) error {
			_, readErr := workflows.GetWorkflow(ctx, workflowID, userID)
			return readErr
		}},
		{"get workflow by ID", 0, 0, func(ctx context.Context, _ *Repository, workflows *workflowsrepo.Repository) error {
			_, readErr := workflows.GetWorkflowByID(ctx, workflowID)
			return readErr
		}},
		{"list workflows", 0, 0, func(ctx context.Context, _ *Repository, workflows *workflowsrepo.Repository) error {
			_, readErr := workflows.ListWorkflows(ctx, userID, "", nil)
			return readErr
		}},
		{"user analytics totals", 0, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := analyticsrepo.New(nil, jobs.pg).GetUserAnalytics(ctx, userID)
			return readErr
		}},
		{"user analytics workflow kinds", 1, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := analyticsrepo.New(nil, jobs.pg).GetUserAnalytics(ctx, userID)
			return readErr
		}},
		{"user analytics top workflows", 2, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := analyticsrepo.New(nil, jobs.pg).GetUserAnalytics(ctx, userID)
			return readErr
		}},
		{"workflow analytics", 0, 0, func(ctx context.Context, jobs *Repository, _ *workflowsrepo.Repository) error {
			_, readErr := analyticsrepo.New(nil, jobs.pg).GetWorkflowAnalytics(ctx, userID, workflowID)
			return readErr
		}},
		{"create workflow returning", 0, 19, func(ctx context.Context, _ *Repository, workflows *workflowsrepo.Repository) error {
			_, readErr := workflows.CreateWorkflow(ctx, userID, "deadline-write", `{"image":"alpine:3.22.2"}`, "CONTAINER",
				workflowsmodel.Schedule{CronExpression: "0 * * * *", Timezone: "UTC"},
				3, true, "deadline-write")
			return readErr
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rowWithheld := make(chan struct{}, 1)
			var armed atomic.Bool
			var rowsSeen atomic.Int32
			release := make(chan struct{})
			defer close(release)
			faulty := discoveryWireFault(t, repo, func(kind byte, body []byte) bool {
				// Forward RowDescription, then withhold a row from the target result.
				// Pool setup may also return rows, so arm this after it connects.
				if kind != 'D' || !armed.Load() {
					return false
				}
				if tc.columns != 0 && binary.BigEndian.Uint16(body) != tc.columns {
					return false
				}
				if rowsSeen.Add(1) <= tc.skipRows {
					return false
				}
				select {
				case rowWithheld <- struct{}{}:
				default:
				}
				<-release
				return true
			})
			workflows := workflowsrepo.New(&workflowsrepo.Config{FetchLimit: 2}, faulty.pg, testkit.WorkflowPayloadCipher())
			armed.Store(true)
			caller, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			readErr := tc.read(caller, faulty, workflows)
			select {
			case <-rowWithheld:
			default:
				t.Fatalf("query did not begin returning rows: %v", readErr)
			}
			require.Equal(t, codes.DeadlineExceeded, status.Code(readErr), "%v", readErr)
			if tc.columns != 0 {
				var committed bool
				require.NoError(t, pg.QueryRow(t.Context(), `
					SELECT EXISTS (SELECT 1 FROM workflows WHERE user_id = $1 AND name = $2)
				`, userID, "deadline-write").Scan(&committed))
				require.False(t, committed)
			}
		})
	}
}

func TestIntegrationRecoveryCollectorsPreserveDeadline(t *testing.T) {
	pg := testkit.Postgres(t)
	repo := New(&Config{}, nil, pg, nil, nil, nil, nil)
	for _, replay := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		rows, err := pg.Query(ctx, "SELECT 'job'::text FROM pg_sleep(10)")
		if err != nil {
			cancel()
			t.Fatalf("query failed before collecting recovery rows: %v", err)
		}
		var result []*jobsmodel.ExpiredJobLease
		if replay {
			result, err = collectRenewedRecoveryJobs(rows, nil)
		} else {
			result, err = repo.completeExpiredRecovery(ctx, nil, "", "", "", rows)
		}
		cancel()
		require.Nil(t, result)
		require.Equal(t, codes.DeadlineExceeded, status.Code(err), "%v", err)
	}
}
