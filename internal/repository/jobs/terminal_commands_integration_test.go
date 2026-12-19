//nolint:testpackage // Integration tests share package-internal helpers and constructors.
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	"github.com/hitesh22rana/chronoverse/internal/pkg/testkit"
)

const (
	failureKindColumn = "failure_kind"
	// terminalFailureErrorCode is the gRPC status the executor reports for a
	// non-zero workload exit.
	terminalFailureErrorCode = "Aborted"
	// terminalFailureMessage is the raw container stderr persisted as failure reason.
	terminalFailureMessage = "container exited with code 1"
	// staleLeaseTokenSuffix replaces the random half of a lease token so the
	// command carries a well-formed token no worker ever held.
	staleLeaseTokenSuffix = "00000000-0000-4000-8000-00000000dead"
	// multiByteRuneBytes is the encoded width of the rune used by the
	// truncation boundary fixture.
	multiByteRuneBytes = 3
	// expectedTruncatedRunes is the literal expectation for the truncation
	// boundary: maxJobErrorMessageLength bytes of 3-byte runes hold
	// (4096/3) complete runes plus one byte of a partial rune, which
	// truncateJobError trims back to the last whole rune.
	expectedTruncatedRunes = maxJobErrorMessageLength / multiByteRuneBytes
	// cleanupTimeout bounds every t.Cleanup statement so a stuck container
	// cannot hang the suite.
	cleanupTimeout = 15 * time.Second
)

// terminalJobState is the durable jobs-row surface every terminal command must
// converge to, or leave byte-identical when it rejects the caller.
type terminalJobState struct {
	Status                 string
	StartedAt              sql.NullTime
	CompletedAt            sql.NullTime
	LeaseToken             sql.NullString
	LeasedBy               sql.NullString
	LeaseProcessInstanceID sql.NullString
	LeaseExpiresAt         sql.NullTime
	LastHeartbeatAt        sql.NullTime
	TerminalReasonCode     sql.NullString
	FailureKind            sql.NullString
	LastErrorCode          sql.NullString
	LastErrorMessage       sql.NullString
	RuntimeNodeID          sql.NullString
	Attempts               int32
	DispatchAttempts       int32
	ClaimedGeneration      sql.NullInt64
}

// jobOutboxEvent is the durable outbox row a terminal command publishes.
type jobOutboxEvent struct {
	Topic    string
	KafkaKey string
	EventKey string
	Payload  []byte
}

// jobCommandRow is the durable command-ledger record of one job command.
type jobCommandRow struct {
	Status      string
	RequestHash string
	ResourceID  sql.NullString
	Response    []byte
	CompletedAt sql.NullTime
	ExpiresAt   sql.NullTime
}

// claimedFixture is one job brought all the way to a held lease, together with
// the durable identities its assertions need.
type claimedFixture struct {
	JobID      string
	WorkflowID string
	UserID     string
	LeaseToken string
}

// terminalCommandOperation binds a terminal command to its ledger operation so
// one table can drive every test that must hold for every command that holds a
// lease.
type terminalCommandOperation struct {
	Name       string
	Operation  string
	WantStatus string
	// WantReason is the terminal_reason_code the command must record. Completion
	// records none, so its entry is empty: a successful finish has nothing to
	// explain.
	WantReason string
	Invoke     func(ctx context.Context, repo *Repository, jobID, leaseToken, commandID string) error
}

// terminalCommandOperations is the single source of truth for the three
// lease-holding terminal commands. Tests that must prove the same reservation
// discipline for all of them iterate this table so coverage cannot silently
// diverge.
var terminalCommandOperations = []terminalCommandOperation{
	{
		Name: "complete job", Operation: commandidempotency.OperationJobComplete, WantStatus: "COMPLETED",
		Invoke: completeJobTerminal,
	},
	{
		Name: "fail job", Operation: commandidempotency.OperationJobFail, WantStatus: "FAILED",
		WantReason: terminalreason.NonZeroExit.String(), Invoke: failJobTerminal,
	},
	{
		Name: "cancel claimed job", Operation: commandidempotency.OperationJobCancelClaimed, WantStatus: "CANCELED",
		WantReason: terminalreason.WorkflowTerminated.String(), Invoke: cancelClaimedTerminal,
	},
}

// completeJobTerminal invokes CompleteJob with the arguments the executor uses
// to report a workload that ran to a successful finish.
func completeJobTerminal(ctx context.Context, repo *Repository, jobID, leaseToken, commandID string) error {
	return repo.CompleteJob(ctx, jobID, leaseToken, commandID, 0)
}

// failJobTerminal invokes FailJob with the arguments the executor uses for a
// non-zero workload exit.
func failJobTerminal(ctx context.Context, repo *Repository, jobID, leaseToken, commandID string) error {
	return repo.FailJob(
		ctx, jobID, leaseToken,
		jobsmodel.FailureKindUser.ToString(), terminalFailureErrorCode, terminalFailureMessage,
		terminalreason.NonZeroExit.String(), commandID, 0,
	)
}

// failJobSystemTerminal invokes FailJob with the system-failure shape the
// executor reports when unexecuted work exhausts its retry budget.
func failJobSystemTerminal(ctx context.Context, repo *Repository, jobID, leaseToken, commandID string) error {
	return repo.FailJob(
		ctx, jobID, leaseToken,
		jobsmodel.FailureKindSystem.ToString(), terminalFailureErrorCode, terminalFailureMessage,
		terminalreason.SystemError.String(), commandID, 0,
	)
}

// cancelClaimedTerminal invokes CancelClaimedJob with the reason the executor
// reports when workflow termination cancels a claimed job.
func cancelClaimedTerminal(ctx context.Context, repo *Repository, jobID, leaseToken, commandID string) error {
	return repo.CancelClaimedJob(ctx, jobID, leaseToken, terminalreason.WorkflowTerminated.String(), commandID)
}

// fixtureTag returns a short unique identity fragment. Fixtures never derive
// identity from t.Name(): a test that seeds several fixtures reuses one name,
// and the long names of subtests overflow users.email VARCHAR(100).
func fixtureTag() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
}

// seedIsolatedWorkflow inserts a fresh user and workflow owned by nobody else,
// and registers cleanup that deletes exactly those rows (jobs included, through
// the user cascade) even when the test aborts.
func seedIsolatedWorkflow(ctx context.Context, t *testing.T, pg *postgres.Postgres) (userID, workflowID string) {
	t.Helper()

	tag := fixtureTag()
	userID = testkit.SeedUser(ctx, t, pg, "cv-"+tag+"@chronoverse.test")
	workflowID = testkit.SeedWorkflow(ctx, t, pg, userID, "cv-"+tag)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		// workflows and jobs cascade from users, so one delete removes exactly
		// this fixture's rows and nothing any other test seeded.
		if _, err := pg.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("delete fixture user %q: %v", userID, err)
		}
	})
	return userID, workflowID
}

// seedClaimedJob schedules, queues and claims one job on a private workflow and
// a private runtime node, letting the database name the job. The node identity
// is unique per fixture so no two fixtures reset each other's running_jobs
// through seedReadyRuntimeNode, and the node is restored to its seeded baseline
// when the test ends.
func seedClaimedJob(ctx context.Context, t *testing.T, pg *postgres.Postgres, repo *Repository) claimedFixture {
	t.Helper()

	return seedClaimedJobAs(ctx, t, pg, repo, "")
}

// seedClaimedJobAs is seedClaimedJob under a caller-chosen job identity, for a
// test that must control how two of its jobs compare to each other. An empty
// jobID keeps the identity the database generated, which is what every fixture
// that does not care about ordering wants. A non-empty identity is applied to the
// freshly scheduled row, before the job is queued or claimed.
//
// The rewrite cannot disturb another fixture: the row is seconds old, still
// PENDING and private to this fixture's own user and workflow, and no table
// references jobs.id. The only other record ScheduleJob wrote is its own command
// ledger row, keyed by this fixture's user scope and an idempotency key nothing
// replays, holding the superseded id as its response; neither the queue, claim,
// lease nor recovery path reads it, and the claim and terminal commands each
// reserve their own ledger row under the new identity afterwards.
func seedClaimedJobAs(ctx context.Context, t *testing.T, pg *postgres.Postgres, repo *Repository, jobID string) claimedFixture {
	t.Helper()

	userID, workflowID := seedIsolatedWorkflow(ctx, t, pg)
	nodeID := seedReadyRuntimeNode(ctx, t, pg, "lease-"+fixtureTag())
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, err := pg.Exec(cleanupCtx, `
			UPDATE runtime_nodes
			SET
				status = 'READY',
				running_jobs = 0,
				last_heartbeat_at = now() AT TIME ZONE 'utc'
			WHERE
				id = $1
		`, nodeID); err != nil {
			t.Errorf("restore fixture runtime node %q: %v", nodeID, err)
		}
	})

	scheduledAt := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	scheduledID, err := repo.ScheduleJob(ctx, workflowID, userID, scheduledAt, "MANUAL", "idem-lease-"+fixtureTag(), 1)
	if err != nil {
		t.Fatalf("ScheduleJob: %v", err)
	}
	if jobID == "" {
		// The default fixture: the database named the job, so keep that identity.
		jobID = scheduledID
	} else if scheduledID != jobID {
		tag, renameErr := pg.Exec(ctx, `UPDATE jobs SET id = $2 WHERE id = $1`, scheduledID, jobID)
		if renameErr != nil {
			t.Fatalf("assign fixture job id %q: %v", jobID, renameErr)
		}
		if tag.RowsAffected() != 1 {
			t.Fatalf("assign fixture job id %q affected %d rows, want 1", jobID, tag.RowsAffected())
		}
	}
	queueJob(ctx, t, pg, jobID)
	claimed, ok, reason, err := repo.ClaimJob(ctx, jobID, workflowID, "lease-test-worker", uuid.NewString(), "claim-"+fixtureTag(), 30*time.Second, 1)
	if err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if !ok {
		t.Fatalf("ClaimJob did not claim the job: %s", reason)
	}

	return claimedFixture{
		JobID:      jobID,
		WorkflowID: workflowID,
		UserID:     userID,
		LeaseToken: claimed.LeaseToken,
	}
}

