//nolint:testpackage // Exercises lease recovery through existing executor seams.
package executor

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	containerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/kind/container"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
)

// recoveryContainer records every lifecycle call so recovery settlement can be
// asserted on the order of inspect, terminate, logs, and remove.
type recoveryContainer struct {
	onInspect   func(context.Context, string) (*containerpkg.State, error)
	onTerminate func(context.Context, string) error
	onRemove    func(context.Context, string) error
	observedContainerSvc
	state                                        containerpkg.State
	inspectErr, terminateErr, logsErr, removeErr error
	calls                                        []string
}

func (s *recoveryContainer) Inspect(ctx context.Context, id string) (*containerpkg.State, error) {
	s.calls = append(s.calls, "inspect:"+id)
	if s.onInspect != nil {
		return s.onInspect(ctx, id)
	}
	return &s.state, s.inspectErr
}

func (s *recoveryContainer) Terminate(ctx context.Context, id string) error {
	s.calls = append(s.calls, "terminate:"+id)
	if s.onTerminate != nil {
		return s.onTerminate(ctx, id)
	}
	return s.terminateErr
}

func (s *recoveryContainer) Logs(_ context.Context, id string) (logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	s.calls = append(s.calls, "logs:"+id)
	return nil, nil, s.logsErr
}

func (s *recoveryContainer) Remove(ctx context.Context, id string) error {
	s.calls = append(s.calls, "remove:"+id)
	if s.onRemove != nil {
		return s.onRemove(ctx, id)
	}
	return s.removeErr
}

