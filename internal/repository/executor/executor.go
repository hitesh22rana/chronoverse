package executor

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hitesh22rana/wallcron"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/joblogevents"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/redis"
	"github.com/hitesh22rana/chronoverse/internal/pkg/scheduleerror"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	authSubject               = "internal/executor"
	retryBackoff              = time.Second
	containerLogReplayTimeout = 2 * time.Minute
	containerCleanupTimeout   = 10 * time.Second
)

// ContainerSvc represents the container service.
type ContainerSvc interface {
	Build(ctx context.Context, imageName string) error
	ImageExists(ctx context.Context, imageName string) (bool, error)
	DockerHost() string
	RuntimeInstance(ctx context.Context) (string, error)
	Create(ctx context.Context, req container.CreateRequest) (string, error)
	Start(ctx context.Context, timeout time.Duration, containerID string, retainLogs bool) (<-chan *jobsmodel.JobLog, <-chan error, error)
	Logs(ctx context.Context, containerID string) (<-chan *jobsmodel.JobLog, <-chan error, error)
	Inspect(ctx context.Context, containerID string) (*container.State, error)
	Remove(ctx context.Context, containerID string) error
	Terminate(ctx context.Context, containerID string) error
}

// ContainerSvcFactory creates a container service for a runtime node endpoint.
type ContainerSvcFactory func(runtimeNodeID, endpoint string) (ContainerSvc, error)

// HeartBeatSvc represents the heartbeat service.
type HeartBeatSvc interface {
	Execute(ctx context.Context, timeout time.Duration, endpoint string, expectedStatusCode int, headers map[string][]string) error
}

// Services represents the services used by the executor.
type Services struct {
	Workflows       workflowspb.WorkflowsServiceClient
	Jobs            jobspb.JobsServiceClient
	Notifications   notificationspb.NotificationsServiceClient
	CsvcForEndpoint ContainerSvcFactory
	Hsvc            HeartBeatSvc
}

// Config represents the execution worker configuration.
type Config struct {
	WorkerID                    string
	Concurrency                 int
	LeaseDuration               time.Duration
	LeaseRenewInterval          time.Duration
	SystemRetryLimit            int
	SystemRetryBackoff          time.Duration
	RecoveryInterval            time.Duration
	RecoveryBatchSize           int32
	JobLogBatchSize             int
	JobLogBatchInterval         time.Duration
	JobLogPublishTimeout        time.Duration
	JobLogPublishRetries        int
	JobLogPublishBackoff        time.Duration
	JobLogLiveTimeout           time.Duration
	JobLogLiveBufferSize        int
	AwaitingReconciliationLimit int
}

type kafkaProducer interface {
	ProduceSync(context.Context, ...*kgo.Record) kgo.ProduceResults
}

// Repository provides executor repository.
type Repository struct {
	tp            trace.Tracer
	cfg           Config
	kfk           kafkaProducer
	auth          auth.IAuth
	slots         chan struct{}
	processID     string
	handoffs      *handoffRegistry
	livePublisher *joblogevents.LivePublisher

	execWG  sync.WaitGroup
	stateMu sync.Mutex

	runner *kafka.PartitionRunner
	svc    *Services

	alertDispatcher     *alertdispatch.Dispatcher
	alertDispatcherOnce sync.Once
}

// New creates a new executor repository.
func New(
	cfg *Config,
	auth auth.IAuth,
	kfk *kgo.Client,
	rdb *redis.Store,
	lifecycle *kafka.PartitionLifecycle,
	svc *Services,
) (*Repository, error) {
	normalizedCfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	r := &Repository{
		tp:        otel.Tracer(svcpkg.Info().GetName()),
		cfg:       normalizedCfg,
		auth:      auth,
		svc:       svc,
		slots:     make(chan struct{}, normalizedCfg.Concurrency),
		processID: uuid.NewString(),
		handoffs:  newHandoffRegistry(normalizedCfg.AwaitingReconciliationLimit),
		livePublisher: joblogevents.NewLivePublisher(rdb, joblogevents.LivePublisherConfig{
			BufferSize:     normalizedCfg.JobLogLiveBufferSize,
			PublishTimeout: normalizedCfg.JobLogLiveTimeout,
		}),
	}
	if kfk != nil {
		r.kfk = kfk
	}
	r.runner = kafka.NewPartitionRunner(kfk, r.processRecord, &kafka.PartitionRunnerConfig{
		Name:         "executor.worker",
		RetryBackoff: retryBackoff,
		Tracer:       r.tp,
	}, lifecycle)

	return r, nil
}