func readTerminalJobState(ctx context.Context, t *testing.T, pg *postgres.Postgres, jobID string) *terminalJobState {
	t.Helper()

	var state terminalJobState
	if err := pg.QueryRow(ctx, `
		SELECT
			status,
			started_at,
			completed_at,
			lease_token,
			leased_by,
			lease_process_instance_id,
			lease_expires_at,
			last_heartbeat_at,
			terminal_reason_code,
			failure_kind,
			last_error_code,
			last_error_message,
			runtime_node_id,
			attempts,
			dispatch_attempts,
			claimed_workflow_generation
		FROM
			jobs
		WHERE
			id = $1
	`, jobID).Scan(
		&state.Status, &state.StartedAt, &state.CompletedAt, &state.LeaseToken, &state.LeasedBy,
		&state.LeaseProcessInstanceID, &state.LeaseExpiresAt, &state.LastHeartbeatAt,
		&state.TerminalReasonCode, &state.FailureKind, &state.LastErrorCode, &state.LastErrorMessage,
		&state.RuntimeNodeID, &state.Attempts, &state.DispatchAttempts, &state.ClaimedGeneration,
	); err != nil {
		t.Fatalf("read terminal job state: %v", err)
	}
	return &state
}

func readRuntimeRunningJobs(ctx context.Context, t *testing.T, pg *postgres.Postgres, nodeID string) int {
	t.Helper()

	var running int
	if err := pg.QueryRow(ctx, `SELECT running_jobs FROM runtime_nodes WHERE id = $1`, nodeID).Scan(&running); err != nil {
		t.Fatalf("read runtime running_jobs: %v", err)
	}
	return running
}

// mustClaimedRuntimeNode returns the node that actually owns the claimed job's
// slot. Claim may select any healthy node, so the node the fixture seeded is not
// a valid substitute for the one the job row records.
func mustClaimedRuntimeNode(ctx context.Context, t *testing.T, pg *postgres.Postgres, jobID string) string {
	t.Helper()

	nodeID := readTerminalJobState(ctx, t, pg, jobID).RuntimeNodeID
	if !nodeID.Valid || nodeID.String == "" {
		t.Fatalf("claimed job %q has no runtime node, want a durable runtime slot owner", jobID)
	}
	return nodeID.String
}

// occupySpareSlots adds spare occupied slots so a duplicate decrement cannot be
// hidden by the GREATEST(0, running_jobs - 1) clamp. The spare slots are real
// RUNNING allocations on the same runtime, so heartbeat/reconciliation derives
// the same occupancy the terminal command must release. Cleanup deletes only the
// allocation rows this fixture created.
func occupySpareSlots(ctx context.Context, t *testing.T, pg *postgres.Postgres, jobID string) (nodeID string, occupied int) {
	t.Helper()

	const spare = 2
	nodeID = mustClaimedRuntimeNode(ctx, t, pg, jobID)
	var workflowID, userID string
	if err := pg.QueryRow(ctx, `SELECT workflow_id,user_id FROM jobs WHERE id=$1`, jobID).Scan(&workflowID, &userID); err != nil {
		t.Fatalf("read spare-slot owner: %v", err)
	}
	spareIDs := make([]string, 0, spare)
	for range spare {
		spareID := uuid.NewString()
		if _, err := pg.Exec(ctx, `
			INSERT INTO
				jobs (
					id,
					workflow_id,
					user_id,
					"trigger",
					scheduled_at,
					started_at,
					status,
					runtime_node_id,
					attempts,
					dispatch_attempts
				)
			VALUES
				(
					$1,
					$2,
					$3,
					'MANUAL',
					now() AT TIME ZONE 'utc',
					now() AT TIME ZONE 'utc',
					'RUNNING',
					$4,
					1,
					1
				)
		`, spareID, workflowID, userID, nodeID); err != nil {
			t.Fatalf("occupy spare runtime allocation on %q: %v", nodeID, err)
		}
		spareIDs = append(spareIDs, spareID)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if _, err := pg.Exec(cleanupCtx, `DELETE FROM jobs WHERE id = ANY($1)`, spareIDs); err != nil {
			t.Errorf("delete spare runtime allocations on %q: %v", nodeID, err)
		}
	})
	if _, err := pg.Exec(ctx, `SELECT reconcile_runtime_capacity($1)`, nodeID); err != nil {
		t.Fatalf("reconcile spare runtime allocations on %q: %v", nodeID, err)
	}
	return nodeID, readRuntimeRunningJobs(ctx, t, pg, nodeID)
}

// countTerminalOutboxEvents counts the outbox events whose deterministic keys a
// terminal job command owns. PostgreSQL's UNIQUE (topic, event_key) makes a
// repeated insert of the same key invisible here, so this proves the persisted
// footprint of those keys, not the number of insert attempts.
func countTerminalOutboxEvents(ctx context.Context, t *testing.T, pg *postgres.Postgres, jobID, operation string) int {
	t.Helper()

	var count int
	if err := pg.QueryRow(ctx, `
		SELECT count(*)
		FROM outbox_events
		WHERE event_key = ANY($1::text[])
	`, terminalOutboxEventKeys(operation, jobID)).Scan(&count); err != nil {
		t.Fatalf("count terminal outbox events: %v", err)
	}
	return count
}

// countJobScopedOutboxEvents counts every outbox event naming this job or its
// workflow in its payload, whatever event key or payload shape it uses. A
// cancellation that emitted an unexpected JOB_CANCELED notification would still
// be counted here, which a key allowlist cannot prove.
func countJobScopedOutboxEvents(ctx context.Context, t *testing.T, pg *postgres.Postgres, jobID, workflowID string) int {
	t.Helper()

	var count int
	if err := pg.QueryRow(ctx, `
		SELECT
			count(*)
		FROM
			outbox_events
		WHERE
			payload ->> 'JobID' = $1
			OR payload ->> 'WorkflowID' = $2
	`, jobID, workflowID).Scan(&count); err != nil {
		t.Fatalf("count job scoped outbox events: %v", err)
	}
	return count
}

func readJobOutboxEvent(ctx context.Context, t *testing.T, pg *postgres.Postgres, eventKey string) jobOutboxEvent {
	t.Helper()

	var event jobOutboxEvent
	err := pg.QueryRow(ctx, `
		SELECT
			topic,
			kafka_key,
			event_key,
			payload
		FROM
			outbox_events
		WHERE
			event_key = $1
	`, eventKey).Scan(&event.Topic, &event.KafkaKey, &event.EventKey, &event.Payload)
	if err != nil {
		t.Fatalf("read outbox event %q: %v", eventKey, err)
	}
	return event
}

// readCommandByScope reads the ledger row one command reserves, from whichever scope owns it.
func readCommandByScope(ctx context.Context, t *testing.T, pg *postgres.Postgres, scope, operation, key string) (*jobCommandRow, bool) {
	t.Helper()

	var row jobCommandRow
	err := pg.QueryRow(ctx, `
		SELECT
			status,
			request_hash,
			resource_id,
			response,
			completed_at,
			expires_at
		FROM
			command_idempotency_keys
		WHERE
			scope = $1
			AND operation = $2
			AND idempotency_key = $3
	`, scope, operation, key,
	).Scan(&row.Status, &row.RequestHash, &row.ResourceID, &row.Response, &row.CompletedAt, &row.ExpiresAt)
	if pg.IsNoRows(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read command ledger row for scope %q: %v", scope, err)
	}
	return &row, true
}

func readJobCommand(ctx context.Context, t *testing.T, pg *postgres.Postgres, jobID, operation, commandID string) (*jobCommandRow, bool) {
	t.Helper()

	return readCommandByScope(ctx, t, pg, commandidempotency.JobScope(jobID), operation, commandID)
}

func countCommandRowsByKey(ctx context.Context, t *testing.T, pg *postgres.Postgres, operation, commandID string) int {
	t.Helper()

	var count int
	if err := pg.QueryRow(ctx, `
		SELECT
			count(*)
		FROM
			command_idempotency_keys
		WHERE
			operation = $1
			AND idempotency_key = $2
	`, operation, commandID).Scan(&count); err != nil {
		t.Fatalf("count command ledger rows: %v", err)
	}
	return count
}

func assertNullString(t *testing.T, name string, column sql.NullString, want string) {
	t.Helper()

	if !column.Valid {
		t.Fatalf("%s is NULL, want %q", name, want)
	}
	if column.String != want {
		t.Fatalf("%s = %q, want %q", name, column.String, want)
	}
}

func assertNullText(t *testing.T, name string, column sql.NullString) {
	t.Helper()

	if column.Valid {
		t.Fatalf("%s = %q, want NULL", name, column.String)
	}
}

// assertTerminalLeaseReleased asserts every lease ownership column is cleared.
func assertTerminalLeaseReleased(t *testing.T, state *terminalJobState) {
	t.Helper()

	for name, column := range map[string]sql.NullString{
		"lease_token":               state.LeaseToken,
		"leased_by":                 state.LeasedBy,
		"lease_process_instance_id": state.LeaseProcessInstanceID,
	} {
		assertNullText(t, name, column)
	}
	for name, column := range map[string]sql.NullTime{
		"lease_expires_at":  state.LeaseExpiresAt,
		"last_heartbeat_at": state.LastHeartbeatAt,
	} {
		if column.Valid {
			t.Errorf("%s = %v, want NULL after a terminal command", name, column.Time.UTC())
		}
	}
}

// assertTerminalReason asserts the terminal_reason_code the accepted command
// recorded. Completion records none, which is why its table entry carries an
// empty expectation instead of a code.
func assertTerminalReason(t *testing.T, operation terminalCommandOperation, state *terminalJobState) {
	t.Helper()

	if operation.WantReason == "" {
		assertNullText(t, "terminal_reason_code", state.TerminalReasonCode)
		return
	}
	assertNullString(t, "terminal_reason_code", state.TerminalReasonCode, operation.WantReason)
}

