package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"strings"
	"time"

	"github.com/hitesh22rana/wallcron"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/heartbeat"
	"github.com/hitesh22rana/chronoverse/internal/pkg/outbox"
	"github.com/hitesh22rana/chronoverse/internal/pkg/scheduleerror"
)

const (
	delimiter                                     = '$'
	workflowRequestWorkflowIDField                = "workflow_id"
	workflowRequestUserIDField                    = "user_id"
	workflowRequestNameField                      = "name"
	workflowRequestPayloadField                   = "payload"
	workflowRequestScheduleField                  = "schedule"
	workflowRequestCronExpressionField            = "cron_expression"
	workflowRequestTimezoneField                  = "timezone"
	workflowRequestMaxConsecutiveJobFailuresField = "max_consecutive_job_failures_allowed"
	workflowRequestExpectedConfigRevisionField    = "expected_config_revision"
)

type updateWorkflowActionDecision struct {
	buildRequired            bool
	rescheduleRequired       bool
	resetConsecutiveFailures bool
	nextGeneration           int64
	// nextConfigRevision is the optimistic-concurrency revision after the
	// update. It moves by one when the editable configuration canonically
	// changes or the update reactivates a terminated workflow, and by
	// never more than one per update; see decideWorkflowUpdateAction.
	nextConfigRevision int64
	buildStatus        string
}

// checkExpectedConfigRevision refuses an update whose caller loaded an
// older configuration than the one stored. Termination moves the stored
// revision, so this also refuses a save loaded before the workflow was
// terminated, which would otherwise clear terminated_at and revive it
// without the caller ever seeing the termination. It runs under the
// workflow row lock, after the idempotency replay check, so a retry of a
// recorded command replays instead of conflicting with the revision its
// own first execution produced. The refusal is Aborted (HTTP 409): the
// caller must reload and reapply its edit on the current configuration,
// reactivating deliberately if that is still what it wants.
func checkExpectedConfigRevision(expectedConfigRevision, currentConfigRevision int64) error {
	if expectedConfigRevision == currentConfigRevision {
		return nil
	}
	return status.Errorf(
		codes.Aborted,
		"workflow configuration has changed since it was loaded (expected config revision %d, current %d); reload and retry",
		expectedConfigRevision,
		currentConfigRevision,
	)
}

// validateWorkflowPayloadKind rejects payloads that do not match the
// workflow's stored kind, so a cross-kind update cannot poison build
// state that the executor later dispatches on the stored kind.
func validateWorkflowPayloadKind(kind, payload string) error {
	switch kind {
	case workflowsmodel.KindHeartbeat.ToString():
		if _, err := heartbeat.ExtractAndValidateHeartbeatDetails(payload); err != nil {
			return err
		}
		return nil
	case workflowsmodel.KindContainer.ToString():
		if _, err := container.ExtractAndValidateContainerDetails(payload); err != nil {
			return err
		}
		return nil
	default:
		return status.Errorf(codes.InvalidArgument, "invalid kind: %s", kind)
	}
}

