//nolint:testpackage // Behavioral tests drive the unexported claimed-run state machine.
package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	containerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	// claimedJobID, claimedWorkflowID and claimedLeaseToken are the durable
	// identities every command for one claim must carry. Ownership assertions
	// compare against them, so a command built from any other job or lease fails.
	claimedJobID      = "job-1"
	claimedWorkflowID = "workflow-1"
	claimedLeaseToken = "lease-1"
	// claimedRunBound bounds every wait for the executor's own goroutines, so a
	// broken cancellation path fails the test instead of hanging the suite.
	claimedRunBound = 10 * time.Second
	// claimedHeartbeatPayload is a valid HEARTBEAT workflow body; it routes
	// execution to the heartbeat seam instead of a container runtime.
	claimedHeartbeatPayload = `{"endpoint":"https://example.test/health","timeout":"5s"}`
	// claimedContainerPayload is a valid CONTAINER workflow body.
	claimedContainerPayload = `{"image":"alpine:3.22","cmd":["echo","ok"],"timeout":"5s"}`
)

// jobCommand names one jobs-service command the executor can issue.
type jobCommand string

const (
	commandRenewLease   jobCommand = "RenewJobLease"
	commandScheduleJob  jobCommand = "ScheduleJob"
	commandReleaseRetry jobCommand = "ReleaseJobForRetry"
	commandCancelClaim  jobCommand = "CancelClaimedJob"
	commandFailJob      jobCommand = "FailJob"
	commandCompleteJob  jobCommand = "CompleteJob"
	commandAttach       jobCommand = "AttachJobContainer"
)

// recordedCommand is one jobs-service command reduced to the fields that carry
// ownership, scheduling and settlement decisions. Assertions read these fields
// instead of the executor's internal call sequence, so an equivalent
// reimplementation still passes.
type recordedCommand struct {
	Op                   jobCommand
	JobID                string
	WorkflowID           string
	UserID               string
	Trigger              string
	LeaseToken           string
	CommandID            string
	ScheduledAt          string
	NextAttemptAt        string
	WorkflowGeneration   int64
	LeaseDurationSeconds int32
	ErrorCode            string
	ErrorMessage         string
	FailureKind          string
	TerminalReasonCode   string
}

// settleOp reports whether an operation settles a claim. Renewal, scheduling and
// container attachment are progress, not settlement.
func settleOp(op jobCommand) bool {
	switch op {
	case commandCompleteJob, commandReleaseRetry, commandCancelClaim, commandFailJob:
		return true
	case commandRenewLease, commandScheduleJob, commandAttach:
		return false
	default:
		panic(fmt.Sprintf("%q is unclassified by settleOp", op))
	}
}

// leaseScoped reports whether a command acts on the claimed job's lease.
// ScheduleJob creates a new job for the workflow, so it is deliberately not scoped
// to the claim and carries neither a job id nor a lease token.
func leaseScoped(op jobCommand) bool {
	switch op {
	case commandRenewLease, commandAttach, commandReleaseRetry, commandCancelClaim, commandFailJob, commandCompleteJob:
		return true
	case commandScheduleJob:
		return false
	default:
		panic(fmt.Sprintf("%q is unclassified by leaseScoped", op))
	}
}

// commandScoped reports whether a command must be replay safe through a command
// id. RenewJobLease extends a lease in place and ScheduleJob deduplicates on the
// scheduling instant, so neither carries one.
func commandScoped(op jobCommand) bool {
	switch op {
	case commandAttach, commandReleaseRetry, commandCancelClaim, commandFailJob, commandCompleteJob:
		return true
	case commandRenewLease, commandScheduleJob:
		return false
	default:
		panic(fmt.Sprintf("%q is unclassified by commandScoped", op))
	}
}

// jobsCallLog records the jobs-service commands one claimed run issued. It is
// mutex guarded because the executor's lease-renewal loop writes to it from its
// own goroutine while the test reads it. Commands are held by pointer so the
// executor's own goroutines never hand a test a torn copy.
type jobsCallLog struct {
	mu       sync.Mutex
	commands []*recordedCommand
}

func (l *jobsCallLog) add(command *recordedCommand) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.commands = append(l.commands, command)
}

func (l *jobsCallLog) snapshot() []*recordedCommand {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]*recordedCommand(nil), l.commands...)
}

// settleOps returns the commands that settled a claim, in issue order.
func settleOps(commands []*recordedCommand) []jobCommand {
	ops := make([]jobCommand, 0, len(commands))
	for _, command := range commands {
		if settleOp(command.Op) {
			ops = append(ops, command.Op)
		}
	}

	return ops
}

func countOp(commands []*recordedCommand, op jobCommand) int {
	count := 0
	for _, command := range commands {
		if command.Op == op {
			count++
		}
	}

	return count
}

func firstOp(commands []*recordedCommand, op jobCommand) (*recordedCommand, bool) {
	for _, command := range commands {
		if command.Op == op {
			return command, true
		}
	}

	return nil, false
}

// scriptedJobsClient is a jobs-service seam that records every command and
// leaves each outcome to the test. Nil hooks succeed, so a test only has to
// describe the failure it exercises. Every hook receives the caller's context so
// a test can observe the executor's cancellation directly.
type scriptedJobsClient struct {
	cleanupReceipts sync.Map
	getReceipt      func(context.Context, *jobspb.ContainerCleanupReceiptRequest) (*jobspb.GetContainerCleanupReceiptResponse, error)
	recordReceipt   func(context.Context, *jobspb.ContainerCleanupReceiptRequest) error
	jobspb.JobsServiceClient

	log *jobsCallLog

	renewLease         func(context.Context, *jobspb.RenewJobLeaseRequest) error
	scheduleJob        func(context.Context, *jobspb.ScheduleJobRequest) error
	releaseJobForRetry func(context.Context, *jobspb.ReleaseJobForRetryRequest) error
	cancelClaimedJob   func(context.Context, *jobspb.CancelClaimedJobRequest) error
	failJob            func(context.Context, *jobspb.FailJobRequest) error
	completeJob        func(context.Context, *jobspb.CompleteJobRequest) error
	attachJobContainer func(context.Context, *jobspb.AttachJobContainerRequest) error
}

func (c *scriptedJobsClient) RenewJobLease(
	ctx context.Context,
	req *jobspb.RenewJobLeaseRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.RenewJobLeaseResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:                   commandRenewLease,
		JobID:                req.GetId(),
		LeaseToken:           req.GetLeaseToken(),
		LeaseDurationSeconds: req.GetLeaseDurationSeconds(),
		WorkflowGeneration:   req.GetWorkflowGeneration(),
	})
	if c.renewLease != nil {
		if err := c.renewLease(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.RenewJobLeaseResponse{}, nil
}

func (c *scriptedJobsClient) ScheduleJob(
	ctx context.Context,
	req *jobspb.ScheduleJobRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ScheduleJobResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:                 commandScheduleJob,
		WorkflowID:         req.GetWorkflowId(),
		UserID:             req.GetUserId(),
		Trigger:            req.GetTrigger(),
		ScheduledAt:        req.GetScheduledAt(),
		WorkflowGeneration: req.GetWorkflowGeneration(),
	})
	if c.scheduleJob != nil {
		if err := c.scheduleJob(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.ScheduleJobResponse{Id: "scheduled-follow-up"}, nil
}

func (c *scriptedJobsClient) ReleaseJobForRetry(
	ctx context.Context,
	req *jobspb.ReleaseJobForRetryRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ReleaseJobForRetryResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:            commandReleaseRetry,
		JobID:         req.GetId(),
		LeaseToken:    req.GetLeaseToken(),
		CommandID:     req.GetCommandId(),
		NextAttemptAt: req.GetNextAttemptAt(),
		ErrorCode:     req.GetErrorCode(),
		ErrorMessage:  req.GetErrorMessage(),
	})
	if c.releaseJobForRetry != nil {
		if err := c.releaseJobForRetry(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.ReleaseJobForRetryResponse{}, nil
}

func (c *scriptedJobsClient) CancelClaimedJob(
	ctx context.Context,
	req *jobspb.CancelClaimedJobRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.CancelClaimedJobResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:                 commandCancelClaim,
		JobID:              req.GetId(),
		LeaseToken:         req.GetLeaseToken(),
		CommandID:          req.GetCommandId(),
		TerminalReasonCode: req.GetTerminalReasonCode(),
	})
	if c.cancelClaimedJob != nil {
		if err := c.cancelClaimedJob(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.CancelClaimedJobResponse{}, nil
}

func (c *scriptedJobsClient) FailJob(
	ctx context.Context,
	req *jobspb.FailJobRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.FailJobResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:                 commandFailJob,
		JobID:              req.GetId(),
		LeaseToken:         req.GetLeaseToken(),
		CommandID:          req.GetCommandId(),
		ErrorCode:          req.GetErrorCode(),
		ErrorMessage:       req.GetErrorMessage(),
		FailureKind:        req.GetFailureKind(),
		TerminalReasonCode: req.GetTerminalReasonCode(),
	})
	if c.failJob != nil {
		if err := c.failJob(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.FailJobResponse{}, nil
}

func (c *scriptedJobsClient) CompleteJob(
	ctx context.Context,
	req *jobspb.CompleteJobRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.CompleteJobResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:         commandCompleteJob,
		JobID:      req.GetId(),
		LeaseToken: req.GetLeaseToken(),
		CommandID:  req.GetCommandId(),
	})
	if c.completeJob != nil {
		if err := c.completeJob(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.CompleteJobResponse{}, nil
}

func (c *scriptedJobsClient) AttachJobContainer(
	ctx context.Context,
	req *jobspb.AttachJobContainerRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.AttachJobContainerResponse,
	error,
) {
	c.log.add(&recordedCommand{
		Op:         commandAttach,
		JobID:      req.GetId(),
		LeaseToken: req.GetLeaseToken(),
		CommandID:  req.GetCommandId(),
	})
	if c.attachJobContainer != nil {
		if err := c.attachJobContainer(ctx, req); err != nil {
			return nil, err
		}
	}

	return &jobspb.AttachJobContainerResponse{}, nil
}

// workflowLookupLog counts the workflow reads one claimed run performed, so a
// test can prove the executor never reached the workflow or the execution seam
// instead of merely failing later.
type workflowLookupLog struct {
	mu      sync.Mutex
	lookups []string
}

func (l *workflowLookupLog) record(workflowID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.lookups = append(l.lookups, workflowID)
}

func (l *workflowLookupLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return len(l.lookups)
}

// scriptedWorkflowsClient serves one workflow snapshot and records every read.
type scriptedWorkflowsClient struct {
	workflowspb.WorkflowsServiceClient

	log          *workflowLookupLog
	flow         *workflowspb.GetWorkflowByIDResponse
	metadataFlow *workflowspb.GetWorkflowMetadataResponse
	failure      error
	// byIDFailure fails only the payload-bearing read.
	byIDFailure        error
	quiescedCalls      []*workflowspb.SetWorkflowScheduleQuiescedRequest
	quiescedErr        error
	quiescedNotApplied bool
}

// scriptedNotificationsClient records every CreateNotification request
// and leaves the outcome to the test. A nil hook succeeds.
type scriptedNotificationsClient struct {
	notificationspb.NotificationsServiceClient

	mu       sync.Mutex
	requests []*notificationspb.CreateNotificationRequest
	create   func(context.Context, *notificationspb.CreateNotificationRequest) error
}

func (c *scriptedNotificationsClient) CreateNotification(
	ctx context.Context,
	req *notificationspb.CreateNotificationRequest,
	_ ...grpc.CallOption,
) (*notificationspb.CreateNotificationResponse, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	if c.create != nil {
		if err := c.create(ctx, req); err != nil {
			return nil, err
		}
	}
	return &notificationspb.CreateNotificationResponse{}, nil
}

func (c *scriptedNotificationsClient) recorded() []*notificationspb.CreateNotificationRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*notificationspb.CreateNotificationRequest(nil), c.requests...)
}