// assertUnchangedLeaseOwnership asserts a rejected command left every durable
// lease column exactly as the pre-command snapshot recorded it.
func assertUnchangedLeaseOwnership(t *testing.T, after, before *terminalJobState) {
	t.Helper()

	assertNullString(t, "lease_token", after.LeaseToken, before.LeaseToken.String)
	assertNullString(t, "leased_by", after.LeasedBy, before.LeasedBy.String)
	assertNullString(t, "lease_process_instance_id", after.LeaseProcessInstanceID, before.LeaseProcessInstanceID.String)
	if !after.LeaseExpiresAt.Valid || !after.LeaseExpiresAt.Time.Equal(before.LeaseExpiresAt.Time) {
		t.Fatalf("lease_expires_at = %v, want unchanged %v", after.LeaseExpiresAt.Time.UTC(), before.LeaseExpiresAt.Time.UTC())
	}
	if !after.LastHeartbeatAt.Valid || !after.LastHeartbeatAt.Time.Equal(before.LastHeartbeatAt.Time) {
		t.Fatalf("last_heartbeat_at = %v, want unchanged %v", after.LastHeartbeatAt.Time.UTC(), before.LastHeartbeatAt.Time.UTC())
	}
}

func assertUnchangedCompletion(t *testing.T, after, before *terminalJobState) {
	t.Helper()

	if !after.CompletedAt.Valid || !before.CompletedAt.Valid {
		t.Fatalf("completed_at validity = %v/%v, want both set", after.CompletedAt.Valid, before.CompletedAt.Valid)
	}
	if !after.CompletedAt.Time.Equal(before.CompletedAt.Time) {
		t.Fatalf("completed_at = %v, want unchanged %v", after.CompletedAt.Time.UTC(), before.CompletedAt.Time.UTC())
	}
}

func assertRetryCountersUnchanged(t *testing.T, state, want *terminalJobState) {
	t.Helper()

	if state.Attempts != want.Attempts {
		t.Errorf("attempts = %d, want %d (terminal commands must not inflate retry counters)", state.Attempts, want.Attempts)
	}
	if state.DispatchAttempts != want.DispatchAttempts {
		t.Errorf("dispatch_attempts = %d, want %d", state.DispatchAttempts, want.DispatchAttempts)
	}
}

// assertNoOutboxEffect asserts the fixture produced no outbox event of any shape,
// not merely none of the two known terminal keys.
func assertNoOutboxEffect(ctx context.Context, t *testing.T, pg *postgres.Postgres, fixture claimedFixture) {
	t.Helper()

	if count := countJobScopedOutboxEvents(ctx, t, pg, fixture.JobID, fixture.WorkflowID); count != 0 {
		t.Fatalf("outbox events naming job %q or workflow %q = %d, want 0 while the command is rejected", fixture.JobID, fixture.WorkflowID, count)
	}
}

func assertSameLedgerRow(t *testing.T, after, before *jobCommandRow) {
	t.Helper()

	if after.RequestHash != before.RequestHash {
		t.Fatalf("command request hash = %q, want unchanged %q", after.RequestHash, before.RequestHash)
	}
	if !after.CompletedAt.Valid || !before.CompletedAt.Valid || !after.CompletedAt.Time.Equal(before.CompletedAt.Time) {
		t.Fatalf("command completed_at = %v, want unchanged %v", after.CompletedAt.Time, before.CompletedAt.Time)
	}
}

func decodeAnalyticsEvent(t *testing.T, payload []byte) (analyticsmodel.AnalyticEvent, analyticsmodel.EventTypeJobsData) {
	t.Helper()

	var event analyticsmodel.AnalyticEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatalf("decode analytics outbox payload: %v", err)
	}
	var data analyticsmodel.EventTypeJobsData
	if err := json.Unmarshal(event.Data, &data); err != nil {
		t.Fatalf("decode analytics outbox data: %v", err)
	}
	return event, data
}

func decodeWorkflowEvent(t *testing.T, payload []byte) workflowsmodel.WorkflowEvent {
	t.Helper()

	var event workflowsmodel.WorkflowEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatalf("decode workflow outbox payload: %v", err)
	}
	return event
}

// staleLeaseToken keeps the worker prefix and swaps only the random half, so the
// forged token is well formed, owned by the same worker, and distinct.
func staleLeaseToken(leaseToken string) string {
	worker, _, found := strings.Cut(leaseToken, ":")
	if !found {
		return staleLeaseTokenSuffix
	}
	return worker + ":" + staleLeaseTokenSuffix
}

// TestIntegrationRenewJobLeaseRebasesClaimedGeneration proves a lease renewal
// can rebase the claim's recorded generation (used when a manual run executes
// a newer definition), and that a zero generation keeps the recorded value.
func TestIntegrationRenewJobLeaseRebasesClaimedGeneration(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)
	fixture := seedClaimedJob(ctx, t, pg, repo)

	if _, err := pg.Exec(ctx, `UPDATE workflows SET generation = 2 WHERE id = $1`, fixture.WorkflowID); err != nil {
		t.Fatalf("bump workflow generation: %v", err)
	}
	if _, err := repo.RenewJobLease(ctx, fixture.JobID, fixture.LeaseToken, time.Minute, 2); err != nil {
		t.Fatalf("RenewJobLease(rebase): %v", err)
	}
	claimedGeneration := func() int64 {
		t.Helper()
		var generation int64
		if err := pg.QueryRow(ctx, `SELECT claimed_workflow_generation FROM jobs WHERE id = $1`, fixture.JobID).Scan(&generation); err != nil {
			t.Fatalf("read claimed generation: %v", err)
		}
		return generation
	}
	if got := claimedGeneration(); got != 2 {
		t.Fatalf("claimed generation = %d, want rebased 2", got)
	}
	if _, err := repo.RenewJobLease(ctx, fixture.JobID, fixture.LeaseToken, time.Minute, 0); err != nil {
		t.Fatalf("RenewJobLease(keep): %v", err)
	}
	if got := claimedGeneration(); got != 2 {
		t.Fatalf("claimed generation after zero rebase = %d, want kept 2", got)
	}
}

//nolint:gocyclo // One durable failure transition verifies job, lease, runtime, ledger and both outbox effects together.
func TestIntegrationFailJobPersistsTerminalFailureStateAndEffects(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	fixture := seedClaimedJob(ctx, t, pg, repo)
	nodeID, occupied := occupySpareSlots(ctx, t, pg, fixture.JobID)
	commandID := "fail-" + fixtureTag()

	if err := failJobTerminal(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID); err != nil {
		t.Fatalf("FailJob: %v", err)
	}

	state := readTerminalJobState(ctx, t, pg, fixture.JobID)
	if state.Status != "FAILED" {
		t.Fatalf("job status = %q, want %q", state.Status, "FAILED")
	}
	if !state.CompletedAt.Valid {
		t.Fatal("completed_at is NULL, want a durable completion instant")
	}
	if state.CompletedAt.Time.Before(state.StartedAt.Time) {
		t.Fatalf("completed_at %v precedes started_at %v", state.CompletedAt.Time.UTC(), state.StartedAt.Time.UTC())
	}
	assertTerminalLeaseReleased(t, state)
	assertNullString(t, "terminal_reason_code", state.TerminalReasonCode, terminalreason.NonZeroExit.String())
	assertNullString(t, failureKindColumn, state.FailureKind, jobsmodel.FailureKindUser.ToString())
	assertNullString(t, "last_error_code", state.LastErrorCode, terminalFailureErrorCode)
	assertNullString(t, "last_error_message", state.LastErrorMessage, terminalFailureMessage)
	assertRetryCountersUnchanged(t, state, &terminalJobState{Attempts: 1, DispatchAttempts: 1})

	// Exactly one occupied slot is released; the spare slots survive so a
	// duplicate decrement would be visible.
	if got := readRuntimeRunningJobs(ctx, t, pg, nodeID); got != occupied-1 {
		t.Fatalf("runtime running_jobs = %d, want %d after releasing exactly one slot", got, occupied-1)
	}

	analyticsEvent := readJobOutboxEvent(ctx, t, pg, idempotency.JobCompletedAnalyticsEventKey(fixture.JobID))
	if analyticsEvent.Topic != "analytics" || analyticsEvent.KafkaKey != fixture.WorkflowID {
		t.Fatalf("analytics outbox topic/key = %q/%q, want %q/%q", analyticsEvent.Topic, analyticsEvent.KafkaKey, "analytics", fixture.WorkflowID)
	}
	decodedAnalytics, duration := decodeAnalyticsEvent(t, analyticsEvent.Payload)
	if decodedAnalytics.EventKey != idempotency.JobCompletedAnalyticsEventKey(fixture.JobID) {
		t.Fatalf("analytics event key = %q, want the job-scoped deterministic key", decodedAnalytics.EventKey)
	}
	if decodedAnalytics.EventType != analyticsmodel.EventTypeJobs {
		t.Fatalf("analytics event type = %q, want %q", decodedAnalytics.EventType, analyticsmodel.EventTypeJobs)
	}
	if decodedAnalytics.UserID != fixture.UserID || decodedAnalytics.WorkflowID != fixture.WorkflowID {
		t.Fatalf("analytics user/workflow = %q/%q, want %q/%q", decodedAnalytics.UserID, decodedAnalytics.WorkflowID, fixture.UserID, fixture.WorkflowID)
	}
	wantMs := state.CompletedAt.Time.Sub(state.StartedAt.Time).Milliseconds()
	if wantMs < 0 {
		wantMs = 0
	}
	if uint64(wantMs) != duration.JobExecutionDurationMs {
		t.Fatalf("analytics job_execution_duration_ms = %d, want %d derived from the durable row", duration.JobExecutionDurationMs, wantMs)
	}
	if duration.TerminalDurationMs != duration.JobExecutionDurationMs || duration.TerminalLogsCount != duration.LogsCount {
		t.Fatalf("analytics terminal fields = %dms/%d logs, want the final attempt's %dms/%d", duration.TerminalDurationMs, duration.TerminalLogsCount, duration.JobExecutionDurationMs, duration.LogsCount)
	}

	workflowEvent := readJobOutboxEvent(ctx, t, pg, idempotency.JobWorkflowEventKey(fixture.JobID, workflowsmodel.ActionJobFailed.ToString()))
	if workflowEvent.Topic != "workflows" || workflowEvent.KafkaKey != fixture.WorkflowID {
		t.Fatalf("workflow outbox topic/key = %q/%q, want %q/%q", workflowEvent.Topic, workflowEvent.KafkaKey, "workflows", fixture.WorkflowID)
	}
	decodedWorkflow := decodeWorkflowEvent(t, workflowEvent.Payload)
	if decodedWorkflow.Action != workflowsmodel.ActionJobFailed {
		t.Fatalf("workflow event action = %q, want %q", decodedWorkflow.Action, workflowsmodel.ActionJobFailed)
	}
	if decodedWorkflow.EventKey != idempotency.JobWorkflowEventKey(fixture.JobID, workflowsmodel.ActionJobFailed.ToString()) {
		t.Fatalf("workflow event key = %q, want the job/action deterministic key", decodedWorkflow.EventKey)
	}
	if decodedWorkflow.ID != fixture.WorkflowID || decodedWorkflow.UserID != fixture.UserID || decodedWorkflow.JobID != fixture.JobID {
		t.Fatalf("workflow event ownership = %q/%q/%q, want %q/%q/%q", decodedWorkflow.ID, decodedWorkflow.UserID, decodedWorkflow.JobID, fixture.WorkflowID, fixture.UserID, fixture.JobID)
	}
	assertNullString(t, "workflow event failure_kind", sql.NullString{String: decodedWorkflow.FailureKind, Valid: true}, jobsmodel.FailureKindUser.ToString())
	assertNullString(t, "workflow event error_code", sql.NullString{String: decodedWorkflow.ErrorCode, Valid: true}, terminalFailureErrorCode)
	assertNullString(t, "workflow event error_message", sql.NullString{String: decodedWorkflow.ErrorMessage, Valid: true}, terminalFailureMessage)
	// The failure event carries the claim generation so the workflow worker
	// can fence lifecycle effects against a superseded definition.
	if decodedWorkflow.Generation != state.ClaimedGeneration.Int64 || decodedWorkflow.Generation <= 0 {
		t.Fatalf("workflow event generation = %d, want the claimed generation %d", decodedWorkflow.Generation, state.ClaimedGeneration.Int64)
	}

	// Both counters must land on the command's own key count, so a replay that
	// emitted an extra terminal notification of another shape fails too.
	assertOutboxEffectCount(ctx, t, pg, fixture, commandidempotency.OperationJobFail)

	command, ok := readJobCommand(ctx, t, pg, fixture.JobID, commandidempotency.OperationJobFail, commandID)
	if !ok {
		t.Fatalf("command ledger has no row for the completed fail command %q", commandID)
	}
	if command.Status != "COMPLETED" {
		t.Fatalf("command status = %q, want %q", command.Status, "COMPLETED")
	}
	assertNullString(t, "command resource_id", command.ResourceID, fixture.JobID)
	if !command.ExpiresAt.Valid || !command.CompletedAt.Valid {
		t.Fatalf("command completed_at/expires_at = %v/%v, want both set", command.CompletedAt.Valid, command.ExpiresAt.Valid)
	}
}

