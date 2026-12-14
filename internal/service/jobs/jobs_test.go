package jobs_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/go-redis/redismock/v9"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	"github.com/hitesh22rana/chronoverse/internal/pkg/terminalreason"
	"github.com/hitesh22rana/chronoverse/internal/service/jobs"
	jobsmock "github.com/hitesh22rana/chronoverse/internal/service/jobs/mock"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
)

func TestScheduleJob(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := jobsmock.NewMockRepository(ctrl)

	s := jobs.New(validator.New(), repo)

	type want struct {
		jobID string
	}

	tests := []struct {
		name  string
		req   *jobspb.ScheduleJobRequest
		mock  func(req *jobspb.ScheduleJobRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:         "workflow_id",
				UserId:             "user1",
				ScheduledAt:        time.Now().Add(time.Minute).Format(time.RFC3339Nano),
				Trigger:            "AUTOMATIC",
				IdempotencyKey:     "event-key",
				WorkflowGeneration: 3,
			},
			mock: func(req *jobspb.ScheduleJobRequest) {
				repo.EXPECT().ScheduleJob(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetScheduledAt(),
					req.GetTrigger(),
					req.GetIdempotencyKey(),
					req.GetWorkflowGeneration(),
				).Return("job_id", nil)
			},
			want: want{
				jobID: "job_id",
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:         "",
				UserId:             "user1",
				ScheduledAt:        time.Now().Add(time.Minute).Format(time.RFC3339Nano),
				Trigger:            "AUTOMATIC",
				IdempotencyKey:     "event-key",
				WorkflowGeneration: 3,
			},
			mock:  func(_ *jobspb.ScheduleJobRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: invalid scheduled_at time",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:         "workflow_id",
				UserId:             "user1",
				ScheduledAt:        "invalid_time",
				Trigger:            "AUTOMATIC",
				IdempotencyKey:     "event-key",
				WorkflowGeneration: 3,
			},
			mock:  func(_ *jobspb.ScheduleJobRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:         "invalid_workflow_id",
				UserId:             "user1",
				ScheduledAt:        time.Now().Add(time.Minute).Format(time.RFC3339Nano),
				Trigger:            "AUTOMATIC",
				IdempotencyKey:     "event-key",
				WorkflowGeneration: 3,
			},
			mock: func(req *jobspb.ScheduleJobRequest) {
				repo.EXPECT().ScheduleJob(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetScheduledAt(),
					req.GetTrigger(),
					req.GetIdempotencyKey(),
					req.GetWorkflowGeneration(),
				).Return("", status.Error(codes.NotFound, "workflow not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: workflow not owned by user",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:         "workflow_id",
				UserId:             "invalid_user_id",
				ScheduledAt:        time.Now().Add(time.Minute).Format(time.RFC3339Nano),
				Trigger:            "AUTOMATIC",
				IdempotencyKey:     "event-key",
				WorkflowGeneration: 3,
			},
			mock: func(req *jobspb.ScheduleJobRequest) {
				repo.EXPECT().ScheduleJob(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetScheduledAt(),
					req.GetTrigger(),
					req.GetIdempotencyKey(),
					req.GetWorkflowGeneration(),
				).Return("", status.Error(codes.NotFound, "workflow not found or not owned by user"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name:  "error: automatic trigger missing workflow generation",
			req:   &jobspb.ScheduleJobRequest{WorkflowId: "workflow_id", UserId: "user1", ScheduledAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano), Trigger: "AUTOMATIC", IdempotencyKey: "event"},
			mock:  func(_ *jobspb.ScheduleJobRequest) {},
			isErr: true,
		},
		{
			name:  "error: automatic trigger missing idempotency key",
			req:   &jobspb.ScheduleJobRequest{WorkflowId: "workflow_id", UserId: "user1", ScheduledAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano), Trigger: "AUTOMATIC", WorkflowGeneration: 3},
			mock:  func(_ *jobspb.ScheduleJobRequest) {},
			isErr: true,
		},
		{
			name: "error: manual trigger missing idempotency key",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:  "workflow_id",
				UserId:      "user1",
				ScheduledAt: time.Now().Add(time.Minute).Format(time.RFC3339Nano),
				Trigger:     "MANUAL",
			},
			mock:  func(_ *jobspb.ScheduleJobRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &jobspb.ScheduleJobRequest{
				WorkflowId:         "workflow_id",
				UserId:             "user1",
				ScheduledAt:        time.Now().Add(time.Minute).Format(time.RFC3339Nano),
				Trigger:            "AUTOMATIC",
				IdempotencyKey:     "event-key",
				WorkflowGeneration: 3,
			},
			mock: func(req *jobspb.ScheduleJobRequest) {
				repo.EXPECT().ScheduleJob(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetScheduledAt(),
					req.GetTrigger(),
					req.GetIdempotencyKey(),
					req.GetWorkflowGeneration(),
				).Return("", status.Error(codes.Internal, "internal server error"))
			},
			want:  want{},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			jobID, err := s.ScheduleJob(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			assert.Equal(t, jobID, tt.want.jobID)
		})
	}
}

func TestCancelJob(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		request  *jobspb.CancelJobRequest
		setup    func(*jobsmock.MockRepository)
		want     *jobsmodel.CancelJobSnapshot
		wantCode codes.Code
	}{
		{
			name: "success",
			request: &jobspb.CancelJobRequest{
				Id: "job-1", CommandId: "cancel-command", TerminalReasonCode: terminalreason.WorkflowTerminated.String(), WorkflowGeneration: 3,
			},
			setup: func(repo *jobsmock.MockRepository) {
				repo.EXPECT().CancelJob(
					gomock.Any(), "job-1", "cancel-command", terminalreason.WorkflowTerminated.String(), int64(3),
				).Return(&jobsmodel.CancelJobSnapshot{
					ID:              "job-1",
					PreviousStatus:  jobsmodel.JobStatusRunning.ToString(),
					ContainerID:     sql.NullString{String: "container-1", Valid: true},
					RuntimeNodeID:   sql.NullString{String: "runtime-1", Valid: true},
					RuntimeEndpoint: sql.NullString{String: "tcp://runtime:2375", Valid: true},
					Attempt:         2,
				}, nil)
			},
			want: &jobsmodel.CancelJobSnapshot{
				ID:              "job-1",
				PreviousStatus:  jobsmodel.JobStatusRunning.ToString(),
				ContainerID:     sql.NullString{String: "container-1", Valid: true},
				RuntimeNodeID:   sql.NullString{String: "runtime-1", Valid: true},
				RuntimeEndpoint: sql.NullString{String: "tcp://runtime:2375", Valid: true},
				Attempt:         2,
			},
			wantCode: codes.OK,
		},
		{
			name: "missing job ID",
			request: &jobspb.CancelJobRequest{
				CommandId: "cancel-command", TerminalReasonCode: terminalreason.WorkflowTerminated.String(), WorkflowGeneration: 3,
			},
			setup:    func(*jobsmock.MockRepository) {},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "missing command ID",
			request: &jobspb.CancelJobRequest{
				Id: "job-1", TerminalReasonCode: terminalreason.WorkflowTerminated.String(), WorkflowGeneration: 3,
			},
			setup:    func(*jobsmock.MockRepository) {},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "invalid terminal reason",
			request: &jobspb.CancelJobRequest{
				Id: "job-1", CommandId: "cancel-command", TerminalReasonCode: terminalreason.NonZeroExit.String(),
			},
			setup:    func(*jobsmock.MockRepository) {},
			wantCode: codes.InvalidArgument,
		},
		{
			name: "repository failure",
			request: &jobspb.CancelJobRequest{
				Id: "job-1", CommandId: "cancel-command", TerminalReasonCode: terminalreason.WorkflowTerminated.String(), WorkflowGeneration: 3,
			},
			setup: func(repo *jobsmock.MockRepository) {
				repo.EXPECT().CancelJob(
					gomock.Any(), "job-1", "cancel-command", terminalreason.WorkflowTerminated.String(), int64(3),
				).Return(nil, status.Error(codes.Internal, "cancel failed"))
			},
			wantCode: codes.Internal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			repo := jobsmock.NewMockRepository(ctrl)
			tt.setup(repo)
			service := jobs.New(validator.New(), repo)

			snapshot, err := service.CancelJob(t.Context(), tt.request)
			if code := status.Code(err); code != tt.wantCode {
				t.Fatalf("CancelJob() code = %s, want %s: %v", code, tt.wantCode, err)
			}
			if tt.want != nil {
				assert.Equal(t, tt.want, snapshot)
			}
		})
	}
}