//nolint:gocyclo // One decision matrix keeps build, reschedule, failure-reset and config-revision outcomes consistent.
func decideWorkflowUpdateAction(
	currentBuildHash sql.NullString,
	currentGeneration int64,
	currentConfigRevision int64,
	currentSchedule workflowsmodel.Schedule,
	currentBuildStatus string,
	reactivatingTerminatedWorkflow bool,
	currentPayloadUndecryptable bool,
	otherFieldsChanged bool,
	newBuildHash string,
	newBuildHashValid bool,
	newSchedule workflowsmodel.Schedule,
) updateWorkflowActionDecision {
	buildHashChanged := currentBuildHash.Valid != newBuildHashValid || currentBuildHash.String != newBuildHash
	scheduleChanged := !schedulesEquivalent(currentSchedule, newSchedule)
	workflowNeedsBuild := currentBuildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() &&
		currentBuildStatus != workflowsmodel.WorkflowBuildStatusStarted.ToString()
	// Replacing an undecryptable stored payload is a repair: the in-flight
	// build started from the corrupt ciphertext and its late durable
	// failure must not land on the repaired workflow unscheduled. Forcing
	// a rebuild bumps the generation, which fences the stale build's
	// status transition, and emits the build event for the repaired payload.
	// A workflow that still needs a build only queues one when the update
	// actually changes something: a pure schedule respelling (equivalent
	// expression and timezone, nothing else changed) must not replace a
	// queued build intent, retry a failed or canceled build, or bump the
	// generation in any state. Reactivation and payload repair above are
	// genuine changes, so they queue a build even for a respelling.
	buildRequired := buildHashChanged || reactivatingTerminatedWorkflow || currentPayloadUndecryptable ||
		(workflowNeedsBuild && (scheduleChanged || otherFieldsChanged))
	rescheduleRequired := !buildRequired &&
		scheduleChanged &&
		currentBuildStatus == workflowsmodel.WorkflowBuildStatusCompleted.ToString()
	// The consecutive failure count is cleared only by a genuine change:
	// a new name, payload, threshold or schedule predicate, a rebuild, a
	// reactivation or a payload repair. A pure respelling (equivalent
	// schedule, nothing else changed) is the same workflow that recorded
	// those failures, so clearing the count would silently move it away
	// from the termination threshold. Reactivation resets because the
	// terminated workflow is being deliberately revived — preserving a
	// count at the threshold would re-terminate it on its next failure.
	// Repair resets because the undecryptable payload being replaced
	// cannot be shown to be the payload that accumulated the failures,
	// so it counts as changed, as in workflowUpdateOtherFieldsChanged.
	// This is deliberately not buildRequired||rescheduleRequired: a
	// genuine change on a started or completed workflow may queue
	// neither, yet still resets, as it did before respellings existed.
	resetConsecutiveFailures := buildHashChanged || scheduleChanged || otherFieldsChanged ||
		reactivatingTerminatedWorkflow || currentPayloadUndecryptable
	// The config revision tracks the editable configuration: name,
	// payload and failure threshold (otherFieldsChanged, payload compared
	// canonically) and the schedule predicate (scheduleChanged, compared
	// by canonical key, so alias respellings do not count). Replacing an
	// undecryptable payload counts, because the replaced configuration
	// cannot be shown to be the one the caller loaded. It also tracks
	// the terminated/active lifecycle: termination moves it (see
	// IncrementWorkflowConsecutiveJobFailuresCount and
	// TerminateWorkflow), so an editor still holding the
	// pre-termination revision conflicts instead of silently reviving
	// the workflow, and a reactivation through this update moves it
	// again, so the revival is itself a state other stale editors
	// conflict with. A save carrying the current revision therefore
	// reactivates intentionally, even when it only respells the
	// schedule; a pure respelling of an active workflow stays a no-op
	// and keeps the revision. The move is a single step however many
	// of these an update combines. Build status, failure count and
	// generation writes outside this decision never touch the column.
	configRevisionMoves := scheduleChanged || otherFieldsChanged || currentPayloadUndecryptable ||
		reactivatingTerminatedWorkflow

	decision := updateWorkflowActionDecision{
		buildRequired:            buildRequired,
		rescheduleRequired:       rescheduleRequired,
		resetConsecutiveFailures: resetConsecutiveFailures,
		nextGeneration:           currentGeneration,
		nextConfigRevision:       currentConfigRevision,
	}
	if configRevisionMoves {
		decision.nextConfigRevision++
	}
	if buildRequired || rescheduleRequired {
		decision.nextGeneration++
	}
	if buildRequired {
		decision.buildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
	}

	return decision
}