// TestIntegrationFailJobOnTerminatedWorkflowSettlesByFailureKind proves
// termination committed after the claim wins over settlement only for system
// failures: unexecuted work settles CANCELED/WORKFLOW_TERMINATED (mirroring
// ReleaseJobForRetry), while an executed user failure keeps its FAILED
// record, diagnostics and failure event, symmetric with CompleteJob
// preserving a racing success.
func TestIntegrationFailJobOnTerminatedWorkflowSettlesByFailureKind(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, tc := range []struct {
		name         string
		fail         func(context.Context, *Repository, string, string, string) error
		wantStatus   string
		wantReason   string
		wantKindKept bool
	}{
		{
			name:       "system failure converts to cancellation",
			fail:       failJobSystemTerminal,
			wantStatus: "CANCELED",
			wantReason: terminalreason.WorkflowTerminated.String(),
		},
		{
			name:         "user failure keeps its diagnostics",
			fail:         failJobTerminal,
			wantStatus:   "FAILED",
			wantReason:   terminalreason.NonZeroExit.String(),
			wantKindKept: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			if _, err := pg.Exec(ctx, `UPDATE workflows SET terminated_at = now() AT TIME ZONE 'utc' WHERE id = $1`, fixture.WorkflowID); err != nil {
				t.Fatalf("terminate workflow row: %v", err)
			}

			if err := tc.fail(ctx, repo, fixture.JobID, fixture.LeaseToken, "fail-terminated-"+fixtureTag()); err != nil {
				t.Fatalf("FailJob on terminated workflow: %v", err)
			}

			state := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if state.Status != tc.wantStatus {
				t.Fatalf("job status = %q, want %q", state.Status, tc.wantStatus)
			}
			assertTerminalLeaseReleased(t, state)
			assertNullString(t, "terminal_reason_code", state.TerminalReasonCode, tc.wantReason)
			if tc.wantKindKept {
				assertNullString(t, "failure_kind", state.FailureKind, jobsmodel.FailureKindUser.ToString())
				assertNullString(t, "last_error_code", state.LastErrorCode, terminalFailureErrorCode)
				return
			}
			if state.FailureKind.Valid {
				t.Fatalf("failure_kind = %q, want NULL on cancellation", state.FailureKind.String)
			}
			if state.LastErrorCode.Valid || state.LastErrorMessage.Valid {
				t.Fatalf("last error = (%q, %q), want NULL on cancellation", state.LastErrorCode.String, state.LastErrorMessage.String)
			}
			assertRetryCountersUnchanged(t, state, &terminalJobState{Attempts: 1, DispatchAttempts: 1})

			// Terminal analytics still settle exactly once for the canceled attempt.
			analyticsEvent := readJobOutboxEvent(ctx, t, pg, idempotency.JobCompletedAnalyticsEventKey(fixture.JobID))
			if analyticsEvent.Topic != "analytics" || analyticsEvent.KafkaKey != fixture.WorkflowID {
				t.Fatalf("analytics outbox topic/key = %q/%q, want %q/%q", analyticsEvent.Topic, analyticsEvent.KafkaKey, "analytics", fixture.WorkflowID)
			}
		})
	}
}

// TestIntegrationFailJobTerminatedFaultsRollbackAndPermitSameCommandRetry
// proves every failure inside the terminated conversion (settlement,
// command completion, commit) rolls the whole FailJob transaction back, so
// the same command can retry and land CANCELED exactly once.
func TestIntegrationFailJobTerminatedFaultsRollbackAndPermitSameCommandRetry(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, fault := range []struct {
		name, table, event string
		deferred           bool
	}{
		{name: "settlement", table: "jobs", event: "UPDATE"},
		{name: "completion", table: "command_idempotency_keys", event: "UPDATE"},
		{name: "commit", table: "jobs", event: "UPDATE", deferred: true},
	} {
		t.Run(fault.name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			if _, err := pg.Exec(ctx, `UPDATE workflows SET terminated_at = now() AT TIME ZONE 'utc' WHERE id = $1`, fixture.WorkflowID); err != nil {
				t.Fatalf("terminate workflow row: %v", err)
			}
			before := readTerminalJobState(ctx, t, pg, fixture.JobID)
			commandID := "fail-terminated-fault-" + fixtureTag()
			fields := map[string]string{"id": fixture.JobID}
			if fault.table == "command_idempotency_keys" {
				fields = map[string]string{"scope": commandidempotency.JobScope(fixture.JobID), "operation": commandidempotency.OperationJobFail, "idempotency_key": commandID}
			}
			remove := scopedJobFaultTrigger(ctx, t, pg, fault.table, fault.event, fault.deferred, fields)
			invoke := func() error {
				return failJobSystemTerminal(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID)
			}
			if err := invoke(); status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "job contract fault") {
				t.Fatalf("fault error=%v, want Internal job contract fault", err)
			}
			if after := readTerminalJobState(ctx, t, pg, fixture.JobID); !reflect.DeepEqual(after, before) {
				t.Fatalf("fault changed job: %+v -> %+v", before, after)
			}
			if _, ok := readJobCommand(ctx, t, pg, fixture.JobID, commandidempotency.OperationJobFail, commandID); ok {
				t.Fatal("fault retained the fail command ledger row")
			}
			remove()
			if err := invoke(); err != nil {
				t.Fatalf("retry: %v", err)
			}
			final := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if final.Status != "CANCELED" {
				t.Fatalf("status=%s, want CANCELED after retry", final.Status)
			}
			assertNullString(t, "terminal reason", final.TerminalReasonCode, terminalreason.WorkflowTerminated.String())
		})
	}
}

// TestIntegrationFailJobTerminationLookupCancellationRollsBack proves a
// cancellation landing exactly on the terminated lookup aborts the whole
// FailJob transaction (reservation included) instead of settling FAILED.
func TestIntegrationFailJobTerminationLookupCancellationRollsBack(t *testing.T) {
	repo := newCommitCancellationRepository(t)
	pg := testkit.Postgres(t)
	fixture := seedClaimedJob(t.Context(), t, pg, repo)
	before := readTerminalJobState(t.Context(), t, pg, fixture.JobID)
	commandID := "fail-query-cancel-" + fixtureTag()

	ctx, target := cancelAtQueryContext(t, "SELECT", "SELECT w.terminated_at IS NOT NULL")
	err := repo.FailJob(ctx, fixture.JobID, fixture.LeaseToken,
		jobsmodel.FailureKindUser.ToString(), terminalFailureErrorCode, terminalFailureMessage,
		terminalreason.NonZeroExit.String(), commandID, 0)
	if !target.fired.Load() || ctx.Err() != context.Canceled || status.Code(err) != codes.Canceled {
		t.Fatalf("target=%t error=%v, want fired cancellation", target.fired.Load(), err)
	}
	if after := readTerminalJobState(t.Context(), t, pg, fixture.JobID); !reflect.DeepEqual(after, before) {
		t.Fatalf("canceled lookup changed job: %+v -> %+v", before, after)
	}
	if _, ok := readJobCommand(t.Context(), t, pg, fixture.JobID, commandidempotency.OperationJobFail, commandID); ok {
		t.Fatal("canceled lookup retained the fail command ledger row")
	}
}

