package executor

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// noOccurrenceAlertTitle is the user-visible alert for a schedule that
// can never fire again. It matches the build/reschedule alert title, so
// the user sees one wording whichever worker ends the chain.
const noOccurrenceAlertTitle = "Workflow Schedule Has No Occurrence"

// noOccurrenceAlertTimeout bounds the synchronous alert attempt. The
// current job must not wait on live notification delivery, so a hung
// notifications service delays execution by at most this much; the
// claim lease keeps renewing meanwhile.
const noOccurrenceAlertTimeout = 5 * time.Second

// alertNoOccurrenceSchedule makes the best-effort user alert for a
// quiesced automatic chain, mirroring build/reschedule: one synchronous
// CreateNotification under a deterministic key, so a claim retry or
// redelivery of this job deduplicates on the key instead of alerting
// twice. The occurrence identity is this job, the same identity its
// deterministic successor key derives from.
//
// Notifications are best-effort system-wide: a failed attempt (or no
// notifications client) is logged with the schedule identity and
// nothing retries it. There is no Kafka record to retry here, only a
// claimed job whose workload is still due, so the current job executes
// whether or not the alert lands. The workflow details page shows the
// explicit no-upcoming-occurrence state, so the quiesced schedule stays
// visible even when the alert is lost.
func (r *Repository) alertNoOccurrenceSchedule(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
) {
	if r.svc == nil || r.svc.Notifications == nil {
		loggerpkg.FromContext(ctx).Warn("no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
			zap.String("cron_expression", workflow.GetCronExpression()),
			zap.String("timezone", workflow.GetTimezone()),
		)
		return
	}
	r.sendNoOccurrenceAlert(ctx, jobID, workflow)
}

// sendNoOccurrenceAlert makes the direct synchronous alert attempt.
// AlreadyExists means this job's deterministic alert was already
// recorded (a claim retry after the alert landed, with display fields
// since drifted): the effect exists, so it is complete, exactly as in
// the workflow worker's sendNotification. Any other failure is logged
// and dropped: the alert is best-effort and never blocks the job.
func (r *Repository) sendNoOccurrenceAlert(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
) {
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
		return
	}
	loggerpkg.FromContext(ctx).Warn("no-occurrence alert failed; automatic scheduling remains quiesced",
		zap.String("site", "executor.schedule_next_automatic_job"),
		zap.String("workflow_id", workflow.GetId()),
		zap.String("job_id", jobID),
		zap.String("cron_expression", workflow.GetCronExpression()),
		zap.String("timezone", workflow.GetTimezone()),
		zap.String("error_code", status.Code(err).String()),
		zap.Error(err),
	)
}
