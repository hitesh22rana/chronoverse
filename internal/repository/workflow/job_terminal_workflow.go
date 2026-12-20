package workflow

import (
	"context"
	"fmt"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

func (r *Repository) handleJobCompleted(ctx context.Context, workflowEvent *workflowsmodel.WorkflowEvent) error {
	authCtx, workflow, err := r.loadWorkflowForTerminalJobEvent(ctx, workflowEvent)
	if err != nil || workflow == nil {
		return err
	}

	if _, err = r.svc.Workflows.ResetWorkflowConsecutiveJobFailuresCount(authCtx, &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
		Id:     workflow.GetId(),
		UserId: workflow.GetUserId(),
		JobId:  workflowEvent.JobID,
	}); err != nil {
		if status.Code(err) != codes.NotFound {
			return err
		}
	}

	return r.sendNotification(
		authCtx,
		workflow.GetUserId(),
		workflow.GetId(),
		workflowEvent.JobID,
		"Job Execution Completed",
		fmt.Sprintf("Job execution completed successfully for workflow '%s'.", workflow.GetName()),
		notificationsmodel.KindWebSuccess.ToString(),
		notificationsmodel.EntityJob.ToString(),
		"",
	)
}

func (r *Repository) handleJobFailed(ctx context.Context, workflowEvent *workflowsmodel.WorkflowEvent) error {
	authCtx, workflow, err := r.loadWorkflowForTerminalJobEvent(ctx, workflowEvent)
	if err != nil || workflow == nil {
		return err
	}

	// Only user workload failures count toward auto-termination. The event
	// carries the failure kind written by the same transaction that settled
	// the job, and a system failure (corrupt or foreign ciphertext,
	// infrastructure fault) says nothing about the workflow's health:
	// counting it would let a lost key terminate healthy workflows after
	// the threshold. Superseded generations are not filtered here: the
	// repository replays a recorded threshold first (so a termination alert
	// lost to a publish failure is recovered even after revival) and only
	// then fences the increment on the claim generation.
	// A generation-less failure event (no claim generation recorded) cannot be
	// fenced by the repository, whose request requires a positive generation.
	// Skip the counter and keep the notification instead of committing the
	// event as a non-retryable invalid request.
	thresholdReached := false
	if workflowEvent.FailureKind != jobsmodel.FailureKindSystem.ToString() && workflowEvent.Generation > 0 {
		res, err := r.svc.Workflows.IncrementWorkflowConsecutiveJobFailuresCount(authCtx, &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
			Id:         workflow.GetId(),
			UserId:     workflow.GetUserId(),
			JobId:      workflowEvent.JobID,
			Generation: workflowEvent.Generation,
		})
		if err != nil {
			if status.Code(err) != codes.NotFound {
				return err
			}
		} else {
			thresholdReached = res.GetThresholdReached()
		}
	}

	if notifyErr := r.sendNotification(
		authCtx,
		workflow.GetUserId(),
		workflow.GetId(),
		workflowEvent.JobID,
		"Job Execution Failed",
		fmt.Sprintf("Job execution failed for workflow '%s'. Please check the logs for more details.", workflow.GetName()),
		notificationsmodel.KindWebError.ToString(),
		notificationsmodel.EntityJob.ToString(),
		"",
	); notifyErr != nil {
		return notifyErr
	}

	if !thresholdReached {
		return nil
	}

	return r.sendNotification(
		authCtx,
		workflow.GetUserId(),
		workflow.GetId(),
		workflowEvent.JobID,
		"Workflow Terminated",
		// Replay may follow an edit to the limit. Only the threshold decision is durable.
		fmt.Sprintf("Workflow '%s' was terminated after reaching its consecutive failure limit.", workflow.GetName()),
		notificationsmodel.KindWebAlert.ToString(),
		notificationsmodel.EntityWorkflow.ToString(),
		workflowEvent.JobID,
	)
}

func (r *Repository) loadWorkflowForTerminalJobEvent(
	ctx context.Context,
	workflowEvent *workflowsmodel.WorkflowEvent,
) (context.Context, *workflowspb.GetWorkflowMetadataResponse, error) {
	if workflowEvent.JobID == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "missing job ID for terminal job event")
	}

	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return nil, nil, err
	}

	workflow, err := r.svc.Workflows.GetWorkflowMetadata(authCtx, &workflowspb.GetWorkflowMetadataRequest{
		Id: workflowEvent.ID,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			loggerpkg.FromContext(ctx).Warn("terminal job event references missing workflow",
				zap.String("workflow_id", workflowEvent.ID),
				zap.String("job_id", workflowEvent.JobID),
				zap.String("action", workflowEvent.Action.ToString()),
			)
			return authCtx, nil, nil
		}
		return nil, nil, err
	}

	if !eventOwnerMatches(workflow, workflowEvent) {
		return authCtx, nil, nil
	}

	return authCtx, workflow, nil
}
