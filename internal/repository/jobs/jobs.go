package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/meilisearch/meilisearch-go"
	goredis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	"github.com/hitesh22rana/chronoverse/internal/pkg/clickhouse"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	meilisearchpkg "github.com/hitesh22rana/chronoverse/internal/pkg/meilisearch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/paginate"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/redis"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	subscriptionKindSubscribe = "subscribe"
	formattedSearchResultKey  = "_formatted"
	authSubject               = "internal/jobs"
	delimiter                 = '$'

	// Leave room below the default 4 MiB gRPC receive limit for response metadata.
	jobLogPageBytes = 3 * 1024 * 1024

	// Leave one result for the cursor under Meilisearch's default maxTotalHits of 1000.
	jobLogSearchPageLimit = 999

	jobLogsHighlightTokenBytes = 16
	jobLogsHighlightStart      = "__CV_HL_START_"
	jobLogsHighlightEnd        = "__CV_HL_END_"
	jobLogsHighlightSuffix     = "__"
	jobLogsMessageField        = "message"
	terminalReasonCodeField    = "terminal_reason_code"
	leaseTokenField            = "lease_token"
	capturedLogsField          = "captured_logs"
	claimResultField           = "claimed"
	claimReasonField           = "reason"
	jobLogsEventIDField        = "event_id"
	jobLogsSequenceNumField    = "sequence_num"
	jobLogsStreamField         = "stream"
	jobLogsTimestampField      = "timestamp"
)

type jobLogsCursor struct {
	SequenceNum uint32 `json:"sequence_num"`
	Stream      string `json:"stream,omitempty"`
	EventID     string `json:"event_id,omitempty"`
}

// Services represents the services used by the executor.
type Services struct {
	Workflows workflowspb.WorkflowsServiceClient
}

// Config represents the repository constants configuration.
type Config struct {
	FetchLimit            int
	LogsFetchLimit        int
	RuntimeHeartbeatTTL   time.Duration
	RuntimeLostAfter      time.Duration
	EventCommandRetention time.Duration
}

// Repository provides jobs repository.
type Repository struct {
	tp   trace.Tracer
	cfg  *Config
	auth auth.IAuth
	pg   *postgres.Postgres
	rdb  *redis.Store
	ch   *clickhouse.Client
	ms   meilisearch.ServiceManager
	svc  *Services
}

// New creates a new jobs repository.
func New(
	cfg *Config,
	auth auth.IAuth,
	pg *postgres.Postgres,
	rdb *redis.Store,
	ch *clickhouse.Client,
	ms meilisearch.ServiceManager,
	svc *Services,
) *Repository {
	if cfg == nil {
		cfg = &Config{}
	}
	if cfg.RuntimeHeartbeatTTL <= 0 {
		cfg.RuntimeHeartbeatTTL = 30 * time.Second
	}
	if cfg.RuntimeLostAfter <= 0 {
		cfg.RuntimeLostAfter = 5 * time.Minute
	}
	if cfg.EventCommandRetention <= 0 {
		cfg.EventCommandRetention = commandidempotency.DefaultEventCommandRetention
	}
	r := &Repository{
		tp:   otel.Tracer(svcpkg.Info().GetName()),
		cfg:  cfg,
		auth: auth,
		pg:   pg,
		rdb:  rdb,
		ch:   ch,
		ms:   ms,
		svc:  svc,
	}
	if pg != nil {
		if metricsErr := r.registerContainerIntentMetrics(otel.Meter("chronoverse/jobs/container-intents")); metricsErr != nil {
			otel.Handle(metricsErr)
		}
		if metricsErr := r.registerCleanupMetrics(otel.Meter("chronoverse/jobs/container-cleanup")); metricsErr != nil {
			otel.Handle(metricsErr)
		}
	}
	return r
}

// ScheduleJob schedules a job.
//
//nolint:gocyclo // Scheduling combines validation, ledger reservation, and one atomic insert.
func (r *Repository) ScheduleJob(
	ctx context.Context,
	workflowID,
	userID,
	scheduledAt,
	trigger,
	idempotencyKey string,
	workflowGeneration int64,
) (jobID string, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.ScheduleJob")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	workflowID, userID, err = commandidempotency.CanonicalWorkflowIdentity(workflowID, userID)
	if err != nil {
		return "", err
	}

	if trigger == jobsmodel.JobTriggerAutomatic.ToString() && workflowGeneration < 1 {
		return "", status.Error(codes.InvalidArgument, "workflow generation is required for automatic jobs")
	}

	scheduledAtTime, err := parseTime(scheduledAt)
	if err != nil {
		err = status.Errorf(codes.InvalidArgument, "invalid scheduled_at time format: %v", err)
		return "", err
	}
	// parseTime normalizes to UTC, which is what jobs.scheduled_at needs: it is
	// TIMESTAMP WITHOUT TIME ZONE, so an offset spelling would otherwise be kept as its own
	// wall clock and dispatched the offset's distance from the instant it denotes.
	idempotencyKey, err = commandidempotency.NormalizeKey(idempotencyKey)
	if err != nil {
		return "", err
	}
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return "", mapBeginTxError(err, "start schedule transaction")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)

	// scheduled_at is server-generated output for automatic occurrences, so the
	// deterministic event identity—not wall-clock retry timing—defines the command.
	hashFields := scheduleJobHashFields(workflowID, userID, trigger, workflowGeneration)
	var scope, operation string
	automatic := trigger == jobsmodel.JobTriggerAutomatic.ToString()
	if automatic {
		scope = commandidempotency.WorkflowScope(workflowID)
		operation = commandidempotency.OperationJobScheduleAutomatic
	} else {
		scope = commandidempotency.UserScope(userID)
		operation = commandidempotency.ManualScheduleOperation(workflowID)
	}
	if automatic {
		// Serialize against quiescence recording, which takes the same
		// workflow row lock before checking whether this scheduling
		// identity was already accepted. Holding the lock for the whole
		// transaction makes "job accepted" and "schedule quiesced"
		// mutually exclusive outcomes for one identity, in either order.
		if lockErr := lockWorkflowForAutomaticSchedule(ctx, tx, workflowID, userID); lockErr != nil {
			return "", lockErr
		}
	}
	// These fields contain only strings and integers.
	//nolint:errcheck // The concrete input cannot produce a recoverable encoding error.
	requestHash, _ := idempotency.HashCanonical(hashFields)
	reservation, err := commandidempotency.Reserve(ctx, tx, scope, operation, idempotencyKey, requestHash)
	if err != nil {
		return "", err
	}
	if reservation.Replay {
		// Replay creates no new job, so it must not clear recorded
		// quiescence: the accepted job may since have failed to
		// schedule a successor and quiesced the chain, and an old
		// retry must not hide that stopped state.
		if err = tx.Commit(ctx); err != nil {
			return "", status.Errorf(codes.Internal, "failed to commit schedule replay: %v", err)
		}
		return reservation.ResourceID, nil
	}
	var (
		storedWorkflowID         string
		storedUserID             string
		storedTrigger            string
		storedWorkflowGeneration sql.NullInt64
		inserted                 bool
	)
	query, args, err := scheduleJobInsertStatement(
		workflowID,
		userID,
		scheduledAtTime,
		trigger,
		idempotencyKey,
		workflowGeneration,
	)
	if err != nil {
		return "", err
	}

	row := tx.QueryRow(ctx, query, args...)
	if err = row.Scan(
		&jobID,
		&storedWorkflowID,
		&storedUserID,
		&storedTrigger,
		&storedWorkflowGeneration,
		&inserted,
	); err != nil {
		return "", r.mapScheduleInsertError(err, trigger, workflowGeneration)
	}
	if validateErr := validateStoredScheduleCommand(
		requestHash,
		storedWorkflowID,
		storedUserID,
		storedTrigger,
		storedWorkflowGeneration,
	); validateErr != nil {
		return "", validateErr
	}

	retention := commandidempotency.ClientCommandRetention
	if automatic {
		retention = r.cfg.EventCommandRetention
	}
	if completeErr := commandidempotency.Complete(ctx, tx, scope, operation, idempotencyKey, requestHash, jobID, map[string]string{"id": jobID}, retention); completeErr != nil {
		return "", completeErr
	}
	if automatic && inserted {
		// A fresh automatic job (re-)establishes scheduling: clear
		// recorded quiescence for this generation in the same
		// transaction, so the dashboard state can never claim stopped
		// while this job is pending. An existing-job upsert (the
		// idempotency record expired and this is a replay of an old
		// request) creates nothing and must not clear: that job may
		// since have quiesced the chain.
		if clearErr := clearScheduleQuiescedTx(ctx, tx, workflowID, userID, workflowGeneration); clearErr != nil {
			return "", clearErr
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return "", status.Errorf(codes.Internal, "failed to commit schedule command: %v", err)
	}
	return jobID, nil
}

