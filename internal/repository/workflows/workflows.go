package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/commandidempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/crypto"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/postgres"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
)

const (
	workflowTerminalEffectCompleted = "COMPLETED"
	workflowTerminalEffectFailed    = "FAILED"

	// maxWorkflowPayloadBytes bounds the canonical payload sealed at rest.
	// Single-workflow reads (build, execution) must retrieve it over gRPC,
	// whose default receive limit is 4 MiB, with room for encoding and
	// message overhead. The bound applies to the canonical encoding, so
	// escape-heavy content is measured in the form actually returned.
	maxWorkflowPayloadBytes = 256 * 1024

	// maxListCiphertextBytes bounds the summed stored payload lengths of a
	// returned list page, keeping the decrypted response below the same
	// receive limit. Stored lengths are used because they are available
	// before decryption and conservative (Base64 inflates the plaintext).
	maxListCiphertextBytes = 3 * 1024 * 1024

	// listRowOverheadBytes is the per-workflow allowance for the remaining
	// fixed-size fields when budgeting a list page. Variable-length fields
	// are measured at their actual lengths in trimListPage.
	listRowOverheadBytes = 256

	// settleInFlightBuildOnTermination cancels a QUEUED/STARTED build when a
	// workflow is terminated, so no terminated workflow stays pollable as an
	// active build forever. Terminal build states are historical and kept,
	// and revival through UpdateWorkflow always re-queues the build.
	settleInFlightBuildOnTermination = `build_status = CASE
				WHEN build_status IN ('QUEUED'::workflow_build_status, 'STARTED'::workflow_build_status)
					THEN 'CANCELED'::workflow_build_status
				ELSE build_status
			END`

	// scheduleQuiescedAtProjection exposes the quiescence marker only
	// while the recorded generation is current; a stale marker from an
	// older generation reads as live scheduling.
	scheduleQuiescedAtProjection = `CASE
				WHEN schedule_quiesced_generation = generation THEN schedule_quiesced_at
			END AS schedule_quiesced_at`
)

// Config represents the repository constants configuration.
type Config struct {
	FetchLimit int
}

// Repository provides workflows repository.
type Repository struct {
	tp            trace.Tracer
	cfg           *Config
	pg            *postgres.Postgres
	payloadCipher *crypto.Crypto
}

// New creates a new workflows repository. payloadCipher encrypts workflow
// payloads at rest; it is required on every path that reaches the database.
func New(cfg *Config, pg *postgres.Postgres, payloadCipher *crypto.Crypto) *Repository {
	return &Repository{
		tp:            otel.Tracer(svcpkg.Info().GetName()),
		cfg:           cfg,
		pg:            pg,
		payloadCipher: payloadCipher,
	}
}

// decryptPayload decrypts a stored payload bound to its workflow ID. Every
// legitimate write stores versioned ciphertext (even an empty plaintext
// seals to a non-empty value), so anything else fails closed.
func (r *Repository) decryptPayload(payload, workflowID string) (string, error) {
	return r.payloadCipher.DecryptAtRest(payload, workflowID)
}

// collectCreatedWorkflow scans the INSERT ... RETURNING row and decrypts its
// payload before the plaintext reaches callers or the idempotency ledger.
func (r *Repository) collectCreatedWorkflow(rows pgx.Rows) (*workflowsmodel.GetWorkflowResponse, error) {
	res, err := pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[workflowsmodel.GetWorkflowResponse])
	if err != nil {
		return nil, err
	}

	res.Payload, err = r.decryptPayload(res.Payload, res.ID)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// sealPayload canonicalizes a validated payload, enforces the stored size
// bound, and seals it bound to the workflow ID.
func (r *Repository) sealPayload(payload, workflowID string) (string, error) {
	canonicalPayload := mustCanonicalPayload(payload)
	if len(canonicalPayload) > maxWorkflowPayloadBytes {
		return "", status.Errorf(codes.InvalidArgument, "workflow payload exceeds maximum size of %d bytes", maxWorkflowPayloadBytes)
	}
	return r.payloadCipher.EncryptAtRest(canonicalPayload, workflowID)
}

// mustCanonicalPayload returns the storage representation of a validated
// workflow payload: canonical JSON (sorted keys, normalized escapes,
// preserved numeric tokens) encoded without HTML escaping, so neither
// insignificant whitespace nor Unicode or HTML escape sequences can inflate
// stored rows or list responses past client receive limits. The request
// hash keeps using CanonicalJSON, so digests are unchanged. Callers have
// already validated the payload as JSON (service validation, request-hash
// canonicalization on create, kind validation on update), so
// canonicalization cannot fail here.
func mustCanonicalPayload(payload string) string {
	canonical, err := idempotency.CanonicalJSONWithoutHTMLEscaping(payload)
	if err != nil {
		panic(err)
	}
	return string(canonical)
}

// trimListPage limits fetched rows (page size plus one cursor probe) by
// count and by summed stored sizes. Variable-length metadata fields are
// measured at their actual lengths so multibyte names and image references
// cannot push the response towards the gRPC receive limit uncounted; the
// fixed allowance covers the remaining scalar fields and framing. The
// cursor points at the first excluded row, so rows trimmed for size are
// returned by the next page, not skipped. The first row is always kept:
// single rows are already bounded by the per-payload size limit.
func trimListPage(data []*workflowsmodel.WorkflowByUserIDResponse, limit int) (page []*workflowsmodel.WorkflowByUserIDResponse, cursor string) {
	pageEnd := len(data)
	if pageEnd > limit {
		pageEnd = limit
	}
	storedBytes := 0
	for i := 0; i < pageEnd; i++ {
		rowBytes := len(data[i].Payload) + len(data[i].ID) + len(data[i].Name) + len(data[i].Kind) +
			len(data[i].WorkflowBuildStatus) + len(data[i].ResolvedImageRef.String) +
			len(data[i].ResolvedImageDigest.String) + listRowOverheadBytes
		if i > 0 && storedBytes+rowBytes > maxListCiphertextBytes {
			pageEnd = i
			break
		}
		storedBytes += rowBytes
	}
	if pageEnd < len(data) {
		next := data[pageEnd]
		cursor = fmt.Sprintf("%s%c%s", next.ID, delimiter, next.CreatedAt.Format(time.RFC3339Nano))
	}
	return data[:pageEnd], cursor
}

// decryptWorkflowPayloads decrypts every stored payload in place.
func (r *Repository) decryptWorkflowPayloads(rows []*workflowsmodel.WorkflowByUserIDResponse) error {
	for i := range rows {
		payload, err := r.decryptPayload(rows[i].Payload, rows[i].ID)
		if err != nil {
			return err
		}
		rows[i].Payload = payload
	}
	return nil
}

