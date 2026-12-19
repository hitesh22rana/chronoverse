package main

// Embedded tzdata is a fallback only: system zoneinfo (the image
// tzdata package) takes precedence. It guarantees LoadLocation
// works identically in every schedule-computing process even if
// system zoneinfo is absent.
import (
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"time"
	_ "time/tzdata"

	_ "github.com/KimMachineGun/automemlimit"
	"github.com/docker/go-units"
	_ "go.uber.org/automaxprocs"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"

	"github.com/hitesh22rana/chronoverse/internal/app/executor"
	"github.com/hitesh22rana/chronoverse/internal/config"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	grpcclient "github.com/hitesh22rana/chronoverse/internal/pkg/grpc/client"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/redis"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
	executorrepo "github.com/hitesh22rana/chronoverse/internal/repository/executor"
	executorsvc "github.com/hitesh22rana/chronoverse/internal/service/executor"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	ExitOk = iota
	ExitError
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, cancel := svcpkg.Init()
	defer cancel()

	cfg, err := config.InitExecutionJobConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitError
	}

	heartbeatProvider, err := newHeartbeatProvider(cfg.ExecutionWorkerConfig.HeartbeatNAT64Prefixes)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitError
	}

	auth, err := auth.New()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitError
	}

	kafkaLifecycle := kafka.NewPartitionLifecycle()
	kfk, err := kafka.New(ctx, cfg.Kafka.ClientConfig(),
		kafka.WithConsumerGroup(cfg.Kafka.ConsumerGroup),
		kafka.WithConsumeTopics(kafka.TopicJobs),
		kafka.WithDisableAutoCommit(),
		kafka.WithPartitionLifecycle(kafkaLifecycle),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitError
	}
	defer kfk.Close()

	rdb, err := redis.New(ctx, cfg.Redis.ClientConfig())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitError
	}
	defer rdb.Close()

	//nolint:errcheck // InitExecutionJobConfig has already validated the same memory conversion.
	resourceLimits, _ := workloadResourceLimits(&cfg.ExecutionWorkerConfig)
	containerProvider, closeContainers := newContainerProvider(cfg, resourceLimits, rdb)
	defer svcpkg.CloseAndLog(ctx, closeContainers, "failed to close docker endpoint clients")

	workflowsConn, err := grpcclient.NewClient(
		cfg.WorkflowsService.ClientConfig(cfg.ClientTLS),
		grpcclient.DefaultCircuitBreakerConfig(),
		executionWorkerRetryConfig(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return ExitError
	}
	defer workflowsConn.Close()

	jobsConn, err := grpcclient.NewClient(
		cfg.JobsService.ClientConfig(cfg.ClientTLS),
		grpcclient.DefaultCircuitBreakerConfig(),
		executionWorkerRetryConfig(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return ExitError
	}
	defer jobsConn.Close()

	notificationsConn, err := grpcclient.NewClient(
		cfg.NotificationsService.ClientConfig(cfg.ClientTLS),
		grpcclient.DefaultCircuitBreakerConfig(),
		executionWorkerRetryConfig(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return ExitError
	}
	defer notificationsConn.Close()

	repo, err := executorrepo.New(&executorrepo.Config{
		WorkerID:                    cfg.ExecutionWorkerConfig.WorkerID,
		Concurrency:                 cfg.ExecutionWorkerConfig.Concurrency,
		AwaitingReconciliationLimit: cfg.ExecutionWorkerConfig.AwaitingReconciliationLimit,
		LeaseDuration:               cfg.ExecutionWorkerConfig.LeaseDuration,
		LeaseRenewInterval:          cfg.ExecutionWorkerConfig.LeaseRenewInterval,
		SystemRetryLimit:            cfg.ExecutionWorkerConfig.SystemRetryLimit,
		SystemRetryBackoff:          cfg.ExecutionWorkerConfig.SystemRetryBackoff,
		RecoveryInterval:            cfg.ExecutionWorkerConfig.RecoveryInterval,
		RecoveryBatchSize:           cfg.ExecutionWorkerConfig.RecoveryBatchSize,
		JobLogBatchSize:             cfg.ExecutionWorkerConfig.JobLogBatchSize,
		JobLogBatchInterval:         cfg.ExecutionWorkerConfig.JobLogBatchInterval,
		JobLogPublishTimeout:        cfg.ExecutionWorkerConfig.JobLogPublishTimeout,
		JobLogPublishRetries:        cfg.ExecutionWorkerConfig.JobLogPublishRetries,
		JobLogPublishBackoff:        cfg.ExecutionWorkerConfig.JobLogPublishBackoff,
		JobLogLiveTimeout:           cfg.ExecutionWorkerConfig.JobLogLiveTimeout,
		JobLogLiveBufferSize:        cfg.ExecutionWorkerConfig.JobLogLiveBufferSize,
	}, auth, kfk, rdb, kafkaLifecycle, &executorrepo.Services{
		Workflows:       workflowspb.NewWorkflowsServiceClient(workflowsConn),
		Jobs:            jobspb.NewJobsServiceClient(jobsConn),
		Notifications:   notificationspb.NewNotificationsServiceClient(notificationsConn),
		CsvcForEndpoint: containerProvider,
		Hsvc:            heartbeatProvider,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return ExitError
	}
	svc := executorsvc.New(repo)
	app := executor.New(ctx, svc)

	loggerpkg.FromContext(ctx).Info(
		"starting job",
		loggerpkg.TraceContext(ctx),
		zap.String("name", svcpkg.Info().GetName()),
		zap.String("version", svcpkg.Info().GetVersion()),
		zap.String("environment", cfg.Environment.Env),
		zap.Int("gomaxprocs", runtime.GOMAXPROCS(0)),
		zap.Int64("gomemlimit", debug.SetMemoryLimit(-1)),
	)

	return svcpkg.WorkerExitCode(ctx, app.Run(ctx), os.Stderr)
}

func executionWorkerRetryConfig() *grpcclient.RetryConfig {
	return &grpcclient.RetryConfig{
		MaxAttempts:        3,
		BackoffExponential: 100 * time.Millisecond,
		RetryableCodes:     []codes.Code{codes.Unavailable, codes.DeadlineExceeded},
		PerRetryTimeout:    5 * time.Second,
	}
}

// workloadResourceLimits converts the validated execution worker configuration
// into container limits. ExecutionWorkerConfig.validate rejects out-of-range
// values before startup reaches this point.
func workloadResourceLimits(cfg *config.ExecutionWorkerConfig) (container.ResourceLimits, error) {
	if cfg == nil {
		return container.ResourceLimits{}, nil
	}

	memoryBytes, err := units.RAMInBytes(cfg.WorkloadMemory)
	if err != nil {
		return container.ResourceLimits{}, fmt.Errorf("invalid EXECUTION_WORKER_WORKLOAD_CONTAINER_MEMORY: %w", err)
	}

	return container.ResourceLimits{
		MemoryBytes: memoryBytes,
		NanoCPUs:    int64(math.Round(cfg.WorkloadCPUs * 1e9)),
		PidsLimit:   cfg.WorkloadPidsLimit,
	}, nil
}
