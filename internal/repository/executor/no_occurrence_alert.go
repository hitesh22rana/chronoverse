package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// noOccurrenceAlertTitle is the user-visible alert for a schedule that
// can never fire again. It matches the build/reschedule alert title, so
// the user sees one wording whichever worker ends the chain.
const noOccurrenceAlertTitle = "Workflow Schedule Has No Occurrence"

// noOccurrenceAlertTimeout bounds each synchronous alert attempt (the
// direct notification and, if that fails, the reschedule publish). The
// current job must not wait on live notification or broker delivery, so
// a hung notifications service or broker delays execution by at most
// this much per attempt; the claim lease keeps renewing meanwhile.
const noOccurrenceAlertTimeout = 5 * time.Second

// alertNoOccurrenceSchedule records the durable user alert for a
// quiesced automatic chain, mirroring the build/reschedule mechanism:
// a synchronous CreateNotification under a deterministic key, so the
// alert is persisted (not a log line or a fire-and-forget goroutine)
// and a claim retry or redelivery of this job deduplicates on the key
// instead of alerting twice. The occurrence identity is this job, the
// same identity its deterministic successor key derives from.
//
// If the direct attempt fails, or no notifications client is
// configured, the alert is handed to the workflow worker instead: a
// deterministic NO_OCCURRENCE_ALERT event is published to the workflow_alerts topic,
// and that worker's reschedule path re-derives the no-occurrence
// outcome and retries the alert under its Kafka retry loop, so a
// transient notifications outage no longer strands the alert on a log
// line. The event key is the same job occurrence identity the direct
// alert used, so the reschedule path's notification key (and, were an
// occurrence to exist after all, its automatic-schedule key) coincide
// with the direct attempt's: a direct attempt that recorded the alert
// but reported failure deduplicates instead of alerting twice. The
// event carries the workflow generation, so an update that supersedes
// this schedule fences the retry off as stale and the new schedule's
// own reschedule decides whether an alert is still due.
//
// Unlike build/reschedule, a failed attempt does not fail the caller:
// there is no Kafka record to retry here, only a claimed job whose
// workload is still due, so the current job executes whether or not
// the alert lands. Only a direct failure followed by a publish
// failure loses the alert, and that is logged at error level with the
// schedule identity.
func (r *Repository) alertNoOccurrenceSchedule(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) {
	if r.svc != nil && r.svc.Notifications != nil {
		if r.sendNoOccurrenceAlert(ctx, jobID, workflow) {
			return
		}
	} else {
		loggerpkg.FromContext(ctx).Warn("no-occurrence alert not sent directly: notifications service is not configured; publishing alert event for durable retry",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
			zap.String("cron_expression", workflow.GetCronExpression()),
			zap.String("timezone", workflow.GetTimezone()),
		)
	}
	r.publishNoOccurrenceAlert(ctx, jobID, workflow, generation)
}

// sendNoOccurrenceAlert makes the direct synchronous alert attempt and
// reports whether the durable effect exists. AlreadyExists means this
// job's deterministic alert was already recorded (a claim retry after
// the alert landed, with display fields since drifted): the durable
// effect exists, so it is complete, exactly as in the workflow
// worker's sendNotification.
func (r *Repository) sendNoOccurrenceAlert(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
) bool {
	//nolint:errcheck // The helper marshals only a fixed map of string values.
	payload, _ := notificationsmodel.CreateWorkflowsNotificationPayload(
		noOccurrenceAlertTitle,
		fmt.Sprintf(
			"Workflow '%s' has a cron schedule (%s in %s) with no future occurrence, so no automatic run was scheduled. Update the schedule to resume automatic runs.",
			workflow.GetName(),
			workflow.GetCronExpression(),
			workflow.GetTimezone(),
		),
		workflow.GetId(),
	)
	occurrenceKey := "job:" + idempotency.CanonicalUUIDText(jobID)

	alertCtx, cancel := context.WithTimeout(ctx, noOccurrenceAlertTimeout)
	defer cancel()
	_, err := r.svc.Notifications.CreateNotification(alertCtx, &notificationspb.CreateNotificationRequest{
		UserId:  workflow.GetUserId(),
		Kind:    notificationsmodel.KindWebAlert.ToString(),
		Payload: payload,
		IdempotencyKey: idempotency.WorkflowNotificationEventKey(
			workflow.GetId(),
			noOccurrenceAlertTitle,
			occurrenceKey,
		),
	})
	if err == nil || status.Code(err) == codes.AlreadyExists {
		return true
	}
	loggerpkg.FromContext(ctx).Warn("no-occurrence alert failed; publishing alert event for durable retry",
		zap.String("site", "executor.schedule_next_automatic_job"),
		zap.String("workflow_id", workflow.GetId()),
		zap.String("job_id", jobID),
		zap.String("cron_expression", workflow.GetCronExpression()),
		zap.String("timezone", workflow.GetTimezone()),
		zap.String("error_code", status.Code(err).String()),
		zap.Error(err),
	)
	return false
}

// publishNoOccurrenceAlert queues the deterministic alert-only event
// on its own topic/lane, so retrying it during a notifications outage
// cannot stall unrelated workflow scheduling events. An unstamped
// dispatch generation (0) falls back to the metadata generation: the
// reschedule path fences strictly on generation, so stamping 0 would
// drop the retry as stale even though this schedule is current. The
// publish is detached from claim cancellation (a lost lease must not
// strand the alert; a claim retry deduplicates on the event key) but
// stays bounded by the alert timeout. A publish failure is the one
// path that loses the alert, so it is logged at error level; the
// current job still executes either way.
func (r *Repository) publishNoOccurrenceAlert(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) {
	if generation == 0 {
		generation = workflow.GetGeneration()
	}
	event := &workflowsmodel.WorkflowEvent{
		EventKey:   "job:" + idempotency.CanonicalUUIDText(jobID),
		ID:         workflow.GetId(),
		UserID:     workflow.GetUserId(),
		Action:     workflowsmodel.ActionNoOccurrenceAlert,
		Generation: generation,
		JobID:      jobID,
	}
	//nolint:errcheck // The event marshals only fixed string and integer fields.
	payload, _ := json.Marshal(event)

	var err error
	if r.kfk == nil {
		err = status.Error(codes.FailedPrecondition, "kafka client is not configured")
	} else {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), noOccurrenceAlertTimeout)
		defer cancel()
		err = r.kfk.ProduceSync(publishCtx, &kgo.Record{
			Topic: kafka.TopicWorkflowAlerts,
			Key:   []byte(workflow.GetId()),
			Value: payload,
		}).FirstErr()
	}

	logger := loggerpkg.FromContext(ctx)
	fields := []zap.Field{
		zap.String("site", "executor.schedule_next_automatic_job"),
		zap.String("workflow_id", workflow.GetId()),
		zap.String("job_id", jobID),
		zap.Int64("workflow_generation", generation),
		zap.String("event_key", event.EventKey),
		zap.String("cron_expression", workflow.GetCronExpression()),
		zap.String("timezone", workflow.GetTimezone()),
	}
	if err != nil {
		logger.Error("no-occurrence alert could not be recorded or queued for retry; current job still executes",
			append(fields, zap.Error(err))...,
		)
		return
	}
	logger.Info("published alert event to retry no-occurrence alert durably", fields...)
}
