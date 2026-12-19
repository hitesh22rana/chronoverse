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

// alertNoOccurrenceSchedule records the durable user alert for a
// quiesced automatic chain, mirroring the build/reschedule mechanism:
// a synchronous CreateNotification under a deterministic key, so the
// alert is persisted (not a log line or a fire-and-forget goroutine)
// and a claim retry or redelivery of this job deduplicates on the key
// instead of alerting twice. The occurrence identity is this job, the
// same identity its deterministic successor key derives from.
//
// Unlike build/reschedule, a failed attempt does not fail the caller:
// there is no Kafka record to retry here, only a claimed job whose
// workload is still due, so the current job executes whether or not
// the alert lands. A failure is logged with the schedule identity.
func (r *Repository) alertNoOccurrenceSchedule(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
) {
	logger := loggerpkg.FromContext(ctx)
	if r.svc == nil || r.svc.Notifications == nil {
		logger.Warn("no-occurrence alert not sent: notifications service is not configured",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
			zap.String("cron_expression", workflow.GetCronExpression()),
			zap.String("timezone", workflow.GetTimezone()),
		)
		return
	}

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
	// AlreadyExists means this job's deterministic alert was already
	// recorded (a claim retry after the alert landed, with display
	// fields since drifted): the durable effect exists, so it is
	// complete, exactly as in the workflow worker's sendNotification.
	if err == nil || status.Code(err) == codes.AlreadyExists {
		return
	}
	logger.Warn("no-occurrence alert failed; current job still executes",
		zap.String("site", "executor.schedule_next_automatic_job"),
		zap.String("workflow_id", workflow.GetId()),
		zap.String("job_id", jobID),
		zap.String("cron_expression", workflow.GetCronExpression()),
		zap.String("timezone", workflow.GetTimezone()),
		zap.String("error_code", status.Code(err).String()),
		zap.Error(err),
	)
}