func (c *scriptedWorkflowsClient) GetWorkflowMetadata(
	_ context.Context,
	req *workflowspb.GetWorkflowMetadataRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.GetWorkflowMetadataResponse,
	error,
) {
	c.log.record(req.GetId())
	if c.failure != nil {
		return nil, c.failure
	}
	if c.metadataFlow != nil {
		return c.metadataFlow, nil
	}
	if c.flow == nil {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	return &workflowspb.GetWorkflowMetadataResponse{
		Id:                               c.flow.GetId(),
		UserId:                           c.flow.GetUserId(),
		Name:                             c.flow.GetName(),
		Kind:                             c.flow.GetKind(),
		TerminatedAt:                     c.flow.GetTerminatedAt(),
		LogRetention:                     c.flow.GetLogRetention(),
		Generation:                       c.flow.GetGeneration(),
		BuildStatus:                      c.flow.GetBuildStatus(),
		Schedule:                         &workflowspb.Schedule{CronExpression: c.flow.GetSchedule().GetCronExpression(), Timezone: c.flow.GetSchedule().GetTimezone()},
		MaxConsecutiveJobFailuresAllowed: c.flow.GetMaxConsecutiveJobFailuresAllowed(),
		ScheduleQuiescedAt:               c.flow.GetScheduleQuiescedAt(),
	}, nil
}

func (c *scriptedWorkflowsClient) SetWorkflowScheduleQuiesced(
	_ context.Context,
	req *workflowspb.SetWorkflowScheduleQuiescedRequest,
	_ ...grpc.CallOption,
) (*workflowspb.SetWorkflowScheduleQuiescedResponse, error) {
	c.quiescedCalls = append(c.quiescedCalls, req)
	if c.flow != nil {
		c.flow.ScheduleQuiescedAt = "2026-01-01T00:00:00Z"
	}
	if c.metadataFlow != nil {
		c.metadataFlow.ScheduleQuiescedAt = "2026-01-01T00:00:00Z"
	}
	if c.quiescedErr != nil {
		return nil, c.quiescedErr
	}
	return &workflowspb.SetWorkflowScheduleQuiescedResponse{Applied: !c.quiescedNotApplied}, nil
}

func (c *scriptedWorkflowsClient) GetWorkflowByID(
	_ context.Context,
	req *workflowspb.GetWorkflowByIDRequest,
	_ ...grpc.CallOption,
) (
	*workflowspb.GetWorkflowByIDResponse,
	error,
) {
	c.log.record(req.GetId())
	if c.failure != nil {
		return nil, c.failure
	}
	if c.byIDFailure != nil {
		return nil, c.byIDFailure
	}

	return c.flow, nil
}

// failingTokenAuth refuses to mint the internal service token, which is what a
// misconfigured or expired signing key looks like to the worker.
type failingTokenAuth struct{}

func (failingTokenAuth) IssueToken(context.Context, string, ...string) (string, error) {
	return "", status.Error(codes.Unavailable, "auth signing key is unavailable")
}

func (failingTokenAuth) ValidateToken(context.Context, string) (context.Context, *jwt.Token, error) {
	return context.Background(), &jwt.Token{}, nil
}

// blockingHeartbeatSvc holds a heartbeat execution open until its context ends,
// exactly like a real endpoint call. It reports the cancellation it observed so a
// test can prove lease loss stops in-flight work.
type blockingHeartbeatSvc struct {
	started   chan struct{}
	stopped   chan error
	startOnce sync.Once
}

// newBlockingHeartbeatSvc returns the heartbeat seam plus the channels a test
// uses to observe that execution really started and really ended.
func newBlockingHeartbeatSvc() *blockingHeartbeatSvc {
	return &blockingHeartbeatSvc{
		started: make(chan struct{}),
		stopped: make(chan error, 1),
	}
}

func (s *blockingHeartbeatSvc) Execute(ctx context.Context, _ time.Duration, _ string, _ int, _ map[string][]string) error {
	s.startOnce.Do(func() { close(s.started) })
	<-ctx.Done()
	err := status.Errorf(codes.Canceled, "heartbeat execution canceled: %v", ctx.Err())
	s.stopped <- err

	return err
}

// observedContainerSvc runs a workload to an immediate clean exit and records
// every build, execution and removal so a test can prove a container was never
// started for a claim that must not execute.
type observedContainerSvc struct {
	intentTestLifecycle
	mu       sync.Mutex
	executes []string
	removes  []string
}

func (s *observedContainerSvc) Build(context.Context, string) error {
	return nil
}

func (*observedContainerSvc) ImageExists(context.Context, string) (bool, error) {
	return true, nil
}

func (*observedContainerSvc) DockerHost() string {
	return "tcp://docker-proxy:2375"
}

func (s *observedContainerSvc) Execute(
	_ context.Context,
	_ time.Duration,
	image string,
	_, _ []string,
) (containerID string, logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	s.mu.Lock()
	s.executes = append(s.executes, image)
	s.mu.Unlock()

	// The workload finishes immediately, so both channels are already drained when
	// the executor starts reading them.
	logCh := make(chan *jobsmodel.JobLog)
	errCh := make(chan error)
	close(logCh)
	close(errCh)

	return "container-1", logCh, errCh, nil
}

func (*observedContainerSvc) Logs(
	context.Context,
	string,
) (logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	return nil, nil, nil
}

func (s *observedContainerSvc) Inspect(ctx context.Context, id string) (*containerpkg.State, error) {
	return s.intentTestLifecycle.Inspect(ctx, id)
}

func (s *observedContainerSvc) Remove(_ context.Context, containerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.removes = append(s.removes, containerID)
	return nil
}

func (*observedContainerSvc) Terminate(context.Context, string) error {
	return nil
}

func (s *observedContainerSvc) executionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.executes)
}

func (s *observedContainerSvc) removals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.removes...)
}

// failingContainerSvc runs a workload that exits non-zero and records every
// execution and removal, including the removals that fail. executeErr replaces
// the non-zero exit with a bare gRPC code, which is what separates a user mistake
// from a retryable runtime fault.
type failingContainerSvc struct {
	intentTestLifecycle
	removeErr  error
	executeErr error

	mu       sync.Mutex
	executes int
	removes  []string
}

func (*failingContainerSvc) Build(context.Context, string) error {
	return nil
}

func (*failingContainerSvc) ImageExists(context.Context, string) (bool, error) {
	return true, nil
}

func (*failingContainerSvc) DockerHost() string {
	return "tcp://docker-proxy:2375"
}

func (s *failingContainerSvc) Execute(
	context.Context,
	time.Duration,
	string,
	[]string,
	[]string,
) (containerID string, logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	s.mu.Lock()
	s.executes++
	s.mu.Unlock()

	logCh := make(chan *jobsmodel.JobLog)
	errCh := make(chan error, 1)
	close(logCh)
	failure := s.executeErr
	if failure == nil {
		failure = terminalreason.Wrap(
			terminalreason.NonZeroExit,
			status.Error(codes.Aborted, "container exited with non-zero code: 1"),
		)
	}
	errCh <- failure
	close(errCh)

	return "container-1", logCh, errCh, nil
}

func (*failingContainerSvc) Logs(
	context.Context,
	string,
) (logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	return nil, nil, nil
}

func (s *failingContainerSvc) Inspect(ctx context.Context, id string) (*containerpkg.State, error) {
	return s.intentTestLifecycle.Inspect(ctx, id)
}

func (s *failingContainerSvc) Remove(_ context.Context, containerID string) error {
	s.mu.Lock()
	s.removes = append(s.removes, containerID)
	s.mu.Unlock()

	return s.removeErr
}

func (*failingContainerSvc) Terminate(context.Context, string) error {
	return nil
}

func (s *failingContainerSvc) executionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.executes
}

func (s *failingContainerSvc) removals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.removes...)
}

// containerObserver is the surface a test asserts on after a run: how many
// workloads were started, and which containers the executor removed.
type containerObserver interface {
	executionCount() int
	removals() []string
}

// claimedRunFixture bundles the seams one claimed-run test drives.
type claimedRunFixture struct {
	repo      *Repository
	log       *jobsCallLog
	lookups   *workflowLookupLog
	container containerObserver
}

// newClaimedRunFixture builds a Repository whose only live collaborators are the
// recording jobs client, the scripted workflow read and the supplied execution
// seams. The handoff registry starts with one activated permit for this claim, so
// tests can observe exactly when the worker stops tracking a settled job.
func newClaimedRunFixture(
	jobs *scriptedJobsClient,
	workflows *scriptedWorkflowsClient,
	heartbeat *blockingHeartbeatSvc,
	container ContainerSvc,
) *claimedRunFixture {
	return newClaimedRunFixtureWithAuth(jobs, workflows, heartbeat, container, fakeAuth{})
}