func TestIntegrationFailJobStoresBoundedValidUTF8FailureMessage(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	tests := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "multi-byte rune straddling the byte boundary",
			message: strings.Repeat("日", maxJobErrorMessageLength) + "trailing detail",
			// The literal expectation, not the production helper: a partial rune
			// at the 4096th byte must be trimmed back to the last whole rune.
			want: strings.Repeat("日", expectedTruncatedRunes),
		},
		{
			// Sanitizing drops the leading invalid byte, leaving 4098 bytes, so the
			// truncation boundary lands inside the trailing rune: this covers the
			// sanitization and the partial-rune trim in one pass.
			name:    "invalid utf-8 bytes with a rune straddling the boundary",
			message: "\xff" + strings.Repeat("a", maxJobErrorMessageLength-1) + "日",
			want:    strings.Repeat("a", maxJobErrorMessageLength-1),
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			commandID := "fail-truncate-" + fixtureTag()

			if err := repo.FailJob(
				ctx, fixture.JobID, fixture.LeaseToken,
				jobsmodel.FailureKindUser.ToString(), terminalFailureErrorCode, testCase.message,
				terminalreason.ExecutionFailed.String(), commandID, 0,
			); err != nil {
				t.Fatalf("FailJob: %v", err)
			}

			stored := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if stored.Status != "FAILED" {
				t.Fatalf("job status = %q, want %q", stored.Status, "FAILED")
			}
			if !utf8.ValidString(stored.LastErrorMessage.String) {
				t.Fatalf("stored failure message %q is not valid UTF-8", stored.LastErrorMessage.String)
			}
			if got := len(stored.LastErrorMessage.String); got != len(testCase.want) {
				t.Fatalf("stored failure message length = %d, want %d", got, len(testCase.want))
			}
			assertNullString(t, "last_error_message", stored.LastErrorMessage, testCase.want)
			workflowEvent := decodeWorkflowEvent(t, readJobOutboxEvent(ctx, t, pg, idempotency.JobWorkflowEventKey(fixture.JobID, workflowsmodel.ActionJobFailed.ToString())).Payload)
			if workflowEvent.ErrorMessage != testCase.want {
				t.Fatalf("workflow event error message = %q, want the literal %q", workflowEvent.ErrorMessage, testCase.want)
			}

			// The truncated message, not the raw one, is what the command ledger
			// hashes, so replaying the same oversized payload is still the same
			// command rather than a conflicting one.
			if err := repo.FailJob(
				ctx, fixture.JobID, fixture.LeaseToken,
				jobsmodel.FailureKindUser.ToString(), terminalFailureErrorCode, testCase.message,
				terminalreason.ExecutionFailed.String(), commandID, 0,
			); err != nil {
				t.Fatalf("FailJob (replay of the same oversized message): %v", err)
			}
			if got := countJobScopedOutboxEvents(ctx, t, pg, fixture.JobID, fixture.WorkflowID); got != 2 {
				t.Fatalf("job scoped outbox events = %d after replay, want exactly 2", got)
			}
		})
	}
}

func TestIntegrationTerminalCommandsRejectStaleLeaseTokenWithoutAnyEffect(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, operation := range terminalCommandOperations {
		t.Run(operation.Name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			nodeID, occupied := occupySpareSlots(ctx, t, pg, fixture.JobID)
			before := readTerminalJobState(ctx, t, pg, fixture.JobID)
			commandID := "stale-" + fixtureTag()

			err := operation.Invoke(ctx, repo, fixture.JobID, staleLeaseToken(fixture.LeaseToken), commandID)
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("%s(stale token) code = %v, want %v (err: %v)", operation.Name, status.Code(err), codes.FailedPrecondition, err)
			}

			after := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if after.Status != "RUNNING" {
				t.Fatalf("job status = %q, want %q after a rejected terminal command", after.Status, "RUNNING")
			}
			if after.CompletedAt.Valid {
				t.Fatalf("completed_at = %v, want NULL after a rejected terminal command", after.CompletedAt.Time.UTC())
			}
			assertUnchangedLeaseOwnership(t, after, before)
			for name, column := range map[string]sql.NullString{
				failureKindColumn:      after.FailureKind,
				"last_error_code":      after.LastErrorCode,
				"last_error_message":   after.LastErrorMessage,
				"terminal_reason_code": after.TerminalReasonCode,
			} {
				assertNullText(t, name, column)
			}
			assertRetryCountersUnchanged(t, after, before)
			if got := readRuntimeRunningJobs(ctx, t, pg, nodeID); got != occupied {
				t.Fatalf("runtime running_jobs = %d, want unchanged %d after a rejected terminal command", got, occupied)
			}
			assertNoOutboxEffect(ctx, t, pg, fixture)
			if _, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID); ok {
				t.Fatalf("command ledger kept a reservation for the rejected %s command %q", operation.Operation, commandID)
			}

			// The still-held lease must remain usable, proving the rejection
			// mutated neither the job nor its lease.
			if err := operation.Invoke(ctx, repo, fixture.JobID, fixture.LeaseToken, "authoritative-"+fixtureTag()); err != nil {
				t.Fatalf("%s with the authoritative lease after a stale rejection: %v", operation.Name, err)
			}
			settled := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if settled.Status != operation.WantStatus {
				t.Fatalf("job status = %q, want %q once the authoritative lease is used", settled.Status, operation.WantStatus)
			}
			assertTerminalReason(t, operation, settled)
		})
	}
}

func TestIntegrationTerminalCommandsReplaysCommandWithoutRepeatingEffects(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, operation := range terminalCommandOperations {
		t.Run(operation.Name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			nodeID, occupied := occupySpareSlots(ctx, t, pg, fixture.JobID)
			commandID := "replay-" + fixtureTag()

			if err := operation.Invoke(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID); err != nil {
				t.Fatalf("%s: %v", operation.Name, err)
			}
			accepted := readTerminalJobState(ctx, t, pg, fixture.JobID)
			commandAfterFirst, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID)
			if !ok {
				t.Fatalf("command ledger has no row for %q", commandID)
			}
			firstSlotCount := readRuntimeRunningJobs(ctx, t, pg, nodeID)
			if firstSlotCount != occupied-1 {
				t.Fatalf("runtime running_jobs = %d, want %d after the first terminal command", firstSlotCount, occupied-1)
			}
			assertOutboxEffectCount(ctx, t, pg, fixture, operation.Operation)

			if err := operation.Invoke(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID); err != nil {
				t.Fatalf("%s (idempotent replay): %v", operation.Name, err)
			}

			replayed := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if replayed.Status != accepted.Status {
				t.Fatalf("replayed job status = %q, want unchanged %q", replayed.Status, accepted.Status)
			}
			assertUnchangedCompletion(t, replayed, accepted)
			assertRetryCountersUnchanged(t, replayed, accepted)
			// The spare slots make a repeated decrement observable.
			if got := readRuntimeRunningJobs(ctx, t, pg, nodeID); got != firstSlotCount {
				t.Fatalf("runtime running_jobs = %d after replay, want unchanged %d", got, firstSlotCount)
			}
			assertOutboxEffectCount(ctx, t, pg, fixture, operation.Operation)

			commandAfterReplay, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID)
			if !ok {
				t.Fatalf("command ledger lost the row for %q", commandID)
			}
			assertSameLedgerRow(t, commandAfterReplay, commandAfterFirst)
		})
	}
}

func TestIntegrationTerminalCommandsRejectsConflictingCommandPayload(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, operation := range terminalCommandOperations {
		t.Run(operation.Name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			nodeID, occupied := occupySpareSlots(ctx, t, pg, fixture.JobID)
			commandID := "conflict-" + fixtureTag()

			if err := operation.Invoke(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID); err != nil {
				t.Fatalf("%s: %v", operation.Name, err)
			}
			accepted := readTerminalJobState(ctx, t, pg, fixture.JobID)
			assertOutboxEffectCount(ctx, t, pg, fixture, operation.Operation)
			commandAfterFirst, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID)
			if !ok {
				t.Fatalf("command ledger has no row for %q", commandID)
			}
			occupiedAfterFirst := readRuntimeRunningJobs(ctx, t, pg, nodeID)
			if occupiedAfterFirst != occupied-1 {
				t.Fatalf("runtime running_jobs = %d, want %d after the first terminal command", occupiedAfterFirst, occupied-1)
			}

			// The same command identity must never be re-bound to a different
			// payload. Every varied field is part of the reserved request hash.
			for _, conflict := range conflictingTerminalPayloads(operation.Operation) {
				t.Run(conflict.name, func(t *testing.T) {
					err := conflict.invoke(ctx, repo, fixture, commandID)
					if status.Code(err) != codes.AlreadyExists {
						t.Fatalf("%s(conflicting %s) code = %v, want %v (err: %v)", operation.Name, conflict.name, status.Code(err), codes.AlreadyExists, err)
					}

					after := readTerminalJobState(ctx, t, pg, fixture.JobID)
					assertUnchangedCompletion(t, after, accepted)
					if after.Status != accepted.Status || after.FailureKind != accepted.FailureKind ||
						after.LastErrorCode != accepted.LastErrorCode ||
						after.LastErrorMessage != accepted.LastErrorMessage ||
						after.TerminalReasonCode != accepted.TerminalReasonCode {
						t.Fatalf("conflicting %s changed the terminal row: before %+v after %+v", conflict.name, accepted, after)
					}
					if got := readRuntimeRunningJobs(ctx, t, pg, nodeID); got != occupiedAfterFirst {
						t.Fatalf("runtime running_jobs = %d, want unchanged %d", got, occupiedAfterFirst)
					}
					assertOutboxEffectCount(ctx, t, pg, fixture, operation.Operation)
					commandAfterConflict, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID)
					if !ok {
						t.Fatalf("command ledger lost the row for %q", commandID)
					}
					assertSameLedgerRow(t, commandAfterConflict, commandAfterFirst)
				})
			}
		})
	}
}

// invokeTerminalCommand adapts a job-id command to the fixture form the table
// driven scenarios use.
func invokeTerminalCommand(
	command func(ctx context.Context, repo *Repository, jobID, leaseToken, commandID string) error,
) func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error {
	return func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error {
		return command(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID)
	}
}

// conflictingTerminalPayload is one already-accepted terminal command replayed
// with exactly one hashed field changed.
type conflictingTerminalPayload struct {
	name   string
	invoke func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error
}

