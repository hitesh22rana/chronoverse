package executor

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// noOccurrenceAlertTitle is the user-visible alert for a schedule that
// can never fire again. It matches the build/reschedule alert title, so
// the user sees one wording whichever worker ends the chain.
const noOccurrenceAlertTitle = "Workflow Schedule Has No Occurrence"

// alertDispatcherFor returns this repository's bounded asynchronous
// alert dispatcher (32 concurrent, 5s per attempt), created lazily so
// literal-constructed repositories in tests each get their own — a
// package-global dispatcher would be shared across parallel tests and
// synctest bubbles.
func (r *Repository) alertDispatcherFor() *alertdispatch.Dispatcher {
	r.alertDispatcherOnce.Do(func() {
		r.alertDispatcher = alertdispatch.New(32, 5*time.Second)
	})
	return r.alertDispatcher
}

// recordScheduleQuiesced persists authoritative quiescence for the
// generation that could not schedule a successor, under this job's
// deterministic successor-scheduling identity, and reports whether
// quiescence is recorded for the generation (applied). Applied is
// false when fenced or when the successor was already accepted on an
// earlier claim attempt: neither may alert. Failure is returned so
// the claim retries rather than the stopped chain staying invisible.
func (r *Repository) recordScheduleQuiesced(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) (bool, error) {
	if r.svc == nil || r.svc.Workflows == nil {
		return false, status.Error(codes.FailedPrecondition, "workflows service is not configured")
	}
	res, err := r.svc.Workflows.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id:         workflow.GetId(),
		UserId:     workflow.GetUserId(),
		Generation: generation,
		SchedulingIdempotencyKey: idempotency.AutomaticScheduleEventKey(
			"job:" + idempotency.CanonicalUUIDText(jobID),
		),
	})
	if err != nil {
		return false, err
	}
	return res.GetApplied(), nil
}

// alertNoOccurrenceSchedule records authoritative quiescence, then
// dispatches the best-effort user alert asynchronously under a
// deterministic key (this job's identity), so a claim retry
// deduplicates instead of alerting twice. Notifications are best-effort
// system-wide: a failed, unconfigured or saturated attempt is logged
// and dropped, and the current job executes regardless. The
// server-recorded schedule_quiesced_at in the dashboard is the durable
// signal when the alert is lost.
func (r *Repository) alertNoOccurrenceSchedule(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) error {
	applied, err := r.recordScheduleQuiesced(ctx, jobID, workflow, generation)
	if err != nil {
		return err
	}
	if !applied {
		loggerpkg.FromContext(ctx).Info("no-occurrence quiescence not applied; alert suppressed",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
		)
		return nil
	}
	loggerpkg.FromContext(ctx).Warn("cron schedule has no occurrence; automatic scheduling quiesced",
		zap.String("site", "executor.schedule_next_automatic_job"),
		zap.String("workflow_id", workflow.GetId()),
		zap.String("job_id", jobID),
		zap.Int64("workflow_generation", generation),
		zap.String("cron_expression", workflow.GetCronExpression()),
		zap.String("timezone", workflow.GetTimezone()),
	)
	if r.svc == nil || r.svc.Notifications == nil {
		loggerpkg.FromContext(ctx).Warn("no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
			zap.String("cron_expression", workflow.GetCronExpression()),
			zap.String("timezone", workflow.GetTimezone()),
		)
		return nil
	}
	dispatched := r.alertDispatcherFor().Dispatch(ctx, func(alertCtx context.Context) {
		r.sendNoOccurrenceAlert(alertCtx, jobID, workflow, generation)
	})
	if !dispatched {
		loggerpkg.FromContext(ctx).Warn("no-occurrence alert dropped: alert dispatcher saturated; automatic scheduling remains quiesced",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
		)
	}
	return nil
}

// sendNoOccurrenceAlert makes the direct alert attempt (async, bounded
// by the dispatcher). AlreadyExists means this job's deterministic
// alert was already recorded: the effect exists, so it is complete.
// Any other failure is logged and dropped.
func (r *Repository) sendNoOccurrenceAlert(
	ctx context.Context,
	jobID string,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) {
	// Recheck inside the bounded callback: a save or fresh insert may
	// have restored scheduling after the quiescence write committed.
	current, err := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id: workflow.GetId(), UserId: workflow.GetUserId(),
	})
	if status.Code(err) == codes.NotFound || (err == nil && (current.GetGeneration() != generation || current.GetScheduleQuiescedAt() == "" || current.GetTerminatedAt() != "")) {
		loggerpkg.FromContext(ctx).Info("no-occurrence alert suppressed: scheduling already restored",
			zap.String("site", "executor.schedule_next_automatic_job"),
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", jobID),
		)
		return
	}
	//nolint:errcheck // The helper marshals only a fixed map of string values.
	payload, _ := notificationsmodel.CreateWorkflowsNotificationPayload(
		noOccurrenceAlertTitle,
		fmt.Sprintf(
			"Workflow '%s' had a cron schedule (%s in %s) with no future occurrence, so automatic scheduling stopped at that time. "+
				"Check the workflow's current status; if it is still stopped, update the schedule to resume automatic runs.",
			workflow.GetName(),
			workflow.GetCronExpression(),
			workflow.GetTimezone(),
		),
		workflow.GetId(),
	)
	occurrenceKey := "job:" + idempotency.CanonicalUUIDText(jobID)

	_, err = r.svc.Notifications.CreateNotification(ctx, &notificationspb.CreateNotificationRequest{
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