// newClaimedRunFixtureWithAuth is the fixture constructor for the cases that must
// drive a non-default authorization seam.
func newClaimedRunFixtureWithAuth(
	jobs *scriptedJobsClient,
	workflows *scriptedWorkflowsClient,
	heartbeat *blockingHeartbeatSvc,
	container ContainerSvc,
	auth auth.IAuth,
) *claimedRunFixture {
	log := &jobsCallLog{}
	lookups := &workflowLookupLog{}
	jobs.log = log
	workflows.log = lookups

	gate := newHandoffRegistry(1)
	entry, owner, err := gate.getOrReserve("claim-command", &jobspb.ClaimJobRequest{Id: claimedJobID, WorkflowId: claimedWorkflowID})
	if err != nil || !owner {
		panic("claimed run fixture could not reserve a handoff permit")
	}
	if !gate.activate(entry, &jobspb.ClaimJobResponse{Claimed: true, Id: claimedJobID, LeaseToken: claimedLeaseToken}) {
		panic("claimed run fixture could not activate a handoff permit")
	}

	var observed containerObserver
	if container == nil {
		recorder := &observedContainerSvc{}
		container = recorder
		observed = recorder
	} else {
		recorder, ok := container.(containerObserver)
		if !ok {
			panic("claimed run fixture container must report executions and removals")
		}
		observed = recorder
	}

	var hsvc HeartBeatSvc
	if heartbeat != nil {
		hsvc = heartbeat
	}

	repo := &Repository{
		tp:       otel.Tracer("executor-claimed-run-test"),
		cfg:      claimedRunConfig(),
		auth:     auth,
		handoffs: gate,
		svc: &Services{
			Jobs:      jobs,
			Workflows: workflows,
			Hsvc:      hsvc,
			CsvcForEndpoint: func(nodeID, endpoint string) (ContainerSvc, error) {
				if endpoint == "" {
					return nil, status.Errorf(codes.Unavailable, "no runtime endpoint for node %q", nodeID)
				}
				return container, nil
			},
		},
	}

	return &claimedRunFixture{repo: repo, log: log, lookups: lookups, container: observed}
}

// claimedRunConfig keeps lease renewals fast enough to observe inside a test
// while leaving enough retry budget that a single execution failure is released
// instead of failed.
func claimedRunConfig() Config {
	return Config{
		WorkerID:            "worker-1",
		Concurrency:         1,
		LeaseDuration:       time.Minute,
		LeaseRenewInterval:  5 * time.Millisecond,
		SystemRetryLimit:    3,
		SystemRetryBackoff:  time.Minute,
		JobLogBatchSize:     10,
		JobLogBatchInterval: time.Hour,
	}
}

// claimedJob is the claim snapshot a worker received from ClaimJob.
func claimedJob(attempts int32) *jobspb.ClaimJobResponse {
	return &jobspb.ClaimJobResponse{
		Claimed:          true,
		Id:               claimedJobID,
		WorkflowId:       claimedWorkflowID,
		UserId:           "user-1",
		Trigger:          jobsmodel.JobTriggerAutomatic.ToString(),
		Attempts:         attempts,
		LeaseToken:       claimedLeaseToken,
		RuntimeNodeId:    "runtime-1",
		RuntimeEndpoint:  "tcp://docker-proxy:2375",
		LeaseExpiresAt:   time.Now().Add(time.Minute).Format(time.RFC3339Nano),
		ScheduledAt:      time.Now().Format(time.RFC3339Nano),
		DispatchAttempts: 1,
	}
}

// heartbeatWorkflow is a ready HEARTBEAT workflow snapshot. Generation 1
// matches the dispatch stamp most claimed-run fixtures pass, mirroring the
// production invariant that a claim stamp never exceeds the workflow
// generation it was dispatched under.
func heartbeatWorkflow() *workflowspb.GetWorkflowByIDResponse {
	return &workflowspb.GetWorkflowByIDResponse{
		Id:           claimedWorkflowID,
		UserId:       "user-1",
		Kind:         workflowsmodel.KindHeartbeat.ToString(),
		BuildStatus:  workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
		Schedule:     &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"},
		Generation:   1,
		Payload:      claimedHeartbeatPayload,
		LogRetention: false,
	}
}

// containerWorkflow is a ready CONTAINER workflow snapshot.
func containerWorkflow() *workflowspb.GetWorkflowByIDResponse {
	return &workflowspb.GetWorkflowByIDResponse{
		Id:                  claimedWorkflowID,
		UserId:              "user-1",
		Kind:                workflowsmodel.KindContainer.ToString(),
		BuildStatus:         workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
		Schedule:            &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"},
		Generation:          1,
		Payload:             claimedContainerPayload,
		LogRetention:        false,
		ResolvedImageDigest: "alpine@sha256:abc",
	}
}

// assertSingleSettlement fails unless the run issued exactly the given claim
// settlement, which is the durable decision a claimed run must make exactly once.
func assertSingleSettlement(t *testing.T, log *jobsCallLog, want jobCommand) {
	t.Helper()

	ops := settleOps(log.snapshot())
	if len(ops) != 1 || ops[0] != want {
		t.Fatalf("claim settlements = %v, want exactly [%s]", ops, want)
	}
}

// assertNoOwnershipStealing fails when any command the run issued carried a job
// id or lease token other than the ones the claim granted it, or when a
// state-changing command was not made replay safe.
func assertNoOwnershipStealing(t *testing.T, log *jobsCallLog) {
	t.Helper()

	for _, command := range log.snapshot() {
		if commandScoped(command.Op) && command.CommandID == "" {
			t.Fatalf("%s carried no command id, want a replay-safe command", command.Op)
		}
		if !leaseScoped(command.Op) {
			continue
		}
		if command.LeaseToken != claimedLeaseToken {
			t.Fatalf("%s used lease token %q, want the claimed token %q", command.Op, command.LeaseToken, claimedLeaseToken)
		}
		if command.JobID != claimedJobID {
			t.Fatalf("%s used job id %q, want the claimed job %q", command.Op, command.JobID, claimedJobID)
		}
	}
}

// TestRunClaimedWorkflowRejectsClaimUserMismatch proves a claim whose
// job-row user differs from the workflow owner never executes or
// schedules a successor for the owner; it is released as a system
// fault instead.
func TestRunClaimedWorkflowRejectsClaimUserMismatch(t *testing.T) {
	t.Parallel()
	for _, claimUser := range []string{"user-2", ""} {
		jobs := &scriptedJobsClient{}
		fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: heartbeatWorkflow()}, nil, nil)
		claim := claimedJob(1)
		claim.UserId = claimUser
		if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 1); err != nil {
			t.Fatalf("runClaimedWorkflow() error = %v, want nil once released", err)
		}
		commands := fixture.log.snapshot()
		assertSingleSettlement(t, fixture.log, commandReleaseRetry)
		if got := countOp(commands, commandScheduleJob); got != 0 {
			t.Fatalf("follow-up schedules = %d, want 0 for mismatched claim user %q", got, claimUser)
		}
	}
}

// TestRunClaimedWorkflowStopsBeforeWorkflowReadWhenLeaseRenewalFails proves the
// executor proves lease authority before it reads the workflow or touches any
// execution seam. The mandatory first renewal is what distinguishes a job this
// worker still owns from one another worker already took over, so a rejected
// renewal must stop the run before any workload or follow-up schedule exists.
func TestRunClaimedWorkflowStopsBeforeWorkflowReadWhenLeaseRenewalFails(t *testing.T) {
	t.Parallel()

	renewed := make(chan struct{}, 1)
	jobs := &scriptedJobsClient{
		renewLease: func(context.Context, *jobspb.RenewJobLeaseRequest) error {
			select {
			case renewed <- struct{}{}:
			default:
			}
			return status.Error(codes.FailedPrecondition, "lease is no longer held")
		},
	}
	fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: containerWorkflow()}, nil, nil)

	err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 1)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.FailedPrecondition, err)
	}

	select {
	case <-renewed:
	case <-time.After(claimedRunBound):
		t.Fatal("timed out waiting for the mandatory lease renewal")
	}

	commands := fixture.log.snapshot()
	if got := fixture.lookups.count(); got != 0 {
		t.Fatalf("workflow reads = %d, want 0 after a failed lease renewal", got)
	}
	if got := settleOps(commands); len(got) != 0 {
		t.Fatalf("claim settlements = %v, want none: the lost lease belongs to another worker", got)
	}
	if got := countOp(commands, commandScheduleJob); got != 0 {
		t.Fatalf("follow-up schedules = %d, want 0 after a failed lease renewal", got)
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 after a failed lease renewal", got)
	}
	assertNoOwnershipStealing(t, fixture.log)

	if got := fixture.repo.handoffs.size(); got != 1 {
		t.Fatalf("handoff permits = %d, want 1: reconciliation must still observe the ambiguous lease", got)
	}
}

// TestRunClaimedWorkflowCancelsExecutionWhenLeaseRenewalFailsMidRun proves a
// lease lost mid-run stops in-flight work instead of letting it finish and settle
// the claim. The heartbeat seam blocks until the executor's own context ends, so
// the assertion is about real cancellation rather than call ordering.
func TestRunClaimedWorkflowCancelsExecutionWhenLeaseRenewalFailsMidRun(t *testing.T) {
	t.Parallel()

	heartbeat := newBlockingHeartbeatSvc()
	jobs := &scriptedJobsClient{renewLease: loseLeaseAfterFirstRenewal(heartbeat)}
	fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: heartbeatWorkflow()}, heartbeat, nil)

	claim := claimedJob(1)
	claim.Trigger = jobsmodel.JobTriggerManual.ToString()

	// The run gets its own deadline so a cancellation regression fails this test
	// with a precise cause instead of stalling until the suite timeout. The
	// deadline check below proves the run ended on its own: without it the
	// deadline alone would cancel the heartbeat and make a broken executor look
	// correct.
	runCtx, cancelRun := context.WithTimeout(t.Context(), claimedRunBound)
	defer cancelRun()

	if err := fixture.repo.runClaimedWorkflow(runCtx, claim, time.Now(), 0); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim is released", err)
	}
	if err := runCtx.Err(); err != nil {
		t.Fatalf("run context ended with %v, want the renewal failure alone to stop the run", err)
	}

	assertHeartbeatStartedAndCanceled(t, heartbeat)
	assertSingleSettlement(t, fixture.log, commandReleaseRetry)
	commands := fixture.log.snapshot()
	release, ok := firstOp(commands, commandReleaseRetry)
	if !ok {
		t.Fatal("no ReleaseJobForRetry command was recorded")
	}
	if got := release.ErrorCode; got != codes.Canceled.String() {
		t.Fatalf("release error code = %q, want %q so recovery treats it as a system fault", got, codes.Canceled.String())
	}
	if got := release.ErrorMessage; got == "" {
		t.Fatal("release carried no error message, want the lease-loss cause")
	}
	assertFutureBackoff(t, release.NextAttemptAt)
	if got := countOp(commands, commandCompleteJob); got != 0 {
		t.Fatalf("completions = %d, want 0: a lost lease must never report success", got)
	}
	assertNoOwnershipStealing(t, fixture.log)

	if got := fixture.repo.handoffs.size(); got != 0 {
		t.Fatalf("handoff permits = %d, want 0 once the jobs service accepted the release", got)
	}
}

// loseLeaseAfterFirstRenewal builds a renewal hook that proves the lease once and
// then loses it, but only once a workload is in flight. Waiting for the workload
// before failing is what makes the mid-run cancellation deterministic instead of a
// race against the renewal ticker.
func loseLeaseAfterFirstRenewal(heartbeat *blockingHeartbeatSvc) func(context.Context, *jobspb.RenewJobLeaseRequest) error {
	var renewals atomic.Int32

	return func(ctx context.Context, _ *jobspb.RenewJobLeaseRequest) error {
		if renewals.Add(1) == 1 {
			return nil
		}
		select {
		case <-heartbeat.started:
		case <-ctx.Done():
		}

		return status.Error(codes.FailedPrecondition, "lease is no longer held")
	}
}