// lockWorkflowForAutomaticSchedule takes the workflow row lock that
// quiescence recording also takes first, serializing the two decisions.
// A missing workflow is not an error here: replay of an accepted command
// must still resolve, and the insert guard reports fresh-command errors.
func lockWorkflowForAutomaticSchedule(ctx context.Context, tx pgx.Tx, workflowID, userID string) error {
	query := fmt.Sprintf(`
		SELECT
			id
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		FOR UPDATE;
	`, postgres.TableWorkflows)
	var lockedID string
	err := tx.QueryRow(ctx, query, workflowID, userID).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return status.Errorf(codes.Internal, "failed to lock workflow for automatic schedule: %v", err)
	}
	return nil
}

// clearScheduleQuiescedTx clears recorded quiescence for the scheduled
// generation inside the scheduling transaction. Caller holds the
// workflow row lock.
func clearScheduleQuiescedTx(
	ctx context.Context,
	tx pgx.Tx,
	workflowID, userID string,
	workflowGeneration int64,
) error {
	query := fmt.Sprintf(`
		UPDATE %s
		SET
			schedule_quiesced_at = NULL,
			schedule_quiesced_generation = NULL
		WHERE
			id = $1
			AND user_id = $2
			AND schedule_quiesced_generation = $3;
	`, postgres.TableWorkflows)
	if _, err := tx.Exec(ctx, query, workflowID, userID, workflowGeneration); err != nil {
		return status.Errorf(codes.Internal, "failed to clear schedule quiescence: %v", err)
	}
	return nil
}

func validateStoredScheduleCommand(
	requestHash,
	workflowID,
	userID,
	trigger string,
	workflowGeneration sql.NullInt64,
) error {
	if trigger == jobsmodel.JobTriggerAutomatic.ToString() && !workflowGeneration.Valid {
		return status.Error(codes.AlreadyExists, "automatic job workflow generation is required")
	}
	storedGeneration := int64(0)
	if workflowGeneration.Valid {
		storedGeneration = workflowGeneration.Int64
	}
	// These fields contain only strings and integers.
	//nolint:errcheck // The concrete input cannot produce a recoverable encoding error.
	storedRequestHash, _ := idempotency.HashCanonical(
		scheduleJobHashFields(workflowID, userID, trigger, storedGeneration),
	)
	if storedRequestHash != requestHash {
		return status.Error(codes.AlreadyExists, "idempotency key was already used with a different request")
	}
	return nil
}

func scheduleJobHashFields(workflowID, userID, trigger string, workflowGeneration int64) map[string]any {
	fields := map[string]any{
		"workflow_id": workflowID,
		"user_id":     userID,
		"trigger":     trigger,
	}
	if trigger == jobsmodel.JobTriggerAutomatic.ToString() {
		fields["workflow_generation"] = workflowGeneration
	}
	return fields
}

func scheduleJobInsertStatement(
	workflowID,
	userID string,
	scheduledAt time.Time,
	trigger,
	idempotencyKey string,
	workflowGeneration int64,
) (query string, args []any, err error) {
	args = []any{workflowID, userID, scheduledAt, trigger, idempotencyKey}
	if trigger == jobsmodel.JobTriggerAutomatic.ToString() {
		args = append(args, workflowGeneration)
	}

	switch {
	case trigger == jobsmodel.JobTriggerManual.ToString():
		// Ownership guard: the caller must own the target workflow and the
		// workflow must be schedulable. Mirrors automaticScheduleGuardSQL so
		// cross-user scheduling cannot insert job rows.
		return fmt.Sprintf(`
			INSERT INTO
				%s (
					workflow_id,
					user_id,
					scheduled_at,
					trigger,
					idempotency_key,
					workflow_generation
				)
			SELECT
				$1,
				$2,
				$3,
				$4,
				$5,
				NULL
			FROM
				%s AS w
			WHERE
				w.id = $1
				AND w.user_id = $2
				AND w.terminated_at IS NULL
				AND w.build_status = 'COMPLETED'
			FOR SHARE
			RETURNING
				id,
				workflow_id,
				user_id,
				trigger,
				workflow_generation,
			(OLD.id IS NULL) AS inserted;
		`, postgres.TableJobs, postgres.TableWorkflows), args, nil
	case trigger == jobsmodel.JobTriggerAutomatic.ToString():
		guard := automaticScheduleGuardSQL()
		return fmt.Sprintf(`
			INSERT INTO
				%s (
					workflow_id,
					user_id,
					scheduled_at,
					trigger,
					idempotency_key,
					workflow_generation
				)
			SELECT
				$1,
				$2,
				$3,
				$4,
				$5,
				$6 %s
			ON CONFLICT (workflow_id, idempotency_key)
			WHERE
				trigger = 'AUTOMATIC'
				AND idempotency_key IS NOT NULL DO UPDATE
			SET
				idempotency_key = EXCLUDED.idempotency_key
			RETURNING
				id,
				workflow_id,
				user_id,
				trigger,
				workflow_generation,
			(OLD.id IS NULL) AS inserted;
		`, postgres.TableJobs, guard), args, nil
	default:
		return "", nil, status.Errorf(codes.InvalidArgument, "invalid job trigger: %s", trigger)
	}
}

