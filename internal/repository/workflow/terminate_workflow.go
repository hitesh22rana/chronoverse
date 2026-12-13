package workflow

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/joblogevents"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	terminateWorkflowExpirationTimeout = 5 * time.Minute
	canceledJobLogReplayTimeout        = 2 * time.Minute
	containerCleanupAttemptTimeout     = 3 * time.Minute
)

// cancelJobs marks the workflow jobs as canceled and returns the jobs that need container cleanup.
func (r *Repository) cancelJobs(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID string,
	jobs *jobspb.ListJobsResponse,
	excludedJobIDs map[string]struct{},
) ([]*jobspb.JobsResponse, error) {
	cleanupJobs := make([]*jobspb.JobsResponse, 0, len(jobs.GetJobs()))

	for _, job := range jobs.GetJobs() {
		if _, ok := excludedJobIDs[job.GetId()]; ok {
			continue
		}

		reason := terminalreason.WorkflowUpdated
		if workflow.GetTerminatedAt() != "" {
			reason = terminalreason.WorkflowTerminated
		}
		cancelSnapshot, err := r.cancelJobRecord(parentCtx, job.GetId(), reason.String(), workflow.GetGeneration())
		if err != nil {
			return nil, err
		}
		if cancelSnapshot == nil || (cancelSnapshot.GetPreviousStatus() != jobsmodel.JobStatusPending.ToString() &&
			cancelSnapshot.GetPreviousStatus() != jobsmodel.JobStatusQueued.ToString() &&
			cancelSnapshot.GetPreviousStatus() != jobsmodel.JobStatusRunning.ToString()) {
			continue
		}

		r.sendJobCanceledNotification(parentCtx, userID, workflow, job)
		if workflow.GetKind() == workflowsmodel.KindContainer.ToString() && cancelSnapshot.GetContainerId() != "" {
			cleanupJobs = append(cleanupJobs, &jobspb.JobsResponse{
				Id:              cancelSnapshot.GetId(),
				WorkflowId:      workflow.GetId(),
				ContainerId:     cancelSnapshot.GetContainerId(),
				Status:          jobsmodel.JobStatusCanceled.ToString(),
				Attempts:        cancelSnapshot.GetAttempt(),
				RuntimeNodeId:   cancelSnapshot.GetRuntimeNodeId(),
				RuntimeEndpoint: cancelSnapshot.GetRuntimeEndpoint(),
				RuntimeInstance: cancelSnapshot.GetRuntimeInstance(), IntentId: cancelSnapshot.GetIntentId(),
			})
		}
	}

	return cleanupJobs, nil
}

