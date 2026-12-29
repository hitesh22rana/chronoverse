package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/hitesh22rana/wallcron"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	analyticsmodel "github.com/hitesh22rana/chronoverse/internal/model/analytics"
	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	retrypkg "github.com/hitesh22rana/chronoverse/internal/pkg/retry"
	"github.com/hitesh22rana/chronoverse/internal/pkg/scheduleerror"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	buildWorkflowDefaultExpirationTimeout = 5 * time.Minute
	defaultImagePrefetchMaxFanout         = 8
	defaultImagePrefetchTimeout           = 10 * time.Minute
)

var transientBuildRetryErrorCodes = []codes.Code{
	codes.Canceled,
	codes.DeadlineExceeded,
	codes.Internal,
	codes.ResourceExhausted,
	codes.Unavailable,
}

// buildWorkflow executes the build workflow.
func (r *Repository) buildWorkflow(parentCtx context.Context, workflowEvent *workflowsmodel.WorkflowEvent) error {
	workflowID := workflowEvent.ID
	occurrenceKey := workflowEvent.EventKey
	scheduleIdempotencyKey := idempotency.AutomaticScheduleEventKey(occurrenceKey)

	ctx, err := r.withAuthorization(parentCtx)
	if err != nil {
		return err
	}

	// Detached context for notifications; ignores cancellation.
	//nolint:errcheck // Ignore the error as we don't want to block the workflow build process
	notificationCtx, _ := r.withAuthorization(context.Background())

	// Lifecycle gates run on payload-free metadata first, so stale or
	// terminated build events are identified without depending on payload
	// decryption. The full workflow is fetched only when a build step runs.
	_, proceed, err := r.checkBuildLifecycle(ctx, workflowID, workflowEvent, scheduleIdempotencyKey)
	if err != nil || !proceed {
		return err
	}

	lockKey := fmt.Sprintf(
		"%s:%s:%s",
		lockKeyPrefix,
		workflowsmodel.ActionBuild.ToString(),
		workflowID,
	)
	return r.withLifecycleLock(ctx, lockKey, buildWorkflowDefaultExpirationTimeout, func(ctx context.Context) error {
		return r.runBuildUnderLock(ctx, parentCtx, notificationCtx, workflowID, workflowEvent, scheduleIdempotencyKey, occurrenceKey)
	})
}

// runBuildUnderLock refreshes lifecycle state inside the build lock and runs
// the build side effects. Termination or completion may have landed after
// the pre-lock metadata read, so every gate is applied again here.
func (r *Repository) runBuildUnderLock(
	ctx, parentCtx, notificationCtx context.Context,
	workflowID string,
	workflowEvent *workflowsmodel.WorkflowEvent,
	scheduleIdempotencyKey, occurrenceKey string,
) error {
	// Refresh lifecycle state inside the lock: termination or completion
	// may have landed after the pre-lock metadata read.
	refreshed, proceed, refreshErr := r.checkBuildLifecycle(ctx, workflowID, workflowEvent, scheduleIdempotencyKey)
	if refreshErr != nil || !proceed {
		return refreshErr
	}

	// This handles the condition where the workflow is updated, since the schedule might be changed
	if err := r.cancelJobsWithStatus(ctx, refreshed, refreshed.GetUserId(), jobsmodel.JobStatusQueued.ToString()); err != nil {
		return err
	}

	if err := r.cancelJobsWithStatus(ctx, refreshed, refreshed.GetUserId(), jobsmodel.JobStatusPending.ToString()); err != nil {
		return err
	}

	if err := r.publishWorkflowBuildAnalytics(ctx, workflowID, refreshed); err != nil {
		return err
	}

	if !isBuildStepRequired(refreshed.GetKind()) {
		return r.completeSkippedWorkflowBuild(ctx, notificationCtx, refreshed, workflowEvent, scheduleIdempotencyKey, occurrenceKey)
	}

	workflow, err := r.svc.Workflows.GetWorkflowByID(ctx, &workflowspb.GetWorkflowByIDRequest{
		Id: workflowID,
	})
	if err != nil {
		if status.Code(err) == codes.DataLoss {
			// Persistent decryption failure: record the durable build
			// failure so this record commits and the partition can
			// progress, while execution stays fail-closed.
			return r.handleWorkflowBuildFailure(ctx, notificationCtx, refreshed, workflowEvent, occurrenceKey, err)
		}
		return err
	}
	if isStaleWorkflowEvent(workflow, workflowEvent) {
		return nil
	}
	if workflow.GetTerminatedAt() != "" {
		return status.Error(codes.FailedPrecondition, "workflow is already terminated")
	}
	if workflow.GetBuildStatus() == workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		_, err := r.scheduleOrQuiesce(ctx, workflow, workflow.GetId(), workflow.GetUserId(), workflow.GetGeneration(),
			"workflow.build_completed_schedule", occurrenceKey, scheduleIdempotencyKey)
		return err
	}
	if !isResumableWorkflowBuildStatus(workflow.GetBuildStatus()) {
		return nil
	}

	return r.buildContainerWorkflow(ctx, parentCtx, notificationCtx, workflow, workflowEvent, scheduleIdempotencyKey, occurrenceKey)
}