func automaticScheduleGuardSQL() string {
	return fmt.Sprintf(`
            FROM %s AS w
            WHERE w.id = $1
                AND w.user_id = $2
                AND w.generation = $6
                AND w.terminated_at IS NULL
                AND w.build_status = 'COMPLETED'
            FOR SHARE
    `, postgres.TableWorkflows)
}

// Resolve cleanup identity from persisted provenance, never from caller routing.
const jobCleanupIdentityJoin = `
LEFT JOIN LATERAL (
 SELECT i.runtime_instance, i.id::text AS intent_id
 FROM container_creation_intents i
 JOIN container_materializations m ON m.intent_id=i.id
 WHERE i.job_id=j.id AND i.attempt=j.attempts
   AND i.container_id=j.container_id AND m.container_id=j.container_id
   AND m.runtime_instance=i.runtime_instance
   AND i.runtime_node_id=j.runtime_node_id AND i.runtime_endpoint=j.runtime_endpoint
) cleanup ON true`

// CancelJob applies a deterministic workflow-driven cancellation and persists
// the pre-cancellation cleanup snapshot for response-loss replay.
func (r *Repository) CancelJob(
	ctx context.Context,
	jobID,
	commandID,
	terminalReasonCode string,
	workflowGeneration int64,
) (
	snapshot *jobsmodel.CancelJobSnapshot,
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.CancelJob")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return nil, err
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return nil, mapBeginTxError(err, "start cancel-job transaction")
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)
	if lockErr := r.lockJobWorkflow(ctx, tx, jobID); lockErr != nil {
		return nil, lockErr
	}

	scope := commandidempotency.JobScope(jobID)
	reservation, requestHash, err := r.reserveJobCancellation(ctx, tx, scope, jobID, commandID, terminalReasonCode, workflowGeneration)
	if err != nil {
		return nil, err
	}
	if reservation.Replay {
		return finishCancelReplay(ctx, tx, reservation.Response)
	}

	snapshot = &jobsmodel.CancelJobSnapshot{}
	query := fmt.Sprintf(`
		SELECT
			j.id,
			j.status,
			j.container_id,
			j.runtime_node_id,
			j.runtime_endpoint,
			j.attempts,
			COALESCE(cleanup.runtime_instance, ''),
			COALESCE(cleanup.intent_id, '')
		FROM
			%s j %s
		WHERE
			j.id = $1
		FOR UPDATE OF
			j;
	`, postgres.TableJobs, jobCleanupIdentityJoin)
	if err = tx.QueryRow(ctx, query, jobID).Scan(
		&snapshot.ID,
		&snapshot.PreviousStatus,
		&snapshot.ContainerID,
		&snapshot.RuntimeNodeID,
		&snapshot.RuntimeEndpoint,
		&snapshot.Attempt,
		&snapshot.RuntimeInstance,
		&snapshot.IntentID,
	); err != nil {
		if r.pg.IsNoRows(err) {
			return nil, status.Error(codes.NotFound, "job not found")
		}
		return nil, status.Errorf(codes.Internal, "failed to read cancellation snapshot: %v", err)
	}

	if snapshot.PreviousStatus == jobsmodel.JobStatusPending.ToString() ||
		snapshot.PreviousStatus == jobsmodel.JobStatusQueued.ToString() ||
		snapshot.PreviousStatus == jobsmodel.JobStatusRunning.ToString() {
		query = fmt.Sprintf(`
			UPDATE %s
			SET
				status = 'CANCELED',
				canceled_logs_reported = pending_captured_logs > 0,
				pending_captured_logs = 0,
				completed_at = clock_timestamp() AT TIME ZONE 'utc',
				lease_token = NULL,
				leased_by = NULL,
				lease_process_instance_id = NULL,
				lease_expires_at = NULL,
				last_heartbeat_at = NULL,
				terminal_reason_code = $2
			WHERE
				id = $1
			RETURNING
				id, workflow_id, user_id, attempts, OLD.started_at,
				completed_at, OLD.pending_captured_logs, last_attempt_logs_count, last_attempt_duration_ms;
		`, postgres.TableJobs)
		row := tx.QueryRow(ctx, query, jobID, terminalReasonCode)
		if err = r.settleJobCancellation(ctx, tx, row, jobID, snapshot.PreviousStatus, snapshot.Attempt); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to cancel job: %v", err)
		}
	}

	if completeErr := commandidempotency.Complete(ctx, tx, scope, commandidempotency.OperationJobCancel, commandID, requestHash, jobID, snapshot, r.cfg.EventCommandRetention); completeErr != nil {
		return nil, completeErr
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to commit cancel command: %v", err)
	}
	return snapshot, nil
}