// Run starts the executor.
func (r *Repository) Run(ctx context.Context) error {
	logger := loggerpkg.FromContext(ctx)
	r.runner.SetLogger(logger)

	liveCtx, cancelLive := context.WithCancel(ctx)
	liveDone := r.runLiveJobLogPublisher(liveCtx, logger)

	recoveryCtx, cancelRecovery := context.WithCancel(ctx)
	defer cancelRecovery()

	discoveryDone := make(chan struct{})
	go func() { defer close(discoveryDone); r.reconcileContainerIntents(recoveryCtx) }()
	recoveryDone := make(chan struct{})
	go func() {
		defer close(recoveryDone)
		r.recoverExpiredLeases(recoveryCtx)
	}()

	err := r.runner.Run(ctx)
	cancelRecovery()
	r.execWG.Wait()
	cancelLive()
	if liveDone != nil {
		<-liveDone
	}
	<-recoveryDone
	<-discoveryDone
	return err
}

func (r *Repository) processRecord(ctx context.Context, record *kgo.Record) error {
	r.ensureHandoffState()
	ctxWithTrace, span := r.tp.Start(
		ctx,
		"executor.worker.processRecord",
		trace.WithAttributes(
			attribute.String("topic", record.Topic),
			attribute.Int64("offset", record.Offset),
			attribute.Int64("partition", int64(record.Partition)),
			attribute.String("key", string(record.Key)),
		),
	)
	defer span.End()

	logger := loggerpkg.FromContext(ctxWithTrace)

	scheduledJob, err := extractFieldFromRecordValue(record.Value)
	if err != nil {
		return err
	}

	if slotErr := r.acquireExecutionSlot(ctxWithTrace); slotErr != nil {
		return slotErr
	}

	authCtx, err := r.withAuthorization(ctxWithTrace)
	if err != nil {
		r.releaseExecutionSlot()
		return err
	}

	commandID := idempotency.ClaimCommandID(r.processID, scheduledJob.jobID, scheduledJob.dispatchAttempt)
	claimRequest := &jobspb.ClaimJobRequest{
		Id:                   scheduledJob.jobID,
		WorkflowId:           scheduledJob.workflowID,
		WorkerId:             r.cfg.WorkerID,
		LeaseDurationSeconds: int32(r.cfg.LeaseDuration.Seconds()),
		DispatchAttempt:      scheduledJob.dispatchAttempt,
		CommandId:            commandID,
		ProcessInstanceId:    r.processID,
	}
	entry, owner, reserveErr := r.handoffs.getOrReserve(commandID, claimRequest)
	if reserveErr != nil {
		r.releaseExecutionSlot()
		return reserveErr
	}
	if !owner {
		r.releaseExecutionSlot()
		return r.handoffs.wait(ctxWithTrace, entry)
	}

	claim, err := r.svc.Jobs.ClaimJob(authCtx, claimRequest)
	if err != nil {
		r.handoffs.resolveRemoved(entry, err)
		r.releaseExecutionSlot()
		return err
	}
	if !claim.GetClaimed() {
		r.handoffs.resolveRemoved(entry, nil)
		r.releaseExecutionSlot()
		logger.Info("job dispatch skipped",
			zap.String("topic", record.Topic),
			zap.Int64("offset", record.Offset),
			zap.Int32("partition", record.Partition),
			zap.String("job_id", scheduledJob.jobID),
			zap.String("workflow_id", scheduledJob.workflowID),
			zap.String("reason", claim.GetReason()),
		)
		return nil
	}
	if !r.handoffs.activate(entry, claim) {
		r.releaseExecutionSlot()
		return status.Error(codes.Internal, "claim handoff placeholder ownership was lost")
	}

	r.execWG.Go(func() {
		defer r.releaseExecutionSlot()

		execCtx := r.newExecutionContext(ctxWithTrace)
		start := time.Now()
		if runErr := r.runClaimedWorkflow(execCtx, claim, scheduledJob.lastScheduledAt, scheduledJob.workflowGeneration); runErr != nil {
			logger.Warn("claimed job execution finished with error",
				zap.String("job_id", claim.GetId()),
				zap.String("workflow_id", claim.GetWorkflowId()),
				zap.Int32("attempts", claim.GetAttempts()),
				zap.Int32("dispatch_attempt", scheduledJob.dispatchAttempt),
				zap.Duration("execution_delay", time.Since(start)),
				zap.String("error_code", status.Code(runErr).String()),
				zap.Error(runErr),
			)
		}
		r.handoffs.markAwaiting(commandID)
	})

	logger.Info("job claimed and handed off",
		zap.String("topic", record.Topic),
		zap.Int64("offset", record.Offset),
		zap.Int32("partition", record.Partition),
		zap.String("job_id", scheduledJob.jobID),
		zap.String("workflow_id", scheduledJob.workflowID),
		zap.Int32("dispatch_attempt", scheduledJob.dispatchAttempt),
		zap.Int32("attempts", claim.GetAttempts()),
		// Queue delay distinguishes scheduler wait from execution time.
		zap.Duration("queue_delay", time.Since(scheduledJob.lastScheduledAt)),
	)

	return nil
}

func (r *Repository) ensureHandoffState() {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if r.processID == "" {
		r.processID = uuid.NewString()
	}
	if r.handoffs == nil {
		limit := r.cfg.AwaitingReconciliationLimit
		if limit <= 0 {
			limit = max(1, r.cfg.Concurrency)
		}
		r.handoffs = newHandoffRegistry(limit)
	}
}