// conflictingTerminalPayloads enumerates the payload fields each terminal
// command reserves. Cancellation hashes terminal_reason_code beyond the lease
// token and job identity; failure also hashes the failure metadata. Completion
// reserves only the lease token, so that token is its one conflicting field.
func conflictingTerminalPayloads(operation string) []conflictingTerminalPayload {
	cancel := func(reason string) func(context.Context, *Repository, claimedFixture, string) error {
		return func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error {
			return repo.CancelClaimedJob(ctx, fixture.JobID, fixture.LeaseToken, reason, commandID)
		}
	}
	fail := func(kind, errorCode, message, reason string) func(context.Context, *Repository, claimedFixture, string) error {
		return func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error {
			return repo.FailJob(ctx, fixture.JobID, fixture.LeaseToken, kind, errorCode, message, reason, commandID, 0)
		}
	}
	if operation == commandidempotency.OperationJobCancelClaimed {
		return []conflictingTerminalPayload{
			{name: "different terminal reason code", invoke: cancel(terminalreason.WorkflowUpdated.String())},
			{name: "empty terminal reason code", invoke: cancel("")},
		}
	}
	if operation == commandidempotency.OperationJobComplete {
		// The lease token is the only field completion reserves, so the conflict
		// must come from it. Re-binding an accepted command identity to a token
		// no worker held has to be refused by the ledger's request-hash check,
		// which the job is already terminal would otherwise mask.
		return []conflictingTerminalPayload{{
			name: "different lease token",
			invoke: func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error {
				return repo.CompleteJob(ctx, fixture.JobID, staleLeaseToken(fixture.LeaseToken), commandID, 0)
			},
		}}
	}

	user := jobsmodel.FailureKindUser.ToString()
	return []conflictingTerminalPayload{
		{name: "different error message", invoke: fail(user, terminalFailureErrorCode, "container exited with code 2", terminalreason.NonZeroExit.String())},
		{name: "different error code", invoke: fail(user, "DeadlineExceeded", terminalFailureMessage, terminalreason.NonZeroExit.String())},
		{name: "different failure kind", invoke: fail(jobsmodel.FailureKindSystem.ToString(), terminalFailureErrorCode, terminalFailureMessage, terminalreason.NonZeroExit.String())},
		{name: "different terminal reason code", invoke: fail(user, terminalFailureErrorCode, terminalFailureMessage, terminalreason.ExecutionFailed.String())},
	}
}

// terminalOutboxEventKeys returns the deterministic outbox event keys a terminal
// command owns. Completion and failure each publish an analytics plus a workflow
// event, the workflow event under its own action; claimed-job cancellation
// publishes only the analytics event, so the job counts as a terminal job
// without notifying the workflow of a completion or failure.
func terminalOutboxEventKeys(operation, jobID string) []string {
	var action workflowsmodel.Action
	switch operation {
	case commandidempotency.OperationJobComplete:
		action = workflowsmodel.ActionJobCompleted
	case commandidempotency.OperationJobFail:
		action = workflowsmodel.ActionJobFailed
	case commandidempotency.OperationJobCancelClaimed:
		return []string{idempotency.JobCompletedAnalyticsEventKey(jobID)}
	default:
		return nil
	}
	return []string{
		idempotency.JobCompletedAnalyticsEventKey(jobID),
		idempotency.JobWorkflowEventKey(jobID, action.ToString()),
	}
}

// terminalOutboxEventCount is the durable outbox footprint each terminal command
// owns: one deterministic key per published event, so the payload-scoped count
// and the deterministic count must always agree.
func terminalOutboxEventCount(operation string) int {
	// The job identity is irrelevant to how many keys a command owns.
	return len(terminalOutboxEventKeys(operation, ""))
}

func TestIntegrationTerminalCommandsRollbackReservationWhenOwnershipFails(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, operation := range terminalCommandOperations {
		t.Run(operation.Name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			commandID := "rollback-" + fixtureTag()

			err := operation.Invoke(ctx, repo, fixture.JobID, staleLeaseToken(fixture.LeaseToken), commandID)
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("%s(stale token) code = %v, want %v (err: %v)", operation.Name, status.Code(err), codes.FailedPrecondition, err)
			}
			if _, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID); ok {
				t.Fatalf("command ledger kept a %s reservation after the owning transaction rolled back", operation.Operation)
			}
			if got := readTerminalJobState(ctx, t, pg, fixture.JobID).Status; got != "RUNNING" {
				t.Fatalf("job status = %q, want %q", got, "RUNNING")
			}

			// Reusing the very same command identity afterwards must be accepted.
			// A leaked PROCESSING reservation would surface here as codes.Aborted
			// instead, which is what makes this the strongest available proof.
			if err := operation.Invoke(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID); err != nil {
				t.Fatalf("%s after a rolled-back reservation: %v", operation.Name, err)
			}
			command, ok := readJobCommand(ctx, t, pg, fixture.JobID, operation.Operation, commandID)
			if !ok {
				t.Fatalf("command ledger has no row for the accepted %s command %q", operation.Name, commandID)
			}
			if command.Status != "COMPLETED" {
				t.Fatalf("command status = %q, want %q", command.Status, "COMPLETED")
			}
			assertNullString(t, "command resource_id", command.ResourceID, fixture.JobID)
		})
	}
}

func TestIntegrationTerminalCommandsCannotMutateTerminalJobUnderFreshCommand(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	// Both terminal commands are tried against a job the other one finished:
	// terminal state is final regardless of which command arrives next.
	scenarios := []struct {
		name            string
		first           func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error
		firstOperation  string
		second          func(ctx context.Context, repo *Repository, fixture claimedFixture, commandID string) error
		secondOperation string
		wantStatus      string
		wantReason      string
	}{
		{
			name:            "failure is not cancellable",
			first:           invokeTerminalCommand(failJobTerminal),
			firstOperation:  commandidempotency.OperationJobFail,
			second:          invokeTerminalCommand(cancelClaimedTerminal),
			secondOperation: commandidempotency.OperationJobCancelClaimed,
			wantStatus:      "FAILED",
			wantReason:      terminalreason.NonZeroExit.String(),
		},
		{
			name:            "cancellation is not failable",
			first:           invokeTerminalCommand(cancelClaimedTerminal),
			firstOperation:  commandidempotency.OperationJobCancelClaimed,
			second:          invokeTerminalCommand(failJobTerminal),
			secondOperation: commandidempotency.OperationJobFail,
			wantStatus:      "CANCELED",
			wantReason:      terminalreason.WorkflowTerminated.String(),
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := seedClaimedJob(ctx, t, pg, repo)
			nodeID, occupied := occupySpareSlots(ctx, t, pg, fixture.JobID)
			if err := scenario.first(ctx, repo, fixture, "first-"+fixtureTag()); err != nil {
				t.Fatalf("first terminal command: %v", err)
			}
			settled := readTerminalJobState(ctx, t, pg, fixture.JobID)
			assertOutboxEffectCount(ctx, t, pg, fixture, scenario.firstOperation)

			// A different fresh command must not rewrite the terminal row.
			rejected := "rejected-" + fixtureTag()
			err := scenario.second(ctx, repo, fixture, rejected)
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("second terminal command code = %v, want %v (err: %v)", status.Code(err), codes.FailedPrecondition, err)
			}
			if _, ok := readJobCommand(ctx, t, pg, fixture.JobID, scenario.secondOperation, rejected); ok {
				t.Fatalf("command ledger kept a reservation for the rejected %s command %q", scenario.secondOperation, rejected)
			}

			after := readTerminalJobState(ctx, t, pg, fixture.JobID)
			if after.Status != scenario.wantStatus {
				t.Fatalf("job status = %q, want %q after a rejected terminal command", after.Status, scenario.wantStatus)
			}
			assertUnchangedCompletion(t, after, settled)
			assertNullString(t, "terminal_reason_code", after.TerminalReasonCode, scenario.wantReason)
			assertTerminalLeaseReleased(t, after)
			if after.FailureKind != settled.FailureKind || after.LastErrorCode != settled.LastErrorCode ||
				after.LastErrorMessage != settled.LastErrorMessage {
				t.Fatalf("rejected terminal command rewrote the failure metadata: before %+v after %+v", settled, after)
			}
			if got := readRuntimeRunningJobs(ctx, t, pg, nodeID); got != occupied-1 {
				t.Fatalf("runtime running_jobs = %d, want %d after exactly one terminal transition", got, occupied-1)
			}
			assertOutboxEffectCount(ctx, t, pg, fixture, scenario.firstOperation)
		})
	}
}