// reserveJobCancellation checks authority under the workflow lock after resolving completed replays.
func (r *Repository) reserveJobCancellation(
	ctx context.Context,
	tx pgx.Tx,
	scope, jobID, commandID, terminalReasonCode string,
	workflowGeneration int64,
) (*commandidempotency.Reservation, string, error) {
	terminate := terminalReasonCode == terminalreason.WorkflowTerminated.String()
	lifecycle := terminate || terminalReasonCode == terminalreason.WorkflowUpdated.String()
	if lifecycle && workflowGeneration <= 0 {
		return nil, "", status.Error(codes.InvalidArgument, "workflow generation must be positive")
	}

	fields := map[string]string{
		"job_id":                jobID,
		terminalReasonCodeField: terminalReasonCode,
	}
	if lifecycle {
		fields["workflow_generation"] = strconv.FormatInt(workflowGeneration, 10)
	}
	//nolint:errcheck // A string map always has a JSON representation.
	requestHash, _ := idempotency.HashCanonical(fields)
	reservation, err := commandidempotency.Reserve(ctx, tx, scope, commandidempotency.OperationJobCancel, commandID, requestHash)
	if err != nil {
		return nil, "", err
	}
	if lifecycle && !reservation.Replay {
		if fenceErr := r.requireCancellationGeneration(ctx, tx, jobID, workflowGeneration, terminate); fenceErr != nil {
			return nil, "", fenceErr
		}
	}
	return reservation, requestHash, nil
}

// Retry release preserves claim generation, so termination can still cancel the
// job before it is claimed again under a newer generation.
func (r *Repository) requireCancellationGeneration(ctx context.Context, tx pgx.Tx, jobID string, generation int64, terminated bool) error {
	var matches bool
	err := tx.QueryRow(ctx, `
		SELECT
			(w.generation = $2 AND (w.terminated_at IS NOT NULL) = $3)
			OR (
				$3 AND w.generation > $2
				AND j.status IN ('PENDING', 'QUEUED', 'RUNNING')
				AND COALESCE(j.claimed_workflow_generation <= $2, FALSE)
			)
		FROM
			workflows w
			JOIN jobs j ON j.workflow_id = w.id
		WHERE
			j.id = $1;
	`, jobID, generation, terminated).Scan(&matches)
	if errors.Is(err, pgx.ErrNoRows) {
		return status.Error(codes.NotFound, "job not found")
	}
	if err != nil {
		return r.mapJobLeaseReadError(err, "read workflow cancellation authority")
	}
	if !matches {
		return status.Error(codes.FailedPrecondition, "workflow cancellation authority is obsolete")
	}
	return nil
}