// workflowUpdateOtherFieldsChanged reports whether an update changes
// anything besides the schedule: the name, the payload or the failure
// threshold. The payload is compared in its canonical stored form, so
// respelling the JSON whitespace, key order or escapes is not a change
// (numeric tokens are preserved, as in storage and the request hash).
// An undecryptable current payload counts as changed, because the
// update replaces ciphertext whose plaintext cannot be compared. The requested payload must already be
// validated JSON, as UpdateWorkflow guarantees before deciding.
func workflowUpdateOtherFieldsChanged(
	currentName string,
	currentPayload string,
	currentPayloadUndecryptable bool,
	currentMaxConsecutiveJobFailuresAllowed int32,
	name string,
	payload string,
	maxConsecutiveJobFailuresAllowed int32,
) bool {
	return currentPayloadUndecryptable ||
		currentName != name ||
		currentMaxConsecutiveJobFailuresAllowed != maxConsecutiveJobFailuresAllowed ||
		currentPayload != mustCanonicalPayload(payload)
}

// schedulesEquivalent reports whether two stored/requested schedules have
// the same wall-clock predicate (see wallcron.Canonical), so
// rewriting "@daily" as "0 0 * * *", "0 0 1-31 * *" as "0 0 * * *" (or
// Etc/UTC as UTC) neither rebuilds, bumps the generation nor
// reschedules, and the pending automatic job is preserved; with
// nothing else changed it also keeps the consecutive failure count.
// An invalid schedule is never equivalent, not even to itself
// verbatim, so it always takes the update path.
func schedulesEquivalent(currentSchedule, newSchedule workflowsmodel.Schedule) bool {
	current, currentErr := wallcron.Canonical(currentSchedule.CronExpression, currentSchedule.Timezone)
	next, nextErr := wallcron.Canonical(newSchedule.CronExpression, newSchedule.Timezone)
	if currentErr != nil || nextErr != nil {
		return false
	}
	return current == next
}

// validateScheduleOccurrence rejects a schedule with no future
// occurrence. It runs only for a new command, after the idempotency
// replay check: occurrence depends on the current time and timezone
// rules, so checking it before the replay decision would refuse an
// identical retry of a command accepted when the schedule still
// occurred (for example after a timezone-rule change moved every
// matching wall time into a daylight-saving gap) instead of returning
// its recorded result. Syntax and timezone canonicalization are
// deterministic and already validated before the command is identified
// (the request hash canonicalizes the schedule the same way), so the
// only failure left here is the occurrence check itself. The refusal
// rolls the reservation back with the transaction, so the idempotency
// key is not consumed and a corrected request may reuse it.
func validateScheduleOccurrence(schedule workflowsmodel.Schedule) error {
	parsed, err := wallcron.Parse(schedule.CronExpression, schedule.Timezone)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid schedule: %s", scheduleerror.Message(err))
	}
	if err := parsed.ValidateAt(time.Now()); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid schedule: %s", scheduleerror.Message(err))
	}
	return nil
}

// workflowRequestHash hashes canonical workflow request fields without changing the input.
func workflowRequestHash(fields map[string]any) (string, error) {
	canonicalFields := make(map[string]any, len(fields))
	for key, value := range fields {
		canonicalFields[key] = value
	}
	if payload, ok := canonicalFields[workflowRequestPayloadField].(string); ok {
		canonicalPayload, err := idempotency.CanonicalJSON(payload)
		if err != nil {
			return "", status.Errorf(codes.InvalidArgument, "invalid workflow payload JSON: %v", err)
		}
		canonicalFields[workflowRequestPayloadField] = string(canonicalPayload)
	}
	// Schedules with the same wall-clock predicate hash identically
	// (see wallcron.Canonical), so an idempotent replay that
	// respells the schedule (@daily vs "0 0 * * *", "0 0 1-31 * *" vs
	// "0 0 * * *", Etc/UTC vs UTC) replays instead of conflicting.
	canonicalSchedule, hasSchedule, err := canonicalWorkflowSchedule(canonicalFields)
	if err != nil {
		return "", err
	}
	if hasSchedule {
		canonicalFields[workflowRequestScheduleField] = canonicalSchedule
	}
	hash, err := idempotency.HashCanonical(canonicalFields)
	if err != nil {
		return "", status.Errorf(codes.Internal, "failed to hash idempotency request: %v", err)
	}
	return hash, nil
}