// assertHeartbeatStartedAndCanceled proves the execution seam both ran and was
// stopped by the executor's own cancellation, without waiting: after runClaimedWorkflow
// returns, the channels already carry the outcome.
func assertHeartbeatStartedAndCanceled(t *testing.T, heartbeat *blockingHeartbeatSvc) {
	t.Helper()

	select {
	case <-heartbeat.started:
	default:
		t.Fatal("heartbeat execution never started, so the test proved nothing")
	}
	select {
	case stopped := <-heartbeat.stopped:
		if status.Code(stopped) != codes.Canceled {
			t.Fatalf("heartbeat cancellation = %s, want %s: %v", status.Code(stopped), codes.Canceled, stopped)
		}
	default:
		t.Fatal("a failed lease renewal did not stop the in-flight execution")
	}
}

// assertFutureBackoff proves a release scheduled a bounded, RFC3339Nano retry
// instant in the future, so a released job cannot spin.
func assertFutureBackoff(t *testing.T, nextAttemptAt string) {
	t.Helper()

	if nextAttemptAt == "" {
		t.Fatal("release carried no retry instant, want a bounded backoff")
	}
	nextAttempt, err := time.Parse(time.RFC3339Nano, nextAttemptAt)
	if err != nil {
		t.Fatalf("release retry instant %q is not RFC3339Nano: %v", nextAttemptAt, err)
	}
	if !nextAttempt.After(time.Now()) {
		t.Fatalf("release retry instant = %s, want a future backoff", nextAttempt)
	}
}

// TestRunClaimedWorkflowSeparatesUserTerminationFromTransientReadiness proves
// the three readiness outcomes stay distinct. A terminated workflow is a user
// decision that cancels the job outright, while an unreadable or unbuilt workflow
// is transient and must release the claim so another attempt can still succeed.
func TestRunClaimedWorkflowSeparatesUserTerminationFromTransientReadiness(t *testing.T) {
	t.Parallel()

	terminated := func() *scriptedWorkflowsClient {
		flow := containerWorkflow()
		flow.Generation = 4
		flow.TerminatedAt = time.Now().Format(time.RFC3339Nano)
		return &scriptedWorkflowsClient{flow: flow}
	}
	building := func() *scriptedWorkflowsClient {
		flow := containerWorkflow()
		flow.Generation = 4
		flow.BuildStatus = workflowsmodel.WorkflowBuildStatusStarted.ToString()
		return &scriptedWorkflowsClient{flow: flow}
	}

	tests := []struct {
		name          string
		workflows     *scriptedWorkflowsClient
		want          jobCommand
		wantErrorCode string
	}{
		{
			name:          "terminated workflow cancels the claimed job",
			workflows:     terminated(),
			want:          commandCancelClaim,
			wantErrorCode: "",
		},
		{
			name:          "unavailable workflow read releases the claim",
			workflows:     &scriptedWorkflowsClient{failure: status.Error(codes.Unavailable, "workflows service is draining")},
			want:          commandReleaseRetry,
			wantErrorCode: codes.Unavailable.String(),
		},
		{
			name:          "missing workflow releases the claim",
			workflows:     &scriptedWorkflowsClient{failure: status.Error(codes.NotFound, "workflow not found")},
			want:          commandReleaseRetry,
			wantErrorCode: codes.NotFound.String(),
		},
		{
			name:          "unfinished build releases the claim",
			workflows:     building(),
			want:          commandReleaseRetry,
			wantErrorCode: codes.FailedPrecondition.String(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fixture := newClaimedRunFixture(&scriptedJobsClient{}, tt.workflows, nil, nil)

			if err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 4); err != nil {
				t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
			}

			assertSingleSettlement(t, fixture.log, tt.want)
			commands := fixture.log.snapshot()
			assertNoOwnershipStealing(t, fixture.log)

			if got := countOp(commands, commandScheduleJob); got != 0 {
				t.Fatalf("follow-up schedules = %d, want 0: a claim that cannot run must not extend the schedule", got)
			}
			if got := fixture.lookups.count(); got != 1 {
				t.Fatalf("workflow reads = %d, want exactly 1", got)
			}
			if got := fixture.container.executionCount(); got != 0 {
				t.Fatalf("container executions = %d, want 0", got)
			}
			if got := fixture.repo.handoffs.size(); got != 0 {
				t.Fatalf("handoff permits = %d, want 0 once the claim settled", got)
			}

			settled, ok := firstOp(commands, tt.want)
			if !ok {
				t.Fatalf("no %s command was recorded", tt.want)
			}
			if tt.want == commandCancelClaim {
				if got := settled.TerminalReasonCode; got != terminalreason.WorkflowTerminated.String() {
					t.Fatalf("cancel terminal reason = %q, want %q", got, terminalreason.WorkflowTerminated.String())
				}
				return
			}
			if got := settled.ErrorCode; got != tt.wantErrorCode {
				t.Fatalf("release error code = %q, want %q", got, tt.wantErrorCode)
			}
			if got := settled.ErrorMessage; got == "" {
				t.Fatal("release carried no error message, want the readiness cause")
			}
		})
	}
}

// TestRunClaimedWorkflowRechecksFullFetchSnapshot proves lifecycle changes
// landing between the metadata read and the payload read are rechecked
// before execution: terminated, unbuilt, or generation-changed snapshots
// never execute, even though metadata scheduling already happened.
func TestRunClaimedWorkflowRechecksFullFetchSnapshot(t *testing.T) {
	t.Parallel()

	readyMetadata := func() *workflowspb.GetWorkflowMetadataResponse {
		return &workflowspb.GetWorkflowMetadataResponse{
			Id:                               claimedWorkflowID,
			UserId:                           "user-1",
			Name:                             "workflow",
			Kind:                             workflowsmodel.KindContainer.ToString(),
			BuildStatus:                      workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
			Generation:                       4,
			Schedule:                         &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 3,
		}
	}

	tests := []struct {
		name           string
		flow           *workflowspb.GetWorkflowByIDResponse
		trigger        string
		stampZero      bool
		attempts       int32
		wantExecutions int
		want           jobCommand
		wantErrorCode  string
		// wantCancelReason is asserted for cancel settlements; terminated
		// claims cancel with the termination reason, superseded ones with
		// WORKFLOW_UPDATED.
		wantCancelReason string
	}{
		{
			name: "terminated at full fetch cancels",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.TerminatedAt = time.Now().Format(time.RFC3339Nano)
				return flow
			}(),
			want:             commandCancelClaim,
			wantCancelReason: terminalreason.WorkflowTerminated.String(),
		},
		{
			name: "unbuilt at full fetch releases",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 4
				flow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
				return flow
			}(),
			want:          commandReleaseRetry,
			wantErrorCode: codes.FailedPrecondition.String(),
		},
		{
			// The same superseded condition the metadata gate cancels:
			// releasing would head-of-line block the revival successor and
			// settle FAILED/SYSTEM_ERROR at the retry limit.
			name: "generation changed at full fetch cancels automatic claim",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				return flow
			}(),
			want:             commandCancelClaim,
			wantCancelReason: terminalreason.WorkflowUpdated.String(),
		},
		{
			// The fence precedes the build gate at the snapshot recheck too:
			// a superseded claim cancels instead of being released to wait
			// for the queued revival build.
			name: "generation changed at full fetch with unbuilt workflow cancels",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				flow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
				return flow
			}(),
			want:             commandCancelClaim,
			wantCancelReason: terminalreason.WorkflowUpdated.String(),
		},
		{
			name: "generation changed at full fetch releases manual claim",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				return flow
			}(),
			trigger:       jobsmodel.JobTriggerManual.ToString(),
			want:          commandReleaseRetry,
			wantErrorCode: codes.FailedPrecondition.String(),
		},
		{
			// A workflow whose build was reset by the superseding update cannot
			// execute even at the retry limit: the build gate still settles it.
			name: "generation changed at full fetch fails unbuilt manual claim at the retry limit",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				flow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
				return flow
			}(),
			trigger:  jobsmodel.JobTriggerManual.ToString(),
			attempts: 3,
			want:     commandFailJob,
		},
		{
			// At the retry limit the release would settle the run terminally
			// without executing it, so the valid manual run executes instead.
			name: "generation changed at full fetch executes manual claim at the retry limit",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				return flow
			}(),
			trigger:        jobsmodel.JobTriggerManual.ToString(),
			attempts:       3,
			wantExecutions: 1,
			want:           commandCompleteJob,
		},
		{
			// An unstamped automatic claim cannot be fenced as superseded:
			// it releases, and at the retry limit must settle as a SYSTEM
			// failure (no workload ran), never a USER execution failure.
			name: "generation changed at full fetch releases unstamped claim",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				return flow
			}(),
			stampZero:     true,
			want:          commandReleaseRetry,
			wantErrorCode: codes.FailedPrecondition.String(),
		},
		{
			name: "generation changed at full fetch fails unstamped claim as system at retry limit",
			flow: func() *workflowspb.GetWorkflowByIDResponse {
				flow := containerWorkflow()
				flow.Generation = 5
				return flow
			}(),
			stampZero: true,
			attempts:  3,
			want:      commandFailJob,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: tt.flow, metadataFlow: readyMetadata()}, nil, nil)

			claimGeneration := int64(4)
			if tt.stampZero {
				claimGeneration = 0
			}
			claim := claimedJob(tt.attempts)
			if tt.attempts == 0 {
				claim = claimedJob(1)
			}
			if tt.trigger != "" {
				claim.Trigger = tt.trigger
			}
			err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), claimGeneration)
			if tt.want == commandFailJob {
				// A terminal settlement reports its cause back to the caller.
				if status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.FailedPrecondition, err)
				}
			} else if err != nil {
				t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
			}

			assertRecheckSettlement(t, fixture, tt.want, tt.wantErrorCode, tt.wantCancelReason, tt.wantExecutions)
		})
	}
}