func TestRecoverExpiredLeaseWithClaim(t *testing.T) {
	unavailable := status.Error(codes.Unavailable, "runtime unavailable")
	denied := status.Error(codes.PermissionDenied, "runtime denied")
	tests := []struct {
		name        string
		changeJob   func(*jobspb.ExpiredJobLease)
		container   recoveryContainer
		factoryErr  error
		attempts    int32
		settlement  jobCommand
		code        codes.Code
		calls       []string
		failureKind string
		reason      string
		receipt     bool
		changeJobs  func(*scriptedJobsClient)
		noRuntime   bool
	}{
		{name: "receipt read failure preserves lease", code: codes.Unavailable, noRuntime: true, changeJobs: func(j *scriptedJobsClient) {
			j.getReceipt = func(context.Context, *jobspb.ContainerCleanupReceiptRequest) (*jobspb.GetContainerCleanupReceiptResponse, error) {
				return nil, unavailable
			}
		}},
		{
			name: "confirmed cleanup skips retired runtime", settlement: commandReleaseRetry, receipt: true, noRuntime: true,
			changeJobs: func(j *scriptedJobsClient) { j.cleanupReceipts.Store(claimedJobID+":container-1", true) },
		},
		{
			name:      "missing-container receipt write failure preserves lease",
			container: recoveryContainer{inspectErr: status.Error(codes.NotFound, "gone")}, code: codes.Unavailable,
			calls: []string{"inspect:container-1"},
			changeJobs: func(j *scriptedJobsClient) {
				j.recordReceipt = func(context.Context, *jobspb.ContainerCleanupReceiptRequest) error { return unavailable }
			},
		},
		{
			name:      "removed-container receipt write failure preserves lease",
			container: recoveryContainer{state: containerpkg.State{Running: true}}, code: codes.Unavailable,
			calls: []string{"inspect:container-1", "terminate:container-1", "logs:container-1", "remove:container-1"},
			changeJobs: func(j *scriptedJobsClient) {
				j.recordReceipt = func(context.Context, *jobspb.ContainerCleanupReceiptRequest) error { return unavailable }
			},
		},
		{name: "unavailable runtime retries", changeJob: func(j *jobspb.ExpiredJobLease) { j.RuntimeUnavailable = true }, settlement: commandReleaseRetry},
		{name: "missing container retries", changeJob: func(j *jobspb.ExpiredJobLease) { j.ContainerId = "" }, settlement: commandReleaseRetry},
		{name: "missing endpoint retries", changeJob: func(j *jobspb.ExpiredJobLease) { j.RuntimeEndpoint = "" }, settlement: commandReleaseRetry},
		{name: "factory failure retries", factoryErr: unavailable, settlement: commandReleaseRetry},
		{
			name: "missing container at runtime retries", receipt: true,
			container:  recoveryContainer{inspectErr: status.Error(codes.NotFound, "gone")},
			settlement: commandReleaseRetry,
			calls:      []string{"inspect:container-1"},
		},
		{
			name: "created never started retries", receipt: true, settlement: commandReleaseRetry,
			container: recoveryContainer{state: containerpkg.State{Status: "created"}},
			calls:     []string{"inspect:container-1", "remove:container-1"},
		},
		{name: "inspect failure preserves lease", container: recoveryContainer{inspectErr: denied}, code: codes.PermissionDenied, calls: []string{"inspect:container-1"}},
		{
			name:      "terminate failure preserves lease",
			container: recoveryContainer{state: containerpkg.State{Running: true}, terminateErr: denied},
			code:      codes.PermissionDenied,
			calls:     []string{"inspect:container-1", "terminate:container-1"},
		},
		{
			name:      "running log failure preserves lease",
			container: recoveryContainer{state: containerpkg.State{Running: true}, logsErr: denied},
			code:      codes.PermissionDenied,
			calls:     []string{"inspect:container-1", "terminate:container-1", "logs:container-1"},
		},
		{
			name:      "running removal failure preserves lease",
			container: recoveryContainer{state: containerpkg.State{Running: true}, removeErr: denied},
			code:      codes.PermissionDenied,
			calls:     []string{"inspect:container-1", "terminate:container-1", "logs:container-1", "remove:container-1"},
		},
		{
			name: "running container retries after cleanup", receipt: true,
			container:  recoveryContainer{state: containerpkg.State{Running: true}},
			settlement: commandReleaseRetry,
			calls:      []string{"inspect:container-1", "terminate:container-1", "logs:container-1", "remove:container-1"},
		},
		{
			name: "stopped log failure preserves lease", code: codes.PermissionDenied,
			container: recoveryContainer{state: containerpkg.State{Status: "exited"}, logsErr: denied},
			calls:     []string{"inspect:container-1", "logs:container-1"},
		},
		{
			name: "clean exit completes", receipt: true, settlement: commandCompleteJob,
			container: recoveryContainer{state: containerpkg.State{Status: "exited"}},
			calls:     []string{"inspect:container-1", "logs:container-1", "remove:container-1"},
		},
		{
			name: "nonzero exit fails", receipt: true,
			container:   recoveryContainer{state: containerpkg.State{Status: "exited", ExitCode: 17}},
			settlement:  commandFailJob,
			code:        codes.Aborted,
			failureKind: jobsmodel.FailureKindUser.ToString(),
			reason:      terminalreason.NonZeroExit.String(),
			calls:       []string{"inspect:container-1", "logs:container-1", "remove:container-1"},
		},
		{
			name: "exhausted runtime failure fails", changeJob: func(j *jobspb.ExpiredJobLease) { j.RuntimeUnavailable = true },
			attempts: 3, settlement: commandFailJob, code: codes.Unavailable,
			failureKind: jobsmodel.FailureKindSystem.ToString(), reason: terminalreason.SystemError.String(),
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			csvc := &tt.container
			jobs := &scriptedJobsClient{}
			if tt.changeJobs != nil {
				tt.changeJobs(jobs)
			}
			fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{}, nil, csvc)
			claim := claimedJob(tt.attempts)
			job := &jobspb.ExpiredJobLease{
				Id: claim.GetId(), WorkflowId: claim.GetWorkflowId(),
				UserId:      claim.GetUserId(),
				ContainerId: "container-1", RuntimeNodeId: "runtime-1", RuntimeEndpoint: "tcp://docker-proxy:2375",
				LogRetention: true,
			}
			if tt.changeJob != nil {
				tt.changeJob(job)
			}
			fixture.repo.svc.CsvcForEndpoint = func(node, endpoint string) (ContainerSvc, error) {
				if tt.noRuntime {
					t.Fatal("receipt check reached the runtime factory")
				}
				if node != job.GetRuntimeNodeId() || endpoint != job.GetRuntimeEndpoint() {
					t.Fatalf("runtime factory got %q, %q", node, endpoint)
				}
				return csvc, tt.factoryErr
			}
			err := fixture.repo.recoverExpiredLeaseWithClaim(context.Background(), job, claim)
			if status.Code(err) != tt.code {
				t.Fatalf("recovery error = %v, want %s", err, tt.code)
			}
			if tt.settlement != "" {
				assertSingleSettlement(t, fixture.log, tt.settlement)
			} else if ops := settleOps(fixture.log.snapshot()); len(ops) != 0 {
				t.Fatalf("unexpected settlement: %v", ops)
			}
			assertNoOwnershipStealing(t, fixture.log)
			jobs.getReceipt = nil
			receipt, receiptErr := jobs.GetContainerCleanupReceipt(t.Context(), &jobspb.ContainerCleanupReceiptRequest{JobId: claim.Id, ContainerId: "container-1"})
			if receiptErr != nil || receipt.Completed != tt.receipt {
				t.Fatalf("cleanup receipt=%v error=%v want %v", receipt.Completed, receiptErr, tt.receipt)
			}
			if !reflect.DeepEqual(csvc.calls, tt.calls) {
				t.Fatalf("runtime operations = %v, want %v", csvc.calls, tt.calls)
			}
			assertRecoveredFailureClassification(t, fixture.log, tt.code, tt.failureKind, tt.reason)
		})
	}
}