// CreateWorkflow creates a new workflow. The idempotency replay check
// runs before the schedule's future-occurrence validation (see
// validateScheduleOccurrence), so retrying a recorded create replays
// its recorded workflow even if the schedule can no longer occur,
// while a new create with such a schedule is rejected.
//
//nolint:gocyclo // Replay, occurrence validation and outbox insertion are one transaction.
func (r *Repository) CreateWorkflow(
	ctx context.Context,
	userID,
	name,
	payload,
	kind,
	cronExpression,
	timezone string,
	maxConsecutiveJobFailuresAllowed int32,
	logRetention bool,
	idempotencyKey string,
) (res *workflowsmodel.GetWorkflowResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.CreateWorkflow")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	userID, err = commandidempotency.CanonicalUUID(userID, "user ID")
	if err != nil {
		return nil, err
	}

	// The ID is generated here (not by the database) so it can bind the
	// payload ciphertext as AEAD additional data before the INSERT.
	newWorkflowID := uuid.Must(uuid.NewV7())

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return nil, mapWorkflowWriteError(err, "failed to start transaction")
	}
	//nolint:errcheck // The error is handled in the next line
	defer tx.Rollback(ctx)

	requestHash, err := workflowRequestHash(map[string]any{
		workflowRequestUserIDField:                    userID,
		workflowRequestNameField:                      name,
		workflowRequestPayloadField:                   payload,
		"kind":                                        kind,
		workflowRequestCronExpressionField:            cronExpression,
		workflowRequestTimezoneField:                  timezone,
		workflowRequestMaxConsecutiveJobFailuresField: maxConsecutiveJobFailuresAllowed,
		"log_retention":                               logRetention,
	})
	if err != nil {
		return nil, err
	}

	scope := commandidempotency.UserScope(userID)
	operation := commandidempotency.OperationWorkflowCreate
	reservation, err := commandidempotency.Reserve(ctx, tx, scope, operation, idempotencyKey, requestHash)
	if err != nil {
		return nil, err
	}
	if reservation.Replay {
		return r.replayCreatedWorkflow(ctx, tx, reservation)
	}
	if occurrenceErr := validateScheduleOccurrence(cronExpression, timezone); occurrenceErr != nil {
		return nil, occurrenceErr
	}

	buildHash, err := idempotency.WorkflowBuildHash(kind, payload)
	if err != nil {
		return nil, err
	}
	var buildHashArg any
	if buildHash != "" {
		buildHashArg = buildHash
	}

	encryptedPayload, err := r.sealPayload(payload, newWorkflowID.String())
	if err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`
		INSERT INTO
			%s (
				id,
				user_id,
				name,
				payload,
				kind,
				cron_expression,
				timezone,
				max_consecutive_job_failures_allowed,
				log_retention,
				build_hash
			)
		VALUES
			($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING
			id,
			name,
			payload,
			kind,
			build_status,
			cron_expression,
			timezone,
			consecutive_job_failures_count,
			max_consecutive_job_failures_allowed,
			created_at,
			updated_at,
			terminated_at,
			log_retention,
			generation,
			build_hash,
			resolved_image_ref,
			resolved_image_digest,
			config_revision,
			schedule_quiesced_at;
	`, postgres.TableWorkflows)
	args := []any{newWorkflowID.String(), userID, name, encryptedPayload, kind, cronExpression, timezone, maxConsecutiveJobFailuresAllowed, logRetention, buildHashArg}

	rows, err := tx.Query(ctx, query, args...)
	if err == nil {
		res, err = r.collectCreatedWorkflow(rows)
	}
	if err != nil {
		return nil, mapWorkflowWriteError(err, "failed to insert workflow")
	}

	event := workflowEventPayload(res.ID, userID, workflowsmodel.ActionBuild, res.Generation)
	insertErr := insertWorkflowOutboxEvent(ctx, tx, event)
	if insertErr != nil {
		return nil, insertErr
	}

	// The replay response stores the payload exactly as persisted
	// (ciphertext); replayCreatedWorkflow decrypts it before returning, so
	// the idempotency ledger never holds a plaintext copy.
	storedResponse := *res
	storedResponse.Payload = encryptedPayload

	completeErr := commandidempotency.Complete(
		ctx,
		tx,
		scope,
		operation,
		idempotencyKey,
		requestHash,
		res.ID,
		&storedResponse,
		commandidempotency.ClientCommandRetention,
	)
	if completeErr != nil {
		return nil, completeErr
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, mapWorkflowWriteError(err, "failed to commit transaction")
	}

	return res, nil
}

func (r *Repository) replayCreatedWorkflow(
	ctx context.Context,
	tx pgx.Tx,
	reservation *commandidempotency.Reservation,
) (*workflowsmodel.GetWorkflowResponse, error) {
	if err := tx.Commit(ctx); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to commit idempotency replay: %v", err)
	}

	res := &workflowsmodel.GetWorkflowResponse{}
	if err := json.Unmarshal(reservation.Response, res); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to decode workflow replay: %v", err)
	}

	// The ledger ResourceID is authoritative: a snapshot naming any other
	// workflow is damaged, whatever its payload contains.
	if res.ID != reservation.ResourceID {
		return nil, status.Errorf(codes.Internal, "workflow replay identity mismatch: snapshot %s, ledger %s", res.ID, reservation.ResourceID)
	}

	payload, err := r.decryptPayload(res.Payload, reservation.ResourceID)
	if err != nil {
		if status.Code(err) != codes.DataLoss || !r.payloadCipher.WellFormedAtRest(res.Payload) {
			return nil, err
		}
		// Recovery for undecryptable but structurally well-formed
		// ciphertext: this covers a wrong key, and equally a damaged or
		// transplanted snapshot, which GCM cannot distinguish from it.
		// The guarantee is therefore "the recorded ID survives any
		// undecryptable snapshot of plausible shape", not "wrong key
		// only". Plaintext or structurally impossible snapshots fail
		// closed above, and payload reads on their own paths remain
		// fail-closed.
		res.Payload = ""
		return res, nil
	}
	res.Payload = payload

	return res, nil
}