// assertRecheckSettlement pins exactly one settlement of the given kind, the
// expected execution count, the two lifecycle reads, and the settlement's own
// payload fields.
func assertRecheckSettlement(t *testing.T, fixture *claimedRunFixture, want jobCommand, wantErrorCode, wantCancelReason string, wantExecutions int) {
	t.Helper()

	assertSingleSettlement(t, fixture.log, want)
	if got := fixture.container.executionCount(); got != wantExecutions {
		t.Fatalf("container executions = %d, want %d at the full-fetch recheck", got, wantExecutions)
	}
	if got := fixture.lookups.count(); got != 2 {
		t.Fatalf("workflow reads = %d, want exactly 2 (metadata plus full)", got)
	}
	settled, ok := firstOp(fixture.log.snapshot(), want)
	if !ok {
		t.Fatalf("no %s command was recorded", want)
	}
	switch want {
	case commandReleaseRetry:
		if got := settled.ErrorCode; got != wantErrorCode {
			t.Fatalf("release error code = %q, want %q", got, wantErrorCode)
		}
	case commandCancelClaim:
		if got := settled.TerminalReasonCode; got != wantCancelReason {
			t.Fatalf("cancel reason = %q, want %q", got, wantCancelReason)
		}
	case commandFailJob:
		if got := settled.FailureKind; got != jobsmodel.FailureKindSystem.ToString() {
			t.Fatalf("failure kind = %q, want %q", got, jobsmodel.FailureKindSystem.ToString())
		}
		if got := settled.TerminalReasonCode; got != terminalreason.SystemError.String() {
			t.Fatalf("terminal reason = %q, want %q", got, terminalreason.SystemError.String())
		}
	case commandRenewLease, commandScheduleJob, commandCompleteJob, commandAttach:
	}
}

// TestRunClaimedWorkflowSnapshotGateFailsAsSystemAtRetryLimit proves the
// full-fetch readiness gate classifies as a system failure when the retry
// budget is spent, like the metadata gate: no workload ran, so a terminal
// USER / EXECUTION_FAILED would misattribute a lifecycle race to user code.
func TestRunClaimedWorkflowSnapshotGateFailsAsSystemAtRetryLimit(t *testing.T) {
	t.Parallel()

	readyMetadata := &workflowspb.GetWorkflowMetadataResponse{
		Id:          claimedWorkflowID,
		UserId:      "user-1",
		Kind:        workflowsmodel.KindContainer.ToString(),
		BuildStatus: workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
		Generation:  4,
		Schedule:    &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"},
	}
	flow := containerWorkflow()
	flow.Generation = 4
	flow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow, metadataFlow: readyMetadata}, nil, nil)

	err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(3), time.Now(), 4)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.FailedPrecondition, err)
	}

	assertSingleSettlement(t, fixture.log, commandFailJob)
	failed, ok := firstOp(fixture.log.snapshot(), commandFailJob)
	if !ok {
		t.Fatal("no FailJob command was recorded")
	}
	if got := failed.FailureKind; got != jobsmodel.FailureKindSystem.ToString() {
		t.Fatalf("failure kind = %q, want %q", got, jobsmodel.FailureKindSystem.ToString())
	}
	if got := failed.TerminalReasonCode; got != terminalreason.SystemError.String() {
		t.Fatalf("terminal reason = %q, want %q", got, terminalreason.SystemError.String())
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

// TestRunClaimedWorkflowSupersededAutomaticClaimCancels proves a claim
// dispatched for a superseded generation is decided at the metadata gate
// before the build gate: an automatic claim is canceled instead of executing
// the current payload early, and a manual claim is released so the run is
// reacquired under the generation it will execute.
func TestRunClaimedWorkflowSupersededAutomaticClaimCancels(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		trigger           string
		unbuilt           bool
		claimedGeneration int64
		attempts          int32
		want              jobCommand
	}{
		{name: "automatic superseded claim cancels", trigger: jobsmodel.JobTriggerAutomatic.ToString(), want: commandCancelClaim},
		// The fence precedes the build gate: a superseded claim decides even
		// while the revival build is still queued.
		{name: "automatic superseded claim cancels while revival build is queued", trigger: jobsmodel.JobTriggerAutomatic.ToString(), unbuilt: true, want: commandCancelClaim},
		// A manual request must still run, but under the generation it will
		// execute: a claim made before the update is released and reacquired
		// instead of reporting its failure against the old generation.
		{name: "manual claim made before the update releases for reacquisition", trigger: jobsmodel.JobTriggerManual.ToString(), claimedGeneration: 4, want: commandReleaseRetry},
		// A claim made after the update is already current: the older
		// dispatch stamp must not reject a valid manual run.
		{name: "manual claim made after the update still executes", trigger: jobsmodel.JobTriggerManual.ToString(), claimedGeneration: 5, want: commandCompleteJob},
		// At the retry limit a release would settle the run terminally
		// without executing it, so the valid manual run executes instead.
		{name: "manual superseded claim executes at the retry limit", trigger: jobsmodel.JobTriggerManual.ToString(), claimedGeneration: 4, attempts: 3, want: commandCompleteJob},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			flow := containerWorkflow()
			flow.Generation = 5
			if tt.unbuilt {
				flow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
			}
			fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)
			attempts := tt.attempts
			if attempts == 0 {
				attempts = 1
			}
			claim := claimedJob(attempts)
			claim.Trigger = tt.trigger
			claim.WorkflowGeneration = tt.claimedGeneration

			if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 4); err != nil {
				t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
			}

			assertSingleSettlement(t, fixture.log, tt.want)
			if tt.want == commandCancelClaim {
				assertSupersededClaimCanceled(t, fixture)
			}
			assertNoOwnershipStealing(t, fixture.log)
		})
	}
}

func TestRunClaimedWorkflowReportsRebaseFailureAtRetryLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		metadataGeneration int64
		code               codes.Code
	}{
		{"already stale at metadata read", 5, codes.FailedPrecondition},
		{"changed during payload fetch", 4, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jobs := &scriptedJobsClient{renewLease: func(_ context.Context, req *jobspb.RenewJobLeaseRequest) error {
				if req.GetWorkflowGeneration() > 0 {
					return status.Error(tc.code, "lease renewal rejected")
				}
				return nil
			}}
			flow := containerWorkflow()
			flow.Generation = 5
			metadata := &workflowspb.GetWorkflowMetadataResponse{
				Id: claimedWorkflowID, UserId: "user-1", Kind: workflowsmodel.KindContainer.ToString(),
				BuildStatus: workflowsmodel.WorkflowBuildStatusCompleted.ToString(), Generation: tc.metadataGeneration, Schedule: &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"},
			}
			fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: flow, metadataFlow: metadata}, nil, nil)
			claim := claimedJob(3)
			claim.Trigger = jobsmodel.JobTriggerManual.ToString()
			claim.WorkflowGeneration = 4
			if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 4); status.Code(err) != tc.code {
				t.Fatalf("runClaimedWorkflow() = %v, want %s", err, tc.code)
			}
			if got := fixture.container.executionCount(); got != 0 {
				t.Fatalf("executions after rejected renewal = %d, want 0", got)
			}
		})
	}
}

// TestRunClaimedWorkflowRebasesClaimGenerationAtRetryLimit proves the at-limit
// fall-through rebases the claim's recorded generation under lease authority
// to the definition actually executed, so settlement and recovery do not
// attribute the run to an obsolete generation.
func TestRunClaimedWorkflowRebasesClaimGenerationAtRetryLimit(t *testing.T) {
	t.Parallel()

	flow := containerWorkflow()
	flow.Generation = 5
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)
	claim := claimedJob(3)
	claim.Trigger = jobsmodel.JobTriggerManual.ToString()
	claim.WorkflowGeneration = 4

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 4); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil once the run settled", err)
	}

	var rebases []int64
	for _, command := range fixture.log.snapshot() {
		if command.Op == commandRenewLease {
			rebases = append(rebases, command.WorkflowGeneration)
		}
	}
	if len(rebases) < 2 || rebases[len(rebases)-1] != 5 {
		t.Fatalf("renewal generations = %v, want a final rebase to the executed generation 5", rebases)
	}
}

func assertSupersededClaimCanceled(t *testing.T, fixture *claimedRunFixture) {
	t.Helper()

	commands := fixture.log.snapshot()
	canceled, ok := firstOp(commands, commandCancelClaim)
	if !ok {
		t.Fatal("no CancelClaimedJob command was recorded")
	}
	if got := canceled.TerminalReasonCode; got != terminalreason.WorkflowUpdated.String() {
		t.Fatalf("terminal reason = %q, want %q", got, terminalreason.WorkflowUpdated.String())
	}
	if got := countOp(commands, commandScheduleJob); got != 0 {
		t.Fatalf("follow-up schedules = %d, want 0 for a superseded claim", got)
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 for a superseded claim", got)
	}
	if got := fixture.lookups.count(); got != 1 {
		t.Fatalf("workflow reads = %d, want exactly 1 (metadata only)", got)
	}
}

// TestRunClaimedWorkflowReleasesUnreadyClaimUntilRetryBudgetIsSpent proves an
// unbuilt workflow is retried while budget remains and only becomes a terminal
// system failure once the budget is exhausted. Canceling it instead would silently
// drop a job the user never canceled.
func TestRunClaimedWorkflowReleasesUnreadyClaimUntilRetryBudgetIsSpent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		attempts    int32
		want        jobCommand
		wantErrCode codes.Code
	}{
		{name: "first attempt is released", attempts: 1, want: commandReleaseRetry, wantErrCode: codes.OK},
		{name: "last allowed attempt is released", attempts: 2, want: commandReleaseRetry, wantErrCode: codes.OK},
		{name: "exhausted budget fails terminally", attempts: 3, want: commandFailJob, wantErrCode: codes.FailedPrecondition},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			flow := containerWorkflow()
			flow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
			fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)

			// An exhausted budget reports the readiness cause back to the caller;
			// a released claim has nothing left to report.
			err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(tt.attempts), time.Now(), 1)
			if status.Code(err) != tt.wantErrCode {
				t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), tt.wantErrCode, err)
			}

			assertSingleSettlement(t, fixture.log, tt.want)
			commands := fixture.log.snapshot()
			if got := countOp(commands, commandScheduleJob); got != 0 {
				t.Fatalf("follow-up schedules = %d, want 0 while the workflow is unbuilt", got)
			}
			if got := fixture.container.executionCount(); got != 0 {
				t.Fatalf("container executions = %d, want 0 while the workflow is unbuilt", got)
			}
			if got := fixture.container.removals(); len(got) != 0 {
				t.Fatalf("container removals = %v, want none: no container was created", got)
			}
			assertNoOwnershipStealing(t, fixture.log)

			settled, ok := firstOp(commands, tt.want)
			if !ok {
				t.Fatalf("no %s command was recorded", tt.want)
			}
			if got := settled.ErrorMessage; got == "" {
				t.Fatal("settled command carried no error message, want the readiness cause")
			}
			// No workload ran, so an exhausted lifecycle gate is a system
			// failure, never a user execution failure.
			if tt.want == commandFailJob {
				if got := settled.FailureKind; got != jobsmodel.FailureKindSystem.ToString() {
					t.Fatalf("failure kind = %q, want %q", got, jobsmodel.FailureKindSystem.ToString())
				}
				if got := settled.TerminalReasonCode; got != terminalreason.SystemError.String() {
					t.Fatalf("terminal reason = %q, want %q", got, terminalreason.SystemError.String())
				}
			}
		})
	}
}