// GetJob returns the job details by job, workflow, and user ID.
func (r *Repository) GetJob(ctx context.Context, jobID, workflowID, userID string) (res *jobsmodel.GetJobResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetJob")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	query := fmt.Sprintf(`
		SELECT
			id,
			workflow_id,
			status,
			trigger,
			scheduled_at,
			started_at,
			completed_at,
			created_at,
			updated_at,
			terminal_reason_code,
			failure_kind,
			last_error_code,
			last_error_message
		FROM
			%s
		WHERE
			id = $1
			AND workflow_id = $2
			AND user_id = $3
		LIMIT
			1;
	`, postgres.TableJobs)

	rows, err := r.pg.Query(ctx, query, jobID, workflowID, userID)
	if err == nil {
		res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[jobsmodel.GetJobResponse])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, status.FromContextError(err).Err()
	}
	if err != nil {
		if r.pg.IsNoRows(err) {
			err = status.Errorf(codes.NotFound, "job not found or not owned by user: %v", err)
			return nil, err
		} else if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid job ID: %v", err)
			return nil, err
		}

		err = status.Errorf(codes.Internal, "failed to get job: %v", err)
		return nil, err
	}

	return res, nil
}

// GetJobByID returns the job details by ID.
func (r *Repository) GetJobByID(ctx context.Context, jobID string) (res *jobsmodel.GetJobByIDResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetJobByID")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	query := fmt.Sprintf(`
		SELECT
			id,
			workflow_id,
			container_id,
			user_id,
			status,
			trigger,
			scheduled_at,
			started_at,
			completed_at,
			attempts,
			created_at,
			updated_at
		FROM
			%s
		WHERE
			id = $1
		LIMIT
			1;
	`, postgres.TableJobs)

	rows, err := r.pg.Query(ctx, query, jobID)
	if err == nil {
		res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[jobsmodel.GetJobByIDResponse])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, status.FromContextError(err).Err()
	}
	if err != nil {
		if r.pg.IsNoRows(err) {
			err = status.Errorf(codes.NotFound, "job not found: %v", err)
			return nil, err
		} else if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid job ID: %v", err)
			return nil, err
		}

		err = status.Errorf(codes.Internal, "failed to get job: %v", err)
		return nil, err
	}

	return res, nil
}

// GetJobLogs returns the job logs by ID.
func (r *Repository) GetJobLogs(
	ctx context.Context,
	jobID,
	workflowID,
	userID,
	cursor string,
	sortOrder jobsmodel.JobLogsSortOrder,
	getJobLogsFilters *jobsmodel.GetJobLogsFilters,
) (res *jobsmodel.GetJobLogsResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetJobLogs")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, ctxErr := r.withAuthorization(ctx)
	if ctxErr != nil {
		err = ctxErr
		return nil, err
	}

	workflow, workflowErr := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id:     workflowID,
		UserId: userID,
	})
	if workflowErr != nil {
		err = workflowErr
		return nil, err
	}
	if !workflow.GetLogRetention() {
		err = status.Errorf(codes.FailedPrecondition, "logs retention is disabled for workflow: %s", workflowID)
		return nil, err
	}

	ascending := sortOrder == jobsmodel.JobLogsSortOrderAsc
	logQueryArgs := []any{jobID, workflowID, userID}
	logsQuery := fmt.Sprintf(`
		SELECT
			timestamp,
			message,
			sequence_num,
			stream,
			event_id
		FROM
			%s
		WHERE
			job_id = $1
			AND workflow_id = $2
			AND user_id = $3
	`, clickhouse.TableJobLogs)

	switch getJobLogsFilters.Stream {
	case 1:
		logsQuery += ` AND stream = 'stdout'`
	case 2:
		logsQuery += ` AND stream = 'stderr'`
	}

	if cursor != "" {
		logsCursor, _err := extractDataFromGetJobLogsCursor(cursor)
		if _err != nil {
			err = _err
			return nil, err
		}

		sequenceOperator := "<"
		if ascending {
			sequenceOperator = ">"
		}
		logsQuery += ` AND (
                sequence_num ` + sequenceOperator + ` $4
                OR (sequence_num = $4 AND stream > $5)
                OR (sequence_num = $4 AND stream = $5 AND event_id >= $6)
            )`
		logQueryArgs = append(logQueryArgs, logsCursor.SequenceNum, logsCursor.Stream, logsCursor.EventID)
	}

	sequenceDirection := "DESC"
	if ascending {
		sequenceDirection = "ASC"
	}
	// Deduplicate before applying either limit. Raw message bytes are a lower
	// bound on protobuf size. Keep the crossing row so Go can use it as a cursor.
	logsQuery = fmt.Sprintf(`
		SELECT timestamp, message, sequence_num, stream, event_id
		FROM (
			%s
			ORDER BY sequence_num %s, stream ASC, event_id ASC, timestamp DESC
			LIMIT 1 BY event_id
			LIMIT %d
		)
		QUALIFY sum(length(message)) OVER (
			ORDER BY sequence_num %s, stream ASC, event_id ASC
			ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
		) <= %d
		ORDER BY sequence_num %s, stream ASC, event_id ASC
	`, logsQuery, sequenceDirection, r.cfg.LogsFetchLimit+1, sequenceDirection, jobLogPageBytes, sequenceDirection)

	eg, egCtx := errgroup.WithContext(ctx)
	var (
		logs       []*jobsmodel.JobLog
		nextCursor jobLogsCursor
	)

	eg.Go(func() error {
		rows, qErr := r.ch.Query(egCtx, logsQuery, logQueryArgs...)
		if qErr != nil {
			if errors.Is(qErr, context.DeadlineExceeded) {
				return status.Error(codes.DeadlineExceeded, qErr.Error())
			} else if errors.Is(qErr, context.Canceled) {
				return status.Error(codes.Canceled, qErr.Error())
			}
			return status.Errorf(codes.Internal, "failed to fetch logs: %v", qErr)
		}
		defer rows.Close()

		var collectErr error
		logs, nextCursor, collectErr = collectJobLogPage(rows, r.cfg.LogsFetchLimit)
		return collectErr
	})

	eg.Go(func() error {
		return r.requireJobLogScope(egCtx, jobID, workflowID, userID)
	})

	err = eg.Wait()
	if err != nil {
		return nil, err
	}

	return &jobsmodel.GetJobLogsResponse{
		ID:         jobID,
		WorkflowID: workflowID,
		JobLogs:    logs,
		Cursor:     encodeJobLogsCursor(nextCursor),
	}, nil
}

// collectJobLogPage decodes the driver rows and retains the first omitted row as
// the inclusive pagination cursor. The caller owns closing the result set.
func collectJobLogPage(rows driver.Rows, limit int) (page []*jobsmodel.JobLog, cursor jobLogsCursor, err error) {
	fetched := make([]*jobsmodel.JobLog, 0, limit+1)
	fetchedCursors := make([]jobLogsCursor, 0, limit+1)
	for rows.Next() {
		var (
			ts      time.Time
			msg     string
			seq     uint32
			strm    string
			eventID string
		)
		if scanErr := rows.Scan(&ts, &msg, &seq, &strm, &eventID); scanErr != nil {
			return nil, jobLogsCursor{}, status.Errorf(codes.Internal, "failed to scan logs: %v", scanErr)
		}
		fetched = append(fetched, &jobsmodel.JobLog{
			EventID:     eventID,
			Timestamp:   ts,
			Message:     msg,
			SequenceNum: seq,
			Stream:      strm,
		})
		fetchedCursors = append(fetchedCursors, jobLogsCursor{
			SequenceNum: seq,
			Stream:      strm,
			EventID:     eventID,
		})
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, jobLogsCursor{}, status.Errorf(codes.Internal, "rows error: %v", rowsErr)
	}

	return trimJobLogPage(fetched, fetchedCursors, limit)
}

func trimJobLogPage(logs []*jobsmodel.JobLog, cursors []jobLogsCursor, limit int) ([]*jobsmodel.JobLog, jobLogsCursor, error) {
	var count, pageBytes int
	for _, log := range logs[:min(len(logs), limit)] {
		pageBytes += jobLogWireSize(log)
		if pageBytes > jobLogPageBytes {
			break
		}
		count++
	}
	if count < len(logs) {
		if count == 0 {
			return nil, jobLogsCursor{}, status.Error(codes.ResourceExhausted, "retained log exceeds the response size limit")
		}
		return logs[:count], cursors[count], nil
	}
	return logs, jobLogsCursor{}, nil
}

func jobLogWireSize(log *jobsmodel.JobLog) int {
	// Reserve a tag byte and up to four length bytes for each repeated Log.
	return proto.Size(log.ToProto()) + 5
}

// StreamJobLogs returns a subscription to stream job logs.
func (r *Repository) StreamJobLogs(ctx context.Context, jobID, workflowID, userID string) (sub *goredis.PubSub, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.StreamJobLogs")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, ctxErr := r.withAuthorization(ctx)
	if ctxErr != nil {
		err = ctxErr
		return nil, err
	}

	workflow, workflowErr := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id:     workflowID,
		UserId: userID,
	})
	if workflowErr != nil {
		err = workflowErr
		return nil, err
	}
	if !workflow.GetLogRetention() {
		err = status.Errorf(codes.FailedPrecondition, "logs retention is disabled for workflow: %s", workflowID)
		return nil, err
	}

	query := fmt.Sprintf(`
		SELECT
			id,
			status
		FROM
			%s
		WHERE
			id = $1
			AND workflow_id = $2
			AND user_id = $3
		LIMIT
			1;
	`, postgres.TableJobs)
	row := r.pg.QueryRow(ctx, query, jobID, workflowID, userID)
	var id string
	var jobStatus string
	//nolint:gocritic // Ifelse is used to handle different error types
	if err = row.Scan(&id, &jobStatus); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return nil, err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return nil, err
		} else if r.pg.IsNoRows(err) {
			err = status.Errorf(codes.NotFound, "job not found or not owned by user: %v", err)
			return nil, err
		} else if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid job ID: %v", err)
			return nil, err
		}

		err = status.Errorf(codes.Internal, "failed to validate job: %v", err)
		return nil, err
	}

	if jobStatus != jobsmodel.JobStatusRunning.ToString() {
		err = status.Errorf(codes.FailedPrecondition, "job is not running: %s", jobStatus)
		return nil, err
	}

	// PostgreSQL returns the canonical UUID spelling used by the publisher.
	return r.subscribeToJobLogsChannel(ctx, id)
}

// subscribeToJobLogsChannel subscribes to the job logs channel and waits for
// the subscription acknowledgement: go-redis returns from Subscribe before the
// server has applied it, so events published in that window would be dropped.
func (r *Repository) subscribeToJobLogsChannel(ctx context.Context, jobID string) (*goredis.PubSub, error) {
	channel := redis.GetJobLogsChannel(jobID)
	sub := r.rdb.Subscribe(ctx, channel)

	msg, err := sub.Receive(ctx)
	if err != nil {
		_ = sub.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, status.Error(codes.DeadlineExceeded, err.Error())
		} else if errors.Is(err, context.Canceled) {
			return nil, status.Error(codes.Canceled, err.Error())
		}

		return nil, status.Errorf(codes.Internal, "failed to subscribe to job logs stream: %v", err)
	}

	ack, ok := msg.(*goredis.Subscription)
	if !ok || ack.Kind != subscriptionKindSubscribe || ack.Channel != channel {
		_ = sub.Close()
		return nil, status.Errorf(codes.Internal, "unexpected subscription acknowledgement: %#v", msg)
	}

	return sub, nil
}

// SearchJobLogs returns the filtered logs of a job.
//
//nolint:gocyclo // This function is complex and has multiple responsibilities.
func (r *Repository) SearchJobLogs(
	ctx context.Context,
	jobID,
	workflowID,
	userID,
	cursor string,
	searchJobLogsFilters *jobsmodel.SearchJobLogsFilters,
	options jobsmodel.SearchJobLogsOptions,
) (res *jobsmodel.GetJobLogsResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.SearchJobLogs")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	ctx, ctxErr := r.withAuthorization(ctx)
	if ctxErr != nil {
		err = ctxErr
		return nil, err
	}

	workflow, workflowErr := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id:     workflowID,
		UserId: userID,
	})
	if workflowErr != nil {
		err = workflowErr
		return nil, err
	}
	if !workflow.GetLogRetention() {
		err = status.Errorf(codes.FailedPrecondition, "logs retention is disabled for workflow: %s", workflowID)
		return nil, err
	}

	// Re-validate IDs immediately before filter build so a relaxed caller
	// can never turn filter interpolation into cross-tenant filter injection.
	// The cursor EventID is a composite log key, not a UUID, so it is only escaped.
	if filterErr := validateJobLogsFilterIDs(userID, workflowID, jobID); filterErr != nil {
		return nil, filterErr
	}

	filter := `user_id = "` + meiliFilterValue(userID) +
		`" AND workflow_id = "` + meiliFilterValue(workflowID) +
		`" AND job_id = "` + meiliFilterValue(jobID) + `"`

	switch searchJobLogsFilters.Stream {
	case 1:
		filter += fmt.Sprintf(` AND stream = %q`, "stdout")
	case 2:
		filter += fmt.Sprintf(` AND stream = %q`, "stderr")
	}

	ascending := options.SortOrder == jobsmodel.JobLogsSortOrderAsc

	if cursor != "" {
		logsCursor, _err := extractDataFromGetJobLogsCursor(cursor)
		if _err != nil {
			err = _err
			return nil, err
		}

		sequenceOperator := "<"
		idOperator := ">="
		if ascending {
			sequenceOperator = ">"
		}
		filter = appendJobLogsCursorFilter(filter, sequenceOperator, logsCursor.SequenceNum, idOperator, logsCursor.EventID)
	}

	eg, egCtx := errgroup.WithContext(ctx)
	var (
		logs       []*jobsmodel.JobLog
		nextCursor jobLogsCursor
	)
	highlightToken := ""
	if !options.DisableHighlight {
		highlightToken = newJobLogsHighlightToken()
	}

	pageLimit := min(r.cfg.LogsFetchLimit, jobLogSearchPageLimit)
	eg.Go(func() error {
		request := newJobLogsSearchRequest(filter, highlightToken, int64(pageLimit+1), options)
		searchRes, searchErr := r.searchJobLogHits(egCtx, searchJobLogsFilters.Message, request)
		if searchErr != nil {
			return searchErr
		}
		if len(request.AttributesToHighlight) == 0 {
			highlightToken = ""
		}

		fetched := make([]*jobsmodel.JobLog, 0, len(searchRes.Hits))
		fetchedCursors := make([]jobLogsCursor, 0, len(searchRes.Hits))
		for _, hit := range searchRes.Hits {
			log, logCursor, scanErr := decodeSearchJobLog(hit)
			if scanErr != nil {
				return scanErr
			}
			fetched = append(fetched, log)
			fetchedCursors = append(fetchedCursors, logCursor)
		}

		var pageErr error
		logs, nextCursor, pageErr = trimJobLogPage(fetched, fetchedCursors, int(request.Limit)-1)
		return pageErr
	})

	eg.Go(func() error {
		return r.requireJobLogScope(egCtx, jobID, workflowID, userID)
	})

	err = eg.Wait()
	if err != nil {
		return nil, err
	}

	return &jobsmodel.GetJobLogsResponse{
		ID:             jobID,
		WorkflowID:     workflowID,
		JobLogs:        logs,
		Cursor:         encodeJobLogsCursor(nextCursor),
		HighlightToken: highlightToken,
	}, nil
}