//nolint:nilnil // A stale/missing cancellation is an effect-idempotent no-op.
func (r *Repository) cancelJobRecord(parentCtx context.Context, jobID, terminalReasonCode string, generation int64) (*jobspb.CancelJobResponse, error) {
	ctx, err := r.withAuthorization(parentCtx)
	if err != nil {
		return nil, err
	}

	res, err := r.svc.Jobs.CancelJob(ctx, &jobspb.CancelJobRequest{
		Id:                 jobID,
		CommandId:          idempotency.JobCancelCommandID(jobID, generation, terminalReasonCode),
		TerminalReasonCode: terminalReasonCode,
		WorkflowGeneration: generation,
	})
	if err != nil {
		if status.Code(err) == codes.FailedPrecondition || status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	return res, nil
}

func (r *Repository) sendJobCanceledNotification(
	parentCtx context.Context,
	userID string,
	workflow *workflowspb.GetWorkflowByIDResponse,
	job *jobspb.JobsResponse,
) {
	// Detached context for notifications; ignores cancellation.
	notificationCtx, err := r.withAuthorization(context.WithoutCancel(parentCtx))
	if err != nil {
		return
	}

	//nolint:errcheck // Ignore the error as we don't want to block the job execution.
	go r.sendNotification(
		notificationCtx,
		userID,
		workflow.GetId(),
		job.GetId(),
		"Job Canceled",
		"Job has been canceled",
		notificationsmodel.KindWebInfo.ToString(),
		notificationsmodel.EntityJob.ToString(),
		"",
	)
}

func (r *Repository) sendWorkflowTerminatedNotification(
	parentCtx context.Context,
	userID string,
	workflow *workflowspb.GetWorkflowByIDResponse,
	workflowEvent *workflowsmodel.WorkflowEvent,
) {
	// Detached context for notifications; ignores cancellation.
	notificationCtx, err := r.withAuthorization(context.WithoutCancel(parentCtx))
	if err != nil {
		return
	}

	//nolint:errcheck // Ignore the error as we don't want to block the workflow execution.
	go r.sendNotification(
		notificationCtx,
		userID,
		workflow.GetId(),
		"",
		"Workflow Terminated",
		fmt.Sprintf("Workflow '%s' has been terminated.", workflow.GetName()),
		notificationsmodel.KindWebInfo.ToString(),
		notificationsmodel.EntityWorkflow.ToString(),
		workflowEvent.EventKey,
	)
}

func shouldCleanupJobContainer(workflow *workflowspb.GetWorkflowByIDResponse, job *jobspb.JobsResponse) bool {
	return workflow.GetKind() == workflowsmodel.KindContainer.ToString() && job.GetContainerId() != ""
}

func (r *Repository) cleanupCanceledJobContainers(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	jobs []*jobspb.JobsResponse,
) error {
	var firstErr error
	for _, job := range jobs {
		if err := r.cleanupCanceledJobContainer(parentCtx, workflow, job); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		}
	}

	return firstErr
}

func (r *Repository) cleanupCanceledJobContainer(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	job *jobspb.JobsResponse,
) (
	cleanupErr error,
) {
	defer func() {
		if errors.Is(cleanupErr, context.Canceled) || errors.Is(cleanupErr, context.DeadlineExceeded) {
			cleanupErr = status.FromContextError(cleanupErr).Err()
		}
	}()
	parentCtx, cancel := context.WithTimeout(parentCtx, containerCleanupAttemptTimeout)
	defer cancel()
	if err := parentCtx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if !shouldCleanupJobContainer(workflow, job) {
		return nil
	}

	authCtx, err := r.withAuthorization(parentCtx)
	if err != nil {
		return err
	}
	receiptRequest, err := r.cleanupReceiptRequest(authCtx, job)
	if err != nil {
		return err
	}
	// Recheck after admission: an in-flight receipt write may have raced the attempt grant.
	receipt, err := r.svc.Jobs.GetContainerCleanupReceipt(authCtx, receiptRequest)
	if err != nil {
		return err
	}
	if receipt.GetCompleted() {
		return nil
	}
	csvc, err := r.containerSvcForJob(job)
	if err != nil {
		return err
	}
	if identityErr := verifyCleanupRuntime(parentCtx, csvc, receiptRequest.GetRuntimeInstance()); identityErr != nil {
		return identityErr
	}
	var capturedLogs uint64
	if cleanupErr := r.removeCanceledJobContainer(parentCtx, csvc, workflow, job, &capturedLogs); cleanupErr != nil {
		return cleanupErr
	}
	if identityErr := verifyCleanupRuntime(parentCtx, csvc, receiptRequest.GetRuntimeInstance()); identityErr != nil {
		return identityErr
	}
	receiptRequest.CapturedLogs = capturedLogs
	_, err = r.svc.Jobs.RecordContainerCleanupReceipt(authCtx, receiptRequest)
	return err
}