// TestRunClaimedWorkflowAutomaticScheduleHonorsClaimGeneration proves the
// follow-up schedule carries exactly the generation the job was dispatched for and
// the workflow's own owner. Forwarding any other generation would let a superseded
// worker resurrect a schedule the user already replaced.
func TestRunClaimedWorkflowAutomaticScheduleHonorsClaimGeneration(t *testing.T) {
	t.Parallel()

	const claimGeneration = 7
	// Aligned to a five-minute boundary in the future so the follow-up is
	// deterministically the next boundary, five minutes later.
	lastScheduledAt := time.Now().UTC().Truncate(5 * time.Minute).Add(10 * time.Minute)

	flow := containerWorkflow()
	flow.Generation = claimGeneration
	flow.Schedule.CronExpression = "*/5 * * * *"
	flow.Schedule.Timezone = "UTC"
	flow.UserId = "user-owner"
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)
	claim := claimedJob(1)
	claim.UserId = flow.GetUserId()

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, lastScheduledAt, claimGeneration); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil", err)
	}

	commands := fixture.log.snapshot()
	schedule, ok := firstOp(commands, commandScheduleJob)
	if !ok {
		t.Fatal("no follow-up ScheduleJob command was recorded")
	}
	if got := countOp(commands, commandScheduleJob); got != 1 {
		t.Fatalf("follow-up schedules = %d, want exactly 1", got)
	}
	if got := schedule.WorkflowID; got != flow.GetId() {
		t.Fatalf("follow-up workflow id = %q, want %q", got, flow.GetId())
	}
	if got := schedule.UserID; got != flow.GetUserId() {
		t.Fatalf("follow-up user id = %q, want the workflow owner %q", got, flow.GetUserId())
	}
	if got := schedule.Trigger; got != jobsmodel.JobTriggerAutomatic.ToString() {
		t.Fatalf("follow-up trigger = %q, want %q", got, jobsmodel.JobTriggerAutomatic.ToString())
	}
	if got := schedule.WorkflowGeneration; got != claimGeneration {
		t.Fatalf("follow-up workflow generation = %d, want the claimed generation %d", got, claimGeneration)
	}

	scheduledAt, err := time.Parse(time.RFC3339Nano, schedule.ScheduledAt)
	if err != nil {
		t.Fatalf("follow-up scheduled_at %q is not RFC3339Nano: %v", schedule.ScheduledAt, err)
	}
	if want := lastScheduledAt.UTC().Add(5 * time.Minute); !scheduledAt.UTC().Equal(want) {
		t.Fatalf("follow-up scheduled_at = %s, want %s (next cron occurrence after the dispatched run)", scheduledAt.UTC(), want)
	}

	assertSingleSettlement(t, fixture.log, commandCompleteJob)
	assertNoOwnershipStealing(t, fixture.log)
	if got := fixture.container.executionCount(); got != 1 {
		t.Fatalf("container executions = %d, want 1", got)
	}
}

// TestRunClaimedWorkflowUppercaseClaimUUIDMatchesOwner proves the executor
// owner fence compares parsed UUID identity, not spelling: a claim carrying
// the owner's UUID in uppercase still executes and schedules its successor
// under the stored owner. A raw string comparison would reject the claim as
// a different owner and silently stop the chain.
func TestRunClaimedWorkflowUppercaseClaimUUIDMatchesOwner(t *testing.T) {
	t.Parallel()

	const ownerID = "01a29376-3c36-7b37-a9f6-e45636e3b12d"
	lastScheduledAt := time.Now().UTC().Truncate(5 * time.Minute).Add(10 * time.Minute)

	flow := containerWorkflow()
	flow.Schedule.CronExpression = "*/5 * * * *"
	flow.Schedule.Timezone = "UTC"
	flow.UserId = ownerID
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)
	claim := claimedJob(1)
	claim.UserId = strings.ToUpper(ownerID)

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, lastScheduledAt, flow.GetGeneration()); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil", err)
	}

	commands := fixture.log.snapshot()
	if got := countOp(commands, commandScheduleJob); got != 1 {
		t.Fatalf("follow-up schedules = %d, want exactly 1", got)
	}
	schedule, ok := firstOp(commands, commandScheduleJob)
	if !ok {
		t.Fatal("no follow-up ScheduleJob command was recorded")
	}
	if schedule.UserID != ownerID {
		t.Fatalf("follow-up user id = %q, want the stored owner %q", schedule.UserID, ownerID)
	}
	assertSingleSettlement(t, fixture.log, commandCompleteJob)
	if got := fixture.container.executionCount(); got != 1 {
		t.Fatalf("container executions = %d, want 1", got)
	}
}

// TestRunClaimedWorkflowAutomaticScheduleCoalescesMissedOccurrences proves a
// claim dispatched long after its scheduled time schedules one follow-up at
// the next future cron occurrence, not a burst of catch-up runs for every
// occurrence missed during the delay.
func TestRunClaimedWorkflowAutomaticScheduleCoalescesMissedOccurrences(t *testing.T) {
	t.Parallel()

	flow := containerWorkflow()
	flow.Schedule.CronExpression = "*/5 * * * *"
	flow.Schedule.Timezone = "UTC"
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)

	// The claim is dispatched two hours after its scheduled time, so the
	// successor anchors on the claim time (the later of the previous
	// scheduled time and now), not on the stale scheduled time. Capture
	// the window around the run: the anchor the production code reads
	// lies inside it, so the successor is exactly the first */5 boundary
	// strictly after some instant in [before, after] — one value, or two
	// adjacent boundaries if the run straddles a boundary. Anything in
	// the past relative to the claim, a missed-occurrence catch-up, or a
	// boundary further out fails.
	lastScheduledAt := time.Now().UTC().Add(-2 * time.Hour)
	before := time.Now().UTC()
	if err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), lastScheduledAt, flow.GetGeneration()); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil", err)
	}
	after := time.Now().UTC()

	commands := fixture.log.snapshot()
	if got := countOp(commands, commandScheduleJob); got != 1 {
		t.Fatalf("follow-up schedules = %d, want exactly 1", got)
	}
	schedule, ok := firstOp(commands, commandScheduleJob)
	if !ok {
		t.Fatal("no follow-up ScheduleJob command was recorded")
	}
	scheduledAt, err := time.Parse(time.RFC3339Nano, schedule.ScheduledAt)
	if err != nil {
		t.Fatalf("follow-up scheduled_at %q is not RFC3339Nano: %v", schedule.ScheduledAt, err)
	}
	nextBoundary := func(from time.Time) time.Time {
		return from.Truncate(5 * time.Minute).Add(5 * time.Minute)
	}
	if got := scheduledAt.UTC(); !got.After(before) ||
		(!got.Equal(nextBoundary(before)) && !got.Equal(nextBoundary(after))) {
		t.Fatalf("follow-up scheduled_at = %s, want exactly the next */5 boundary after the claim window [%s, %s] (missed occurrences coalesced, never in the past)", got, before, after)
	}
}

// TestRunClaimedWorkflowAutomaticScheduleSurvivesSupersededGeneration proves a
// stale-generation rejection is not a run failure: the job the user superseded
// still completes and only the follow-up is dropped. The same rejection without a
// generation guard is a genuine error and must not be swallowed, otherwise the
// schedule would stop silently with no recorded cause.
func TestRunClaimedWorkflowAutomaticScheduleSurvivesSupersededGeneration(t *testing.T) {
	t.Parallel()

	rejected := status.Error(codes.FailedPrecondition, "workflow generation 7 is superseded by 9")
	tests := []struct {
		name       string
		generation int64
		want       jobCommand
	}{
		{name: "superseded generation drops only the follow-up", generation: 7, want: commandCompleteJob},
		{name: "unguarded rejection releases the claim", generation: 0, want: commandReleaseRetry},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			jobs := &scriptedJobsClient{
				scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) error {
					return rejected
				},
			}
			flow := containerWorkflow()
			flow.Generation = tt.generation
			fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: flow}, nil, nil)

			if err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), tt.generation); err != nil {
				t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
			}

			assertSingleSettlement(t, fixture.log, tt.want)
			commands := fixture.log.snapshot()
			assertNoOwnershipStealing(t, fixture.log)

			if tt.want == commandCompleteJob {
				if got := fixture.container.executionCount(); got != 1 {
					t.Fatalf("container executions = %d, want 1: a dropped follow-up must not skip the run", got)
				}
				if got := fixture.container.removals(); len(got) != 1 || got[0] != "container-1" {
					t.Fatalf("container removals = %v, want exactly the executed container", got)
				}
				return
			}

			if got := fixture.container.executionCount(); got != 0 {
				t.Fatalf("container executions = %d, want 0 when the follow-up was rejected", got)
			}
			released, ok := firstOp(commands, commandReleaseRetry)
			if !ok {
				t.Fatal("no ReleaseJobForRetry command was recorded")
			}
			if got := released.ErrorCode; got != codes.FailedPrecondition.String() {
				t.Fatalf("release error code = %q, want %q", got, codes.FailedPrecondition.String())
			}
		})
	}
}

// TestRunClaimedWorkflowAutomaticScheduleSurvivesExistingFollowUp proves a
// successor idempotency conflict is not a run failure: the job's deterministic
// follow-up key was already completed under another generation, so the
// successor exists and this run must still execute. Releasing the claim
// instead would retry the same conflict until the retry budget fails a job
// whose workload never ran.
func TestRunClaimedWorkflowAutomaticScheduleSurvivesExistingFollowUp(t *testing.T) {
	t.Parallel()

	jobs := &scriptedJobsClient{
		scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) error {
			return status.Error(codes.AlreadyExists, "idempotency key was already used with a different request")
		},
	}
	flow := containerWorkflow()
	flow.Generation = 7
	fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: flow}, nil, nil)

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 7); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
	}

	assertSingleSettlement(t, fixture.log, commandCompleteJob)
	assertNoOwnershipStealing(t, fixture.log)
	if got := fixture.container.executionCount(); got != 1 {
		t.Fatalf("container executions = %d, want 1: an existing follow-up must not skip the run", got)
	}
}