func TestIntegrationCancelClaimedJobPersistsTerminalCancellation(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	fixture := seedClaimedJob(ctx, t, pg, repo)
	nodeID, occupied := occupySpareSlots(ctx, t, pg, fixture.JobID)
	commandID := "cancel-" + fixtureTag()

	if err := cancelClaimedTerminal(ctx, repo, fixture.JobID, fixture.LeaseToken, commandID); err != nil {
		t.Fatalf("CancelClaimedJob: %v", err)
	}

	state := readTerminalJobState(ctx, t, pg, fixture.JobID)
	if state.Status != "CANCELED" {
		t.Fatalf("job status = %q, want %q", state.Status, "CANCELED")
	}
	if !state.CompletedAt.Valid {
		t.Fatal("completed_at is NULL, want a durable completion instant")
	}
	if state.CompletedAt.Time.Before(state.StartedAt.Time) {
		t.Fatalf("completed_at %v precedes started_at %v", state.CompletedAt.Time.UTC(), state.StartedAt.Time.UTC())
	}
	assertTerminalLeaseReleased(t, state)
	assertNullString(t, "terminal_reason_code", state.TerminalReasonCode, terminalreason.WorkflowTerminated.String())
	for name, column := range map[string]sql.NullString{
		failureKindColumn:    state.FailureKind,
		"last_error_code":    state.LastErrorCode,
		"last_error_message": state.LastErrorMessage,
	} {
		assertNullText(t, name, column)
	}
	assertRetryCountersUnchanged(t, state, &terminalJobState{Attempts: 1, DispatchAttempts: 1})

	if got := readRuntimeRunningJobs(ctx, t, pg, nodeID); got != occupied-1 {
		t.Fatalf("runtime running_jobs = %d, want %d after releasing exactly one slot", got, occupied-1)
	}

	// Claimed-job cancellation publishes exactly the terminal analytics event
	// (no workflow event): the canceled-after-start job counts as a terminal
	// job with its attempt duration, without signaling completion or failure.
	assertOutboxEffectCount(ctx, t, pg, fixture, commandidempotency.OperationJobCancelClaimed)
	analyticsEvent := readJobOutboxEvent(ctx, t, pg, idempotency.JobCompletedAnalyticsEventKey(fixture.JobID))
	_, cancelDuration := decodeAnalyticsEvent(t, analyticsEvent.Payload)
	if cancelDuration.LogsOnly {
		t.Fatalf("canceled analytics event = %+v, want a terminal (not logs-only) event", cancelDuration)
	}
	wantMs := state.CompletedAt.Time.Sub(state.StartedAt.Time).Milliseconds()
	if wantMs < 0 {
		wantMs = 0
	}
	if uint64(wantMs) != cancelDuration.JobExecutionDurationMs {
		t.Fatalf("canceled analytics duration = %dms, want %dms derived from the durable row", cancelDuration.JobExecutionDurationMs, wantMs)
	}
	if cancelDuration.TerminalDurationMs != cancelDuration.JobExecutionDurationMs || cancelDuration.TerminalLogsCount != cancelDuration.LogsCount {
		t.Fatalf("canceled analytics terminal fields = %dms/%d logs, want the final attempt's %dms/%d",
			cancelDuration.TerminalDurationMs, cancelDuration.TerminalLogsCount, cancelDuration.JobExecutionDurationMs, cancelDuration.LogsCount)
	}

	command, ok := readJobCommand(ctx, t, pg, fixture.JobID, commandidempotency.OperationJobCancelClaimed, commandID)
	if !ok {
		t.Fatalf("command ledger has no row for the completed cancel command %q", commandID)
	}
	if command.Status != "COMPLETED" {
		t.Fatalf("command status = %q, want %q", command.Status, "COMPLETED")
	}
	assertNullString(t, "command resource_id", command.ResourceID, fixture.JobID)
}

func TestIntegrationTerminalCommandsRejectMalformedJobIdentity(t *testing.T) {
	ctx := context.Background()
	pg := testkit.Postgres(t)
	repo := newTestRepository(t)

	for _, operation := range terminalCommandOperations {
		t.Run(operation.Name, func(t *testing.T) {
			for _, jobID := range []string{"not-a-uuid", ""} {
				commandID := "malformed-" + fixtureTag()
				err := operation.Invoke(ctx, repo, jobID, "worker:token", commandID)
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("%s(%q) code = %v, want %v (err: %v)", operation.Name, jobID, status.Code(err), codes.InvalidArgument, err)
				}
				if count := countCommandRowsByKey(ctx, t, pg, operation.Operation, commandID); count != 0 {
					t.Fatalf("command ledger holds %d %s rows for the malformed job id %q", count, operation.Operation, jobID)
				}
			}
		})
	}
}

func TestIntegrationCancelPreviouslyStartedJobCountsAsTerminal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       string
		releasedLogs uint64
		wantCredit   bool
	}{
		{"pending with logs", "PENDING", 7, true},
		{"queued with logs", "QUEUED", 7, true},
		{"pending without logs", "PENDING", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			ctx := context.Background()
			pg := testkit.Postgres(t)
			repo := newTestRepository(t)
			fixture := seedClaimedJob(ctx, t, pg, repo)
			// Backdate the claim so the released attempt settles a nonzero
			// duration deterministically instead of depending on wall time.
			_, err := pg.Exec(ctx, `UPDATE jobs SET started_at = started_at - interval '5 seconds' WHERE id = $1`, fixture.JobID)
			require.NoError(t, err)

			next := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
			require.NoError(t, repo.ReleaseJobForRetry(ctx, fixture.JobID, fixture.LeaseToken, next, "Unavailable", "retry", uuid.NewString(), tc.releasedLogs))
			if status == "QUEUED" {
				// The scheduler dispatching the released job is the only writer
				// of QUEUED; mirror its persisted effect (attempts preserved).
				_, err = pg.Exec(ctx, `UPDATE jobs SET status = 'QUEUED' WHERE id = $1`, fixture.JobID)
				require.NoError(t, err)
			}

			// The released attempt already settled its logs and duration.
			attemptKey := idempotency.JobAttemptLogsEventKey(fixture.JobID, 1)
			_, attempt := decodeAnalyticsEvent(t, readJobOutboxEvent(ctx, t, pg, attemptKey).Payload)
			require.True(t, attempt.LogsOnly)
			require.Equal(t, tc.releasedLogs, attempt.LogsCount)
			require.Positive(t, attempt.JobExecutionDurationMs)
			// The release persists the attempt window for a later
			// between-attempts terminal settlement.
			var persistedDuration uint64
			require.NoError(t, pg.QueryRow(ctx, `SELECT last_attempt_duration_ms FROM jobs WHERE id = $1`, fixture.JobID).Scan(&persistedDuration))
			require.Equal(t, attempt.JobExecutionDurationMs, persistedDuration)

			_, err = repo.CancelJob(ctx, fixture.JobID, uuid.NewString(), "OPERATOR_REQUEST", 0)
			require.NoError(t, err)

			// The job started once, so cancellation counts it terminal without
			// settling its duration a second time.
			terminalKey := idempotency.JobCompletedAnalyticsEventKey(fixture.JobID)
			_, terminal := decodeAnalyticsEvent(t, readJobOutboxEvent(ctx, t, pg, terminalKey).Payload)
			require.False(t, terminal.LogsOnly)
			require.Zero(t, terminal.LogsCount)
			require.Zero(t, terminal.JobExecutionDurationMs)
			require.Equal(t, tc.wantCredit, terminal.CountLoggedJob, "cancellation credits the job as logged exactly when its final released attempt captured logs")
			require.Equal(t, attempt.JobExecutionDurationMs, terminal.TerminalDurationMs, "terminal duration carries the final released attempt exactly once")
			require.Equal(t, tc.releasedLogs, terminal.TerminalLogsCount, "terminal logs carry the final released attempt exactly once")
		})
	}
}

// assertOutboxEffectCount asserts both the deterministic terminal keys and the
// job-scoped payload total, so an extra event of an unexpected shape fails too.
// The wanted count comes from the command rather than from the caller, so the two
// counters can never be asserted against different numbers. Neither counter can
// see a second insert attempt under an already-persisted key, which the
// UNIQUE (topic, event_key) constraint suppresses: what a replay proves is that
// the persisted outbox footprint is unchanged.
func assertOutboxEffectCount(ctx context.Context, t *testing.T, pg *postgres.Postgres, fixture claimedFixture, operation string) {
	t.Helper()

	want := terminalOutboxEventCount(operation)
	if got := countTerminalOutboxEvents(ctx, t, pg, fixture.JobID, operation); got != want {
		t.Fatalf("deterministic terminal outbox events for job %q = %d, want %d", fixture.JobID, got, want)
	}
	if got := countJobScopedOutboxEvents(ctx, t, pg, fixture.JobID, fixture.WorkflowID); got != want {
		t.Fatalf("job scoped outbox events for job %q = %d, want %d", fixture.JobID, got, want)
	}
}

func TestIntegrationCapturedLogsFollowAttemptAuthority(t *testing.T) {
	for _, outcome := range []string{"complete", "fail", "retry", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			repo := isolatedContainerIntentRepository(t)
			req := seedIntentFailureFixture(t, repo)
			key := idempotency.JobCompletedAnalyticsEventKey(req.JobID)
			command := uuid.NewString()
			next := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
			const lines = 100_000
			var submit func(uint64) error
			switch outcome {
			case "complete":
				submit = func(n uint64) error { return repo.CompleteJob(ctx, req.JobID, req.LeaseToken, command, n) }
			case "fail":
				submit = func(n uint64) error {
					return repo.FailJob(ctx, req.JobID, req.LeaseToken, "USER", "Aborted", "exit", "NON_ZERO_EXIT", command, n)
				}
			case "retry":
				key = idempotency.JobAttemptLogsEventKey(req.JobID, req.Attempt)
				submit = func(n uint64) error {
					return repo.ReleaseJobForRetry(ctx, req.JobID, req.LeaseToken, next, "Unavailable", "retry", command, n)
				}
			case "cancel":
				key = idempotency.JobAttemptLogsEventKey(req.JobID, req.Attempt)
				submit = canceledLogReceipt(t, repo, req, command)
			}
			assertLogOutboxRollback(t, repo, req.JobID, key, func() error { return submit(lines) })
			for range 2 {
				if err := submit(lines); err != nil {
					t.Fatal(err)
				}
			}
			if outcome != "cancel" && submit(lines+1) == nil {
				t.Fatal("accepted a changed count under the same command")
			}
			row := readJobOutboxEvent(ctx, t, repo.pg, key)
			event, data := decodeAnalyticsEvent(t, row.Payload)
			if event.EventKey != key || data.LogsCount != lines || data.LogsOnly != (outcome == "retry" || outcome == "cancel") {
				t.Fatalf("unexpected analytics event %s", row.Payload)
			}
			assertTerminalFieldsCarryAttempt(t, outcome, data, row.Payload)
		})
	}
}

func assertTerminalFieldsCarryAttempt(t *testing.T, outcome string, data analyticsmodel.EventTypeJobsData, payload []byte) {
	t.Helper()

	if (outcome == "complete" || outcome == "fail") &&
		(data.TerminalDurationMs != data.JobExecutionDurationMs || data.TerminalLogsCount != data.LogsCount) {
		t.Fatalf("terminal analytics event %s does not carry the final attempt terminally", payload)
	}
}

func canceledLogReceipt(t *testing.T, repo *Repository, req *jobsmodel.ContainerIntentCommand, command string) func(uint64) error {
	t.Helper()
	ctx := t.Context()
	identity := attachLogContainer(t, repo, req)
	if err := repo.CancelClaimedJob(ctx, req.JobID, req.LeaseToken, "WORKFLOW_TERMINATED", command); err != nil {
		t.Fatal(err)
	}
	return func(n uint64) error {
		return repo.RecordContainerCleanupReceipt(ctx, identity, n)
	}
}