type scheduledJobRecord struct {
	jobID              string
	workflowID         string
	lastScheduledAt    time.Time
	dispatchAttempt    int32
	workflowGeneration int64
}

// runClaimedWorkflow runs a job that has already been durably claimed.
//

func (r *Repository) runClaimedWorkflow(
	parentCtx context.Context,
	claim *jobspb.ClaimJobResponse,
	lastScheduledAt time.Time,
	workflowGeneration int64,
) (err error) {
	ctx, span := r.tp.Start(
		parentCtx,
		"executor.worker.runClaimedWorkflow",
		trace.WithAttributes(
			attribute.String("job_id", claim.GetId()),
			attribute.String("workflow_id", claim.GetWorkflowId()),
			attribute.String("worker_id", r.cfg.WorkerID),
			attribute.Int("attempts", int(claim.GetAttempts())),
		),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
		}
		span.End()
	}()

	if renewErr := r.renewLease(ctx, claim.GetId(), claim.GetLeaseToken(), 0); renewErr != nil {
		return renewErr
	}
	ctx, stopRenewal := r.startLeaseRenewal(ctx, claim, "execution")
	defer stopRenewal()

	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return r.releaseClaimForSystemRetry(ctx, claim, err, 0)
	}

	workflow, proceed, err := r.prepareClaimedExecution(ctx, authCtx, claim, lastScheduledAt, workflowGeneration)
	if err != nil || !proceed {
		return err
	}

	var csvc ContainerSvc
	if workflow.GetKind() == workflowsmodel.KindContainer.ToString() {
		csvc, err = r.containerSvcForClaim(claim)
		if err != nil {
			return r.releaseClaimForSystemRetry(ctx, claim, err, 0)
		}
	}

	var capturedLogs uint64
	containerID, executeErr := r.executeWorkflow(ctx, csvc, claim.GetId(), claim.GetLeaseToken(), claim.GetRuntimeNodeId(), claim.GetAttempts(), workflow, &capturedLogs)
	if executeErr != nil {
		return r.failClaimedJob(ctx, claim, csvc, executeErr, containerID, capturedLogs)
	}

	return r.completeClaimedJob(ctx, claim, csvc, containerID, capturedLogs)
}

// prepareClaimedExecution applies lifecycle gates and automatic follow-up
// scheduling on payload-free metadata, then fetches the full workflow for
// execution and reapplies the same gates on that snapshot. It reports
// proceed=false when the claim has already been settled by a gate.
func (r *Repository) prepareClaimedExecution(
	ctx, authCtx context.Context,
	claim *jobspb.ClaimJobResponse,
	lastScheduledAt time.Time,
	workflowGeneration int64,
) (*workflowspb.GetWorkflowByIDResponse, bool, error) {
	// Lifecycle gates and automatic follow-up scheduling run on payload-free
	// metadata first, so an undecryptable payload cannot stop the schedule;
	// execution below still fails closed on the full fetch.
	metadata, err := r.svc.Workflows.GetWorkflowMetadata(authCtx, &workflowspb.GetWorkflowMetadataRequest{
		Id: claim.GetWorkflowId(),
	})
	if err != nil {
		return nil, false, r.releaseClaimForSystemRetry(ctx, claim, err, 0)
	}

	// The claim's user comes from the job row; successor scheduling
	// and quiescence use the workflow owner, so a mismatch is corrupt
	// identity data and must not execute or schedule for the owner.
	if claim.GetUserId() == "" || idempotency.CanonicalUUIDText(claim.GetUserId()) != idempotency.CanonicalUUIDText(metadata.GetUserId()) {
		cause := terminalreason.Wrap(terminalreason.SystemError,
			status.Error(codes.FailedPrecondition, "claimed job user does not match workflow owner"))
		return nil, false, r.releaseClaimForSystemRetry(ctx, claim, cause, 0)
	}
	if metadata.GetTerminatedAt() != "" {
		return nil, false, r.cancelClaimedJob(ctx, claim)
	}
	// An automatic claim dispatched for a superseded generation must not
	// execute: the revival successor already carries the schedule forward,
	// and running this job would execute the new payload early alongside
	// it. This fence runs before the build gate: a superseded claim must
	// cancel even while the revival build is still QUEUED, instead of being
	// released to wait for that build. A manual claim made before an update
	// is likewise released for reacquisition under the current generation
	// while retries remain (see fenceSupersededClaim).
	if settled, fenceErr := r.fenceSupersededClaim(ctx, claim, workflowGeneration, metadata.GetGeneration()); settled || fenceErr != nil {
		return nil, false, fenceErr
	}
	if metadata.GetBuildStatus() != workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		return nil, false, r.releaseClaimForSystemRetry(ctx, claim, terminalreason.Wrap(terminalreason.SystemError, status.Error(codes.FailedPrecondition, "workflow build status is not COMPLETED")), 0)
	}

	switch claim.GetTrigger() {
	case jobsmodel.JobTriggerAutomatic.ToString():
		if err = r.scheduleNextAutomaticJob(authCtx, claim, metadata, lastScheduledAt, workflowGeneration); err != nil {
			return nil, false, r.releaseClaimForSystemRetry(ctx, claim, err, 0)
		}
	case jobsmodel.JobTriggerManual.ToString():
	default:
		return nil, false, r.failClaimedJob(ctx, claim, nil, status.Errorf(codes.FailedPrecondition, "unknown job trigger: %s", claim.GetTrigger()), "", 0)
	}

	workflow, err := r.svc.Workflows.GetWorkflowByID(authCtx, &workflowspb.GetWorkflowByIDRequest{
		Id: claim.GetWorkflowId(),
	})
	if err != nil {
		// Jobs resolves termination and supersession under the workflow lock,
		// even if the update followed a successful successor schedule.
		return nil, false, r.releaseClaimForSystemRetry(ctx, claim, err, 0)
	}

	proceed, gateErr := r.recheckClaimedSnapshot(ctx, claim, metadata, workflow, workflowGeneration)
	if gateErr != nil || !proceed {
		return nil, false, gateErr
	}
	return workflow, true, nil
}