// TestRunClaimedWorkflowInvalidStoredScheduleReleasesClaim proves a stored
// schedule that does not parse is a system failure: the claim is released
// for retry with an Internal cause, and neither a follow-up job nor the
// workload runs, so the cadence cannot silently stop or execute unscheduled.
func TestRunClaimedWorkflowInvalidStoredScheduleReleasesClaim(t *testing.T) {
	t.Parallel()

	flow := containerWorkflow()
	flow.Schedule.Timezone = "America/New_Zone"
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), flow.GetGeneration()); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
	}

	assertSingleSettlement(t, fixture.log, commandReleaseRetry)
	commands := fixture.log.snapshot()
	released, ok := firstOp(commands, commandReleaseRetry)
	if !ok {
		t.Fatal("no ReleaseJobForRetry command was recorded")
	}
	if got := released.ErrorCode; got != codes.Internal.String() {
		t.Fatalf("release error code = %q, want %q", got, codes.Internal.String())
	}
	// The persisted job error uses Chronoverse wording, without
	// library vocabulary.
	if got := released.ErrorMessage; !strings.Contains(got,
		`timezone "America/New_Zone" is not a supported timezone`) ||
		strings.Contains(got, "wallcron") ||
		strings.Contains(got, "catalog (") {
		t.Fatalf("release error message = %q, want translated schedule error", got)
	}
	if got := countOp(commands, commandScheduleJob); got != 0 {
		t.Fatalf("follow-up schedules = %d, want 0 for an invalid stored schedule", got)
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 when the follow-up cannot be scheduled", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

// TestRunClaimedWorkflowNoOccurrenceScheduleExecutesAndEndsChain proves a
// stored schedule that can never fire again does not release the claim for a
// system retry that could never schedule a successor: the current job still
// executes and completes, no follow-up is scheduled, the quiesce is logged
// once with the schedule identity, and the user gets the same
// deduplicated alert the build/reschedule paths send. The alert attempt is
// asynchronous and best-effort, and its outcome never gates the current
// job: an unavailable notifications service or a missing notifications
// client logs the dropped alert and the job still executes and
// completes.
func TestRunClaimedWorkflowNoOccurrenceScheduleExecutesAndEndsChain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		notifyErr  error
		configured bool
		wantLogs   int
	}{
		{name: "alert recorded", configured: true, wantLogs: 1},
		{name: "alert already recorded deduplicates", notifyErr: status.Error(codes.AlreadyExists, "idempotency key was already used with a different request"), configured: true, wantLogs: 1},
		{
			name:       "alert failure is logged and does not block the job",
			notifyErr:  status.Error(codes.Unavailable, "notifications unavailable"),
			configured: true, wantLogs: 2,
		},
		{
			name:     "notifications not configured is logged and does not block the job",
			wantLogs: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			flow := containerWorkflow()
			flow.Name = "nightly-report"
			flow.Schedule.CronExpression = "0 0 30 2 *"
			fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)
			notifications := &scriptedNotificationsClient{}
			if tc.notifyErr != nil {
				notifications.create = func(context.Context, *notificationspb.CreateNotificationRequest) error {
					return tc.notifyErr
				}
			}
			if tc.configured {
				fixture.repo.svc.Notifications = notifications
			}
			provider := sdklog.NewLoggerProvider()
			t.Cleanup(func() {
				if err := provider.Shutdown(context.WithoutCancel(t.Context())); err != nil {
					t.Errorf("shutdown log provider: %v", err)
				}
			})
			ctx, logger := loggerpkg.Init(t.Context(), "executor-no-occurrence-test", provider)
			core, entries := observer.New(zap.InfoLevel)
			*logger = *logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))

			if err := fixture.repo.runClaimedWorkflow(ctx, claimedJob(1), time.Now(), flow.GetGeneration()); err != nil {
				t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
			}

			fixture.repo.alertDispatcherFor().Wait()
			assertSingleSettlement(t, fixture.log, commandCompleteJob)
			commands := fixture.log.snapshot()
			if got := countOp(commands, commandScheduleJob); got != 0 {
				t.Fatalf("follow-up schedules = %d, want 0: the chain ends", got)
			}
			if got := countOp(commands, commandReleaseRetry); got != 0 {
				t.Fatalf("system retries = %d, want 0 for a schedule that can never fire", got)
			}
			if got := fixture.container.executionCount(); got != 1 {
				t.Fatalf("container executions = %d, want 1: the current job still runs", got)
			}
			assertNoOwnershipStealing(t, fixture.log)

			if tc.configured {
				assertNoOccurrenceAlert(t, notifications.recorded(), flow)
			} else if alerts := notifications.recorded(); len(alerts) != 0 {
				t.Fatalf("alerts = %d, want 0 without a notifications client", len(alerts))
			}
			assertNoOccurrenceLogs(t, entries.All(), tc.wantLogs, flow.GetGeneration())
		})
	}
}

// assertNoOccurrenceAlert proves exactly one alert was recorded
// for the claimed job, addressed to the workflow owner with the same
// title, message and entity link the build/reschedule paths send, under
// a key deterministic on this job so a claim retry or redelivery
// deduplicates instead of alerting twice.
func assertNoOccurrenceAlert(
	t *testing.T,
	alerts []*notificationspb.CreateNotificationRequest,
	flow *workflowspb.GetWorkflowByIDResponse,
) {
	t.Helper()

	if len(alerts) != 1 {
		t.Fatalf("alerts = %d, want exactly 1 user alert", len(alerts))
	}
	alert := alerts[0]
	if alert.GetUserId() != flow.GetUserId() || alert.GetKind() != notificationsmodel.KindWebAlert.ToString() {
		t.Fatalf("alert user/kind = %q/%q, want %q/%q", alert.GetUserId(), alert.GetKind(), flow.GetUserId(), notificationsmodel.KindWebAlert)
	}
	wantKey := idempotency.WorkflowNotificationEventKey(claimedWorkflowID, noOccurrenceAlertTitle, "job:"+claimedJobID)
	if alert.GetIdempotencyKey() != wantKey {
		t.Fatalf("alert idempotency key = %q, want deterministic %q", alert.GetIdempotencyKey(), wantKey)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(alert.GetPayload()), &payload); err != nil {
		t.Fatalf("alert payload is not JSON: %v", err)
	}
	wantPayload := map[string]string{
		"title": noOccurrenceAlertTitle,
		"message": "Workflow 'nightly-report' had a cron schedule (0 0 30 2 * in UTC) with no future occurrence, so automatic scheduling stopped at that time. " +
			"Check the workflow's current status; if it is still stopped, update the schedule to resume automatic runs.",
		"entity_id":   claimedWorkflowID,
		"entity_type": notificationsmodel.EntityWorkflow.ToString(),
		"action_url":  "/workflows/" + claimedWorkflowID,
	}
	if len(payload) != len(wantPayload) {
		t.Fatalf("alert payload = %v, want %v", payload, wantPayload)
	}
	for key, want := range wantPayload {
		if payload[key] != want {
			t.Errorf("alert payload %s = %q, want %q", key, payload[key], want)
		}
	}
}

// assertNoOccurrenceLogs proves the stable quiesce warning was logged
// once with the schedule identity, plus the dropped-alert warning when
// the direct alert could not be recorded.
func assertNoOccurrenceLogs(t *testing.T, logged []observer.LoggedEntry, wantLogs int, generation int64) {
	t.Helper()

	if len(logged) != wantLogs {
		t.Fatalf("log entries = %d, want %d: %v", len(logged), wantLogs, logged)
	}
	entry := logged[0]
	if entry.Level != zap.WarnLevel || entry.Message != "cron schedule has no occurrence; automatic scheduling quiesced" {
		t.Fatalf("log entry = %s %q, want the stable quiesce warning", entry.Level, entry.Message)
	}
	fields := entry.ContextMap()
	for key, want := range map[string]any{
		"site":                "executor.schedule_next_automatic_job",
		"workflow_id":         claimedWorkflowID,
		"job_id":              claimedJobID,
		"workflow_generation": generation,
		"cron_expression":     "0 0 30 2 *",
		"timezone":            "UTC",
	} {
		if fields[key] != want {
			t.Errorf("log field %s = %v, want %v (all fields %v)", key, fields[key], want, fields)
		}
	}
	if wantLogs > 1 {
		failure := logged[1]
		if failure.Level != zap.WarnLevel {
			t.Fatalf("alert failure log level = %s, want Warn: %v", failure.Level, failure)
		}
		if got := failure.ContextMap()["workflow_id"]; got != claimedWorkflowID {
			t.Errorf("alert failure log workflow_id = %v, want %q", got, claimedWorkflowID)
		}
		if got := failure.ContextMap()["job_id"]; got != claimedJobID {
			t.Errorf("alert failure log job_id = %v, want %q", got, claimedJobID)
		}
	}
}

// TestRunClaimedWorkflowRejectsUnknownTriggerWithoutScheduling proves an
// unrecognized trigger is a user error that fails the claim outright. Releasing it
// would retry forever, and completing it would hide the misconfiguration.
func TestRunClaimedWorkflowRejectsUnknownTriggerWithoutScheduling(t *testing.T) {
	t.Parallel()

	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: containerWorkflow()}, nil, nil)
	claim := claimedJob(1)
	claim.Trigger = "SCHEDULED_BY_CRON"

	err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 3)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.FailedPrecondition, err)
	}

	assertSingleSettlement(t, fixture.log, commandFailJob)
	commands := fixture.log.snapshot()
	failed, ok := firstOp(commands, commandFailJob)
	if !ok {
		t.Fatal("no FailJob command was recorded")
	}
	if got := failed.FailureKind; got != jobsmodel.FailureKindUser.ToString() {
		t.Fatalf("failure kind = %q, want %q", got, jobsmodel.FailureKindUser.ToString())
	}
	if got := failed.TerminalReasonCode; got != terminalreason.ExecutionFailed.String() {
		t.Fatalf("terminal reason = %q, want %q", got, terminalreason.ExecutionFailed.String())
	}
	if got := countOp(commands, commandScheduleJob); got != 0 {
		t.Fatalf("follow-up schedules = %d, want 0 for an unknown trigger", got)
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

// TestRunClaimedWorkflowKeepsReconciliationWhenSettlementIsRejected proves the
// handoff permit survives a rejected settlement. The jobs service still owns the
// ambiguous row, so releasing the permit would let a redelivered record claim it
// again while this worker may still hold runtime resources for it.
func TestRunClaimedWorkflowKeepsReconciliationWhenSettlementIsRejected(t *testing.T) {
	t.Parallel()

	flow := containerWorkflow()
	flow.TerminatedAt = time.Now().Format(time.RFC3339Nano)
	jobs := &scriptedJobsClient{
		cancelClaimedJob: func(context.Context, *jobspb.CancelClaimedJobRequest) error {
			return status.Error(codes.Unavailable, "jobs service is unavailable")
		},
	}
	fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{flow: flow}, nil, nil)

	err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 1)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.Unavailable, err)
	}
	if got := fixture.repo.handoffs.size(); got != 1 {
		t.Fatalf("handoff permits = %d, want 1 after a rejected cancellation", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

// TestRunClaimedWorkflowReleasesContainerClaimWithoutRuntimeEndpoint proves a
// claim the jobs service could not hand a runtime endpoint is retried instead of
// executed or failed. Attempting execution without a runtime would strand the
// claim until its lease expired.
func TestRunClaimedWorkflowReleasesContainerClaimWithoutRuntimeEndpoint(t *testing.T) {
	t.Parallel()

	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: containerWorkflow()}, nil, nil)
	claim := claimedJob(1)
	claim.RuntimeEndpoint = ""

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 1); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim settled", err)
	}

	assertSingleSettlement(t, fixture.log, commandReleaseRetry)
	commands := fixture.log.snapshot()
	released, ok := firstOp(commands, commandReleaseRetry)
	if !ok {
		t.Fatal("no ReleaseJobForRetry command was recorded")
	}
	if got := released.ErrorCode; got != codes.Unavailable.String() {
		t.Fatalf("release error code = %q, want %q", got, codes.Unavailable.String())
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 without a runtime endpoint", got)
	}
	if got := fixture.repo.handoffs.size(); got != 0 {
		t.Fatalf("handoff permits = %d, want 0 after the release", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

// TestRunClaimedWorkflowFailsContainerExecutionAndCleansUp proves a non-zero
// workload exit is reported as a user failure and that the container is removed
// afterwards, including when the jobs service rejects nothing and the cleanup
// itself fails.
func TestRunClaimedWorkflowFailsContainerExecutionAndCleansUp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		removeErr error
	}{
		{name: "cleanup succeeds", removeErr: nil},
		{name: "cleanup failure does not hide the execution failure", removeErr: status.Error(codes.Unavailable, "docker daemon unreachable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			container := &failingContainerSvc{removeErr: tt.removeErr}
			fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: containerWorkflow()}, nil, container)

			err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 1)
			if status.Code(err) != codes.Aborted {
				t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.Aborted, err)
			}

			assertSingleSettlement(t, fixture.log, commandFailJob)
			commands := fixture.log.snapshot()
			failed, ok := firstOp(commands, commandFailJob)
			if !ok {
				t.Fatal("no FailJob command was recorded")
			}
			if got := failed.FailureKind; got != jobsmodel.FailureKindUser.ToString() {
				t.Fatalf("failure kind = %q, want %q", got, jobsmodel.FailureKindUser.ToString())
			}
			if got := failed.TerminalReasonCode; got != terminalreason.NonZeroExit.String() {
				t.Fatalf("terminal reason = %q, want %q", got, terminalreason.NonZeroExit.String())
			}
			if got := container.removals(); len(got) != 1 || got[0] != "container-1" {
				t.Fatalf("container removals = %v, want exactly the executed container", got)
			}
			if got := container.executionCount(); got != 1 {
				t.Fatalf("container executions = %d, want 1", got)
			}
			assertNoOwnershipStealing(t, fixture.log)
		})
	}
}