func attachLogContainer(t *testing.T, repo *Repository, req *jobsmodel.ContainerIntentCommand) jobsmodel.CleanupIdentity {
	t.Helper()
	ctx := t.Context()
	grant, err := repo.UpdateContainerIntent(ctx, jobsmodel.ContainerIntentOperationReserveCreate, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ContainerID = strings.Repeat("a", 64)
	if _, err := repo.UpdateContainerIntent(ctx, jobsmodel.ContainerIntentOperationObserve, req); err != nil {
		t.Fatal(err)
	}
	if err := repo.AttachJobContainer(ctx, req.JobID, req.LeaseToken, req.ContainerID, grant.Intent.RuntimeNodeID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	return jobsmodel.CleanupIdentity{
		JobID: req.JobID, ContainerID: req.ContainerID, RuntimeInstance: req.RuntimeInstance, IntentID: req.IntentID,
	}
}

func TestIntegrationCleanupLogsWaitForSettlement(t *testing.T) {
	ctx := t.Context()
	repo := isolatedContainerIntentRepository(t)
	req := seedIntentFailureFixture(t, repo)
	identity := attachLogContainer(t, repo, req)
	key := idempotency.JobAttemptLogsEventKey(req.JobID, req.Attempt)

	invalid := identity
	invalid.JobID = "invalid"
	require.Equal(t, codes.InvalidArgument, status.Code(repo.RecordContainerCleanupReceipt(ctx, invalid, 2)))
	wrong := identity
	wrong.RuntimeInstance = "different-daemon"
	require.Error(t, repo.RecordContainerCleanupReceipt(ctx, wrong, 2))

	// Physical proof and the saved count must commit together.
	remove := scopedJobFaultTrigger(ctx, t, repo.pg, "jobs", "UPDATE", false, map[string]string{"id": req.JobID})
	require.Error(t, repo.RecordContainerCleanupReceipt(ctx, identity, 2))
	remove()
	completed, err := repo.GetContainerCleanupReceipt(ctx, identity)
	require.NoError(t, err)
	require.False(t, completed)
	// A verified absence can arrive first. Observations of the same stream
	// can then arrive in any order without replacing a larger count.
	for _, count := range []uint64{0, 2, 5, 3, 0} {
		require.NoError(t, repo.RecordContainerCleanupReceipt(ctx, identity, count))
	}

	command := uuid.NewString()
	next := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	release := func() error {
		return repo.ReleaseJobForRetry(ctx, req.JobID, req.LeaseToken, next, "Unavailable", "retry", command, 2)
	}
	pending := func() uint64 {
		var count uint64
		require.NoError(t, repo.pg.QueryRow(ctx, "SELECT pending_captured_logs FROM jobs WHERE id = $1", req.JobID).Scan(&count))
		return count
	}
	remove = scopedJobFaultTrigger(ctx, t, repo.pg, "jobs", "UPDATE", false, map[string]string{"id": req.JobID})
	require.ErrorContains(t, release(), "job contract fault")
	remove()
	remove = scopedJobFaultTrigger(ctx, t, repo.pg, "outbox_events", "INSERT", false, map[string]string{"event_key": key})
	require.ErrorContains(t, release(), "job contract fault")
	remove()
	require.Equal(t, uint64(5), pending())
	require.NoError(t, release())
	require.NoError(t, release())
	require.NoError(t, repo.RecordContainerCleanupReceipt(ctx, identity, 99), "late proof after release")
	require.Zero(t, pending(), "next attempt must start with no saved count")
	_, data := decodeAnalyticsEvent(t, readJobOutboxEvent(ctx, t, repo.pg, key).Payload)
	require.Equal(t, uint64(5), data.LogsCount)
	require.True(t, data.LogsOnly)
	require.Positive(t, data.JobExecutionDurationMs, "retry settlement carries the finished attempt duration")
}

// The same command must still succeed after a failed aggregate write. In
// particular, a committed receipt would cause the next attempt to skip counting.
func assertLogOutboxRollback(t *testing.T, repo *Repository, jobID, key string, submit func() error) {
	t.Helper()
	ctx := t.Context()
	before := readTerminalJobState(ctx, t, repo.pg, jobID)
	remove := scopedJobFaultTrigger(ctx, t, repo.pg, "outbox_events", "INSERT", false, map[string]string{"event_key": key})
	if err := submit(); status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "job contract fault") {
		t.Fatalf("expected analytics outbox failure, got %v", err)
	}
	remove()
	if after := readTerminalJobState(ctx, t, repo.pg, jobID); *after != *before {
		t.Fatalf("failed aggregate changed job state: %+v -> %+v", before, after)
	}
	var persisted bool
	if err := repo.pg.QueryRow(ctx, `
		SELECT
			EXISTS (SELECT 1 FROM outbox_events WHERE event_key = $1)
			OR EXISTS (SELECT 1 FROM container_cleanup_receipts WHERE job_id = $2)
	`, key, jobID).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if persisted {
		t.Fatal("failed aggregate left an event or cleanup receipt behind")
	}
}

func TestIntegrationCanceledLogsSurviveOutboxPruning(t *testing.T) {
	for _, path := range []string{"late count", "cancel", "cancel claimed", "terminated release"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			repo := isolatedContainerIntentRepository(t)
			req := seedIntentFailureFixture(t, repo)
			identity := attachLogContainer(t, repo, req)
			key := idempotency.JobAttemptLogsEventKey(req.JobID, req.Attempt)
			if path != "late count" {
				// Paths that settle a count before cancellation now carry the
				// logs in the terminal analytics event instead of a logs-only
				// attempt event.
				key = idempotency.JobCompletedAnalyticsEventKey(req.JobID)
			}
			report := func(count uint64) error {
				return repo.RecordContainerCleanupReceipt(ctx, identity, count)
			}
			require.NoError(t, report(0))
			if path == "cancel" || path == "cancel claimed" {
				require.NoError(t, report(7))
			}
			switch path {
			case "cancel claimed":
				require.NoError(t, repo.CancelClaimedJob(ctx, req.JobID, req.LeaseToken, "WORKFLOW_TERMINATED", uuid.NewString()))
			case "terminated release":
				_, err := repo.pg.Exec(ctx, `
					UPDATE workflows SET terminated_at = now() AT TIME ZONE 'utc'
					WHERE id = (SELECT workflow_id FROM jobs WHERE id = $1)
				`, req.JobID)
				require.NoError(t, err)
				next := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
				require.NoError(t, repo.ReleaseJobForRetry(ctx, req.JobID, req.LeaseToken, next, "Unavailable", "retry", uuid.NewString(), 7))
			default:
				_, err := repo.CancelJob(ctx, req.JobID, uuid.NewString(), "OPERATOR_REQUEST", 0)
				require.NoError(t, err)
			}
			if path == "late count" {
				remove := scopedJobFaultTrigger(ctx, t, repo.pg, "outbox_events", "INSERT", false, map[string]string{"event_key": key})
				require.ErrorContains(t, report(7), "job contract fault")
				remove()
				require.NoError(t, report(7))
			}
			require.NoError(t, report(11))
			_, data := decodeAnalyticsEvent(t, readJobOutboxEvent(ctx, t, repo.pg, key).Payload)
			require.Equal(t, uint64(7), data.LogsCount)
			require.Equal(t, path == "late count", data.LogsOnly)
			require.Equal(t, path == "late count", data.CountLoggedJob)
			if path != "late count" {
				require.Equal(t, data.JobExecutionDurationMs, data.TerminalDurationMs,
					"terminal settlement carries the final attempt duration terminally")
				require.Equal(t, data.LogsCount, data.TerminalLogsCount,
					"terminal settlement carries the final attempt logs terminally")
			}

			// Once the outbox row is pruned, its unique key no longer protects
			// against a new insert. The job must remember the committed count.
			_, err := repo.pg.Exec(ctx, "DELETE FROM outbox_events WHERE event_key = $1", key)
			require.NoError(t, err)
			require.NoError(t, report(19))
			var emitted bool
			require.NoError(t, repo.pg.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM outbox_events WHERE event_key = $1)", key).Scan(&emitted))
			require.False(t, emitted)
		})
	}
}

func TestIntegrationSupersededAutomaticFailureReplaysCancellation(t *testing.T) {
	ctx := t.Context()
	repo := newTestRepository(t)
	pg := repo.pg
	owner, workflow := seedIsolatedWorkflow(ctx, t, pg)
	seedReadyRuntimeNode(ctx, t, pg, fixtureTag())
	job, err := repo.ScheduleJob(ctx, workflow, owner, time.Now().UTC().Format(time.RFC3339Nano), "AUTOMATIC", "schedule-"+fixtureTag(), 1)
	require.NoError(t, err)
	queueJob(ctx, t, pg, job)
	claim, granted, reason, err := repo.ClaimJob(ctx, job, workflow, "worker", uuid.NewString(), "claim-"+fixtureTag(), time.Minute, 1)
	require.NoError(t, err)
	require.True(t, granted, reason)
	_, err = pg.Exec(ctx, "UPDATE workflows SET generation=2 WHERE id=$1", workflow)
	require.NoError(t, err)
	_, err = repo.RenewJobLease(ctx, job, claim.LeaseToken, time.Minute, 2)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	command := "failure-" + fixtureTag()
	require.NoError(t, failJobSystemTerminal(ctx, repo, job, claim.LeaseToken, command))
	state := readTerminalJobState(ctx, t, pg, job)
	require.Equal(t, "CANCELED", state.Status)
	require.Equal(t, terminalreason.WorkflowUpdated.String(), state.TerminalReasonCode.String)
	assertTerminalLeaseReleased(t, state)
	// Replay must not replace the recorded reason with a later termination.
	_, err = pg.Exec(ctx, "UPDATE workflows SET terminated_at=clock_timestamp() WHERE id=$1", workflow)
	require.NoError(t, err)
	require.NoError(t, failJobSystemTerminal(ctx, repo, job, claim.LeaseToken, command))
	require.Equal(t, state, readTerminalJobState(ctx, t, pg, job))
}