func (r *Repository) replayCanceledJobContainerLogs(
	parentCtx context.Context,
	csvc ContainerSvc,
	workflow *workflowspb.GetWorkflowByIDResponse,
	job *jobspb.JobsResponse,
	capturedLogs *uint64,
) error {
	if !workflow.GetLogRetention() {
		// Canceled containers are already terminated before replay, so no
		// stream needs draining when retention is disabled.
		return nil
	}
	ctx, cancel := context.WithTimeout(parentCtx, canceledJobLogReplayTimeout)
	defer cancel()

	logs, errs, err := csvc.Logs(ctx, job.GetContainerId())
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil
		}
		return err
	}

	for logs != nil || errs != nil {
		select {
		case log, ok := <-logs:
			if !ok {
				logs = nil
				continue
			}
			if log == nil {
				continue
			}
			*capturedLogs++
			if err := r.publishCanceledJobLog(ctx, workflow, job, log); err != nil {
				return err
			}
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if status.Code(err) == codes.NotFound {
				return nil
			}
			return err
		case <-ctx.Done():
			// Preserve caller cancellation separately from the replay deadline.
			return status.FromContextError(ctx.Err()).Err()
		}
	}

	return nil
}

func (r *Repository) containerSvcForJob(job *jobspb.JobsResponse) (ContainerSvc, error) {
	if job.GetRuntimeEndpoint() == "" {
		return nil, status.Error(codes.Unavailable, "container job has no runtime endpoint")
	}
	return r.containerSvcForRuntime(job.GetRuntimeNodeId(), job.GetRuntimeEndpoint())
}

func (r *Repository) publishCanceledJobLog(
	ctx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	job *jobspb.JobsResponse,
	log *jobsmodel.JobLog,
) error {
	if log == nil || !workflow.GetLogRetention() {
		return nil
	}

	timestamp := log.Timestamp
	if timestamp.IsZero() {
		timestamp = time.Now().UTC()
	}
	event := &jobsmodel.JobLogEvent{
		EventKey:    idempotency.LogEventKey(job.GetId(), log.Stream, log.SequenceNum, job.GetAttempts()),
		JobID:       job.GetId(),
		WorkflowID:  workflow.GetId(),
		UserID:      workflow.GetUserId(),
		Message:     log.Message,
		TimeStamp:   timestamp,
		SequenceNum: log.SequenceNum,
		Stream:      log.Stream,
	}
	record, err := joblogevents.KafkaRecord(event)
	if err != nil {
		return err
	}
	if r.kfk == nil {
		return status.Error(codes.FailedPrecondition, "kafka client is not configured")
	}
	if err := r.kfk.ProduceSync(ctx, record).FirstErr(); err != nil {
		return status.Errorf(codes.Unavailable, "failed to publish canceled job log: %v", err)
	}

	return nil
}

func (r *Repository) cleanupJobsWithStatus(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID,
	status string,
) error {
	cursor := ""
	var firstErr error
	for {
		ctx, err := r.withAuthorization(parentCtx)
		if err != nil {
			return err
		}

		jobs, err := r.svc.Jobs.ListJobs(ctx, &jobspb.ListJobsRequest{
			WorkflowId: workflow.GetId(),
			UserId:     userID,
			Cursor:     cursor,
			Filters: &jobspb.ListJobsFilters{
				Status: status,
			},
		})
		if err != nil {
			return err
		}

		for _, job := range jobs.GetJobs() {
			if err := r.cleanupCanceledJobContainer(parentCtx, workflow, job); err != nil {
				if firstErr == nil {
					firstErr = err
				}
			}
		}

		if jobs.GetCursor() == "" {
			return firstErr
		}

		cursor = jobs.GetCursor()
	}
}

// cancelJobs cancels the jobs of the workflow with the specified status.
func (r *Repository) cancelJobsWithStatus(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID,
	status string,
) error {
	return r.cancelJobsWithStatusExcept(parentCtx, workflow, userID, status)
}

func (r *Repository) cancelJobsWithStatusExcept(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID,
	status string,
	excludedJobIDs ...string,
) error {
	return r.cancelJobsWithStatusAndTriggerExcept(parentCtx, workflow, userID, status, "", excludedJobIDs...)
}

func (r *Repository) cancelJobsWithStatusAndTriggerExcept(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID,
	status,
	trigger string,
	excludedJobIDs ...string,
) error {
	cleanupJobs, err := r.markJobsCanceledWithStatusAndTriggerExcept(
		parentCtx,
		workflow,
		userID,
		status,
		trigger,
		excludedJobIDs...,
	)
	if err != nil {
		return err
	}

	return r.cleanupCanceledJobContainers(parentCtx, workflow, cleanupJobs)
}

