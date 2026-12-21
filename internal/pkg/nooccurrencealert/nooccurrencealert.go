// Package nooccurrencealert records authoritative schedule quiescence
// when a workflow's cron schedule has no future occurrence, then
// dispatches the best-effort user alert. It is shared by the workflow
// worker (build/reschedule sites) and the execution worker (successor
// scheduling) so both record, log and alert identically; each caller
// supplies its own lazily created dispatcher, log identity and
// deterministic keys.
//
// Notifications are best-effort system-wide: a failed, unconfigured or
// saturated attempt is logged and dropped. The server-recorded
// schedule_quiesced_at shown in the dashboard is the durable signal
// when the alert is lost. Recording failure, by contrast, is returned
// so the caller retries rather than the stopped chain staying
// invisible.
package nooccurrencealert

import (
	"context"
	"fmt"
	"slices"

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

// Title is the user-visible alert for a schedule that can never fire
// again, identical whichever worker ends the chain.
const Title = "Workflow Schedule Has No Occurrence"

// Workflow is the workflow identity the alert reads. Both the
// payload-bearing and payload-free workflow responses satisfy it.
type Workflow interface {
	GetId() string
	GetUserId() string
	GetName() string
	GetSchedule() *workflowspb.Schedule
}

// Params carries one site's quiescence recording and alert attempt.
type Params struct {
	// Workflows records quiescence and serves the pre-send recheck.
	// A nil client fails recording with FailedPrecondition.
	Workflows workflowspb.WorkflowsServiceClient
	// Notifications receives the alert. Nil logs and drops it after
	// quiescence is recorded.
	Notifications notificationspb.NotificationsServiceClient
	// Dispatcher returns the caller's bounded asynchronous alert
	// dispatcher. It is called only when an alert is dispatched, so
	// per-repository lazy creation is preserved.
	Dispatcher func() *alertdispatch.Dispatcher
	Workflow   Workflow
	// Generation is the generation quiescence is recorded for and
	// the recheck fences on.
	Generation int64
	// Site names the scheduling site in every log line.
	Site string
	// JobID, when set (execution worker), is logged as job_id on
	// every line and workflow_generation only on the quiesced
	// warning. When empty (workflow worker), workflow_generation is
	// logged on every line instead.
	JobID string
	// SchedulingKey is the deterministic automatic-scheduling
	// identity quiescence is recorded under: an identity already
	// accepted as a job must not quiesce or alert on redelivery.
	SchedulingKey string
	// OccurrenceKey is the deterministic notification-key component
	// for this ending of the chain, so a retry deduplicates instead
	// of alerting twice.
	OccurrenceKey string
	// Cause, when set, is logged as the error on the quiesced
	// warning.
	Cause error
}

// Record persists authoritative quiescence for the generation under
// the deterministic scheduling identity, and reports whether
// quiescence is recorded for the generation (applied). Applied is
// false when fenced (stale generation, terminated, non-completed
// build) or when the identity was already accepted as a job on an
// earlier delivery: neither outcome may alert.
func Record(
	ctx context.Context,
	workflows workflowspb.WorkflowsServiceClient,
	workflowID, userID string,
	generation int64,
	schedulingKey string,
) (bool, error) {
	if workflows == nil {
		return false, status.Error(codes.FailedPrecondition, "workflows service is not configured")
	}
	res, err := workflows.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id:                       workflowID,
		UserId:                   userID,
		Generation:               generation,
		SchedulingIdempotencyKey: schedulingKey,
	})
	if err != nil {
		return false, err
	}
	return res.GetApplied(), nil
}