func TestClaimJobPropagatesRuntimeUnavailable(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	repo := jobsmock.NewMockRepository(ctrl)
	s := jobs.New(validator.New(), repo)
	req := &jobspb.ClaimJobRequest{
		Id:                   "job_id",
		WorkflowId:           "workflow_id",
		WorkerId:             "execution-worker",
		LeaseDurationSeconds: 30,
		DispatchAttempt:      1,
		ProcessInstanceId:    "f51e1bde-c3fd-447a-b914-45a66a4719ad",
		CommandId:            "claim-command",
	}

	repo.EXPECT().ClaimJob(
		gomock.Any(),
		req.GetId(),
		req.GetWorkflowId(),
		req.GetWorkerId(),
		req.GetProcessInstanceId(),
		req.GetCommandId(),
		30*time.Second,
		req.GetDispatchAttempt(),
	).Return(nil, false, "", status.Error(codes.Unavailable, "no healthy runtime node is available"))

	res, err := s.ClaimJob(t.Context(), req)
	if res != nil {
		t.Fatalf("ClaimJob() response = %+v, want nil", res)
	}
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("ClaimJob() error code = %s, want %s: %v", status.Code(err), codes.Unavailable, err)
	}
}

func TestClaimJobReturnsDurableUnclaimedResponse(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	repo := jobsmock.NewMockRepository(ctrl)
	s := jobs.New(validator.New(), repo)
	req := &jobspb.ClaimJobRequest{
		Id:                   "job_id",
		WorkflowId:           "workflow_id",
		WorkerId:             "execution-worker",
		LeaseDurationSeconds: 30,
		DispatchAttempt:      1,
		ProcessInstanceId:    "f51e1bde-c3fd-447a-b914-45a66a4719ad",
		CommandId:            "claim-command",
	}

	repo.EXPECT().ClaimJob(
		gomock.Any(),
		req.GetId(),
		req.GetWorkflowId(),
		req.GetWorkerId(),
		req.GetProcessInstanceId(),
		req.GetCommandId(),
		30*time.Second,
		req.GetDispatchAttempt(),
	).Return(nil, false, "job status is COMPLETED with dispatch attempts 1", nil)

	res, err := s.ClaimJob(t.Context(), req)
	if err != nil {
		t.Fatalf("ClaimJob() error = %v", err)
	}
	if res.GetClaimed() {
		t.Fatal("ClaimJob() claimed = true, want false")
	}
	if res.GetReason() != "job status is COMPLETED with dispatch attempts 1" {
		t.Fatalf("ClaimJob() reason = %q", res.GetReason())
	}
}

