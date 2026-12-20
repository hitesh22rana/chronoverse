package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/cronschedule"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const rescheduleWorkflowExpirationTimeout = 5 * time.Minute

func (r *Repository) rescheduleWorkflow(parentCtx context.Context, workflowEvent *workflowsmodel.WorkflowEvent) error {
	workflowID := workflowEvent.ID
	userID := workflowEvent.UserID

	ctx, err := r.withAuthorization(parentCtx)
	if err != nil {
		return err
	}

	workflow, err := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{Id: workflowID})
	if err != nil {
		return err
	}

	if isStaleWorkflowEvent(workflow, workflowEvent) {
		return nil
	}

	if workflow.GetTerminatedAt() != "" {
		return status.Error(codes.FailedPrecondition, "workflow is already terminated")
	}
	if workflow.GetBuildStatus() != workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		return nil
	}

	lockKey := fmt.Sprintf("%s:%s:%s", lockKeyPrefix, workflowsmodel.ActionReschedule.ToString(), workflowID)
	return r.withLifecycleLock(ctx, lockKey, rescheduleWorkflowExpirationTimeout, func(ctx context.Context) error {
		// A schedule change takes effect from the next occurrence strictly
		// after now; occurrences under the old schedule are not replayed.
		scheduledAt, nextErr := nextCronOccurrence(workflow.GetCronExpression(), workflow.GetTimezone(), time.Now())
		if nextErr != nil {
			if errors.Is(nextErr, cronschedule.ErrNoOccurrence) {
				return r.alertNoOccurrenceSchedule(ctx, workflow, "workflow.reschedule", workflowEvent.EventKey, nextErr)
			}
			return nextErr
		}
		_, err := r.svc.Jobs.ScheduleJob(ctx, &jobspb.ScheduleJobRequest{
			WorkflowId:         workflowID,
			UserId:             userID,
			ScheduledAt:        scheduledAt,
			Trigger:            jobsmodel.JobTriggerAutomatic.ToString(),
			IdempotencyKey:     idempotency.AutomaticScheduleEventKey(workflowEvent.EventKey),
			WorkflowGeneration: workflowEvent.Generation,
		})
		if status.Code(err) == codes.FailedPrecondition {
			return nil
		}
		if err != nil {
			return err
		}

		return nil // fresh-insert clear happens in ScheduleJob tx
	})
}
