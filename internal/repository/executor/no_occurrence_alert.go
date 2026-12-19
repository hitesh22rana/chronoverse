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
// generation that could not schedule a successor. Already-recorded
// state is left alone; failure is returned so the claim retries rather
// than the stopped chain staying invisible.
func (r *Repository) recordScheduleQuiesced(
	ctx context.Context,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) error {
	if workflow.GetScheduleQuiescedAt() != "" && generation == workflow.GetGeneration() {
		return nil
	}
	if r.svc == nil || r.svc.Workflows == nil {
		return status.Error(codes.FailedPrecondition, "workflows service is not configured")
	}
	_, err := r.svc.Workflows.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id:         workflow.GetId(),
		UserId:     workflow.GetUserId(),
		Generation: generation,
		Quiesced:   true,
	})
	return err
}

// clearScheduleQuiesced clears recorded quiescence after a successor is
// scheduled for the current generation.
func (r *Repository) clearScheduleQuiesced(
	ctx context.Context,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	generation int64,
) error {
	if workflow.GetScheduleQuiescedAt() == "" {
		return nil
	}
	if r.svc == nil || r.svc.Workflows == nil {
		return status.Error(codes.FailedPrecondition, "workflows service is not configured")
	}
	_, err := r.svc.Workflows.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id:         workflow.GetId(),
		UserId:     workflow.GetUserId(),
		Generation: generation,
		Quiesced:   false,
	})
	return err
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
	if err := r.recordScheduleQuiesced(ctx, workflow, generation); err != nil {
		return err
	}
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
		r.sendNoOccurrenceAlert(alertCtx, jobID, workflow)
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

	_, err := r.svc.Notifications.CreateNotification(ctx, &notificationspb.CreateNotificationRequest{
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