func TestRecoveredLeaseSettlementRejectsStaleOwnership(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "complete"
		if fail {
			name = "fail"
		}
		t.Run(name, func(t *testing.T) {
			fenced := status.Error(codes.FailedPrecondition, "lease changed")
			jobs := &scriptedJobsClient{
				completeJob: func(context.Context, *jobspb.CompleteJobRequest) error { return fenced },
				failJob:     func(context.Context, *jobspb.FailJobRequest) error { return fenced },
			}
			csvc := &recoveryContainer{state: containerpkg.State{Status: "exited"}}
			if fail {
				csvc.state.ExitCode = 2
			}
			fixture := newClaimedRunFixture(jobs, &scriptedWorkflowsClient{}, nil, csvc)
			claim := claimedJob(1)
			job := &jobspb.ExpiredJobLease{
				Id: claim.GetId(), WorkflowId: claim.GetWorkflowId(), ContainerId: "container-1",
				RuntimeNodeId: "runtime-1", RuntimeEndpoint: "tcp://docker-proxy:2375", LogRetention: true,
			}
			err := fixture.repo.recoverExpiredLeaseWithClaim(context.Background(), job, claim)
			if !errors.Is(err, fenced) {
				t.Fatalf("recovery error = %v, want fencing error", err)
			}
			want := commandCompleteJob
			if fail {
				want = commandFailJob
			}
			assertSingleSettlement(t, fixture.log, want)
			assertNoOwnershipStealing(t, fixture.log)
			if !reflect.DeepEqual(csvc.calls, []string{"inspect:container-1", "logs:container-1"}) {
				t.Fatalf("stale lease cleaned up runtime: %v", csvc.calls)
			}
			if fixture.repo.handoffs.size() != 1 {
				t.Fatal("rejected settlement consumed the active handoff")
			}
		})
	}
}

func assertRecoveredFailureClassification(t *testing.T, log *jobsCallLog, code codes.Code, kind, reason string) {
	t.Helper()

	if failed, ok := firstOp(log.snapshot(), commandFailJob); ok {
		if failed.ErrorCode != code.String() {
			t.Fatalf("failure code = %s, want %s", failed.ErrorCode, code)
		}
		if failed.FailureKind != kind || failed.TerminalReasonCode != reason {
			t.Fatalf("failure classification = %s/%s, want %s/%s", failed.FailureKind, failed.TerminalReasonCode, kind, reason)
		}
	}
}