// TestRunClaimedWorkflowClassifiesRetryableContainerFailure pins both outcomes of
// a runtime fault a workload can retry. Releasing keeps the job alive and must
// remove the container first, so the re-dispatch cannot inherit a container the
// previous run left on the node. Once the budget is spent the same fault becomes a
// terminal system failure rather than a user mistake. Only a bare retryable code
// separates the two: a wrapped terminal reason classifies as a user fault whatever
// the retry budget says.
func TestRunClaimedWorkflowClassifiesRetryableContainerFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		attempts        int32
		wantSettlement  jobCommand
		wantFailureKind string
		wantReasonCode  string
	}{
		{
			name:           "retryable fault with budget left releases for system retry",
			attempts:       1,
			wantSettlement: commandReleaseRetry,
		},
		{
			name:            "retryable fault with the budget spent fails as a system fault",
			attempts:        3,
			wantSettlement:  commandFailJob,
			wantFailureKind: jobsmodel.FailureKindSystem.ToString(),
			wantReasonCode:  terminalreason.SystemError.String(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			container := &failingContainerSvc{executeErr: status.Error(codes.Unavailable, "runtime node lost the container")}
			fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: containerWorkflow()}, nil, container)

			err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(tt.attempts), time.Now(), 1)
			if tt.wantSettlement == commandReleaseRetry {
				if err != nil {
					t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim is released", err)
				}
			} else if status.Code(err) != codes.Unavailable {
				// A terminal failure hands the runtime fault back so the caller can
				// see why the run ended rather than an opaque settlement rejection.
				t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.Unavailable, err)
			}

			assertSingleSettlement(t, fixture.log, tt.wantSettlement)
			commands := fixture.log.snapshot()

			settlement, ok := firstOp(commands, tt.wantSettlement)
			if !ok {
				t.Fatalf("no %s command was recorded", tt.wantSettlement)
			}
			if got := settlement.ErrorCode; got != codes.Unavailable.String() {
				t.Fatalf("settlement error code = %q, want %q so recovery sees the runtime fault", got, codes.Unavailable.String())
			}
			if tt.wantSettlement == commandFailJob {
				if got := settlement.FailureKind; got != tt.wantFailureKind {
					t.Fatalf("failure kind = %q, want %q", got, tt.wantFailureKind)
				}
				if got := settlement.TerminalReasonCode; got != tt.wantReasonCode {
					t.Fatalf("terminal reason = %q, want %q", got, tt.wantReasonCode)
				}
			} else {
				assertFutureBackoff(t, settlement.NextAttemptAt)
				if got := countOp(commands, commandFailJob); got != 0 {
					t.Fatalf("terminal failures = %d, want 0 while the retry budget lasts", got)
				}
			}

			// Both paths remove the container: leaving it behind would strand it on
			// the node for whichever run is dispatched next.
			if got := container.removals(); len(got) != 1 || got[0] != "container-1" {
				t.Fatalf("container removals = %v, want exactly the executed container", got)
			}
			if got := container.executionCount(); got != 1 {
				t.Fatalf("container executions = %d, want 1", got)
			}
			if got := fixture.repo.handoffs.size(); got != 0 {
				t.Fatalf("handoff permits = %d, want 0 once the jobs service accepted the settlement", got)
			}
			assertNoOwnershipStealing(t, fixture.log)
		})
	}
}

// TestRunClaimedWorkflowSettlesNothingWhenAuthorizationIsUnavailable proves a
// worker whose signing key is broken settles nothing at all. It cannot prove lease
// authority, cannot read the workflow, and cannot authorize the release itself, so
// the honest outcome is a returned error with the durable row untouched and the
// handoff permit retained for reconciliation.
func TestRunClaimedWorkflowSettlesNothingWhenAuthorizationIsUnavailable(t *testing.T) {
	t.Parallel()

	jobs := &scriptedJobsClient{}
	fixture := newClaimedRunFixtureWithAuth(
		jobs,
		&scriptedWorkflowsClient{flow: containerWorkflow()},
		nil,
		nil,
		failingTokenAuth{},
	)

	err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 1)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.Unavailable, err)
	}

	commands := fixture.log.snapshot()
	if got := settleOps(commands); len(got) != 0 {
		t.Fatalf("claim settlements = %v, want none: an unauthorized worker owns nothing", got)
	}
	if got := countOp(commands, commandScheduleJob); got != 0 {
		t.Fatalf("follow-up schedules = %d, want 0 from an unauthorized worker", got)
	}
	if got := fixture.lookups.count(); got != 0 {
		t.Fatalf("workflow reads = %d, want 0 from an unauthorized worker", got)
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 from an unauthorized worker", got)
	}
	if got := fixture.repo.handoffs.size(); got != 1 {
		t.Fatalf("handoff permits = %d, want 1: reconciliation must still observe the unsettled claim", got)
	}
}

// TestRunClaimedWorkflowFailsUnsupportedWorkflowKind proves an unrecognized kind is
// a user configuration error that fails the claim immediately. Retrying it would
// loop on data that can never become valid, and completing it would report a run
// that never happened.
func TestRunClaimedWorkflowFailsUnsupportedWorkflowKind(t *testing.T) {
	t.Parallel()

	flow := containerWorkflow()
	flow.Kind = "KUBERNETES"
	claim := claimedJob(1)
	claim.Trigger = jobsmodel.JobTriggerManual.ToString()
	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: flow}, nil, nil)

	err := fixture.repo.runClaimedWorkflow(t.Context(), claim, time.Now(), 1)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("runClaimedWorkflow() code = %s, want %s: %v", status.Code(err), codes.InvalidArgument, err)
	}

	assertSingleSettlement(t, fixture.log, commandFailJob)
	commands := fixture.log.snapshot()
	failed, ok := firstOp(commands, commandFailJob)
	if !ok {
		t.Fatal("no FailJob command was recorded")
	}
	if got := failed.FailureKind; got != jobsmodel.FailureKindUser.ToString() {
		t.Fatalf("failure kind = %q, want %q", got, jobsmodel.FailureKindUser.ToString())
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 for an unsupported kind", got)
	}
	if got := fixture.container.removals(); len(got) != 0 {
		t.Fatalf("container removals = %v, want none: no container was created", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

// TestRunClaimedWorkflowReleasesContainerClaimWithoutRuntimeService proves a claim
// the worker cannot reach a container runtime for is released for another attempt.
// Executing anyway would either panic or strand the claim until its lease expires.
func TestRunClaimedWorkflowReleasesContainerClaimWithoutRuntimeService(t *testing.T) {
	t.Parallel()

	fixture := newClaimedRunFixture(&scriptedJobsClient{}, &scriptedWorkflowsClient{flow: containerWorkflow()}, nil, nil)
	fixture.repo.svc.CsvcForEndpoint = nil

	if err := fixture.repo.runClaimedWorkflow(t.Context(), claimedJob(1), time.Now(), 1); err != nil {
		t.Fatalf("runClaimedWorkflow() error = %v, want nil once the claim was released", err)
	}

	assertSingleSettlement(t, fixture.log, commandReleaseRetry)
	commands := fixture.log.snapshot()
	released, ok := firstOp(commands, commandReleaseRetry)
	if !ok {
		t.Fatal("no ReleaseJobForRetry command was recorded")
	}
	if got := released.ErrorCode; got != codes.FailedPrecondition.String() {
		t.Fatalf("release error code = %q, want %q", got, codes.FailedPrecondition.String())
	}
	if got := fixture.container.executionCount(); got != 0 {
		t.Fatalf("container executions = %d, want 0 without a container service", got)
	}
	assertNoOwnershipStealing(t, fixture.log)
}

func (c *scriptedJobsClient) GetContainerCleanupReceipt(
	ctx context.Context,
	req *jobspb.ContainerCleanupReceiptRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.GetContainerCleanupReceiptResponse,
	error,
) {
	if c.getReceipt != nil {
		return c.getReceipt(ctx, req)
	}
	_, completed := c.cleanupReceipts.Load(req.GetJobId() + ":" + req.GetContainerId())
	return &jobspb.GetContainerCleanupReceiptResponse{Completed: completed}, nil
}

func (c *scriptedJobsClient) RecordContainerCleanupReceipt(
	ctx context.Context, req *jobspb.ContainerCleanupReceiptRequest, _ ...grpc.CallOption,
) (*jobspb.RecordContainerCleanupReceiptResponse, error) {
	if c.recordReceipt != nil {
		if err := c.recordReceipt(ctx, req); err != nil {
			return nil, err
		}
	}
	c.cleanupReceipts.Store(req.GetJobId()+":"+req.GetContainerId(), true)
	return &jobspb.RecordContainerCleanupReceiptResponse{}, nil
}
