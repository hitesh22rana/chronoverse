package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/meilisearch/meilisearch-go"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	"github.com/hitesh22rana/chronoverse/internal/pkg/clickhouse"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	kafkapkg "github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/redis"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	authSubject                 = "internal/workflow"
	retryBackoff                = time.Second
	lockKeyPrefix               = "workflow"
	lifecycleLockReleaseTimeout = 5 * time.Second
)

// ContainerSvc represents the container service.
type ContainerSvc interface {
	RuntimeInstance(context.Context) (string, error)
	Build(ctx context.Context, imageName string) error
	ResolveImageDigest(ctx context.Context, imageName string) (string, string, error)
	ImageExists(ctx context.Context, imageName string) (bool, error)
	DockerHost() string
	Logs(ctx context.Context, containerID string) (<-chan *jobsmodel.JobLog, <-chan error, error)
	Remove(ctx context.Context, containerID string) error
	Terminate(ctx context.Context, containerID string) error
}

// ContainerSvcFactory creates a container service for a runtime node endpoint.
type ContainerSvcFactory func(runtimeNodeID, endpoint string) (ContainerSvc, error)

// Services represents the services used by the workflow.
type Services struct {
	Workflows       workflowspb.WorkflowsServiceClient
	Jobs            jobspb.JobsServiceClient
	Notifications   notificationspb.NotificationsServiceClient
	CsvcForEndpoint ContainerSvcFactory
	ImagePrefetch   ImagePrefetchConfig
}

// ImagePrefetchConfig tunes best-effort image fan-out to READY nodes.
type ImagePrefetchConfig struct {
	Enabled   bool
	MaxFanout int
	Timeout   time.Duration
}

type kafkaProducer interface {
	ProduceSync(ctx context.Context, rs ...*kgo.Record) kgo.ProduceResults
}

type workflowLockStore interface {
	ExtendDistributedLockWithToken(context.Context, string, string, time.Duration) (bool, error)
	AcquireDistributedLockWithToken(ctx context.Context, key string, expiration time.Duration) (string, bool, error)
	ReleaseDistributedLockWithToken(ctx context.Context, key, token string) error
}

// Repository provides workflow repository.
type Repository struct {
	tp     trace.Tracer
	auth   auth.IAuth
	rdb    workflowLockStore
	ch     *clickhouse.Client
	ms     meilisearch.ServiceManager
	kfk    kafkaProducer
	runner *kafkapkg.PartitionRunner
	svc    *Services

	alertDispatcher     *alertdispatch.Dispatcher
	alertDispatcherOnce sync.Once
}

// New creates a new workflow repository.
func New(
	auth auth.IAuth,
	rdb *redis.Store,
	ch *clickhouse.Client,
	ms meilisearch.ServiceManager,
	kfk *kgo.Client,
	lifecycle *kafkapkg.PartitionLifecycle,
	svc *Services,
) *Repository {
	r := &Repository{
		tp:   otel.Tracer(svcpkg.Info().GetName()),
		auth: auth,
		rdb:  rdb,
		ch:   ch,
		ms:   ms,
		kfk:  kfk,
		svc:  svc,
	}
	r.runner = kafkapkg.NewPartitionRunner(kfk, r.processRecord, &kafkapkg.PartitionRunnerConfig{
		Name:         "workflow.worker",
		RetryBackoff: retryBackoff,
		Tracer:       r.tp,
	}, lifecycle)

	return r
}

func (r *Repository) runTargetWorkflow(ctx context.Context, workflowEntry *workflowsmodel.WorkflowEvent) error {
	if workflowEntry.EventKey == "" {
		return status.Error(codes.InvalidArgument, "workflow event key is required")
	}
	switch workflowEntry.Action {
	case workflowsmodel.ActionContainerCleanup:
		return r.cleanupContainerEvent(ctx, workflowEntry)
	case workflowsmodel.ActionBuild:
		return r.buildWorkflow(ctx, workflowEntry)
	case workflowsmodel.ActionReschedule:
		return r.rescheduleWorkflow(ctx, workflowEntry)
	case workflowsmodel.ActionTerminate:
		return r.terminateWorkflow(ctx, workflowEntry)
	case workflowsmodel.ActionDelete:
		return r.deleteWorkflow(ctx, workflowEntry.ID, workflowEntry.UserID)
	case workflowsmodel.ActionJobCompleted:
		return r.handleJobCompleted(ctx, workflowEntry)
	case workflowsmodel.ActionJobFailed:
		return r.handleJobFailed(ctx, workflowEntry)
	default:
		return status.Errorf(codes.InvalidArgument, "unknown workflow action: %s", workflowEntry.Action)
	}
}

// workflowLifecycleMetadata is the workflow metadata lifecycle operations
// consume. Both the payload-bearing response and the payload-free metadata
// response satisfy it, so termination can use the metadata RPC while build
// and reschedule keep the full response they already fetched.
type workflowLifecycleMetadata interface {
	GetId() string
	GetUserId() string
	GetName() string
	GetKind() string
	GetGeneration() int64
	GetTerminatedAt() string
	GetLogRetention() bool
	GetBuildStatus() string
	GetCronExpression() string
	GetTimezone() string
	GetMaxConsecutiveJobFailuresAllowed() int32
	GetScheduleQuiescedAt() string
}

func isStaleWorkflowEvent(workflow workflowLifecycleMetadata, workflowEvent *workflowsmodel.WorkflowEvent) bool {
	return workflow.GetGeneration() != workflowEvent.Generation
}