func (r *Repository) markJobsCanceledWithStatusAndTriggerExcept(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID,
	status,
	trigger string,
	excludedJobIDs ...string,
) ([]*jobspb.JobsResponse, error) {
	excluded := make(map[string]struct{}, len(excludedJobIDs))
	for _, id := range excludedJobIDs {
		if id != "" {
			excluded[id] = struct{}{}
		}
	}

	var cleanupJobs []*jobspb.JobsResponse

	cursor := ""
	for {
		ctx, err := r.withAuthorization(parentCtx)
		if err != nil {
			return nil, err
		}

		jobs, err := r.svc.Jobs.ListJobs(ctx, &jobspb.ListJobsRequest{
			WorkflowId: workflow.GetId(),
			UserId:     userID,
			Cursor:     cursor,
			Filters: &jobspb.ListJobsFilters{
				Status:  status,
				Trigger: trigger,
			},
		})
		if err != nil {
			return nil, err
		}

		if len(jobs.GetJobs()) == 0 {
			break
		}

		canceledJobs, err := r.cancelJobs(ctx, workflow, userID, jobs, excluded)
		if err != nil {
			return nil, err
		}
		cleanupJobs = append(cleanupJobs, canceledJobs...)

		if jobs.GetCursor() == "" {
			break
		}

		cursor = jobs.GetCursor()
	}

	return cleanupJobs, nil
}

// markRunningJobsCanceled marks the running jobs of the workflow as canceled.
func (r *Repository) markRunningJobsCanceled(
	parentCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	userID string,
) ([]*jobspb.JobsResponse, error) {
	var cleanupJobs []*jobspb.JobsResponse

	cursor := ""
	for {
		ctx, err := r.withAuthorization(parentCtx)
		if err != nil {
			return nil, err
		}

		jobs, err := r.svc.Jobs.ListJobs(ctx, &jobspb.ListJobsRequest{
			WorkflowId: workflow.GetId(),
			UserId:     userID,
			Cursor:     cursor,
			Filters: &jobspb.ListJobsFilters{
				Status: jobsmodel.JobStatusRunning.ToString(),
			},
		})
		if err != nil {
			return nil, err
		}

		if len(jobs.GetJobs()) == 0 {
			break
		}

		jobsToCancel := make([]*jobspb.JobsResponse, 0, len(jobs.GetJobs()))

		for _, job := range jobs.GetJobs() {
			if job.GetStartedAt() == "" {
				jobsToCancel = append(jobsToCancel, job)
				continue
			}

			if _, parseError := time.Parse(time.RFC3339Nano, job.GetStartedAt()); parseError != nil {
				continue
			}

			jobsToCancel = append(jobsToCancel, job)
		}

		canceledJobs, err := r.cancelJobs(ctx, workflow, userID, &jobspb.ListJobsResponse{
			Jobs:   jobsToCancel,
			Cursor: jobs.GetCursor(),
		}, nil)
		if err != nil {
			return nil, err
		}
		cleanupJobs = append(cleanupJobs, canceledJobs...)

		if jobs.GetCursor() == "" {
			break
		}

		cursor = jobs.GetCursor()
	}

	return cleanupJobs, nil
}