// UpdateWorkflow updates the workflow details and returns the
// config_revision after the update.
//
// expectedConfigRevision is required and must be the revision the caller
// loaded: under the workflow row lock it is compared with the stored
// revision and a mismatch is refused with Aborted before anything is
// written, so a stale editor cannot overwrite a newer configuration.
// Termination moves the stored revision, so a save loaded before the
// workflow terminated is refused the same way instead of silently
// clearing terminated_at; a save carrying the current revision clears
// it deliberately and reactivates the workflow, moving the revision
// once more (see decideWorkflowUpdateAction). The idempotency replay
// check runs first, so retrying a recorded command under its key
// replays (returning the revision that execution produced) instead of
// conflicting with its own now-stale expectation. The expected revision
// is part of the request hash: the same key with a different
// expectation is a different request intent and conflicts as key reuse
// rather than silently replaying. The schedule's future-occurrence
// validation likewise runs after the replay check (see
// validateScheduleOccurrence), before the stored workflow is loaded,
// so a new command with a schedule that can no longer occur is
// refused as InvalidArgument exactly as it was when the check ran in
// the service, without revealing or depending on the stored state.
//
//nolint:gocyclo // The cyclomatic complexity is high due to the different conditions and queries.
func (r *Repository) UpdateWorkflow(
	ctx context.Context,
	workflowID,
	userID,
	name,
	payload,
	cronExpression,
	timezone string,
	maxConsecutiveJobFailuresAllowed int32,
	expectedConfigRevision int64,
	idempotencyKey string,
) (configRevision int64, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.UpdateWorkflow")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	workflowID, userID, err = commandidempotency.CanonicalWorkflowIdentity(workflowID, userID)
	if err != nil {
		return 0, err
	}
	if expectedConfigRevision < 1 {
		return 0, status.Error(codes.InvalidArgument, "expected_config_revision is required and must be at least 1")
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return 0, mapWorkflowWriteError(err, "failed to start transaction")
	}
	//nolint:errcheck // The error is handled in the next line
	defer tx.Rollback(ctx)

	requestHash, err := workflowRequestHash(map[string]any{
		workflowRequestWorkflowIDField:                workflowID,
		workflowRequestUserIDField:                    userID,
		workflowRequestNameField:                      name,
		workflowRequestPayloadField:                   payload,
		workflowRequestCronExpressionField:            cronExpression,
		workflowRequestTimezoneField:                  timezone,
		workflowRequestMaxConsecutiveJobFailuresField: maxConsecutiveJobFailuresAllowed,
		workflowRequestExpectedConfigRevisionField:    expectedConfigRevision,
	})
	if err != nil {
		return 0, err
	}

	scope := commandidempotency.UserScope(userID)
	operation := commandidempotency.WorkflowUpdateOperation(workflowID)
	reservation, err := commandidempotency.Reserve(ctx, tx, scope, operation, idempotencyKey, requestHash)
	if err != nil {
		return 0, err
	}
	if reservation.Replay {
		if reservation.ResourceID != workflowID {
			return 0, status.Error(codes.AlreadyExists, "idempotency key resolved to a different workflow")
		}
		return replayUpdatedWorkflowConfigRevision(ctx, tx, reservation)
	}
	if occurrenceErr := validateScheduleOccurrence(cronExpression, timezone); occurrenceErr != nil {
		return 0, occurrenceErr
	}

	current, err := r.loadWorkflowUpdateState(ctx, tx, workflowID, userID)
	if err != nil {
		return 0, err
	}
	if revisionErr := checkExpectedConfigRevision(expectedConfigRevision, current.configRevision); revisionErr != nil {
		return 0, revisionErr
	}

	if kindErr := validateWorkflowPayloadKind(current.kind, payload); kindErr != nil {
		return 0, kindErr
	}

	// The payload's stored kind and build details were just validated.
	//nolint:errcheck // The remaining hash input is a fixed image string.
	newBuildHash, _ := idempotency.WorkflowBuildHash(current.kind, payload)

	newBuildHashValid := newBuildHash != ""

	encryptedPayload, encErr := r.sealPayload(payload, workflowID)
	if encErr != nil {
		return 0, encErr
	}

	// A stored payload that no longer decrypts is being repaired by this
	// update; deciding under the same row lock makes the rebuild fence
	// atomic against a late build-failure transition for the old payload.
	currentPayload, decryptErr := r.decryptPayload(current.payload, workflowID)

	decision := decideWorkflowUpdateAction(
		current.buildHash,
		current.generation,
		current.configRevision,
		current.cronExpression,
		current.timezone,
		current.buildStatus,
		current.terminatedAt.Valid,
		decryptErr != nil,
		workflowUpdateOtherFieldsChanged(
			current.name,
			currentPayload,
			decryptErr != nil,
			current.maxConsecutiveJobFailuresAllowed,
			name,
			payload,
			maxConsecutiveJobFailuresAllowed,
		),
		newBuildHash,
		newBuildHashValid,
		cronExpression,
		timezone,
	)
	decision = applyQuiescedScheduleRecovery(decision, current.scheduleQuiesced, current.buildStatus, current.terminatedAt.Valid)
	buildStatus := "build_status"
	var buildHashArg any
	if newBuildHashValid {
		buildHashArg = newBuildHash
	}
	if decision.buildRequired {
		buildStatus = fmt.Sprintf("'%s'", decision.buildStatus)
	}

	query := fmt.Sprintf(`
		UPDATE %s
		SET
			name = $1,
			payload = $2,
			cron_expression = $3,
			timezone = $4,
			max_consecutive_job_failures_allowed = $5,
			build_hash = $6,
			generation = $7,
			build_status = %s,
			resolved_image_ref = CASE
				WHEN %s THEN NULL
				ELSE resolved_image_ref
			END,
			resolved_image_digest = CASE
				WHEN %s THEN NULL
				ELSE resolved_image_digest
			END,
			consecutive_job_failures_count = CASE
				WHEN %s THEN 0
				ELSE consecutive_job_failures_count
			END,
			terminated_at = NULL,
			config_revision = $10
		WHERE
			id = $8
			AND user_id = $9;
	`, postgres.TableWorkflows, buildStatus, boolSQL(decision.buildRequired), boolSQL(decision.buildRequired), boolSQL(decision.resetConsecutiveFailures))
	ct, err := tx.Exec(
		ctx, query, name, encryptedPayload, cronExpression, timezone,
		maxConsecutiveJobFailuresAllowed, buildHashArg, decision.nextGeneration,
		workflowID, userID, decision.nextConfigRevision,
	)
	if err != nil {
		return 0, mapWorkflowWriteError(err, "failed to update workflow")
	}
	if ct.RowsAffected() != 1 {
		return 0, status.Error(codes.Internal, "workflow update invariant violated")
	}

	if decision.buildRequired || decision.rescheduleRequired {
		if cancelErr := cancelStaleWorkflowJobs(ctx, tx, workflowID, userID, decision.rescheduleRequired && !decision.buildRequired); cancelErr != nil {
			return 0, cancelErr
		}
	}

	switch {
	case decision.buildRequired:
		event := workflowEventPayload(workflowID, userID, workflowsmodel.ActionBuild, decision.nextGeneration)
		insertErr := insertWorkflowOutboxEvent(ctx, tx, event)
		if insertErr != nil {
			return 0, insertErr
		}
	case decision.rescheduleRequired:
		event := workflowEventPayload(workflowID, userID, workflowsmodel.ActionReschedule, decision.nextGeneration)
		insertErr := insertWorkflowOutboxEvent(ctx, tx, event)
		if insertErr != nil {
			return 0, insertErr
		}
	}

	completeErr := commandidempotency.Complete(
		ctx,
		tx,
		scope,
		operation,
		idempotencyKey,
		requestHash,
		workflowID,
		map[string]any{"id": workflowID, "config_revision": decision.nextConfigRevision},
		commandidempotency.ClientCommandRetention,
	)
	if completeErr != nil {
		return 0, completeErr
	}

	if err = tx.Commit(ctx); err != nil {
		return 0, mapWorkflowWriteError(err, "failed to commit transaction")
	}

	return decision.nextConfigRevision, nil
}

// replayUpdatedWorkflowConfigRevision commits a replayed update command
// and returns the config_revision its original execution recorded in the
// ledger, so a retry learns the revision it produced even if the
// workflow has since moved on.
func replayUpdatedWorkflowConfigRevision(
	ctx context.Context,
	tx pgx.Tx,
	reservation *commandidempotency.Reservation,
) (int64, error) {
	if err := tx.Commit(ctx); err != nil {
		return 0, status.Errorf(codes.Internal, "failed to commit idempotency replay: %v", err)
	}

	var recorded struct {
		ConfigRevision int64 `json:"config_revision"`
	}
	if err := json.Unmarshal(reservation.Response, &recorded); err != nil {
		return 0, status.Errorf(codes.Internal, "failed to decode workflow update replay: %v", err)
	}
	if recorded.ConfigRevision < 1 {
		return 0, status.Error(codes.Internal, "workflow update replay is missing its config revision")
	}
	return recorded.ConfigRevision, nil
}