// checkBuildLifecycle fetches payload-free metadata and applies the build
// lifecycle gates. Stale generations and terminated workflows never proceed
// (stale reports proceed=false with no error), already-completed builds retry
// only the idempotent scheduling side effect, and non-resumable statuses
// stop. It reports whether the caller should continue to the build step.
func (r *Repository) checkBuildLifecycle(
	ctx context.Context,
	workflowID string,
	workflowEvent *workflowsmodel.WorkflowEvent,
	scheduleIdempotencyKey string,
) (workflowLifecycleMetadata, bool, error) {
	metadata, err := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id: workflowID,
	})
	if err != nil {
		return nil, false, err
	}

	if isStaleWorkflowEvent(metadata, workflowEvent) || !eventOwnerMatches(metadata, workflowEvent) {
		return nil, false, nil
	}

	if metadata.GetTerminatedAt() != "" {
		return nil, false, status.Error(codes.FailedPrecondition, "workflow is already terminated")
	}

	// If the build already completed, retry the automatic scheduling side effect
	// idempotently in case the previous delivery crashed after updating status.
	if metadata.GetBuildStatus() == workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		return nil, false, r.retryCompletedBuildSchedule(ctx, workflowID, metadata, workflowEvent, scheduleIdempotencyKey)
	}

	if !isResumableWorkflowBuildStatus(metadata.GetBuildStatus()) {
		return nil, false, nil
	}

	return metadata, true, nil
}

// isBuildStepRequired checks if the build step is required for the given kind.
func isBuildStepRequired(kind string) bool {
	switch kind {
	case workflowsmodel.KindHeartbeat.ToString():
		return false
	default:
		return true
	}
}

func isResumableWorkflowBuildStatus(buildStatus string) bool {
	return buildStatus == workflowsmodel.WorkflowBuildStatusQueued.ToString() ||
		buildStatus == workflowsmodel.WorkflowBuildStatusStarted.ToString()
}

func isTransientBuildRetryError(err error) bool {
	return slices.Contains(transientBuildRetryErrorCodes, status.Code(err))
}