func (r *Repository) searchJobLogHits(
	ctx context.Context,
	query string,
	request *meilisearch.SearchRequest,
) (*meilisearch.SearchResponse, error) {
	index := r.ms.Index(meilisearchpkg.IndexJobLogs)
	for {
		result, err := index.Search(ctx, query, request)
		if err == nil {
			return result, nil
		}
		var oversized *http.MaxBytesError
		if !errors.As(err, &oversized) {
			return nil, status.Errorf(codes.Internal, "failed to search job logs: %v", err)
		}

		// Retry from the same cursor. Let the next request keep its lookahead hit.
		if len(request.AttributesToHighlight) > 0 {
			request.AttributesToHighlight = nil
			request.HighlightPreTag = ""
			request.HighlightPostTag = ""
			continue
		}
		if request.Limit <= 2 {
			return nil, status.Error(codes.ResourceExhausted, "retained log search response exceeds its byte limit")
		}
		request.Limit = (request.Limit-1)/2 + 1
	}
}

// ListJobs returns jobs.
func (r *Repository) ListJobs(
	ctx context.Context,
	workflowID,
	userID,
	cursor string,
	filters *jobsmodel.ListJobsFilters,
) (
	res *jobsmodel.ListJobsResponse,
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.ListJobs")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	query := fmt.Sprintf(`
		SELECT
			j.id,
			j.workflow_id,
			j.container_id,
			j.status,
			j.trigger,
			j.attempts,
			j.scheduled_at,
			j.started_at,
			j.completed_at,
			j.created_at,
			j.updated_at,
			j.runtime_node_id,
			j.runtime_endpoint,
			j.terminal_reason_code,
			j.failure_kind,
			j.last_error_code,
			j.last_error_message,
			COALESCE(cleanup.runtime_instance, '') AS runtime_instance,
			COALESCE(cleanup.intent_id, '') AS intent_id
		FROM
			%s j %s
		WHERE
			j.workflow_id = $1
			AND j.user_id = $2
	`, postgres.TableJobs, jobCleanupIdentityJoin)
	args := []any{workflowID, userID}
	paramIndex := 3

	if filters != nil {
		if filters.Status != "" {
			query += fmt.Sprintf(` AND status = $%d`, paramIndex)
			args = append(args, filters.Status)
			paramIndex++
		}

		if filters.Trigger != "" {
			query += fmt.Sprintf(` AND trigger = $%d`, paramIndex)
			args = append(args, filters.Trigger)
			paramIndex++
		}
	}

	if cursor != "" {
		id, createdAt, _err := extractDataFromListJobsCursor(cursor)
		if _err != nil {
			err = _err
			return nil, err
		}

		query += fmt.Sprintf(` AND (created_at, id) <= ($%d, $%d)`, paramIndex, paramIndex+1)
		args = append(args, createdAt, id)
	}

	query += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT %d;`, r.cfg.FetchLimit+1)

	rows, err := r.pg.Query(ctx, query, args...)
	var data []*jobsmodel.JobByWorkflowIDResponse
	if err == nil {
		data, err = pgx.CollectRows(rows, pgx.RowToAddrOfStructByName[jobsmodel.JobByWorkflowIDResponse])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, status.FromContextError(err).Err()
	}
	if err != nil {
		if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid job ID: %v", err)
			return nil, err
		}

		err = status.Errorf(codes.Internal, "failed to list all jobs: %v", err)
		return nil, err
	}

	data, cursor = paginate.TrimWithCursor(data, r.cfg.FetchLimit, func(v *jobsmodel.JobByWorkflowIDResponse) string {
		return fmt.Sprintf(
			"%s%c%s",
			v.ID,
			delimiter,
			v.CreatedAt.Format(time.RFC3339Nano),
		)
	})

	return &jobsmodel.ListJobsResponse{
		Jobs:   data,
		Cursor: encodeListJobsCursor(cursor),
	}, nil
}