// UpdateWorkflowBuildStatus updates the workflow build status.
// The service validates buildStatus against the workflow build-status enum;
// identities are canonicalized here so malformed UUIDs fail before any SQL.
func (r *Repository) UpdateWorkflowBuildStatus(
	ctx context.Context,
	workflowID,
	userID,
	buildStatus string,
	generation int64,
	resolvedImageRef,
	resolvedImageDigest string,
) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.UpdateWorkflowBuildStatus")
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
	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to start build-status transaction: %v", err)
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)

	var kind, currentStatus string
	var currentGeneration int64
	var currentRef, currentDigest sql.NullString
	var terminatedAt sql.NullTime
	query := fmt.Sprintf(`
		SELECT
			kind,
			build_status,
			generation,
			resolved_image_ref,
			resolved_image_digest,
			terminated_at
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		FOR UPDATE;
	`, postgres.TableWorkflows)
	if err = tx.QueryRow(ctx, query, workflowID, userID).Scan(&kind, &currentStatus, &currentGeneration, &currentRef, &currentDigest, &terminatedAt); err != nil {
		if r.pg.IsNoRows(err) {
			return status.Error(codes.NotFound, "workflow not found")
		}
		return status.Errorf(codes.Internal, "failed to read workflow build state: %v", err)
	}
	if fenceErr := validateWorkflowBuildFence(currentGeneration, generation, terminatedAt); fenceErr != nil {
		return fenceErr
	}
	if identityErr := validateBuildImageIdentity(kind, buildStatus, resolvedImageRef, resolvedImageDigest); identityErr != nil {
		return identityErr
	}

	if currentStatus == buildStatus {
		return replayWorkflowBuildStatus(ctx, tx, currentRef.String, currentDigest.String, resolvedImageRef, resolvedImageDigest)
	}

	allowed := workflowBuildTransitionAllowed(kind, currentStatus, buildStatus)
	if !allowed {
		return status.Errorf(codes.FailedPrecondition, "invalid workflow build transition %s -> %s", currentStatus, buildStatus)
	}

	query = fmt.Sprintf(`
		UPDATE %s
		SET
			build_status = $1::workflow_build_status,
			resolved_image_ref = CASE
				WHEN $1::workflow_build_status = 'COMPLETED' THEN NULLIF($4, '')
				ELSE NULL
			END,
			resolved_image_digest = CASE
				WHEN $1::workflow_build_status = 'COMPLETED' THEN NULLIF($5, '')
				ELSE NULL
			END
		WHERE
			id = $2
			AND user_id = $3
			AND generation = $6;
	`, postgres.TableWorkflows)
	ct, err := tx.Exec(ctx, query, buildStatus, workflowID, userID, resolvedImageRef, resolvedImageDigest, generation)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return err
		}

		err = status.Errorf(codes.Internal, "failed to update workflow build status: %v", err)
		return err
	}

	if ct.RowsAffected() != 1 {
		return status.Error(codes.Internal, "workflow build transition invariant violated")
	}
	return tx.Commit(ctx)
}

// GetWorkflow returns the workflow details by ID and user ID.
func (r *Repository) GetWorkflow(ctx context.Context, workflowID, userID string) (res *workflowsmodel.GetWorkflowResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetWorkflow")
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
			name,
			payload,
			kind,
			build_status,
			cron_expression,
			timezone,
			consecutive_job_failures_count,
			max_consecutive_job_failures_allowed,
			created_at,
			updated_at,
			terminated_at,
			log_retention,
			generation,
			build_hash,
			resolved_image_ref,
			resolved_image_digest,
			config_revision,
			%s
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		LIMIT
			1;
	`, scheduleQuiescedAtProjection, postgres.TableWorkflows)

	rows, err := r.pg.Query(ctx, query, workflowID, userID)
	if err == nil {
		res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[workflowsmodel.GetWorkflowResponse])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, status.FromContextError(err).Err()
	}
	if err != nil {
		return nil, r.mapWorkflowReadError(err, "workflow not found or not owned by user")
	}

	res.Payload, err = r.decryptPayload(res.Payload, res.ID)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// GetWorkflowByID returns the workflow details by ID.
func (r *Repository) GetWorkflowByID(ctx context.Context, workflowID string) (res *workflowsmodel.GetWorkflowByIDResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetWorkflowByID")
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
			user_id,
			name,
			payload,
			kind,
			build_status,
			cron_expression,
			timezone,
			consecutive_job_failures_count,
			max_consecutive_job_failures_allowed,
			created_at,
			updated_at,
			terminated_at,
			log_retention,
			generation,
			build_hash,
			resolved_image_ref,
			resolved_image_digest,
			config_revision,
			%s
		FROM
			%s
		WHERE
			id = $1
		LIMIT
			1;
	`, scheduleQuiescedAtProjection, postgres.TableWorkflows)

	rows, err := r.pg.Query(ctx, query, workflowID)
	if err == nil {
		res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[workflowsmodel.GetWorkflowByIDResponse])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, status.FromContextError(err).Err()
	}
	if err != nil {
		return nil, r.mapWorkflowReadError(err, "workflow not found")
	}

	res.Payload, err = r.decryptPayload(res.Payload, res.ID)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// GetWorkflowMetadata returns lifecycle metadata for a workflow without