func (r *Repository) updateWorkflowBuildStatus(
	ctx context.Context,
	workflowID,
	userID,
	buildStatus string,
	generation int64,
	resolvedImageRef,
	resolvedImageDigest string,
) (bool, error) {
	_, err := r.svc.Workflows.UpdateWorkflowBuildStatus(ctx, &workflowspb.UpdateWorkflowBuildStatusRequest{
		Id:                  workflowID,
		UserId:              userID,
		BuildStatus:         buildStatus,
		Generation:          generation,
		ResolvedImageRef:    resolvedImageRef,
		ResolvedImageDigest: resolvedImageDigest,
	})
	if err != nil {
		if status.Code(err) == codes.FailedPrecondition {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

func (r *Repository) completeWorkflowBuildAndSchedule(
	ctx context.Context,
	workflowID, userID string,
	generation int64,
	scheduleIdempotencyKey string,
	workflowEvent *workflowsmodel.WorkflowEvent,
	resolvedImageRef,
	resolvedImageDigest string,
) (*workflowspb.GetWorkflowMetadataResponse, bool, error) {
	updated, err := r.updateWorkflowBuildStatus(
		ctx,
		workflowID,
		userID,
		workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
		generation,
		resolvedImageRef,
		resolvedImageDigest,
	)
	if err != nil || !updated {
		return nil, false, err
	}

	workflow, schedulable, err := r.getSchedulableWorkflow(ctx, workflowID, workflowEvent)
	if err != nil || !schedulable {
		return nil, false, err
	}

	// scheduled=false (quiesced) suppresses the callers' scheduled
	// notice and image prefetch; recorded quiescence is the durable
	// signal.
	scheduled, err := r.scheduleOrQuiesce(ctx, workflow, workflow.GetId(), workflow.GetUserId(), workflow.GetGeneration(),
		"workflow.build_complete_and_schedule", workflowEvent.EventKey, scheduleIdempotencyKey)
	if err != nil || !scheduled {
		return nil, false, err
	}

	return workflow, true, nil
}

func (r *Repository) getSchedulableWorkflow(
	ctx context.Context,
	workflowID string,
	workflowEvent *workflowsmodel.WorkflowEvent,
) (
	*workflowspb.GetWorkflowMetadataResponse,
	bool,
	error,
) {
	workflow, err := r.svc.Workflows.GetWorkflowMetadata(ctx, &workflowspb.GetWorkflowMetadataRequest{
		Id: workflowID,
	})
	if err != nil {
		return nil, false, err
	}

	if isStaleWorkflowEvent(workflow, workflowEvent) || workflow.GetTerminatedAt() != "" {
		return nil, false, nil
	}

	return workflow, true, nil
}

// scheduleOrQuiesce schedules the automatic job at the next cron
// occurrence strictly after now, or records quiescence and alerts
// when the schedule can never occur again. It reports scheduled=false
// for that quiesced outcome or a FailedPrecondition from ScheduleJob
// (a generation race fenced the insert): neither accepted a job, so
// callers skip prefetch and the scheduled notice, while the nil error
// still acknowledges the stale event.
//
// workflowID, userID and generation are explicit rather than read
// from workflow: the reschedule site fences on the event's user and
// generation, which must not silently become the workflow owner's.
func (r *Repository) scheduleOrQuiesce(
	ctx context.Context,
	workflow workflowLifecycleMetadata,
	workflowID, userID string,
	generation int64,
	site, occurrenceKey, scheduleIdempotencyKey string,
) (bool, error) {
	scheduledAt, err := nextCronOccurrence(workflow.GetSchedule(), time.Now())
	if err != nil {
		if errors.Is(err, wallcron.ErrNoOccurrence) {
			return false, r.alertNoOccurrenceSchedule(ctx, workflow, site, occurrenceKey, err)
		}
		return false, err
	}
	_, err = r.svc.Jobs.ScheduleJob(ctx, &jobspb.ScheduleJobRequest{
		WorkflowId:         workflowID,
		UserId:             userID,
		ScheduledAt:        scheduledAt,
		Trigger:            jobsmodel.JobTriggerAutomatic.ToString(),
		IdempotencyKey:     scheduleIdempotencyKey,
		WorkflowGeneration: generation,
	})
	if status.Code(err) == codes.FailedPrecondition {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil // fresh-insert clear happens in ScheduleJob tx
}

// prefetchImageToNodes pulls image on up to MaxFanout READY nodes except the warmed one.
// Best-effort only: all errors are log-only, the execution-time Ensure stays the fallback.
// In-memory fan-out, not a durable queue; add one if loss measurably hurts hit-rate.
func (r *Repository) prefetchImageToNodes(ctx context.Context, image, warmedNodeID string) {
	if image == "" {
		return
	}

	nodes, err := r.svc.Jobs.ListReadyRuntimeNodes(ctx, &jobspb.ListReadyRuntimeNodesRequest{})
	if err != nil {
		loggerpkg.FromContext(ctx).Warn("image prefetch: list runtime nodes failed",
			zap.String("image", image),
			zap.Error(err),
		)
		return
	}

	maxFanout := r.svc.ImagePrefetch.MaxFanout
	if maxFanout <= 0 {
		maxFanout = defaultImagePrefetchMaxFanout
	}

	// Eligible targets in claim-preference order; cap the total fan-out, not just concurrency.
	var targets []*jobspb.GetReadyRuntimeNodeResponse
	for _, node := range nodes.GetNodes() {
		if node.GetRuntimeNodeId() == "" || node.GetRuntimeNodeId() == warmedNodeID {
			continue
		}
		targets = append(targets, node)
		if len(targets) >= maxFanout {
			break
		}
	}

	var wg sync.WaitGroup
	for _, node := range targets {
		csvc, err := r.containerSvcForRuntime(node.GetRuntimeNodeId(), node.GetRuntimeEndpoint())
		if err != nil {
			loggerpkg.FromContext(ctx).Warn("image prefetch: container service failed",
				zap.String("image", image),
				zap.String("runtime_node_id", node.GetRuntimeNodeId()),
				zap.Error(err),
			)
			continue
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := csvc.Build(ctx, image); err != nil {
				loggerpkg.FromContext(ctx).Warn("image prefetch failed",
					zap.String("image", image),
					zap.String("runtime_node_id", node.GetRuntimeNodeId()),
					zap.Error(err),
				)
			}
		}()
	}
	wg.Wait()
}

func (r *Repository) publishWorkflowBuildAnalytics(
	ctx context.Context,
	workflowID string,
	workflow workflowLifecycleMetadata,
) error {
	// The concrete payload and event metadata contain only JSON-safe strings.
	//nolint:errcheck // Both marshal stages encode fixed string fields.
	analyticEventBytes, _ := analyticsmodel.NewAnalyticEventBytesWithKey(
		idempotency.WorkflowAnalyticsEventKey(workflowID),
		workflow.GetUserId(),
		workflowID,
		analyticsmodel.EventTypeWorkflows,
		&analyticsmodel.EventTypeWorkflowsData{
			Kind: workflow.GetKind(),
		},
	)
	record := &kgo.Record{
		Topic: kafka.TopicAnalytics,
		Key:   []byte(workflowID),
		Value: analyticEventBytes,
	}
	if err := r.kfk.ProduceSync(ctx, record).FirstErr(); err != nil {
		return status.Errorf(codes.Unavailable, "failed to publish workflow analytics event: %v", err)
	}

	return nil
}

func (r *Repository) startImagePrefetch(parentCtx context.Context, workflowID, resolvedImageRef, resolvedImageDigest, warmedNodeID string) {
	// Best-effort fan-out: warm up to MaxFanout other READY nodes off the critical path.
	// Execution-time Ensure is the correctness fallback, so prefetch never fails the build.
	// Prefetch the immutable digest (what the executor Ensures), not the mutable tag.
	prefetchImage := resolvedImageDigest
	if prefetchImage == "" {
		prefetchImage = resolvedImageRef
	}
	if r.svc.ImagePrefetch.Enabled && prefetchImage != "" {
		authCtx, authErr := r.withAuthorization(context.WithoutCancel(parentCtx))
		if authErr != nil {
			loggerpkg.FromContext(parentCtx).Warn("image prefetch: authorization failed",
				zap.String("workflow_id", workflowID),
				zap.Error(authErr),
			)
		} else {
			timeout := r.svc.ImagePrefetch.Timeout
			if timeout <= 0 {
				timeout = defaultImagePrefetchTimeout
			}
			prefetchCtx, cancel := context.WithTimeout(authCtx, timeout)
			go func() {
				defer cancel()
				r.prefetchImageToNodes(prefetchCtx, prefetchImage, warmedNodeID)
			}()
		}
	}
}

func (r *Repository) handleWorkflowBuildFailure(
	ctx, notificationCtx context.Context,
	workflow workflowLifecycleMetadata,
	workflowEvent *workflowsmodel.WorkflowEvent,
	occurrenceKey string,
	workflowErr error,
) error {
	workflowID := workflowEvent.ID
	if isTransientBuildRetryError(workflowErr) {
		return workflowErr
	}

	updated, updateErr := r.updateWorkflowBuildStatus(
		ctx,
		workflowID,
		workflow.GetUserId(),
		workflowsmodel.WorkflowBuildStatusFailed.ToString(),
		workflowEvent.Generation,
		"",
		"",
	)
	if updateErr != nil {
		return updateErr
	}
	if !updated {
		return nil
	}

	//nolint:errcheck // Ignore the error as we don't want to block the workflow execution
	go r.sendNotification(
		notificationCtx,
		workflow.GetUserId(),
		workflowID,
		"",
		"Workflow Build Failed",
		fmt.Sprintf("Build process for workflow '%s' has failed.", workflow.GetName()),
		notificationsmodel.KindWebAlert.ToString(),
		notificationsmodel.EntityWorkflow.ToString(),
		occurrenceKey,
	)

	return workflowErr
}

func (r *Repository) completeSkippedWorkflowBuild(
	ctx, notificationCtx context.Context,
	workflow workflowLifecycleMetadata,
	workflowEvent *workflowsmodel.WorkflowEvent,
	scheduleIdempotencyKey, occurrenceKey string,
) error {
	workflowID := workflowEvent.ID
	scheduledWorkflow, scheduled, _err := r.completeWorkflowBuildAndSchedule(
		ctx,
		workflowID,
		workflow.GetUserId(),
		workflowEvent.Generation,
		scheduleIdempotencyKey,
		workflowEvent,
		"",
		"",
	)
	if _err != nil {
		return _err
	}
	if !scheduled {
		return nil
	}

	//nolint:errcheck // Ignore the error as we don't want to block the workflow execution
	go r.sendNotification(
		notificationCtx,
		scheduledWorkflow.GetUserId(),
		workflowID,
		"",
		"Workflow Build Skipped",
		fmt.Sprintf("Build process for workflow '%s' is skipped and is scheduled to run.", scheduledWorkflow.GetName()),
		notificationsmodel.KindWebInfo.ToString(),
		notificationsmodel.EntityWorkflow.ToString(),
		occurrenceKey,
	)

	return nil
}

func (r *Repository) buildContainerWorkflow(
	ctx, parentCtx, notificationCtx context.Context,
	workflow *workflowspb.GetWorkflowByIDResponse,
	workflowEvent *workflowsmodel.WorkflowEvent,
	scheduleIdempotencyKey, occurrenceKey string,
) error {
	workflowID := workflowEvent.ID
	buildStatus := workflow.GetBuildStatus()
	var (
		updated bool
		_err    error
	)
	if buildStatus == workflowsmodel.WorkflowBuildStatusQueued.ToString() {
		updated, _err = r.updateWorkflowBuildStatus(
			ctx,
			workflowID,
			workflow.GetUserId(),
			workflowsmodel.WorkflowBuildStatusStarted.ToString(),
			workflowEvent.Generation,
			"",
			"",
		)
		if _err != nil {
			return _err
		}
		if !updated {
			return nil
		}
	}

	//nolint:errcheck // Ignore the error as we don't want to block the workflow execution
	go r.sendNotification(
		notificationCtx,
		workflow.GetUserId(),
		workflowID,
		"",
		"Workflow Build Started",
		fmt.Sprintf("Build process for workflow '%s' has started.", workflow.GetName()),
		notificationsmodel.KindWebInfo.ToString(),
		notificationsmodel.EntityWorkflow.ToString(),
		occurrenceKey,
	)

	var resolvedImageRef, resolvedImageDigest, warmedNodeID string
	workflowErr := retrypkg.Do(ctx, 2, retryBackoff, func() error {
		details, err := container.ExtractAndValidateContainerDetails(workflow.GetPayload())
		if err != nil {
			return err
		}

		runtimeNode, err := r.svc.Jobs.GetReadyRuntimeNode(ctx, &jobspb.GetReadyRuntimeNodeRequest{})
		if err != nil {
			return err
		}

		csvc, err := r.containerSvcForRuntime(runtimeNode.GetRuntimeNodeId(), runtimeNode.GetRuntimeEndpoint())
		if err != nil {
			return err
		}

		warmedNodeID = runtimeNode.GetRuntimeNodeId()
		resolvedImageRef, resolvedImageDigest, err = csvc.ResolveImageDigest(ctx, details.Image)
		return err
	})

	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}

	// Since, build process can take time to execute and can led to authorization issues
	// So, we need to re-issue the authorization token
	//nolint:errcheck // Ignore authorization errors during the build.
	ctx, _ = r.withAuthorization(ctx)

	// Detached context for notifications; ignores cancellation.
	//nolint:errcheck // Ignore the error as we don't want to block the workflow build process
	notificationCtx, _ = r.withAuthorization(context.Background())

	if workflowErr != nil {
		return r.handleWorkflowBuildFailure(ctx, notificationCtx, workflow, workflowEvent, occurrenceKey, workflowErr)
	}

	scheduledWorkflow, scheduled, _err := r.completeWorkflowBuildAndSchedule(
		ctx,
		workflowID,
		workflow.GetUserId(),
		workflowEvent.Generation,
		scheduleIdempotencyKey,
		workflowEvent,
		resolvedImageRef,
		resolvedImageDigest,
	)
	if _err != nil {
		return _err
	}
	if !scheduled {
		return nil
	}

	r.startImagePrefetch(parentCtx, workflowID, resolvedImageRef, resolvedImageDigest, warmedNodeID)

	//nolint:errcheck,contextcheck // Completion notifications intentionally use detached authorization.
	go r.sendNotification(
		notificationCtx,
		scheduledWorkflow.GetUserId(),
		workflowID,
		"",
		"Workflow Build Completed",
		fmt.Sprintf("Build process for workflow '%s' has completed and is scheduled to run.", scheduledWorkflow.GetName()),
		notificationsmodel.KindWebSuccess.ToString(),
		notificationsmodel.EntityWorkflow.ToString(),
		occurrenceKey,
	)

	return nil
}

// nextCronOccurrence formats the first cron occurrence strictly after after
// for a ScheduleJob request. A schedule with no occurrence propagates
// wallcron.ErrNoOccurrence so callers can quiesce instead of retrying a
// record that can never schedule. Any other stored schedule that does not
// parse is an internal error: schedules are validated before they are stored.
func nextCronOccurrence(schedule *workflowspb.Schedule, after time.Time) (string, error) {
	next, err := wallcron.NextAfter(schedule.GetCronExpression(), schedule.GetTimezone(), after)
	if err != nil {
		if errors.Is(err, wallcron.ErrNoOccurrence) {
			return "", err
		}
		return "", status.Errorf(codes.Internal, "invalid stored workflow schedule: %s", scheduleerror.Message(err))
	}
	return next.Format(time.RFC3339Nano), nil
}

// retryCompletedBuildSchedule retries the idempotent scheduling side
// effect for an already-completed build, recording quiescence when
// the schedule can no longer occur.
func (r *Repository) retryCompletedBuildSchedule(
	ctx context.Context,
	workflowID string,
	metadata workflowLifecycleMetadata,
	workflowEvent *workflowsmodel.WorkflowEvent,
	scheduleIdempotencyKey string,
) error {
	_, err := r.scheduleOrQuiesce(ctx, metadata, workflowID, metadata.GetUserId(), workflowEvent.Generation,
		"workflow.build_check_lifecycle", workflowEvent.EventKey, scheduleIdempotencyKey)
	return err
}