// Job-log lookups call workflows-service to enforce workflow ownership.
func (r *Repository) withAuthorization(ctx context.Context) (context.Context, error) {
	return auth.WithInternalServiceAuthorization(ctx, r.auth, authSubject, auth.ServiceNameWorkflows)
}

// parseTime is the single entry point for a caller-supplied instant, and normalizes to UTC.
// Every column it feeds is TIMESTAMP WITHOUT TIME ZONE, which discards an offset and keeps
// the wall clock the caller spelled. Without this, a caller outside UTC stores its own wall
// clock for an instant it meant, and the scheduler, which compares against
// now() AT TIME ZONE 'utc', reads it as that much too early or too late.
func parseTime(t string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339Nano, t)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

// encodeJobLogsCursor encodes the cursor for descending log pagination.
func encodeJobLogsCursor(cursor jobLogsCursor) string {
	if cursor.SequenceNum == 0 && cursor.Stream == "" && cursor.EventID == "" {
		return ""
	}

	// The cursor contains only strings and an unsigned integer.
	//nolint:errcheck // The concrete input cannot produce a recoverable encoding error.
	payload, _ := json.Marshal(cursor)

	return base64.StdEncoding.EncodeToString(payload)
}

func encodeListJobsCursor(cursor string) string {
	if cursor == "" {
		return ""
	}

	return base64.StdEncoding.EncodeToString([]byte(cursor))
}

func newJobLogsHighlightToken() string {
	token := make([]byte, jobLogsHighlightTokenBytes)
	// crypto/rand.Read fills the buffer or terminates the process.
	_, _ = rand.Read(token)
	return hex.EncodeToString(token)
}

func jobLogsHighlightTags(token string) (startTag, endTag string) {
	return jobLogsHighlightStart + token + jobLogsHighlightSuffix,
		jobLogsHighlightEnd + token + jobLogsHighlightSuffix
}

func newJobLogsSearchRequest(
	filter,
	highlightToken string,
	limit int64,
	options jobsmodel.SearchJobLogsOptions,
) *meilisearch.SearchRequest {
	sequenceDirection := "desc"
	if options.SortOrder == jobsmodel.JobLogsSortOrderAsc {
		sequenceDirection = "asc"
	}

	req := &meilisearch.SearchRequest{
		Filter:               filter,
		AttributesToRetrieve: []string{"id", jobLogsEventIDField, jobLogsMessageField, jobLogsSequenceNumField, jobLogsStreamField, jobLogsTimestampField},
		AttributesToSearchOn: []string{jobLogsMessageField},
		Sort:                 []string{"sequence_num:" + sequenceDirection, "id:asc"},
		Limit:                limit,
		MatchingStrategy:     meilisearch.All,
	}

	if !options.DisableHighlight {
		highlightPreTag, highlightPostTag := jobLogsHighlightTags(highlightToken)
		req.AttributesToHighlight = []string{jobLogsMessageField}
		req.HighlightPreTag = highlightPreTag
		req.HighlightPostTag = highlightPostTag
	}

	return req
}

// validateJobLogsFilterIDs re-validates tenant-scoping IDs before Meili filter build.
func validateJobLogsFilterIDs(userID, workflowID, jobID string) error {
	for _, id := range []string{userID, workflowID, jobID} {
		if _, err := uuid.Parse(id); err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid ID: %v", err)
		}
	}
	return nil
}

// meiliFilterValue escapes backslashes and quotes so `"` concatenation into a
// Meili filter cannot break out of its quoted string.
func meiliFilterValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return strings.ReplaceAll(value, `"`, `\"`)
}

// appendJobLogsCursorFilter appends the keyset-pagination clause for a decoded
// cursor. The clause opens two groups (the OR group and the inner AND group),
// so the EventID suffix must close both parentheses.
func appendJobLogsCursorFilter(filter, sequenceOperator string, sequenceNum uint32, idOperator, eventID string) string {
	return filter + fmt.Sprintf(
		` AND (sequence_num %s %d OR (sequence_num = %d AND id %s `,
		sequenceOperator,
		sequenceNum,
		sequenceNum,
		idOperator,
	) + `"` + meiliFilterValue(eventID) + `"))`
}