// recheckClaimedSnapshot reapplies lifecycle checks on the payload snapshot
// actually executed: termination, build readiness, or a generation change may
// have landed between the metadata read and the full fetch. It reports
// proceed=false when a gate already settled the claim.
func (r *Repository) recheckClaimedSnapshot(
	ctx context.Context,
	claim *jobspb.ClaimJobResponse,
	metadata *workflowspb.GetWorkflowMetadataResponse,
	workflow *workflowspb.GetWorkflowByIDResponse,
	workflowGeneration int64,
) (bool, error) {
	if workflow.GetTerminatedAt() != "" {
		return false, r.cancelClaimedJob(ctx, claim)
	}
	changed := workflow.GetGeneration() != metadata.GetGeneration()
	if changed {
		// The same superseded condition the metadata gate cancels: a
		// released automatic claim would head-of-line block the revival
		// successor until retry backoff, or settle FAILED/SYSTEM_ERROR at
		// the retry limit. Ordered before the build gate for the same
		// reason it is there.
		if claim.GetTrigger() == jobsmodel.JobTriggerAutomatic.ToString() && workflowGeneration > 0 {
			return false, r.cancelClaimedJobWithReason(ctx, claim, terminalreason.WorkflowUpdated)
		}
		if claim.GetTrigger() != jobsmodel.JobTriggerManual.ToString() || int(claim.GetAttempts()) < r.cfg.SystemRetryLimit {
			return false, r.releaseClaimForSystemRetry(ctx, claim, terminalreason.Wrap(terminalreason.SystemError, status.Error(codes.FailedPrecondition, "workflow generation changed during claim")), 0)
		}
	}
	if workflow.GetBuildStatus() != workflowsmodel.WorkflowBuildStatusCompleted.ToString() {
		return false, r.releaseClaimForSystemRetry(ctx, claim, terminalreason.Wrap(terminalreason.SystemError, status.Error(codes.FailedPrecondition, "workflow build status is not COMPLETED")), 0)
	}
	// A final manual attempt cannot spend another retry. Record the generation
	// of the executable snapshot exactly once, and stop if the lease was lost.
	staleClaim := claim.GetWorkflowGeneration() > 0 && claim.GetWorkflowGeneration() != workflow.GetGeneration()
	if claim.GetTrigger() == jobsmodel.JobTriggerManual.ToString() && (changed || staleClaim) {
		if err := r.renewLease(ctx, claim.GetId(), claim.GetLeaseToken(), workflow.GetGeneration()); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Automatic jobs belong to their dispatch generation. Manual jobs run the
// current definition, reacquiring a stale claim while retries remain.
func (r *Repository) fenceSupersededClaim(
	ctx context.Context,
	claim *jobspb.ClaimJobResponse,
	dispatchGeneration,
	currentGeneration int64,
) (bool, error) {
	switch claim.GetTrigger() {
	case jobsmodel.JobTriggerAutomatic.ToString():
		if dispatchGeneration > 0 && dispatchGeneration != currentGeneration {
			return true, r.cancelClaimedJobWithReason(ctx, claim, terminalreason.WorkflowUpdated)
		}
	case jobsmodel.JobTriggerManual.ToString():
		if claim.GetWorkflowGeneration() > 0 && claim.GetWorkflowGeneration() != currentGeneration && int(claim.GetAttempts()) < r.cfg.SystemRetryLimit {
			cause := terminalreason.Wrap(terminalreason.SystemError,
				status.Error(codes.FailedPrecondition, "workflow generation changed before manual execution"))
			return true, r.releaseClaimForSystemRetry(ctx, claim, cause, 0)
		}
	}
	return false, nil
}

func (r *Repository) scheduleNextAutomaticJob(
	ctx context.Context,
	claim *jobspb.ClaimJobResponse,
	workflow *workflowspb.GetWorkflowMetadataResponse,
	lastScheduledAt time.Time,
	workflowGeneration int64,
) error {
	// Anchor to the later of the previous scheduled time and now: cadence
	// does not drift with execution delays, and occurrences missed during
	// downtime or long delays coalesce into the next future occurrence
	// instead of bursting as back-to-back catch-up runs.
	anchor := lastScheduledAt
	if now := time.Now(); now.After(anchor) {
		anchor = now
	}
	next, err := wallcron.NextAfter(workflow.GetSchedule().GetCronExpression(), workflow.GetSchedule().GetTimezone(), anchor)
	if err != nil {
		if errors.Is(err, wallcron.ErrNoOccurrence) {
			// The stored schedule can never fire again, so retrying this
			// claim can never schedule a successor. Quiesce the chain:
			// the current job still executes and no follow-up is created.
			// Quiescence is recorded synchronously (replay-safe against
			// an already-accepted successor); the user alert is then
			// dispatched asynchronously, best-effort, and never blocks
			// the current job.
			return r.alertNoOccurrenceSchedule(ctx, claim.GetId(), workflow, workflowGeneration)
		}
		return status.Errorf(codes.Internal, "invalid stored workflow schedule: %s", scheduleerror.Message(err))
	}
	_, err = r.svc.Jobs.ScheduleJob(ctx, &jobspb.ScheduleJobRequest{
		WorkflowId:         claim.GetWorkflowId(),
		UserId:             workflow.GetUserId(),
		ScheduledAt:        next.Format(time.RFC3339Nano),
		Trigger:            jobsmodel.JobTriggerAutomatic.ToString(),
		IdempotencyKey:     idempotency.AutomaticScheduleEventKey("job:" + idempotency.CanonicalUUIDText(claim.GetId())),
		WorkflowGeneration: workflowGeneration,
	})
	if status.Code(err) == codes.FailedPrecondition && workflowGeneration > 0 {
		loggerpkg.FromContext(ctx).Info("skipped stale automatic follow-up schedule",
			zap.String("job_id", claim.GetId()),
			zap.String("workflow_id", claim.GetWorkflowId()),
			zap.Int64("workflow_generation", workflowGeneration),
			zap.Error(err),
		)
		return nil
	}
	// AlreadyExists means this job's deterministic successor key was already
	// completed under a different generation (an event stamped before the
	// scheduler preserved the job generation, or a concurrent claim): the
	// successor exists, so retrying this claim can never succeed.
	if status.Code(err) == codes.AlreadyExists {
		loggerpkg.FromContext(ctx).Info("automatic follow-up already scheduled for job",
			zap.String("job_id", claim.GetId()),
			zap.String("workflow_id", claim.GetWorkflowId()),
			zap.Int64("workflow_generation", workflowGeneration),
			zap.Error(err),
		)
		return nil
	}
	if err != nil {
		return err
	}
	// A fresh successor insert clears recorded quiescence inside the
	// ScheduleJob transaction; a replay must not.
	return nil
}

func (r *Repository) acquireExecutionSlot(ctx context.Context) error {
	select {
	case r.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Repository) releaseExecutionSlot() {
	select {
	case <-r.slots:
	default:
	}
}

func (r *Repository) newExecutionContext(parent context.Context) context.Context {
	return context.WithoutCancel(parent)
}

// startLeaseRenewal joins the supervisor before releasing execution capacity.
func (r *Repository) startLeaseRenewal(
	parentCtx context.Context,
	claim *jobspb.ClaimJobResponse,
	executionPath string,
) (
	workCtx context.Context,
	stop func(),
) {
	ctx, cancel := context.WithCancelCause(parentCtx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := r.renewLeaseLoop(ctx, claim.GetId(), claim.GetLeaseToken()); err != nil {
			loggerpkg.FromContext(parentCtx).Warn("job lease renewal failed",
				zap.String("job_id", claim.GetId()),
				zap.String("workflow_id", claim.GetWorkflowId()),
				zap.String("execution_path", executionPath),
				zap.Error(err),
			)
			cancel(err)
		}
	}()
	return ctx, func() { cancel(context.Canceled); <-stopped }
}

func (r *Repository) renewLeaseLoop(ctx context.Context, jobID, leaseToken string) error {
	ticker := time.NewTicker(r.cfg.LeaseRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := r.renewLease(ctx, jobID, leaseToken, 0); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}

func (r *Repository) renewLease(ctx context.Context, jobID, leaseToken string, workflowGeneration int64) error {
	// Leave room for request latency and cancellation before the next lease expiry.
	budget := min(5*time.Second, (r.cfg.LeaseDuration-r.cfg.LeaseRenewInterval)/3)
	if budget <= 0 {
		return status.Error(codes.InvalidArgument, "lease renewal requires an interval below its duration")
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return normalizeExecutionError(err)
	}
	_, err = r.svc.Jobs.RenewJobLease(authCtx, &jobspb.RenewJobLeaseRequest{
		Id:                   jobID,
		LeaseToken:           leaseToken,
		LeaseDurationSeconds: int32(r.cfg.LeaseDuration.Seconds()),
		WorkflowGeneration:   workflowGeneration,
	})
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	return normalizeExecutionError(err)
}

func (r *Repository) cancelClaimedJob(ctx context.Context, claim *jobspb.ClaimJobResponse) error {
	return r.cancelClaimedJobWithReason(ctx, claim, terminalreason.WorkflowTerminated)
}

func (r *Repository) cancelClaimedJobWithReason(ctx context.Context, claim *jobspb.ClaimJobResponse, reason terminalreason.Code) error {
	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return err
	}

	_, err = r.svc.Jobs.CancelClaimedJob(authCtx, &jobspb.CancelClaimedJobRequest{
		Id:                 claim.GetId(),
		LeaseToken:         claim.GetLeaseToken(),
		TerminalReasonCode: reason.String(),
		CommandId:          uuid.NewString(),
	})
	if err == nil {
		r.handoffs.consume(claim.GetId(), claim.GetLeaseToken())
	}
	return err
}

func (r *Repository) releaseClaimForSystemRetry(ctx context.Context, claim *jobspb.ClaimJobResponse, cause error, capturedLogs uint64) error {
	cause = normalizeExecutionError(cause)
	if int(claim.GetAttempts()) >= r.cfg.SystemRetryLimit {
		// This path is for system retries. A dependency status such as
		// FailedPrecondition must not become a user failure at exhaustion.
		return r.failClaimedJob(ctx, claim, nil, terminalreason.Wrap(terminalreason.SystemError, cause), "", capturedLogs)
	}

	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return err
	}

	backoff := r.systemRetryBackoff(claim.GetAttempts())
	nextAttemptAt := time.Now().Add(backoff).Format(time.RFC3339Nano)
	_, err = r.svc.Jobs.ReleaseJobForRetry(authCtx, &jobspb.ReleaseJobForRetryRequest{
		CapturedLogs:  capturedLogs,
		Id:            claim.GetId(),
		LeaseToken:    claim.GetLeaseToken(),
		NextAttemptAt: nextAttemptAt,
		ErrorCode:     status.Code(cause).String(),
		ErrorMessage:  cause.Error(),
		CommandId:     uuid.NewString(),
	})
	if err == nil {
		r.handoffs.consume(claim.GetId(), claim.GetLeaseToken())
		// Retry delay distinguishes dependency backoff from queue wait.
		loggerpkg.FromContext(ctx).Info("job released for system retry",
			zap.String("job_id", claim.GetId()),
			zap.String("workflow_id", claim.GetWorkflowId()),
			zap.Int32("attempts", claim.GetAttempts()),
			zap.Int("retry_limit", r.cfg.SystemRetryLimit),
			zap.Duration("retry_delay", backoff),
			zap.String("error_code", status.Code(cause).String()),
		)
	}
	return err
}

func (r *Repository) failClaimedJob(
	ctx context.Context,
	claim *jobspb.ClaimJobResponse,
	csvc ContainerSvc,
	executeErr error,
	containerID string,
	capturedLogs uint64,
) error {
	executeErr = normalizeExecutionError(executeErr)
	decision := classifyExecutionFailure(executeErr)
	if decision.Retryable && int(claim.GetAttempts()) < r.cfg.SystemRetryLimit {
		retryCtx := context.WithoutCancel(ctx)
		if cleanupErr := r.cleanupContainer(retryCtx, csvc, claim.GetId(), containerID, capturedLogs); cleanupErr != nil {
			loggerpkg.FromContext(ctx).Warn("failed to cleanup container before retry",
				zap.String("job_id", claim.GetId()),
				zap.String("container_id", containerID),
				zap.Error(cleanupErr),
			)
		}
		return r.releaseClaimForSystemRetry(retryCtx, claim, executeErr, capturedLogs)
	}

	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return err
	}

	_, err = r.svc.Jobs.FailJob(authCtx, &jobspb.FailJobRequest{
		CapturedLogs:       capturedLogs,
		Id:                 claim.GetId(),
		LeaseToken:         claim.GetLeaseToken(),
		FailureKind:        decision.Kind,
		ErrorCode:          status.Code(executeErr).String(),
		ErrorMessage:       executeErr.Error(),
		TerminalReasonCode: decision.ReasonCode,
		CommandId:          uuid.NewString(),
	})
	if err != nil {
		return err
	}
	r.handoffs.consume(claim.GetId(), claim.GetLeaseToken())
	// Terminal signal distinguishes dependency failure from user failure.
	loggerpkg.FromContext(ctx).Info("job reached terminal failure",
		zap.String("job_id", claim.GetId()),
		zap.String("workflow_id", claim.GetWorkflowId()),
		zap.Int32("attempts", claim.GetAttempts()),
		zap.String("failure_kind", decision.Kind),
		zap.String("terminal_reason", decision.ReasonCode),
		zap.String("error_code", status.Code(executeErr).String()),
	)

	if cleanupErr := r.cleanupContainer(context.WithoutCancel(ctx), csvc, claim.GetId(), containerID, 0); cleanupErr != nil {
		loggerpkg.FromContext(ctx).Warn("failed to cleanup container after job failure",
			zap.String("job_id", claim.GetId()),
			zap.String("container_id", containerID),
			zap.Error(cleanupErr),
		)
	}

	return executeErr
}

func (r *Repository) completeClaimedJob(
	ctx context.Context,
	claim *jobspb.ClaimJobResponse,
	csvc ContainerSvc,
	containerID string,
	capturedLogs uint64,
) error {
	authCtx, err := r.withAuthorization(ctx)
	if err != nil {
		return err
	}

	if _, err = r.svc.Jobs.CompleteJob(authCtx, &jobspb.CompleteJobRequest{
		CapturedLogs: capturedLogs,
		Id:           claim.GetId(),
		LeaseToken:   claim.GetLeaseToken(),
		CommandId:    uuid.NewString(),
	}); err != nil {
		return err
	}
	r.handoffs.consume(claim.GetId(), claim.GetLeaseToken())

	if cleanupErr := r.cleanupContainer(context.WithoutCancel(ctx), csvc, claim.GetId(), containerID, 0); cleanupErr != nil {
		loggerpkg.FromContext(ctx).Warn("failed to cleanup container after job completion",
			zap.String("job_id", claim.GetId()),
			zap.String("container_id", containerID),
			zap.Error(cleanupErr),
		)
	}

	return nil
}

func (r *Repository) cleanupContainer(ctx context.Context, csvc ContainerSvc, jobID, containerID string, capturedLogs uint64) error {
	if containerID == "" {
		return nil
	}
	if csvc == nil {
		return status.Error(codes.FailedPrecondition, "container service is not configured")
	}

	// Callers choose detachment; recovery must retain lease cancellation.
	cleanupCtx, cancel := context.WithTimeout(ctx, containerCleanupTimeout)
	defer cancel()
	authCtx, err := r.withAuthorization(cleanupCtx)
	if err != nil {
		return normalizeExecutionError(err)
	}
	intentResult, err := r.svc.Jobs.GetContainerIntent(authCtx, &jobspb.ContainerIntentCommand{JobId: jobID, ContainerId: containerID})
	if err != nil {
		return normalizeExecutionError(err)
	}
	intent := intentResult.GetIntent()
	instance, err := containerInstance(cleanupCtx, csvc)
	if err != nil {
		return err
	}
	if instance != intent.GetRuntimeInstance() || intent.GetContainerId() != containerID {
		return status.Error(codes.Unavailable, "cleanup runtime/materialization identity mismatch")
	}
	request := &jobspb.ContainerCleanupReceiptRequest{JobId: jobID, ContainerId: containerID, RuntimeInstance: instance, IntentId: intent.GetId()}
	receipt, err := r.svc.Jobs.GetContainerCleanupReceipt(authCtx, request)
	if err != nil {
		return normalizeExecutionError(err)
	}
	// A receipt proves removal, but the worker that recorded it may have
	// found an absent container and had no output to report.
	if receipt.GetCompleted() {
		if capturedLogs == 0 {
			return nil
		}
	} else if removeErr := removeFromRuntime(cleanupCtx, csvc, containerID, instance); removeErr != nil {
		return removeErr
	}
	request.CapturedLogs = capturedLogs
	_, err = r.svc.Jobs.RecordContainerCleanupReceipt(authCtx, request)
	return normalizeExecutionError(err)
}

// A removal on a replacement daemon cannot confirm the original container's absence.
func removeFromRuntime(ctx context.Context, csvc ContainerSvc, containerID, expectedInstance string) error {
	if err := csvc.Remove(ctx, containerID); err != nil {
		return normalizeExecutionError(err)
	}
	instance, err := containerInstance(ctx, csvc)
	if err != nil {
		return err
	}
	if instance != expectedInstance {
		return status.Error(codes.Unavailable, "runtime instance changed during cleanup")
	}
	return nil
}

type executionFailureDecision struct {
	Retryable  bool
	Kind       string
	ReasonCode string
}

// normalizeExecutionError preserves explicit workload reasons while giving Go
// context errors the same transport classification as their gRPC equivalents.
func normalizeExecutionError(err error) error {
	// The diagnostic wrapper already maps context codes and budgets the full
	// message. Another status wrapper can push secondary text past that budget.
	//nolint:errorlint // Only the outermost wrapper guarantees the full message was rendered.
	if _, ok := err.(*executionDiagnosticError); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		normalized := status.FromContextError(err).Err()
		if reason, ok := terminalreason.FromError(err); ok {
			return withExecutionDiagnostics(terminalreason.Wrap(reason, normalized), "")
		}
		return withExecutionDiagnostics(normalized, "")
	}
	return withExecutionDiagnostics(err, "")
}