// Alert records quiescence, then dispatches the best-effort user
// alert asynchronously under the deterministic occurrence key, off
// the scheduling path. Only a recording failure is returned.
func Alert(ctx context.Context, params *Params) error {
	logger := loggerpkg.FromContext(ctx)
	workflow := params.Workflow
	identity := []zap.Field{
		zap.String("site", params.Site),
		zap.String("workflow_id", workflow.GetId()),
	}
	if params.JobID != "" {
		identity = append(identity, zap.String("job_id", params.JobID))
	} else {
		identity = append(identity, zap.Int64("workflow_generation", params.Generation))
	}
	schedule := []zap.Field{
		zap.String("cron_expression", workflow.GetSchedule().GetCronExpression()),
		zap.String("timezone", workflow.GetSchedule().GetTimezone()),
	}

	applied, err := Record(ctx, params.Workflows, workflow.GetId(), workflow.GetUserId(), params.Generation, params.SchedulingKey)
	if err != nil {
		return err
	}
	if !applied {
		// Fenced or already accepted as a job on an earlier
		// delivery: scheduling state did not stop, so no alert.
		logger.Info("no-occurrence quiescence not applied; alert not sent", identity...)
		return nil
	}
	quiesced := slices.Clone(identity)
	if params.JobID != "" {
		quiesced = append(quiesced, zap.Int64("workflow_generation", params.Generation))
	}
	quiesced = append(quiesced, schedule...)
	if params.Cause != nil {
		quiesced = append(quiesced, zap.Error(params.Cause))
	}
	logger.Warn("cron schedule has no occurrence; automatic scheduling quiesced", quiesced...)
	if params.Notifications == nil {
		logger.Warn("no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced",
			slices.Concat(identity, schedule)...)
		return nil
	}
	dispatched := params.Dispatcher().Dispatch(ctx, func(alertCtx context.Context) {
		send(alertCtx, params, logger, identity, schedule)
	})
	if !dispatched {
		logger.Warn("no-occurrence alert dropped: alert dispatcher saturated; automatic scheduling remains quiesced", identity...)
	}
	return nil
}

// send makes the direct alert attempt (async, bounded by the
// dispatcher). AlreadyExists means this ending's deterministic alert
// was already recorded: the effect exists, so it is complete. Any
// other failure is logged and dropped.
func send(ctx context.Context, params *Params, logger *zap.Logger, identity, schedule []zap.Field) {
	workflow := params.Workflow
	// Recheck inside the bounded callback: a save or fresh insert may
	// have restored scheduling after the quiescence write committed.
	current, err := params.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id: workflow.GetId(), UserId: workflow.GetUserId(),
	})
	if status.Code(err) == codes.NotFound || (err == nil && (current.GetGeneration() != params.Generation || current.GetScheduleQuiescedAt() == "" || current.GetTerminatedAt() != "")) {
		logger.Info("no-occurrence alert not sent: quiesced state no longer current", identity...)
		return
	}
	//nolint:errcheck // The helper marshals only a fixed map of string values.
	payload, _ := notificationsmodel.CreateWorkflowsNotificationPayload(
		Title,
		fmt.Sprintf(
			"Workflow '%s' had a cron schedule (%s in %s) with no future occurrence, so automatic scheduling stopped at that time. "+
				"Check the workflow's current status; if it is still stopped, update the schedule to resume automatic runs.",
			workflow.GetName(),
			workflow.GetSchedule().GetCronExpression(),
			workflow.GetSchedule().GetTimezone(),
		),
		workflow.GetId(),
	)
	_, err = params.Notifications.CreateNotification(ctx, &notificationspb.CreateNotificationRequest{
		UserId:  workflow.GetUserId(),
		Kind:    notificationsmodel.KindWebAlert.ToString(),
		Payload: payload,
		IdempotencyKey: idempotency.WorkflowNotificationEventKey(
			workflow.GetId(),
			Title,
			params.OccurrenceKey,
		),
	})
	if err == nil || status.Code(err) == codes.AlreadyExists {
		return
	}
	logger.Warn("no-occurrence alert failed; automatic scheduling remains quiesced",
		slices.Concat(identity, schedule, []zap.Field{
			zap.String("error_code", status.Code(err).String()),
			zap.Error(err),
		})...)
}
