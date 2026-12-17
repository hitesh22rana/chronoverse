package workflows

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/cronschedule"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/heartbeat"
	"github.com/hitesh22rana/chronoverse/internal/pkg/outbox"
)

const (
	delimiter                                     = '$'
	workflowRequestWorkflowIDField                = "workflow_id"
	workflowRequestUserIDField                    = "user_id"
	workflowRequestNameField                      = "name"
	workflowRequestPayloadField                   = "payload"
	workflowRequestCronExpressionField            = "cron_expression"
	workflowRequestTimezoneField                  = "timezone"
	workflowRequestMaxConsecutiveJobFailuresField = "max_consecutive_job_failures_allowed"
)

type updateWorkflowActionDecision struct {
	buildRequired      bool
	rescheduleRequired bool
	nextGeneration     int64
	buildStatus        string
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

func decideWorkflowUpdateAction(
	currentBuildHash sql.NullString,
	currentGeneration int64,
	currentCronExpression string,
	currentTimezone string,
	currentBuildStatus string,
	reactivatingTerminatedWorkflow bool,
	currentPayloadUndecryptable bool,
	newBuildHash string,
	newBuildHashValid bool,
	newCronExpression string,
	newTimezone string,
) updateWorkflowActionDecision {
	buildHashChanged := currentBuildHash.Valid != newBuildHashValid || currentBuildHash.String != newBuildHash
	scheduleChanged := !schedulesEquivalent(currentCronExpression, currentTimezone, newCronExpression, newTimezone)
	workflowNeedsBuild := currentBuildStatus != workflowsmodel.WorkflowBuildStatusCompleted.ToString() &&
		currentBuildStatus != workflowsmodel.WorkflowBuildStatusStarted.ToString()
	// Replacing an undecryptable stored payload is a repair: the in-flight
	// build started from the corrupt ciphertext and its late durable
	// failure must not land on the repaired workflow unscheduled. Forcing
	// a rebuild bumps the generation, which fences the stale build's
	// status transition, and emits the build event for the repaired payload.
	buildRequired := buildHashChanged || workflowNeedsBuild || reactivatingTerminatedWorkflow || currentPayloadUndecryptable
	rescheduleRequired := !buildRequired &&
		scheduleChanged &&
		currentBuildStatus == workflowsmodel.WorkflowBuildStatusCompleted.ToString()

	decision := updateWorkflowActionDecision{
		buildRequired:      buildRequired,
		rescheduleRequired: rescheduleRequired,
		nextGeneration:     currentGeneration,
	}
	if buildRequired || rescheduleRequired {
		decision.nextGeneration++
	}
	if buildRequired {
		decision.buildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
	}

	return decision
}

// schedulesEquivalent reports whether two stored/requested schedules are
// equivalent spellings of the same fields (see cronschedule.Canonical),
// so rewriting "@daily" as "0 0 * * *" (or Etc/UTC as UTC) neither bumps
// the generation nor reschedules. The comparison is conservative:
// semantically equal schedules with different expanded field sets or
// day-field star flags (for example "0 0 1-31 * *" vs "0 0 * * *") report
// not equivalent and take the update path. An invalid schedule is never
// equivalent, not even to itself verbatim, so it always takes the update
// path.
func schedulesEquivalent(currentCronExpression, currentTimezone, newCronExpression, newTimezone string) bool {
	current, currentErr := cronschedule.Canonical(currentCronExpression, currentTimezone)
	next, nextErr := cronschedule.Canonical(newCronExpression, newTimezone)
	if currentErr != nil || nextErr != nil {
		return false
	}
	return current == next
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
	// Equivalent spellings of the same schedule fields hash identically
	// (see cronschedule.Canonical for the conservative limits), so an
	// idempotent replay that respells the schedule (@daily vs
	// "0 0 * * *", Etc/UTC vs UTC) replays instead of conflicting.
	if cronExpression, ok := canonicalFields[workflowRequestCronExpressionField].(string); ok {
		timezone, timezoneOK := canonicalFields[workflowRequestTimezoneField].(string)
		if !timezoneOK {
			timezone = ""
		}
		canonicalSchedule, err := cronschedule.Canonical(cronExpression, timezone)
		if err != nil {
			return "", status.Errorf(codes.InvalidArgument, "invalid workflow schedule: %v", err)
		}
		canonicalFields[workflowRequestCronExpressionField] = canonicalSchedule
		delete(canonicalFields, workflowRequestTimezoneField)
	}
	hash, err := idempotency.HashCanonical(canonicalFields)
	if err != nil {
		return "", status.Errorf(codes.Internal, "failed to hash idempotency request: %v", err)
	}
	return hash, nil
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