func extractDataFromGetJobLogsCursor(cursor string) (jobLogsCursor, error) {
	decodedBytes, err := base64.StdEncoding.DecodeString(cursor)
	if err != nil {
		return jobLogsCursor{}, status.Errorf(codes.InvalidArgument, "invalid cursor: %v", err)
	}

	var logsCursor jobLogsCursor
	if err = json.Unmarshal(decodedBytes, &logsCursor); err != nil {
		return jobLogsCursor{}, status.Errorf(codes.InvalidArgument, "invalid cursor format: %v", err)
	}

	if logsCursor.Stream == "" || logsCursor.EventID == "" {
		return jobLogsCursor{}, status.Errorf(codes.InvalidArgument, "invalid cursor format")
	}

	return logsCursor, nil
}

func searchHitString(source map[string]any, field string) string {
	if source == nil {
		return ""
	}
	value, ok := source[field].(string)
	if !ok {
		return ""
	}

	return value
}

func searchHitSource(hit map[string]json.RawMessage) (source map[string]any, highlight *string, err error) {
	source = make(map[string]any)
	for k, v := range hit {
		if k == formattedSearchResultKey {
			continue
		}

		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			return nil, nil, status.Errorf(codes.Internal, "failed to unmarshal data: %v", err)
		}
		source[k] = val
	}

	formattedRaw, ok := hit[formattedSearchResultKey]
	if !ok {
		return source, nil, nil
	}

	var formatted map[string]any
	if err := json.Unmarshal(formattedRaw, &formatted); err != nil {
		return nil, nil, status.Errorf(codes.Internal, "failed to unmarshal data: %v", err)
	}
	if msg, ok := formatted[jobLogsMessageField].(string); ok {
		return source, &msg, nil
	}

	return source, nil, nil
}

func extractDataFromListJobsCursor(cursor string) (string, time.Time, error) {
	parts := bytes.Split([]byte(cursor), []byte{delimiter})
	if len(parts) != 2 {
		return "", time.Time{}, status.Error(codes.InvalidArgument, "invalid cursor: expected two parts")
	}

	createdAt, err := time.Parse(time.RFC3339Nano, string(parts[1]))
	if err != nil {
		return "", time.Time{}, status.Errorf(codes.InvalidArgument, "invalid timestamp: %v", err)
	}

	return string(parts[0]), createdAt, nil
}

// decodeSearchJobLog retains the search document ID for pagination separately from its event ID.
func decodeSearchJobLog(hit map[string]json.RawMessage) (*jobsmodel.JobLog, jobLogsCursor, error) {
	source, highlighted, scanErr := searchHitSource(hit)
	if scanErr != nil {
		return nil, jobLogsCursor{}, scanErr
	}

	log := &jobsmodel.JobLog{}
	if ts, ok := source[jobLogsTimestampField].(string); ok {
		parsed, scanErr := time.Parse(time.RFC3339Nano, ts)
		if scanErr != nil {
			return nil, jobLogsCursor{}, status.Errorf(codes.Internal, "invalid timestamp format: %v", scanErr)
		}
		log.Timestamp = parsed
	}

	log.EventID = searchHitString(source, jobLogsEventIDField)

	if msg, ok := source[jobLogsMessageField].(string); ok {
		log.Message = msg
	}

	switch sn := source[jobLogsSequenceNumField].(type) {
	case string:
		snVal, scanErr := strconv.ParseUint(sn, 10, 32)
		if scanErr != nil {
			return nil, jobLogsCursor{}, status.Errorf(codes.Internal, "invalid sequence_num format: %v", sn)
		}
		log.SequenceNum = uint32(snVal)
	case float64:
		log.SequenceNum = uint32(sn)
	}

	if stream, ok := source[jobLogsStreamField].(string); ok {
		log.Stream = stream
	}
	if highlighted != nil {
		raw := log.Message
		log.Message = *highlighted
		if jobLogWireSize(log) > jobLogPageBytes {
			log.Message = raw
		}
	}
	return log, jobLogsCursor{
		SequenceNum: log.SequenceNum,
		Stream:      log.Stream,
		EventID:     searchHitString(source, "id"),
	}, nil
}

// requireJobLogScope checks ownership even when the log store returns an empty page.
func (r *Repository) requireJobLogScope(ctx context.Context, jobID, workflowID, userID string) error {
	query := fmt.Sprintf(`
		SELECT
			1
		FROM
			%s
		WHERE
			id = $1
			AND workflow_id = $2
			AND user_id = $3
	`, postgres.TableJobs)
	var found int
	if err := r.pg.QueryRow(ctx, query, jobID, workflowID, userID).Scan(&found); err != nil {
		return r.mapJobLogsStatusError(err)
	}
	return nil
}

func (r *Repository) mapJobLogsStatusError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case r.pg.IsNoRows(err):
		return status.Errorf(codes.NotFound, "job not found or not owned by user: %v", err)
	case r.pg.IsInvalidTextRepresentation(err):
		return status.Errorf(codes.InvalidArgument, "invalid job ID: %v", err)
	}

	return status.Errorf(codes.Internal, "failed to get job: %v", err)
}

// mapBeginTxError classifies a failure to open a repository transaction. The transaction
// is opened before any statement runs, so a caller that has gone away leaves nothing
// durable behind and is reported as the cancellation or deadline it is rather than as a
// retryable internal failure, matching how the insert path reads the same conditions.
func mapBeginTxError(err error, operation string) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	}

	return status.Errorf(codes.Internal, "failed to %s: %v", operation, err)
}

func (r *Repository) mapScheduleInsertError(err error, trigger string, workflowGeneration int64) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case r.pg.IsNoRows(err) && trigger == jobsmodel.JobTriggerAutomatic.ToString() && workflowGeneration > 0:
		return status.Errorf(codes.FailedPrecondition, "workflow generation mismatch or workflow is not schedulable")
	case r.pg.IsNoRows(err) && trigger == jobsmodel.JobTriggerManual.ToString():
		return status.Errorf(codes.NotFound, "workflow not found, not owned by user, or not schedulable")
	}

	return status.Errorf(codes.Internal, "failed to insert job: %v", err)
}

// finishCancelReplay validates the persisted response before committing its replay.
// The caller retains rollback ownership.
func finishCancelReplay(ctx context.Context, tx pgx.Tx, response []byte) (*jobsmodel.CancelJobSnapshot, error) {
	snapshot := &jobsmodel.CancelJobSnapshot{}
	if err := json.Unmarshal(response, snapshot); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to decode cancel replay: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to commit cancel replay: %v", err)
	}
	return snapshot, nil
}