func TestTerminalReasonValidation(t *testing.T) {
	ctrl := gomock.NewController(t)
	repo := jobsmock.NewMockRepository(ctrl)
	s := jobs.New(validator.New(), repo)

	repo.EXPECT().FailJob(
		gomock.Any(), "job", "lease", jobsmodel.FailureKindUser.ToString(), "Aborted", "failed",
		terminalreason.NonZeroExit.String(), "fail-command", uint64(0),
	).Return(nil)
	if err := s.FailJob(t.Context(), &jobspb.FailJobRequest{
		Id: "job", LeaseToken: "lease", FailureKind: jobsmodel.FailureKindUser.ToString(),
		ErrorCode: "Aborted", ErrorMessage: "failed", TerminalReasonCode: terminalreason.NonZeroExit.String(), CommandId: "fail-command",
	}); err != nil {
		t.Fatal(err)
	}
	// Both cases must supply CommandId: it is validate:"required", so omitting it
	// would trip the struct validator and never reach the terminal-reason guard.
	if err := s.FailJob(t.Context(), &jobspb.FailJobRequest{
		Id: "job", LeaseToken: "lease", FailureKind: jobsmodel.FailureKindUser.ToString(),
		TerminalReasonCode: terminalreason.WorkflowUpdated.String(), CommandId: "fail-command",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("cross-family failure reason error = %v", err)
	}

	repo.EXPECT().CancelClaimedJob(gomock.Any(), "job", "lease", terminalreason.WorkflowTerminated.String(), "cancel-command").Return(nil)
	if err := s.CancelClaimedJob(t.Context(), &jobspb.CancelClaimedJobRequest{
		Id: "job", LeaseToken: "lease", TerminalReasonCode: terminalreason.WorkflowTerminated.String(), CommandId: "cancel-command",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelClaimedJob(t.Context(), &jobspb.CancelClaimedJobRequest{
		Id: "job", LeaseToken: "lease", TerminalReasonCode: terminalreason.NonZeroExit.String(), CommandId: "cancel-command",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("cross-family cancellation reason error = %v", err)
	}
}

func TestGetJob(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := jobsmock.NewMockRepository(ctrl)

	s := jobs.New(validator.New(), repo)

	type want struct {
		*jobsmodel.GetJobResponse
	}

	var (
		createdAt   = time.Now()
		updatedAt   = time.Now()
		scheduledAt = time.Now().Add(time.Minute)
		startedAt   = sql.NullTime{
			Time:  time.Now(),
			Valid: false,
		}
		completedAt = sql.NullTime{
			Time:  time.Now(),
			Valid: false,
		}
	)

	tests := []struct {
		name  string
		req   *jobspb.GetJobRequest
		mock  func(req *jobspb.GetJobRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.GetJobRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.GetJobRequest) {
				repo.EXPECT().GetJob(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(&jobsmodel.GetJobResponse{
					ID:          "job_id",
					WorkflowID:  "workflow_id",
					JobStatus:   "PENDING",
					JobTrigger:  "AUTOMATIC",
					ScheduledAt: scheduledAt,
					StartedAt:   startedAt,
					CompletedAt: completedAt,
					CreatedAt:   createdAt,
					UpdatedAt:   updatedAt,
				}, nil)
			},
			want: want{
				&jobsmodel.GetJobResponse{
					ID:          "job_id",
					WorkflowID:  "workflow_id",
					JobStatus:   "PENDING",
					JobTrigger:  "AUTOMATIC",
					ScheduledAt: scheduledAt,
					StartedAt:   startedAt,
					CompletedAt: completedAt,
					CreatedAt:   createdAt,
					UpdatedAt:   updatedAt,
				},
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &jobspb.GetJobRequest{
				Id:         "",
				WorkflowId: "",
				UserId:     "",
			},
			mock:  func(_ *jobspb.GetJobRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: invalid user",
			req: &jobspb.GetJobRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "invalid_user_id",
			},
			mock: func(req *jobspb.GetJobRequest) {
				repo.EXPECT().GetJob(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.NotFound, "job not found or not owned by user"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not found",
			req: &jobspb.GetJobRequest{
				Id:         "invalid_job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.GetJobRequest) {
				repo.EXPECT().GetJob(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not found",
			req: &jobspb.GetJobRequest{
				Id:         "job_id",
				WorkflowId: "invalid_job_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.GetJobRequest) {
				repo.EXPECT().GetJob(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &jobspb.GetJobRequest{
				Id:         "workflow_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.GetJobRequest) {
				repo.EXPECT().GetJob(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			want:  want{},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			job, err := s.GetJob(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			assert.Equal(t, job, tt.want.GetJobResponse)
		})
	}
}

func TestGetJobByID(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := jobsmock.NewMockRepository(ctrl)

	s := jobs.New(validator.New(), repo)

	type want struct {
		*jobsmodel.GetJobByIDResponse
	}

	var (
		createdAt   = time.Now()
		updatedAt   = time.Now()
		scheduledAt = time.Now().Add(time.Minute)
		startedAt   = sql.NullTime{
			Time:  time.Now(),
			Valid: false,
		}
		completedAt = sql.NullTime{
			Time:  time.Now(),
			Valid: false,
		}
	)

	tests := []struct {
		name  string
		req   *jobspb.GetJobByIDRequest
		mock  func(req *jobspb.GetJobByIDRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.GetJobByIDRequest{
				Id: "job_id",
			},
			mock: func(req *jobspb.GetJobByIDRequest) {
				repo.EXPECT().GetJobByID(
					gomock.Any(),
					req.GetId(),
				).Return(&jobsmodel.GetJobByIDResponse{
					WorkflowID:  "workflow_id",
					UserID:      "user1",
					JobStatus:   "PENDING",
					JobTrigger:  "AUTOMATIC",
					ScheduledAt: scheduledAt,
					StartedAt:   startedAt,
					CompletedAt: completedAt,
					CreatedAt:   createdAt,
					UpdatedAt:   updatedAt,
				}, nil)
			},
			want: want{
				&jobsmodel.GetJobByIDResponse{
					WorkflowID:  "workflow_id",
					UserID:      "user1",
					JobStatus:   "PENDING",
					JobTrigger:  "AUTOMATIC",
					ScheduledAt: scheduledAt,
					StartedAt:   startedAt,
					CompletedAt: completedAt,
					CreatedAt:   createdAt,
					UpdatedAt:   updatedAt,
				},
			},
			isErr: false,
		},
		{
			name: "error: missing job ID",
			req: &jobspb.GetJobByIDRequest{
				Id: "",
			},
			mock:  func(_ *jobspb.GetJobByIDRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not found",
			req: &jobspb.GetJobByIDRequest{
				Id: "invalid_job_id",
			},
			mock: func(req *jobspb.GetJobByIDRequest) {
				repo.EXPECT().GetJobByID(
					gomock.Any(),
					req.GetId(),
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &jobspb.GetJobByIDRequest{
				Id: "job_id",
			},
			mock: func(req *jobspb.GetJobByIDRequest) {
				repo.EXPECT().GetJobByID(
					gomock.Any(),
					req.GetId(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			want:  want{},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			job, err := s.GetJobByID(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			assert.Equal(t, job, tt.want.GetJobByIDResponse)
		})
	}
}

func TestGetJobLogs(t *testing.T) {
	type want struct {
		*jobsmodel.GetJobLogsResponse
	}

	timestamp := time.Now()

	tests := []struct {
		name  string
		req   *jobspb.GetJobLogsRequest
		mock  func(req *jobspb.GetJobLogsRequest, repo *jobsmock.MockRepository)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.GetJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.GetJobLogsFilters{
					Stream: jobspb.LogStream_LOG_STREAM_ALL,
				},
			},
			mock: func(req *jobspb.GetJobLogsRequest, repo *jobsmock.MockRepository) {
				data := &jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "log 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "log 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
				}
				var filters *jobsmodel.GetJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.GetJobLogsFilters{
						Stream: int(req.GetFilters().GetStream()),
					}
				} else {
					filters = &jobsmodel.GetJobLogsFilters{}
				}
				repo.EXPECT().GetJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					jobsmodel.JobLogsSortOrderDesc,
					filters,
				).Return(data, nil)
			},
			want: want{
				&jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "log 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "log 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
				},
			},
			isErr: false,
		},
		{
			name: "success: cursor page",
			req: &jobspb.GetJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "cursor",
				Filters: &jobspb.GetJobLogsFilters{
					Stream: jobspb.LogStream_LOG_STREAM_ALL,
				},
			},
			mock: func(req *jobspb.GetJobLogsRequest, repo *jobsmock.MockRepository) {
				data := &jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "log 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "log 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
					Cursor: "cursor",
				}
				var filters *jobsmodel.GetJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.GetJobLogsFilters{
						Stream: int(req.GetFilters().GetStream()),
					}
				} else {
					filters = &jobsmodel.GetJobLogsFilters{}
				}
				repo.EXPECT().GetJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					jobsmodel.JobLogsSortOrderDesc,
					filters,
				).Return(data, nil)
			},
			want: want{
				&jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "log 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "log 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
					Cursor: "cursor",
				},
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &jobspb.GetJobLogsRequest{
				Id:         "",
				WorkflowId: "",
				UserId:     "",
				Cursor:     "",
			},
			mock:  func(_ *jobspb.GetJobLogsRequest, _ *jobsmock.MockRepository) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not found",
			req: &jobspb.GetJobLogsRequest{
				Id:         "invalid_job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.GetJobLogsFilters{
					Stream: jobspb.LogStream_LOG_STREAM_ALL,
				},
			},
			mock: func(req *jobspb.GetJobLogsRequest, repo *jobsmock.MockRepository) {
				var filters *jobsmodel.GetJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.GetJobLogsFilters{
						Stream: int(req.GetFilters().GetStream()),
					}
				} else {
					filters = &jobsmodel.GetJobLogsFilters{}
				}
				repo.EXPECT().GetJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					jobsmodel.JobLogsSortOrderDesc,
					filters,
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &jobspb.GetJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.GetJobLogsFilters{
					Stream: jobspb.LogStream_LOG_STREAM_ALL,
				},
			},
			mock: func(req *jobspb.GetJobLogsRequest, repo *jobsmock.MockRepository) {
				var filters *jobsmodel.GetJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.GetJobLogsFilters{
						Stream: int(req.GetFilters().GetStream()),
					}
				} else {
					filters = &jobsmodel.GetJobLogsFilters{}
				}
				repo.EXPECT().GetJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					jobsmodel.JobLogsSortOrderDesc,
					filters,
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			want:  want{},
			isErr: true,
		},
	}

	// A controller per subtest, so one case's expectations can never answer
	// another case's call and a mock failure is attributed to the case that
	// made it rather than to the whole table.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			repo := jobsmock.NewMockRepository(ctrl)
			s := jobs.New(validator.New(), repo)

			tt.mock(tt.req, repo)

			jobLogs, err := s.GetJobLogs(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			assert.Equal(t, jobLogs, tt.want.GetJobLogsResponse)
		})
	}
}

func TestGetJobLogsAscendingSortOrder(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	repo := jobsmock.NewMockRepository(ctrl)
	s := jobs.New(validator.New(), repo)

	req := &jobspb.GetJobLogsRequest{
		Id:         "job_id",
		WorkflowId: "workflow_id",
		UserId:     "user_id",
		SortOrder:  jobspb.LogSortOrder_LOG_SORT_ORDER_ASC,
		Filters: &jobspb.GetJobLogsFilters{
			Stream: jobspb.LogStream_LOG_STREAM_ALL,
		},
	}
	filters := &jobsmodel.GetJobLogsFilters{Stream: int(req.GetFilters().GetStream())}

	repo.EXPECT().
		GetJobLogs(gomock.Any(), req.GetId(), req.GetWorkflowId(), req.GetUserId(), req.GetCursor(), jobsmodel.JobLogsSortOrderAsc, filters).
		Return(&jobsmodel.GetJobLogsResponse{ID: req.GetId(), WorkflowID: req.GetWorkflowId()}, nil)

	res, err := s.GetJobLogs(t.Context(), req)
	if err != nil {
		t.Fatalf("GetJobLogs() error = %v", err)
	}
	if res.ID != req.GetId() {
		t.Fatalf("unexpected response ID: got %q want %q", res.ID, req.GetId())
	}
}

func TestStreamJobLogs(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := jobsmock.NewMockRepository(ctrl)

	s := jobs.New(validator.New(), repo)

	type want struct {
		channelType string
	}

	tests := []struct {
		name  string
		req   *jobspb.StreamJobLogsRequest
		mock  func(req *jobspb.StreamJobLogsRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.StreamJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.StreamJobLogsRequest) {
				redisMock, _ := redismock.NewClientMock()
				sub := redisMock.Subscribe(t.Context(), "job_logs")

				repo.EXPECT().StreamJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(sub, nil)

				go func() {
					redisMock.Publish(t.Context(), "job_logs", &jobsmodel.JobLog{
						Timestamp:   time.Now(),
						Message:     "log message",
						SequenceNum: 1,
						Stream:      "stdout",
					})
					sub.Close() // Simulate end of stream
				}()
			},
			want: want{
				channelType: "chan *jobsmodel.JobLog",
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &jobspb.StreamJobLogsRequest{
				Id:         "",
				WorkflowId: "",
				UserId:     "",
			},
			mock:  func(_ *jobspb.StreamJobLogsRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: repository error",
			req: &jobspb.StreamJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.StreamJobLogsRequest) {
				repo.EXPECT().StreamJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not running",
			req: &jobspb.StreamJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
			},
			mock: func(req *jobspb.StreamJobLogsRequest) {
				repo.EXPECT().StreamJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.FailedPrecondition, "job is not running"))
			},
			want:  want{},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			stream, err := s.StreamJobLogs(ctx, tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				if stream != nil {
					t.Errorf("expected nil channel on error, got channel")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			if stream == nil {
				t.Errorf("expected channel, got nil")
				return
			}

			select {
			case <-stream:
			case <-time.After(100 * time.Millisecond):
			}

			go func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()

			select {
			case <-stream:
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

func searchJobLogsOptionsForTest(req *jobspb.SearchJobLogsRequest) jobsmodel.SearchJobLogsOptions {
	sortOrder := jobsmodel.JobLogsSortOrderDesc
	if req.GetSortOrder() == jobspb.LogSortOrder_LOG_SORT_ORDER_ASC {
		sortOrder = jobsmodel.JobLogsSortOrderAsc
	}

	return jobsmodel.SearchJobLogsOptions{
		SortOrder:        sortOrder,
		DisableHighlight: req.GetDisableHighlight(),
	}
}

func TestSearchJobLogs(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := jobsmock.NewMockRepository(ctrl)

	s := jobs.New(validator.New(), repo)

	type want struct {
		*jobsmodel.GetJobLogsResponse
	}

	timestamp := time.Now()

	tests := []struct {
		name  string
		req   *jobspb.SearchJobLogsRequest
		mock  func(req *jobspb.SearchJobLogsRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.SearchJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.SearchJobLogsFilters{
					Stream:  jobspb.LogStream_LOG_STREAM_ALL,
					Message: "message",
				},
			},
			mock: func(req *jobspb.SearchJobLogsRequest) {
				data := &jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "message 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "message 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
				}
				var filters *jobsmodel.SearchJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.SearchJobLogsFilters{
						Stream:  int(req.GetFilters().GetStream()),
						Message: req.GetFilters().GetMessage(),
					}
				} else {
					filters = &jobsmodel.SearchJobLogsFilters{}
				}
				repo.EXPECT().SearchJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					filters,
					searchJobLogsOptionsForTest(req),
				).Return(data, nil)
			},
			want: want{
				&jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "message 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "message 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
				},
			},
			isErr: false,
		},
		{
			name: "success: ascending sort with highlights disabled",
			req: &jobspb.SearchJobLogsRequest{
				Id:               "job_id",
				WorkflowId:       "workflow_id",
				UserId:           "user_id",
				Cursor:           "",
				SortOrder:        jobspb.LogSortOrder_LOG_SORT_ORDER_ASC,
				DisableHighlight: true,
				Filters: &jobspb.SearchJobLogsFilters{
					Stream:  jobspb.LogStream_LOG_STREAM_STDOUT,
					Message: "message",
				},
			},
			mock: func(req *jobspb.SearchJobLogsRequest) {
				data := &jobsmodel.GetJobLogsResponse{
					ID:         req.GetId(),
					WorkflowID: req.GetWorkflowId(),
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "message 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
					},
				}
				filters := &jobsmodel.SearchJobLogsFilters{
					Stream:  int(req.GetFilters().GetStream()),
					Message: req.GetFilters().GetMessage(),
				}
				repo.EXPECT().SearchJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					filters,
					jobsmodel.SearchJobLogsOptions{
						SortOrder:        jobsmodel.JobLogsSortOrderAsc,
						DisableHighlight: true,
					},
				).Return(data, nil)
			},
			want: want{
				&jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "message 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
					},
				},
			},
			isErr: false,
		},
		{
			name: "success: cursor page",
			req: &jobspb.SearchJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "cursor",
				Filters: &jobspb.SearchJobLogsFilters{
					Stream:  jobspb.LogStream_LOG_STREAM_ALL,
					Message: "message",
				},
			},
			mock: func(req *jobspb.SearchJobLogsRequest) {
				data := &jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "message 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "message 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
					Cursor: "cursor",
				}
				var filters *jobsmodel.SearchJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.SearchJobLogsFilters{
						Stream:  int(req.GetFilters().GetStream()),
						Message: req.GetFilters().GetMessage(),
					}
				} else {
					filters = &jobsmodel.SearchJobLogsFilters{}
				}
				repo.EXPECT().SearchJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					filters,
					searchJobLogsOptionsForTest(req),
				).Return(data, nil)
			},
			want: want{
				&jobsmodel.GetJobLogsResponse{
					ID:         "job_id",
					WorkflowID: "workflow_id",
					JobLogs: []*jobsmodel.JobLog{
						{
							Timestamp:   timestamp,
							Message:     "message 1",
							SequenceNum: 1,
							Stream:      "stdout",
						},
						{
							Timestamp:   timestamp,
							Message:     "message 2",
							SequenceNum: 2,
							Stream:      "stdout",
						},
					},
					Cursor: "cursor",
				},
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &jobspb.SearchJobLogsRequest{
				Id:         "",
				WorkflowId: "",
				UserId:     "",
				Cursor:     "",
			},
			mock:  func(_ *jobspb.SearchJobLogsRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not found",
			req: &jobspb.SearchJobLogsRequest{
				Id:         "invalid_job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.SearchJobLogsFilters{
					Stream:  jobspb.LogStream_LOG_STREAM_ALL,
					Message: "message",
				},
			},
			mock: func(req *jobspb.SearchJobLogsRequest) {
				var filters *jobsmodel.SearchJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.SearchJobLogsFilters{
						Stream:  int(req.GetFilters().GetStream()),
						Message: req.GetFilters().GetMessage(),
					}
				} else {
					filters = &jobsmodel.SearchJobLogsFilters{}
				}
				repo.EXPECT().SearchJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					filters,
					searchJobLogsOptionsForTest(req),
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &jobspb.SearchJobLogsRequest{
				Id:         "job_id",
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.SearchJobLogsFilters{
					Stream:  jobspb.LogStream_LOG_STREAM_ALL,
					Message: "message",
				},
			},
			mock: func(req *jobspb.SearchJobLogsRequest) {
				var filters *jobsmodel.SearchJobLogsFilters
				if req.GetFilters() != nil {
					filters = &jobsmodel.SearchJobLogsFilters{
						Stream:  int(req.GetFilters().GetStream()),
						Message: req.GetFilters().GetMessage(),
					}
				} else {
					filters = &jobsmodel.SearchJobLogsFilters{}
				}
				repo.EXPECT().SearchJobLogs(
					gomock.Any(),
					req.GetId(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					filters,
					searchJobLogsOptionsForTest(req),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			want:  want{},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			jobLogs, err := s.SearchJobLogs(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			assert.Equal(t, jobLogs, tt.want.GetJobLogsResponse)
		})
	}
}

func TestListJobs(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := jobsmock.NewMockRepository(ctrl)

	s := jobs.New(validator.New(), repo)

	type want struct {
		*jobsmodel.ListJobsResponse
	}

	var (
		createdAt   = time.Now()
		updatedAt   = time.Now()
		scheduledAt = time.Now().Add(time.Minute)
		startedAt   = sql.NullTime{
			Time:  time.Now(),
			Valid: false,
		}
		completedAt = sql.NullTime{
			Time:  time.Now(),
			Valid: false,
		}
	)

	tests := []struct {
		name  string
		req   *jobspb.ListJobsRequest
		mock  func(req *jobspb.ListJobsRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &jobspb.ListJobsRequest{
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
			},
			mock: func(req *jobspb.ListJobsRequest) {
				repo.EXPECT().ListJobs(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					gomock.Any(),
				).Return(&jobsmodel.ListJobsResponse{
					Jobs: []*jobsmodel.JobByWorkflowIDResponse{
						{
							ID:          "job_id",
							WorkflowID:  "workflow_id",
							JobStatus:   "PENDING",
							ScheduledAt: scheduledAt,
							StartedAt:   startedAt,
							CompletedAt: completedAt,
							CreatedAt:   createdAt,
							UpdatedAt:   updatedAt,
						},
					},
					Cursor: "",
				}, nil)
			},
			want: want{
				&jobsmodel.ListJobsResponse{
					Jobs: []*jobsmodel.JobByWorkflowIDResponse{
						{
							ID:          "job_id",
							WorkflowID:  "workflow_id",
							JobStatus:   "PENDING",
							ScheduledAt: scheduledAt,
							StartedAt:   startedAt,
							CompletedAt: completedAt,
							CreatedAt:   createdAt,
							UpdatedAt:   updatedAt,
						},
					},
					Cursor: "",
				},
			},
			isErr: false,
		},
		{
			name: "success: with filters",
			req: &jobspb.ListJobsRequest{
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
				Filters: &jobspb.ListJobsFilters{
					Status:  "PENDING",
					Trigger: "AUTOMATIC",
				},
			},
			mock: func(req *jobspb.ListJobsRequest) {
				repo.EXPECT().ListJobs(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					gomock.Any(),
				).Return(&jobsmodel.ListJobsResponse{
					Jobs: []*jobsmodel.JobByWorkflowIDResponse{
						{
							ID:          "job_id",
							WorkflowID:  "workflow_id",
							JobStatus:   "PENDING",
							JobTrigger:  "AUTOMATIC",
							ScheduledAt: scheduledAt,
							StartedAt:   startedAt,
							CompletedAt: completedAt,
							CreatedAt:   createdAt,
							UpdatedAt:   updatedAt,
						},
					},
					Cursor: "",
				}, nil)
			},
			want: want{
				&jobsmodel.ListJobsResponse{
					Jobs: []*jobsmodel.JobByWorkflowIDResponse{
						{
							ID:          "job_id",
							WorkflowID:  "workflow_id",
							JobStatus:   "PENDING",
							JobTrigger:  "AUTOMATIC",
							ScheduledAt: scheduledAt,
							StartedAt:   startedAt,
							CompletedAt: completedAt,
							CreatedAt:   createdAt,
							UpdatedAt:   updatedAt,
						},
					},
					Cursor: "",
				},
			},
			isErr: false,
		},
		{
			name: "error: missing job ID",
			req: &jobspb.ListJobsRequest{
				WorkflowId: "",
				UserId:     "user_id",
				Cursor:     "",
			},
			mock:  func(_ *jobspb.ListJobsRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: job not found",
			req: &jobspb.ListJobsRequest{
				WorkflowId: "invalid_job_id",
				UserId:     "user_id",
				Cursor:     "",
			},
			mock: func(req *jobspb.ListJobsRequest) {
				repo.EXPECT().ListJobs(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					gomock.Any(),
				).Return(nil, status.Error(codes.NotFound, "job not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &jobspb.ListJobsRequest{
				WorkflowId: "workflow_id",
				UserId:     "user_id",
				Cursor:     "",
			},
			mock: func(req *jobspb.ListJobsRequest) {
				repo.EXPECT().ListJobs(
					gomock.Any(),
					req.GetWorkflowId(),
					req.GetUserId(),
					req.GetCursor(),
					gomock.Any(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			want:  want{},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			jobs, err := s.ListJobs(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			assert.Equal(t, len(jobs.Jobs), len(tt.want.ListJobsResponse.Jobs))
			assert.Equal(t, jobs.Jobs, tt.want.ListJobsResponse.Jobs)
			assert.Equal(t, jobs.Cursor, tt.want.ListJobsResponse.Cursor)
		})
	}
}