// canonicalWorkflowSchedule returns the canonical form of the nested
// schedule request field, reporting false when the field is absent or
// its cron expression is not a string (the hash then covers it as-is).
// A missing timezone hashes as the default timezone. Canonicalization
// is catalog-only and does not load runtime timezone rules, unlike
// Parse, so replay identity does not depend on one node's zoneinfo;
// the service Parse still rejects a catalog zone the runtime cannot
// load before a new command reaches the hash.
func canonicalWorkflowSchedule(fields map[string]any) (canonicalSchedule string, hasSchedule bool, err error) {
	scheduleFields, ok := fields[workflowRequestScheduleField].(map[string]any)
	if !ok {
		return "", false, nil
	}
	cronExpression, ok := scheduleFields[workflowRequestCronExpressionField].(string)
	if !ok {
		return "", false, nil
	}
	timezone, timezoneOK := scheduleFields[workflowRequestTimezoneField].(string)
	if !timezoneOK {
		timezone = ""
	}
	canonicalSchedule, err = wallcron.Canonical(cronExpression, timezone)
	if err != nil {
		return "", false, status.Errorf(codes.InvalidArgument, "invalid workflow schedule: %s", scheduleerror.Message(err))
	}
	return canonicalSchedule, true, nil
}

func workflowEventPayload(workflowID, userID string, action workflowsmodel.Action, generation int64) *workflowsmodel.WorkflowEvent {
	eventKey := idempotency.WorkflowEventKey(workflowID, action.ToString(), generation)
	return &workflowsmodel.WorkflowEvent{
		EventKey:   eventKey,
		ID:         workflowID,
		UserID:     userID,
		Action:     action,
		Generation: generation,
	}
}

func insertWorkflowOutboxEvent(ctx context.Context, tx pgx.Tx, event *workflowsmodel.WorkflowEvent) error {
	return outbox.InsertTx(ctx, tx, &outbox.Event{
		Topic:    kafka.TopicWorkflows,
		KafkaKey: event.ID,
		EventKey: event.EventKey,
		Payload:  event,
	})
}

// escapeLikeQuery neutralizes `%`, `_`, and the escape character itself so a
// search query cannot widen an ILIKE match or force a full scan.
func escapeLikeQuery(query string) string {
	query = strings.ReplaceAll(query, `\`, `\\`)
	query = strings.ReplaceAll(query, `%`, `\%`)
	return strings.ReplaceAll(query, `_`, `\_`)
}

func encodeCursor(cursor string) string {
	if cursor == "" {
		return ""
	}

	return base64.StdEncoding.EncodeToString([]byte(cursor))
}

func extractDataFromCursor(cursor string) (string, time.Time, error) {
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

// applyQuiescedScheduleRecovery requeues automatic scheduling when an
// update saves a workflow the server recorded as quiesced for its current
// generation. The service has already validated that the submitted
// schedule occurs under current timezone rules, so even a pure respelling
// (equivalent schedule, no other change) must restart the chain: without
// this, a schedule that became valid again after a tzdata change would
// stay stopped forever. Recovery is a scheduling-state change, not a
// configuration change: config_revision and the failure count are left
// alone, and the recorded quiescence is cleared by the worker once it
// schedules the successor (the generation bump fences the stale record).
func applyQuiescedScheduleRecovery(
	decision updateWorkflowActionDecision,
	scheduleQuiesced bool,
	currentBuildStatus string,
	terminated bool,
) updateWorkflowActionDecision {
	if !scheduleQuiesced || terminated ||
		currentBuildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() ||
		decision.buildRequired || decision.rescheduleRequired {
		return decision
	}
	decision.rescheduleRequired = true
	decision.nextGeneration++
	return decision
}