func classifyExecutionFailure(err error) executionFailureDecision {
	err = normalizeExecutionError(err)
	if err == nil {
		return executionFailureDecision{Kind: jobsmodel.FailureKindUser.ToString(), ReasonCode: terminalreason.ExecutionFailed.String()}
	}
	if reason, ok := terminalreason.FromError(err); ok {
		if reason == terminalreason.SystemError {
			return executionFailureDecision{Retryable: true, Kind: jobsmodel.FailureKindSystem.ToString(), ReasonCode: reason.String()}
		}
		return executionFailureDecision{Kind: jobsmodel.FailureKindUser.ToString(), ReasonCode: reason.String()}
	}

	switch status.Code(err) { //nolint:exhaustive // Only retryable infrastructure codes need special handling here.
	case codes.Aborted, codes.Canceled, codes.DataLoss, codes.Internal, codes.ResourceExhausted, codes.Unavailable:
		return executionFailureDecision{Retryable: true, Kind: jobsmodel.FailureKindSystem.ToString(), ReasonCode: terminalreason.SystemError.String()}
	case codes.DeadlineExceeded:
		return executionFailureDecision{Retryable: true, Kind: jobsmodel.FailureKindSystem.ToString(), ReasonCode: terminalreason.SystemError.String()}
	default:
		return executionFailureDecision{Kind: jobsmodel.FailureKindUser.ToString(), ReasonCode: terminalreason.ExecutionFailed.String()}
	}
}

