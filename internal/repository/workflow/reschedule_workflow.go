package workflow

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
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
		// The job fences on the event's user and generation, not the
		// workflow owner's: a mismatched event must fail the fence
		// rather than schedule for the owner.
		_, err := r.scheduleOrQuiesce(ctx, workflow, workflowID, userID, workflowEvent.Generation,
			"workflow.reschedule", workflowEvent.EventKey, idempotency.AutomaticScheduleEventKey(workflowEvent.EventKey))
		return err
	})
}
