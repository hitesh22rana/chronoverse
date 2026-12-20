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

	// The event must name the workflow's owner: ScheduleJob fences on
	// the event user, but quiescence recording uses the metadata
	// owner, so a mismatched event could otherwise mark (and alert)
	// a workflow it does not own. Drop it like stale work.
	if userID == "" || userID != workflow.GetUserId() {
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
		// Ownership was validated above; the job still fences on the
		// event's user and generation.
		_, err := r.scheduleOrQuiesce(ctx, workflow, workflowID, userID, workflowEvent.Generation,
			"workflow.reschedule", workflowEvent.EventKey, idempotency.AutomaticScheduleEventKey(workflowEvent.EventKey))
		return err
	})
}