func (r *Repository) systemRetryBackoff(attempt int32) time.Duration {
	if attempt <= 1 {
		return r.cfg.SystemRetryBackoff
	}

	multiplier := math.Pow(2, float64(attempt-1))
	backoff := time.Duration(float64(r.cfg.SystemRetryBackoff) * multiplier)
	maxBackoff := r.cfg.SystemRetryBackoff * 8
	if backoff > maxBackoff {
		return maxBackoff
	}

	return backoff
}

func extractFieldFromRecordValue(recordValue []byte) (scheduledJobRecord, error) {
	var scheduledJobEntry jobsmodel.ScheduledJobEntry
	if err := json.Unmarshal(recordValue, &scheduledJobEntry); err != nil {
		return scheduledJobRecord{}, status.Error(codes.InvalidArgument, "invalid record value format")
	}

	if scheduledJobEntry.DispatchAttempt <= 0 {
		return scheduledJobRecord{}, status.Error(codes.InvalidArgument, "invalid dispatch attempt")
	}
	lastScheduledAt, err := time.Parse(time.RFC3339Nano, scheduledJobEntry.ScheduledAt)
	if err != nil {
		return scheduledJobRecord{}, status.Error(codes.InvalidArgument, "invalid scheduledAt format")
	}

	return scheduledJobRecord{
		jobID:              scheduledJobEntry.JobID,
		workflowID:         scheduledJobEntry.WorkflowID,
		lastScheduledAt:    lastScheduledAt,
		dispatchAttempt:    scheduledJobEntry.DispatchAttempt,
		workflowGeneration: scheduledJobEntry.WorkflowGeneration,
	}, nil
}