// reading or decrypting its payload, so termination and cleanup can proceed
// even when the stored payload is corrupt or the encryption key is wrong.
func (r *Repository) GetWorkflowMetadata(ctx context.Context, workflowID, userID string) (res *workflowsmodel.GetWorkflowMetadataResponse, err error) {
	ctx, span := r.tp.Start(ctx, "Repository.GetWorkflowMetadata")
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
			user_id,
			name,
			kind,
			terminated_at,
			log_retention,
			generation,
			build_status,
			cron_expression,
			timezone,
			max_consecutive_job_failures_allowed,
			config_revision,
			%s
		FROM
			%s
		WHERE
			id = $1
	`, scheduleQuiescedAtProjection, postgres.TableWorkflows)
	args := []any{workflowID}
	if userID != "" {
		query += fmt.Sprintf(`
			AND user_id = $%d
		`, len(args)+1)
		args = append(args, userID)
	}
	query += `
		LIMIT
			1;
	`

	rows, err := r.pg.Query(ctx, query, args...)
	if err == nil {
		res, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByName[workflowsmodel.GetWorkflowMetadataResponse])
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return nil, status.FromContextError(err).Err()
	}
	if err != nil {
		return nil, r.mapWorkflowReadError(err, "workflow not found")
	}

	return res, nil
}

// mapTerminalLookupError classifies a failed late-failure existence lookup.
func mapTerminalLookupError(ctx context.Context, lookupErr error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.FromContextError(ctxErr).Err()
	}
	return status.Errorf(codes.Internal, "failed to check terminal workflow: %v", lookupErr)
}

// IncrementWorkflowConsecutiveJobFailuresCount increments the consecutive failures counter.
// Returns whether threshold was reached or not. Reaching it terminates
// the workflow and moves config_revision by one in the same statement,
// so an editor holding the pre-termination revision conflicts on its
// next save instead of silently reactivating the workflow; failures
// below the threshold, replays of a recorded failure and late failures
// against an already-terminated workflow leave the revision alone.
//
//nolint:gocyclo,nestif // Failure identity, threshold mutation, termination, and outbox insertion are one transaction.
func (r *Repository) IncrementWorkflowConsecutiveJobFailuresCount(
	ctx context.Context,
	workflowID,
	userID,
	jobID string,
	generation int64,
) (
	thresholdReached bool,
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.IncrementWorkflowConsecutiveJobFailuresCount")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	workflowID, userID, err = commandidempotency.CanonicalWorkflowIdentity(workflowID, userID)
	if err != nil {
		return false, err
	}
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return false, err
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return false, status.Errorf(codes.Internal, "failed to start transaction: %v", err)
	}
	//nolint:errcheck // The error is handled by commit paths.
	defer tx.Rollback(ctx)

	query := fmt.Sprintf(`
		INSERT INTO %s (job_id, workflow_id, user_id, effect, threshold_reached)
		VALUES ($1, $2, $3, 'FAILED', FALSE)
		ON CONFLICT DO NOTHING;
	`, postgres.TableWorkflowTerminalEffects)
	ct, err := tx.Exec(ctx, query, jobID, workflowID, userID)
	if err != nil {
		return false, status.Errorf(codes.Internal, "failed to record workflow failure event: %v", err)
	}

	if ct.RowsAffected() == 0 {
		return replayWorkflowFailureEffect(ctx, tx, workflowID, userID, jobID)
	}

	query = fmt.Sprintf(`
		UPDATE %s
		SET
			consecutive_job_failures_count = consecutive_job_failures_count + 1
		WHERE
			id = $1
			AND user_id = $2
			AND terminated_at IS NULL
			AND generation = $3
		RETURNING
			consecutive_job_failures_count,
			max_consecutive_job_failures_allowed,
			generation;
	`, postgres.TableWorkflows)

	var consecutiveJobFailuresCount, maxConsecutiveJobFailuresAllowed int32
	var workflowGeneration int64
	err = tx.QueryRow(ctx, query, workflowID, userID, generation).Scan(&consecutiveJobFailuresCount, &maxConsecutiveJobFailuresAllowed, &workflowGeneration)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return false, err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return false, err
		}

		if r.pg.IsNoRows(err) {
			var exists bool
			if lookupErr := tx.QueryRow(ctx, fmt.Sprintf(`
				SELECT EXISTS (
					SELECT 1
					FROM %s
					WHERE
						id = $1
						AND user_id = $2
				)
			`, postgres.TableWorkflows), workflowID, userID).Scan(&exists); lookupErr != nil {
				return false, mapTerminalLookupError(ctx, lookupErr)
			}
			if !exists {
				return false, status.Error(codes.NotFound, "workflow not found")
			}
			if err = tx.Commit(ctx); err != nil {
				return false, status.Errorf(codes.Internal, "failed to commit late failure effect: %v", err)
			}
			return false, nil
		}

		err = status.Errorf(codes.Internal, "failed to increment consecutive job failures count: %v", err)
		return false, err
	}

	thresholdReached = consecutiveJobFailuresCount >= maxConsecutiveJobFailuresAllowed
	if thresholdReached {
		// The increment above matched only an active workflow at this
		// generation and holds its row lock, so this transition — and
		// the revision move fencing stale editors out of reactivating
		// it — happens exactly once.
		query = fmt.Sprintf(`
			UPDATE %s
			SET
				terminated_at = clock_timestamp() AT TIME ZONE 'utc',
				config_revision = config_revision + 1,
				%s
			WHERE
				id = $1
				AND user_id = $2
				AND terminated_at IS NULL;
		`, postgres.TableWorkflows, settleInFlightBuildOnTermination)
		if _, err = tx.Exec(ctx, query, workflowID, userID); err != nil {
			return false, status.Errorf(codes.Internal, "failed to terminate threshold workflow: %v", err)
		}
		if outboxErr := insertWorkflowOutboxEvent(ctx, tx, workflowEventPayload(workflowID, userID, workflowsmodel.ActionTerminate, workflowGeneration)); outboxErr != nil {
			return false, outboxErr
		}
	}
	query = fmt.Sprintf(`
		UPDATE %s
		SET
			threshold_reached = $2
		WHERE
			job_id = $1
			AND effect = 'FAILED';
	`, postgres.TableWorkflowTerminalEffects)
	if tag, updateErr := tx.Exec(ctx, query, jobID, thresholdReached); updateErr != nil || tag.RowsAffected() != 1 {
		if updateErr != nil {
			return false, status.Errorf(codes.Internal, "failed to persist terminal threshold result: %v", updateErr)
		}
		return false, status.Error(codes.Internal, "terminal threshold completion invariant violated")
	}
	if err = tx.Commit(ctx); err != nil {
		return false, status.Errorf(codes.Internal, "failed to commit workflow failure count: %v", err)
	}
	return thresholdReached, nil
}

// ResetWorkflowConsecutiveJobFailuresCount resets the consecutive failures counter.
func (r *Repository) ResetWorkflowConsecutiveJobFailuresCount(ctx context.Context, workflowID, userID, jobID string) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.ResetWorkflowConsecutiveJobFailuresCount")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()
	workflowID, userID, err = commandidempotency.CanonicalWorkflowIdentity(workflowID, userID)
	if err != nil {
		return err
	}
	jobID, err = commandidempotency.CanonicalUUID(jobID, "job ID")
	if err != nil {
		return err
	}

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to start completed terminal-effect transaction: %v", err)
	}
	//nolint:errcheck // Rollback is a no-op after commit.
	defer tx.Rollback(ctx)

	query := fmt.Sprintf(`
		INSERT INTO
			%s (
				job_id,
				workflow_id,
				user_id,
				effect,
				threshold_reached
			)
		SELECT
			$1,
			id,
			user_id,
			'COMPLETED',
			NULL
		FROM
			%s
		WHERE
			id = $2
			AND user_id = $3
		ON CONFLICT DO NOTHING;
	`, postgres.TableWorkflowTerminalEffects, postgres.TableWorkflows)
	ct, err := tx.Exec(ctx, query, jobID, workflowID, userID)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return err
		}

		err = status.Errorf(codes.Internal, "failed to reset consecutive job failures count: %v", err)
		return err
	}

	if ct.RowsAffected() == 0 {
		err = verifyCompletedTerminalEffect(ctx, tx, workflowID, userID, jobID)
	} else {
		err = resetWorkflowFailureCount(ctx, tx, workflowID, userID)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return status.Errorf(codes.Internal, "failed to commit completed terminal-effect reset: %v", err)
	}
	return nil
}

// TerminateWorkflow terminates a workflow. The transition moves
// config_revision by one, so an editor holding the pre-termination
// revision conflicts on its next save instead of silently reactivating
// the workflow; a retry against an already-terminated workflow keeps
// the first termination instant and the revision, and only re-enqueues
// the terminate cleanup event.
func (r *Repository) TerminateWorkflow(ctx context.Context, workflowID, userID string) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.TerminateWorkflow")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return mapWorkflowWriteError(err, "failed to start transaction")
	}
	//nolint:errcheck // The error is handled in the next line
	defer tx.Rollback(ctx)

	var generation int64
	query := fmt.Sprintf(`
		SELECT
			id::text,
			user_id::text,
			generation
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		FOR UPDATE
		LIMIT
			1;
	`, postgres.TableWorkflows)

	// Lock the workflow first so a retry against an already-terminated workflow can
	// still enqueue the terminate cleanup event for pending/running jobs.
	// Scanning the identities back canonicalizes equivalent UUID
	// spellings (e.g. uppercase) the caller may have supplied, so the
	// emitted event names the stored owner exactly and passes the
	// worker's owner fence.
	err = tx.QueryRow(ctx, query, workflowID, userID).Scan(&workflowID, &userID, &generation)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		case errors.Is(err, context.Canceled):
			err = status.Error(codes.Canceled, err.Error())
			return err
		case r.pg.IsNoRows(err):
			err = status.Errorf(codes.NotFound, "workflow not found or not owned by user")
			return err
		}

		if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid workflow ID: %v", err)
			return err
		}

		err = status.Errorf(codes.Internal, "failed to terminate workflow: %v", err)
		return err
	}

	// SET expressions read the pre-update row, so the revision moves
	// exactly on the active-to-terminated transition and a retry
	// against an already-terminated workflow leaves it where the
	// first termination put it.
	query = fmt.Sprintf(`
		UPDATE %s
		SET
			terminated_at = COALESCE(
				terminated_at,
				clock_timestamp() AT TIME ZONE 'utc'
			),
			config_revision = CASE
				WHEN terminated_at IS NULL THEN config_revision + 1
				ELSE config_revision
			END,
			%s
		WHERE
			id = $1
			AND user_id = $2;
	`, postgres.TableWorkflows, settleInFlightBuildOnTermination)
	if _, err = tx.Exec(ctx, query, workflowID, userID); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return err
		}

		err = status.Errorf(codes.Internal, "failed to terminate workflow: %v", err)
		return err
	}

	event := workflowEventPayload(workflowID, userID, workflowsmodel.ActionTerminate, generation)
	insertErr := insertWorkflowOutboxEvent(ctx, tx, event)
	if insertErr != nil {
		return insertErr
	}

	if err = tx.Commit(ctx); err != nil {
		return mapWorkflowWriteError(err, "failed to commit transaction")
	}

	return nil
}

// DeleteWorkflow deletes a workflow.
//
//nolint:gocyclo // The cyclomatic complexity is high due to the different conditions and queries.
func (r *Repository) DeleteWorkflow(ctx context.Context, workflowID, userID string) (err error) {
	ctx, span := r.tp.Start(ctx, "Repository.DeleteWorkflow")
	defer func() {
		if err != nil {
			span.SetStatus(otelcodes.Error, err.Error())
			span.RecordError(err)
		}
		span.End()
	}()

	tx, err := r.pg.BeginTx(ctx)
	if err != nil {
		return mapWorkflowWriteError(err, "failed to start transaction")
	}
	//nolint:errcheck // The error is handled in the next line
	defer tx.Rollback(ctx)

	// Only terminated workflows with no RUNNING jobs may be deleted. The
	// guard locks the workflow row so a concurrent claim (which locks the
	// same row) cannot flip a queued job to RUNNING between the guards and
	// the delete, escaping settlement in the cascade below.
	activeWorkflowQuery := fmt.Sprintf(`
		SELECT
			id::text,
			user_id::text,
			terminated_at
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		LIMIT
			1
		FOR UPDATE;
	`, postgres.TableWorkflows)
	var activeWorkflowID string
	var activeWorkflowUserID string
	var terminatedAt *time.Time
	err = tx.QueryRow(ctx, activeWorkflowQuery, workflowID, userID).Scan(&activeWorkflowID, &activeWorkflowUserID, &terminatedAt)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return err
		}

		if r.pg.IsNoRows(err) {
			err = status.Errorf(codes.NotFound, "workflow not found or not owned by user")
			return err
		} else if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid workflow or user ID: %v", err)
			return err
		}

		err = status.Errorf(codes.Internal, "failed to check if workflow is active: %v", err)
		return err
	}

	if terminatedAt == nil {
		err = status.Errorf(codes.FailedPrecondition, "workflow is active, cannot delete")
		return err
	}

	activeJobsQuery := fmt.Sprintf(`
		SELECT
			id
		FROM
			%s
		WHERE
			workflow_id = $1
			AND user_id = $2
			AND status = $3
		LIMIT
			1;
	`, postgres.TableJobs)
	var activeJobID string
	err = tx.QueryRow(ctx, activeJobsQuery, activeWorkflowID, activeWorkflowUserID, jobsmodel.JobStatusRunning.ToString()).Scan(&activeJobID)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return err
		}

		if r.pg.IsNoRows(err) {
			activeJobID = ""
		} else {
			err = status.Errorf(codes.Internal, "failed to check for active jobs: %v", err)
			return err
		}
	}

	if activeJobID != "" {
		err = status.Errorf(codes.FailedPrecondition, "workflow has active jobs, cannot delete")
		return err
	}

	// Settle previously started jobs the cascade is about to remove (attempts > 0
	// between attempts: all-attempts duration already settled at release; the
	// persisted final-attempt duration and logs ride this terminal event for
	// the terminal-scoped aggregates, with logged-job credit when the final
	// attempt captured lines) in the same statement, so deletion cannot lose
	// their terminal analytics. Keep the event key aligned with
	// idempotency.JobCompletedAnalyticsEventKey.
	query := fmt.Sprintf(`
		WITH
			settled AS (
				INSERT INTO
					%s (topic, kafka_key, event_key, payload)
				SELECT
					'%s',
					workflow_id::text,
					'analytics:job:' || id::text || ':completed',
					jsonb_build_object(
						'EventKey', 'analytics:job:' || id::text || ':completed',
						'UserID', user_id::text,
						'WorkflowID', workflow_id::text,
						'EventType', 'JOBS',
						'Data', jsonb_build_object(
							'logs_count', pending_captured_logs,
							'count_logged_job', last_attempt_logs_count > 0,
							'job_execution_duration_ms', 0,
							'terminal_duration_ms', last_attempt_duration_ms,
							'terminal_logs_count', last_attempt_logs_count
						)
					)
				FROM
					%s
				WHERE
					workflow_id = $1
					AND user_id = $2
					AND status IN ($3, $4)
					AND attempts > 0
				ON CONFLICT (topic, event_key) DO NOTHING
				RETURNING
					event_key
			)
		DELETE FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
			AND terminated_at IS NOT NULL;
	`, postgres.TableOutboxEvents, kafka.TopicAnalytics, postgres.TableJobs, postgres.TableWorkflows)

	// The guard above locked this row and read it terminated in this same
	// transaction, so the delete necessarily matches it; a concurrent delete
	// or reactivation is refused by the guard instead.
	if _, err = tx.Exec(ctx, query, activeWorkflowID, activeWorkflowUserID,
		jobsmodel.JobStatusPending.ToString(), jobsmodel.JobStatusQueued.ToString()); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return err
		} else if errors.Is(err, context.Canceled) {
			err = status.Error(codes.Canceled, err.Error())
			return err
		}

		err = status.Errorf(codes.Internal, "failed to delete workflow: %v", err)
		return err
	}

	event := workflowEventPayload(activeWorkflowID, activeWorkflowUserID, workflowsmodel.ActionDelete, 0)
	insertErr := insertWorkflowOutboxEvent(ctx, tx, event)
	if insertErr != nil {
		return insertErr
	}

	if err = tx.Commit(ctx); err != nil {
		return mapWorkflowWriteError(err, "failed to commit transaction")
	}

	return nil
}

// ListWorkflows returns workflows by user ID.
func (r *Repository) ListWorkflows(
	ctx context.Context,
	userID,
	cursor string,
	filters *workflowsmodel.ListWorkflowsFilters,
) (
	res *workflowsmodel.ListWorkflowsResponse,
	err error,
) {
	ctx, span := r.tp.Start(ctx, "Repository.ListWorkflows")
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
			name,
			payload,
			kind,
			build_status,
			cron_expression,
			timezone,
			consecutive_job_failures_count,
			max_consecutive_job_failures_allowed,
			created_at,
			updated_at,
			terminated_at,
			log_retention,
			generation,
			build_hash,
			resolved_image_ref,
			resolved_image_digest,
			config_revision,
			%s
		FROM
			%s
		WHERE
			user_id = $1
	`, scheduleQuiescedAtProjection, postgres.TableWorkflows)
	args := []any{userID}
	paramIndex := 2 // Start from $2 since $1 is already used for userID

	if filters != nil {
		if filters.Query != "" {
			query += fmt.Sprintf(` AND name ILIKE $%d ESCAPE '\'`, paramIndex)
			args = append(args, "%"+escapeLikeQuery(filters.Query)+"%")
			paramIndex++
		}

		if filters.Kind != "" {
			query += fmt.Sprintf(` AND kind = $%d`, paramIndex)
			args = append(args, filters.Kind)
			paramIndex++
		}

		if filters.BuildStatus != "" {
			query += fmt.Sprintf(` AND build_status = $%d`, paramIndex)
			args = append(args, filters.BuildStatus)
			paramIndex++
			query += ` AND terminated_at IS NULL`
		} else if filters.IsTerminated {
			query += ` AND terminated_at IS NOT NULL`
		}
	}

	if cursor != "" {
		id, createdAt, _err := extractDataFromCursor(cursor)
		if _err != nil {
			err = _err
			return nil, err
		}

		query += fmt.Sprintf(` AND (created_at, id) <= ($%d, $%d)`, paramIndex, paramIndex+1)
		args = append(args, createdAt, id)
	}

	query += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT %d;`, r.cfg.FetchLimit+1)

	rows, err := r.pg.Query(ctx, query, args...)
	var data []*workflowsmodel.WorkflowByUserIDResponse
	if err == nil {
		data, err = pgx.CollectRows(rows, pgx.RowToAddrOfStructByName[workflowsmodel.WorkflowByUserIDResponse])
	}
	if err != nil {
		if contextStatus := status.FromContextError(err); contextStatus.Code() != codes.Unknown {
			return nil, contextStatus.Err()
		}
		if r.pg.IsInvalidTextRepresentation(err) {
			err = status.Errorf(codes.InvalidArgument, "invalid user ID: %v", err)
			return nil, err
		}

		err = status.Errorf(codes.Internal, "failed to list all workflows: %v", err)
		return nil, err
	}

	// shortcut: the whole FetchLimit+1 page is loaded before byte trimming,
	// so the working set reaches (fetch cap 100 + 1) x 256 KiB worst case
	// while the returned page stays within the 3 MiB budget. Prefer a
	// SQL-side length trim or an id-first two-phase fetch if this
	// amplification ever matters.
	data, cursor = trimListPage(data, r.cfg.FetchLimit)

	// Decrypt only the returned page: the extra fetched row exists solely to
	// compute the cursor, so its corruption must not fail this page.
	if err := r.decryptWorkflowPayloads(data); err != nil {
		return nil, err
	}

	return &workflowsmodel.ListWorkflowsResponse{
		Workflows: data,
		Cursor:    encodeCursor(cursor),
	}, nil
}

func boolSQL(value bool) string {
	if value {
		return "TRUE"
	}
	return "FALSE"
}

// mapWorkflowWriteError preserves context cancellation before mapping database failures.
func mapWorkflowWriteError(err error, message string) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case status.Code(err) == codes.DataLoss:
		// Persistent decrypt failures (corrupt ciphertext or wrong key) keep
		// their code so callers can distinguish them from transient failures.
		return err
	default:
		return status.Errorf(codes.Internal, "%s: %v", message, err)
	}
}

// mapWorkflowReadError separates a missing workflow from a malformed identity.
func (r *Repository) mapWorkflowReadError(err error, notFound string) error {
	switch {
	case r.pg.IsNoRows(err):
		return status.Errorf(codes.NotFound, "%s: %v", notFound, err)
	case r.pg.IsInvalidTextRepresentation(err):
		return status.Errorf(codes.InvalidArgument, "invalid workflow ID: %v", err)
	default:
		return status.Errorf(codes.Internal, "failed to get workflow: %v", err)
	}
}

// cancelStaleWorkflowJobs invalidates queued work in the same transaction as the workflow update.
// Jobs canceled here were PENDING/QUEUED, so a previously started job (attempts > 0, released
// between attempts with its all-attempts duration already settled logs-only) settling here
// counts terminal in the same statement, carrying its persisted final-attempt duration and
// logs for the terminal-scoped aggregates; never-started jobs settle nothing.
func cancelStaleWorkflowJobs(ctx context.Context, tx pgx.Tx, workflowID, userID string, automaticOnly bool) error {
	cancelJobsArgs := []any{
		jobsmodel.JobStatusCanceled.ToString(),
		workflowID,
		userID,
		jobsmodel.JobStatusPending.ToString(),
		jobsmodel.JobStatusQueued.ToString(),
		terminalreason.WorkflowUpdated.String(),
	}
	triggerFilter := ""
	if automaticOnly {
		triggerFilter = "AND trigger = $7"
		cancelJobsArgs = append(cancelJobsArgs, jobsmodel.JobTriggerAutomatic.ToString())
	}

	// Keep the event key format aligned with idempotency.JobCompletedAnalyticsEventKey.
	cancelJobsQuery := fmt.Sprintf(`
		WITH
			canceled AS (
				UPDATE
					%s
				SET
					status = $1,
					completed_at = now() AT TIME ZONE 'utc',
					lease_token = NULL,
					leased_by = NULL,
					lease_process_instance_id = NULL,
					lease_expires_at = NULL,
					last_heartbeat_at = NULL,
					terminal_reason_code = $6
				WHERE
					workflow_id = $2
					AND user_id = $3
					AND status IN ($4, $5) %s
				RETURNING
					id, user_id, workflow_id, attempts, pending_captured_logs, last_attempt_logs_count, last_attempt_duration_ms
			),
			settled AS (
				INSERT INTO
					%s (topic, kafka_key, event_key, payload)
				SELECT
					'%s',
					workflow_id::text,
					'analytics:job:' || id::text || ':completed',
					jsonb_build_object(
						'EventKey', 'analytics:job:' || id::text || ':completed',
						'UserID', user_id::text,
						'WorkflowID', workflow_id::text,
						'EventType', 'JOBS',
						'Data', jsonb_build_object(
							'logs_count', pending_captured_logs,
							'count_logged_job', last_attempt_logs_count > 0,
							'job_execution_duration_ms', 0,
							'terminal_duration_ms', last_attempt_duration_ms,
							'terminal_logs_count', last_attempt_logs_count
						)
					)
				FROM
					canceled
				WHERE
					attempts > 0
				ON CONFLICT (topic, event_key) DO NOTHING
				RETURNING
					event_key
			)
		SELECT
			count(*)
		FROM
			canceled;
	`, postgres.TableJobs, triggerFilter, postgres.TableOutboxEvents, kafka.TopicAnalytics)
	if _, err := tx.Exec(ctx, cancelJobsQuery, cancelJobsArgs...); err != nil {
		return status.Errorf(codes.Internal, "failed to cancel stale workflow jobs: %v", err)
	}
	return nil
}

// validateWorkflowBuildFence fences a build result to the generation it was
// issued for and refuses terminated workflows. Termination does not bump the
// generation, so the generation check alone would let a result land after
// termination (for example the durable FAILED written for an undecryptable
// payload); the caller's row lock serializes against TerminateWorkflow's.
func validateWorkflowBuildFence(currentGeneration, generation int64, terminatedAt sql.NullTime) error {
	if currentGeneration != generation {
		return status.Error(codes.FailedPrecondition, "workflow generation mismatch")
	}
	if terminatedAt.Valid {
		return status.Error(codes.FailedPrecondition, "workflow is terminated")
	}
	return nil
}

func validateBuildImageIdentity(kind, buildStatus, resolvedImageRef, resolvedImageDigest string) error {
	if buildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() && (resolvedImageRef != "" || resolvedImageDigest != "") {
		return status.Error(codes.InvalidArgument, "resolved image identity is only valid for completed builds")
	}
	if buildStatus == workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		if kind == workflowsmodel.KindContainer.ToString() && (resolvedImageRef == "" || resolvedImageDigest == "") {
			return status.Error(codes.InvalidArgument, "completed container builds require image reference and digest")
		}
		if kind == workflowsmodel.KindHeartbeat.ToString() && (resolvedImageRef != "" || resolvedImageDigest != "") {
			return status.Error(codes.InvalidArgument, "heartbeat builds must not contain resolved image identity")
		}
	}
	return nil
}

func workflowBuildTransitionAllowed(kind, currentStatus, buildStatus string) bool {
	allowed := false
	switch currentStatus {
	case workflowsmodel.WorkflowBuildStatusQueued.ToString():
		allowed = buildStatus == workflowsmodel.WorkflowBuildStatusFailed.ToString() ||
			buildStatus == workflowsmodel.WorkflowBuildStatusCanceled.ToString() ||
			(kind == workflowsmodel.KindContainer.ToString() && buildStatus == workflowsmodel.WorkflowBuildStatusStarted.ToString()) ||
			(kind == workflowsmodel.KindHeartbeat.ToString() && buildStatus == workflowsmodel.WorkflowBuildStatusCompleted.ToString())
	case workflowsmodel.WorkflowBuildStatusStarted.ToString():
		allowed = kind == workflowsmodel.KindContainer.ToString() &&
			(buildStatus == workflowsmodel.WorkflowBuildStatusCompleted.ToString() ||
				buildStatus == workflowsmodel.WorkflowBuildStatusFailed.ToString() ||
				buildStatus == workflowsmodel.WorkflowBuildStatusCanceled.ToString())
	}
	return allowed
}

type workflowUpdateState struct {
	kind                             string
	buildHash                        sql.NullString
	generation                       int64
	configRevision                   int64
	cronExpression                   string
	timezone                         string
	buildStatus                      string
	terminatedAt                     sql.NullTime
	payload                          string
	name                             string
	maxConsecutiveJobFailuresAllowed int32
	scheduleQuiesced                 bool
}

// loadWorkflowUpdateState reads UUIDs already canonicalized by UpdateWorkflow.
func (r *Repository) loadWorkflowUpdateState(ctx context.Context, tx pgx.Tx, workflowID, userID string) (*workflowUpdateState, error) {
	state := &workflowUpdateState{}
	var err error
	query := fmt.Sprintf(`
		SELECT
			kind,
			build_hash,
			generation,
			cron_expression,
			timezone,
			build_status,
			terminated_at,
			payload,
			name,
			max_consecutive_job_failures_allowed,
			config_revision,
			schedule_quiesced_generation IS NOT NULL AND schedule_quiesced_generation = generation
		FROM
			%s
		WHERE
			id = $1
			AND user_id = $2
		FOR UPDATE
		LIMIT
			1;
	`, postgres.TableWorkflows)
	if err = tx.QueryRow(ctx, query, workflowID, userID).Scan(
		&state.kind,
		&state.buildHash,
		&state.generation,
		&state.cronExpression,
		&state.timezone,
		&state.buildStatus,
		&state.terminatedAt,
		&state.payload,
		&state.name,
		&state.maxConsecutiveJobFailuresAllowed,
		&state.configRevision,
		&state.scheduleQuiesced,
	); err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			err = status.Error(codes.DeadlineExceeded, err.Error())
			return nil, err
		case errors.Is(err, context.Canceled):
			err = status.Error(codes.Canceled, err.Error())
			return nil, err
		case r.pg.IsNoRows(err):
			err = status.Error(codes.NotFound, "workflow not found")
			return nil, err
		}

		err = status.Errorf(codes.Internal, "failed to fetch workflow: %v", err)
		return nil, err
	}

	return state, nil
}

// resetWorkflowFailureCount clears the counter the completion this call
// recorded earned, and leaves a workflow this command no longer owns alone.
func resetWorkflowFailureCount(ctx context.Context, tx pgx.Tx, workflowID, userID string) error {
	query := fmt.Sprintf(`
		UPDATE %s
		SET
			consecutive_job_failures_count = 0
		WHERE
			id = $1
			AND user_id = $2
			AND terminated_at IS NULL;
	`, postgres.TableWorkflows)

	if _, err := tx.Exec(ctx, query, workflowID, userID); err != nil {
		return status.Errorf(codes.Internal, "failed to reset workflow failures: %v", err)
	}
	return nil
}

// verifyCompletedTerminalEffect proves an already-recorded COMPLETED effect
// belongs to this workflow and user, so a replay can commit without touching the
// failure counter a later job may have moved.
func verifyCompletedTerminalEffect(ctx context.Context, tx pgx.Tx, workflowID, userID, jobID string) error {
	query := fmt.Sprintf(`SELECT workflow_id::text, user_id::text, effect FROM %s WHERE job_id = $1`, postgres.TableWorkflowTerminalEffects)

	var storedWorkflowID, storedUserID, effect string
	if err := tx.QueryRow(ctx, query, jobID).Scan(&storedWorkflowID, &storedUserID, &effect); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return status.Error(codes.NotFound, "workflow not found or not owned by user")
		}
		return status.Errorf(codes.Internal, "failed to load completed terminal-effect replay: %v", err)
	}
	if storedWorkflowID != workflowID || storedUserID != userID || effect != workflowTerminalEffectCompleted {
		return status.Error(codes.AlreadyExists, "job terminal identity was used with a different effect")
	}
	return nil
}

func replayWorkflowFailureEffect(ctx context.Context, tx pgx.Tx, workflowID, userID, jobID string) (bool, error) {
	query := fmt.Sprintf(`
		SELECT
			workflow_id::text,
			user_id::text,
			effect,
			COALESCE(threshold_reached, FALSE)
		FROM
			%s
		WHERE
			job_id = $1
		LIMIT
			1;
	`, postgres.TableWorkflowTerminalEffects)

	var storedWorkflowID, storedUserID, effect string
	var storedThreshold bool
	if err := tx.QueryRow(ctx, query, jobID).Scan(&storedWorkflowID, &storedUserID, &effect, &storedThreshold); err != nil {
		return false, status.Errorf(codes.Internal, "failed to fetch workflow terminal effect: %v", err)
	}
	if storedWorkflowID != workflowID || storedUserID != userID || effect != workflowTerminalEffectFailed {
		return false, status.Error(codes.AlreadyExists, "job terminal identity was used with a different effect")
	}
	if err := tx.Commit(ctx); err != nil {
		return false, status.Errorf(codes.Internal, "failed to commit terminal-effect replay: %v", err)
	}
	return storedThreshold, nil
}

func replayWorkflowBuildStatus(
	ctx context.Context,
	tx pgx.Tx,
	currentRef,
	currentDigest,
	resolvedImageRef,
	resolvedImageDigest string,
) error {
	if currentRef != resolvedImageRef || currentDigest != resolvedImageDigest {
		return status.Error(codes.FailedPrecondition, "build result differs from the recorded result")
	}
	return tx.Commit(ctx)
}