// terminate workflow terminates the workflow.
func (r *Repository) terminateWorkflow(parentCtx context.Context, workflowEvent *workflowsmodel.WorkflowEvent) error {
	workflowID := workflowEvent.ID
	userID := workflowEvent.UserID

	ctx, err := r.withAuthorization(parentCtx)
	if err != nil {
		return err
	}

	workflow, err := r.svc.Workflows.GetWorkflowByID(ctx, &workflowspb.GetWorkflowByIDRequest{
		Id: workflowID,
	})
	if err != nil {
		return err
	}

	if isStaleWorkflowEvent(workflow, workflowEvent) {
		return nil
	}

	lockKey := fmt.Sprintf(
		"%s:%s:%s",
		lockKeyPrefix,
		workflowsmodel.ActionTerminate.ToString(),
		workflowID,
	)
	return r.withLifecycleLock(ctx, lockKey, terminateWorkflowExpirationTimeout, func(ctx context.Context) error {
		cleanupJobs, err := r.markRunningJobsCanceled(ctx, workflow, userID)
		if err != nil {
			return err
		}

		pendingCleanupJobs, err := r.markJobsCanceledWithStatusAndTriggerExcept(
			ctx,
			workflow,
			userID,
			jobsmodel.JobStatusPending.ToString(),
			"",
		)
		if err != nil {
			return err
		}
		cleanupJobs = append(cleanupJobs, pendingCleanupJobs...)

		queuedCleanupJobs, err := r.markJobsCanceledWithStatusAndTriggerExcept(
			ctx,
			workflow,
			userID,
			jobsmodel.JobStatusQueued.ToString(),
			"",
		)
		if err != nil {
			return err
		}
		cleanupJobs = append(cleanupJobs, queuedCleanupJobs...)

		if err := r.cleanupCanceledJobContainers(ctx, workflow, cleanupJobs); err != nil {
			return err
		}

		// Retry container cleanup after active jobs have been moved to CANCELED so
		// one stale cleanup failure cannot leave other active jobs runnable.
		if err := r.cleanupJobsWithStatus(ctx, workflow, userID, jobsmodel.JobStatusCanceled.ToString()); err != nil {
			return err
		}

		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		r.sendWorkflowTerminatedNotification(ctx, userID, workflow, workflowEvent)

		return nil
	})
}

func (r *Repository) cleanupReceiptRequest(
	ctx context.Context,
	job *jobspb.JobsResponse,
) (*jobspb.ContainerCleanupReceiptRequest, error) {
	instanceID, intentID := job.GetRuntimeInstance(), job.GetIntentId()
	if instanceID == "" || intentID == "" {
		intentResult, lookupErr := r.svc.Jobs.GetContainerIntent(ctx, &jobspb.ContainerIntentCommand{JobId: job.GetId(), ContainerId: job.GetContainerId()})
		if lookupErr != nil {
			return nil, lookupErr
		}
		intent := intentResult.GetIntent()
		if intent.GetRuntimeNodeId() != job.GetRuntimeNodeId() || intent.GetRuntimeEndpoint() != job.GetRuntimeEndpoint() {
			return nil, status.Error(codes.Unavailable, "cleanup routing differs from intent")
		}
		instanceID, intentID = intent.GetRuntimeInstance(), intent.GetId()
	}
	receiptRequest := &jobspb.ContainerCleanupReceiptRequest{JobId: job.GetId(), ContainerId: job.GetContainerId(), RuntimeInstance: instanceID, IntentId: intentID}

	return receiptRequest, nil
}

func verifyCleanupRuntime(ctx context.Context, csvc ContainerSvc, expected string) error {
	instance, err := csvc.RuntimeInstance(ctx)
	if err != nil {
		return err
	}
	if instance != expected {
		return status.Error(codes.Unavailable, "cleanup daemon instance changed")
	}
	return nil
}

func (r *Repository) removeCanceledJobContainer(
	parentCtx context.Context,
	csvc ContainerSvc,
	workflow *workflowspb.GetWorkflowByIDResponse,
	job *jobspb.JobsResponse,
	capturedLogs *uint64,
) error {
	var err error
	if stopErr := csvc.Terminate(parentCtx, job.GetContainerId()); stopErr != nil {
		return stopErr
	}
	if err = parentCtx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if err = r.replayCanceledJobContainerLogs(parentCtx, csvc, workflow, job, capturedLogs); err != nil {
		loggerpkg.FromContext(parentCtx).Warn("failed to replay canceled job logs",
			zap.String("workflow_id", workflow.GetId()),
			zap.String("job_id", job.GetId()),
			zap.String("container_id", job.GetContainerId()),
			zap.Error(err),
		)
		return err
	}

	if err = parentCtx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	return csvc.Remove(parentCtx, job.GetContainerId())
}