// The audience set names every service this repository may call.
func (r *Repository) withAuthorization(parentCtx context.Context) (context.Context, error) {
	return auth.WithInternalServiceAuthorization(
		parentCtx,
		r.auth,
		authSubject,
		auth.ServiceNameJobs,
		auth.ServiceNameWorkflows,
		auth.ServiceNameNotifications,
	)
}

func (r *Repository) executeWorkflow(
	ctx context.Context,
	csvc ContainerSvc,
	jobID,
	leaseToken string,
	runtimeNodeID string,
	attempts int32,
	workflow *workflowspb.GetWorkflowByIDResponse,
	capturedLogs *uint64,
) (string, error) {
	switch workflow.GetKind() {
	case workflowsmodel.KindHeartbeat.ToString():
		return "", r.executeHeartbeatWorkflow(ctx, workflow)
	case workflowsmodel.KindContainer.ToString():
		return r.executeContainerWorkflow(ctx, csvc, jobID, leaseToken, runtimeNodeID, attempts, workflow, capturedLogs)
	default:
		return "", status.Error(codes.InvalidArgument, "invalid workflow kind")
	}
}

func (r *Repository) containerSvcForClaim(claim *jobspb.ClaimJobResponse) (ContainerSvc, error) {
	if claim.GetRuntimeEndpoint() == "" {
		return nil, status.Error(codes.Unavailable, "container job claim has no runtime endpoint")
	}
	if r.svc.CsvcForEndpoint != nil {
		return r.svc.CsvcForEndpoint(claim.GetRuntimeNodeId(), claim.GetRuntimeEndpoint())
	}
	return nil, status.Error(codes.FailedPrecondition, "container service is not configured")
}