// eventOwnerMatches fences an event on the workflow's owner. Handlers
// load metadata by workflow ID alone and several effects use the
// stored owner, so an event naming another user (or none) must be
// dropped like stale work before any effect, rather than acting on
// the owner's workflow.
func eventOwnerMatches(workflow workflowLifecycleMetadata, workflowEvent *workflowsmodel.WorkflowEvent) bool {
	// Compare parsed UUID identities, as authorization does: an
	// equivalent spelling (e.g. uppercase) of the owner's UUID is the
	// owner, not a mismatch. Non-UUID identities fall back to exact
	// comparison via CanonicalUUIDText.
	return workflowEvent.UserID != "" &&
		idempotency.CanonicalUUIDText(workflowEvent.UserID) == idempotency.CanonicalUUIDText(workflow.GetUserId())
}

// Run starts the workflow event execution loop.
func (r *Repository) Run(ctx context.Context) error {
	logger := loggerpkg.FromContext(ctx)
	r.runner.SetLogger(logger)
	return r.runner.Run(ctx)
}

func (r *Repository) processRecord(ctx context.Context, record *kgo.Record) error {
	ctxWithTrace, span := r.tp.Start(
		ctx,
		"workflow.worker.processRecord",
		trace.WithAttributes(
			attribute.String("topic", record.Topic),
			attribute.Int64("offset", record.Offset),
			attribute.Int64("partition", int64(record.Partition)),
			attribute.String("key", string(record.Key)),
		),
	)
	defer span.End()

	logger := loggerpkg.FromContext(ctxWithTrace)

	var workflowEntry workflowsmodel.WorkflowEvent
	if err := json.Unmarshal(record.Value, &workflowEntry); err != nil {
		logger.Error(
			"failed to unmarshal record",
			loggerpkg.TraceContext(ctxWithTrace),
			zap.String("topic", record.Topic),
			zap.Int64("offset", record.Offset),
			zap.Int32("partition", record.Partition),
			zap.String("error_type", fmt.Sprintf("%T", err)),
		)
		return nil
	}

	workflowErr := r.runTargetWorkflow(ctxWithTrace, &workflowEntry)
	if workflowErr == nil {
		logger.Info("record processed successfully",
			loggerpkg.TraceContext(ctxWithTrace),
			zap.String("topic", record.Topic),
			zap.Int64("offset", record.Offset),
			zap.Int32("partition", record.Partition),
		)
		return nil
	}

	fields := []zap.Field{
		loggerpkg.TraceContext(ctxWithTrace),
		zap.String("topic", record.Topic),
		zap.Int64("offset", record.Offset),
		zap.Int32("partition", record.Partition),
		zap.String("error_code", status.Code(workflowErr).String()),
	}
	if status.Code(workflowErr) == codes.Internal || status.Code(workflowErr) == codes.Unavailable {
		logger.Error("internal error while executing workflow", fields...)
	} else {
		logger.Warn("workflow execution failed", fields...)
	}

	return workflowErr
}

func (r *Repository) sendNotification(
	ctx context.Context,
	userID,
	workflowID,
	jobID,
	title,
	message,
	kind,
	notificationType,
	occurrenceKey string,
) error {
	var payload, notificationKey string
	switch notificationType {
	case notificationsmodel.EntityJob.ToString():
		//nolint:errcheck // The helper marshals only a fixed map of string values.
		payload, _ = notificationsmodel.CreateJobsNotificationPayload(title, message, workflowID, jobID)
		notificationKey = idempotency.JobNotificationEventKey(jobID, title)
	case notificationsmodel.EntityWorkflow.ToString():
		//nolint:errcheck // The helper marshals only a fixed map of string values.
		payload, _ = notificationsmodel.CreateWorkflowsNotificationPayload(title, message, workflowID)
		notificationKey = idempotency.WorkflowNotificationEventKey(workflowID, title, occurrenceKey)
	default:
		return status.Error(codes.InvalidArgument, "invalid notification kind")
	}

	_, err := r.svc.Notifications.CreateNotification(ctx, &notificationspb.CreateNotificationRequest{
		UserId:         userID,
		Kind:           kind,
		Payload:        payload,
		IdempotencyKey: notificationKey,
	})
	// The deterministic key identifies this event effect permanently. Mutable
	// display fields may drift before a Kafka replay, but an existing effect is
	// complete and must not prevent later effects from being emitted.
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return err
	}

	return nil
}

// The audience set names every service this repository may call.
func (r *Repository) withAuthorization(parentCtx context.Context) (context.Context, error) {
	return auth.WithInternalServiceAuthorization(
		parentCtx,
		r.auth,
		authSubject,
		auth.ServiceNameWorkflows,
		auth.ServiceNameJobs,
		auth.ServiceNameNotifications,
	)
}

func (r *Repository) containerSvcForRuntime(runtimeNodeID, endpoint string) (ContainerSvc, error) {
	if r.svc.CsvcForEndpoint == nil {
		return nil, status.Error(codes.FailedPrecondition, "container service factory is not configured")
	}

	return r.svc.CsvcForEndpoint(runtimeNodeID, endpoint)
}

// releaseLifecycleLock detaches caller cancellation; its explicit deadline bounds Redis socket I/O.
func (r *Repository) releaseLifecycleLock(parentCtx context.Context, key, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), lifecycleLockReleaseTimeout)
	defer cancel()
	//nolint:errcheck // Release is best effort; the lock may have expired or changed owners.
	_ = r.rdb.ReleaseDistributedLockWithToken(ctx, key, token)
}
