package workflows_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/service/workflows"
	workflowsmock "github.com/hitesh22rana/chronoverse/internal/service/workflows/mock"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

func boolPtr(b bool) *bool {
	return &b
}

func TestCreateWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	type want struct {
		workflowID string
	}

	tests := []struct {
		name  string
		req   *workflowspb.CreateWorkflowRequest
		mock  func(req *workflowspb.CreateWorkflowRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(false),
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.CreateWorkflowRequest) {
				repo.EXPECT().CreateWorkflow(
					gomock.Any(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					req.GetKind(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					req.GetLogRetention(),
					req.GetIdempotencyKey(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        time.Now(),
					UpdatedAt:                        time.Now(),
					TerminatedAt: sql.NullTime{
						Time:  time.Now(),
						Valid: true,
					},
					LogRetention: false,
				}, nil)
			},
			want: want{
				workflowID: "workflow_id",
			},
			isErr: false,
		},
		{
			name: "success: container defaults log retention to true when unset",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`,
				Kind:                             "CONTAINER",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.CreateWorkflowRequest) {
				repo.EXPECT().CreateWorkflow(
					gomock.Any(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					req.GetKind(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					true, // logRetentionEnabled
					req.GetIdempotencyKey(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`,
					Kind:                             "CONTAINER",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        time.Now(),
					UpdatedAt:                        time.Now(),
					TerminatedAt: sql.NullTime{
						Time:  time.Now(),
						Valid: true,
					},
					LogRetention: true,
				}, nil)
			},
			want: want{
				workflowID: "workflow_id",
			},
			isErr: false,
		},
		{
			name: "success: container honors explicit false log retention",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`,
				Kind:                             "CONTAINER",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(false),
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.CreateWorkflowRequest) {
				repo.EXPECT().CreateWorkflow(
					gomock.Any(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					req.GetKind(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					false, // logRetentionEnabled
					req.GetIdempotencyKey(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`,
					Kind:                             "CONTAINER",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        time.Now(),
					UpdatedAt:                        time.Now(),
					TerminatedAt: sql.NullTime{
						Time:  time.Now(),
						Valid: true,
					},
					LogRetention: false,
				}, nil)
			},
			want: want{
				workflowID: "workflow_id",
			},
			isErr: false,
		},
		{
			name: "success: container honors explicit true log retention",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`,
				Kind:                             "CONTAINER",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(true),
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.CreateWorkflowRequest) {
				repo.EXPECT().CreateWorkflow(
					gomock.Any(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					req.GetKind(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					true, // logRetentionEnabled
					req.GetIdempotencyKey(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"image": "alpine:latest", "cmd": ["echo", "hello world"]}`,
					Kind:                             "CONTAINER",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        time.Now(),
					UpdatedAt:                        time.Now(),
					TerminatedAt: sql.NullTime{
						Time:  time.Now(),
						Valid: true,
					},
					LogRetention: true,
				}, nil)
			},
			want: want{
				workflowID: "workflow_id",
			},
			isErr: false,
		},
		{
			name: "success: heartbeat ignores unset log retention and persists false",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     nil,
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.CreateWorkflowRequest) {
				repo.EXPECT().CreateWorkflow(
					gomock.Any(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					req.GetKind(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					false, // logRetentionEnabled
					req.GetIdempotencyKey(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        time.Now(),
					UpdatedAt:                        time.Now(),
					TerminatedAt: sql.NullTime{
						Time:  time.Now(),
						Valid: true,
					},
					LogRetention: false,
				}, nil)
			},
			want: want{
				workflowID: "workflow_id",
			},
			isErr: false,
		},
		{
			name: "error: heartbeat rejects explicit true log retention",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(true),
				IdempotencyKey:                   "workflow-key",
			},
			mock:  func(_ *workflowspb.CreateWorkflowRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:       "",
				Name:         "workflow1",
				Payload:      `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:         "",
				Schedule:     &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				LogRetention: boolPtr(true),
			},
			mock:  func(_ *workflowspb.CreateWorkflowRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: name exceeds 255 characters",
			req: &workflowspb.CreateWorkflowRequest{
				UserId: "user1",
				//nolint:lll // required for test case
				Name:                             "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(false),
				IdempotencyKey:                   "workflow-key",
			},
			mock:  func(_ *workflowspb.CreateWorkflowRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: invalid cron expression",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(true),
				IdempotencyKey:                   "workflow-key",
			},
			mock:  func(_ *workflowspb.CreateWorkflowRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: invalid max consecutive job failures allowed",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 0,
				LogRetention:                     boolPtr(true),
				IdempotencyKey:                   "workflow-key",
			},
			mock:  func(_ *workflowspb.CreateWorkflowRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.CreateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				LogRetention:                     boolPtr(false),
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.CreateWorkflowRequest) {
				repo.EXPECT().CreateWorkflow(
					gomock.Any(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					req.GetKind(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					req.GetLogRetention(),
					req.GetIdempotencyKey(),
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
			created, err := s.CreateWorkflow(t.Context(), tt.req)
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

			assert.Equal(t, tt.want.workflowID, created.ID)
		})
	}
}

func TestUpdateWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	tests := []struct {
		name  string
		req   *workflowspb.UpdateWorkflowRequest
		mock  func(req *workflowspb.UpdateWorkflowRequest)
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.UpdateWorkflowRequest{
				Id:                               "workflow_id",
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				ExpectedConfigRevision:           3,
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.UpdateWorkflowRequest) {
				repo.EXPECT().UpdateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					req.GetExpectedConfigRevision(),
					req.GetIdempotencyKey(),
				).Return(int64(4), nil)
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &workflowspb.UpdateWorkflowRequest{
				Id:       "",
				UserId:   "user1",
				Name:     "workflow1",
				Payload:  `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule: &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			},
			mock:  func(_ *workflowspb.UpdateWorkflowRequest) {},
			isErr: true,
		},
		{
			name: "error: invalid cron expression",
			req: &workflowspb.UpdateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule:                         &workflowspb.Schedule{CronExpression: "", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
			},
			mock:  func(_ *workflowspb.UpdateWorkflowRequest) {},
			isErr: true,
		},
		{
			name: "error: invalid max consecutive job failures allowed",
			req: &workflowspb.UpdateWorkflowRequest{
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 0,
			},
			mock:  func(_ *workflowspb.UpdateWorkflowRequest) {},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.UpdateWorkflowRequest{
				Id:                               "invalid_workflow_id",
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				ExpectedConfigRevision:           3,
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.UpdateWorkflowRequest) {
				repo.EXPECT().UpdateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					req.GetExpectedConfigRevision(),
					req.GetIdempotencyKey(),
				).Return(int64(0), status.Error(codes.NotFound, "workflow not found"))
			},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.UpdateWorkflowRequest{
				Id:                               "workflow_id",
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				ExpectedConfigRevision:           3,
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.UpdateWorkflowRequest) {
				repo.EXPECT().UpdateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					req.GetExpectedConfigRevision(),
					req.GetIdempotencyKey(),
				).Return(int64(0), status.Error(codes.Internal, "internal server error"))
			},
			isErr: true,
		},
		{
			name: "error: stale expected config revision",
			req: &workflowspb.UpdateWorkflowRequest{
				Id:                               "workflow_id",
				UserId:                           "user1",
				Name:                             "workflow1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				MaxConsecutiveJobFailuresAllowed: 5,
				ExpectedConfigRevision:           3,
				IdempotencyKey:                   "workflow-key",
			},
			mock: func(req *workflowspb.UpdateWorkflowRequest) {
				repo.EXPECT().UpdateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetName(),
					req.GetPayload(),
					workflowsmodel.Schedule{CronExpression: req.GetSchedule().GetCronExpression(), Timezone: req.GetSchedule().GetTimezone()},
					req.GetMaxConsecutiveJobFailuresAllowed(),
					req.GetExpectedConfigRevision(),
					req.GetIdempotencyKey(),
				).Return(int64(0), status.Error(codes.Aborted, "workflow configuration has changed since it was loaded"))
			},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.UpdateWorkflow(t.Context(), tt.req)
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
		})
	}
}

func TestUpdateWorkflowBuildStatus(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	tests := []struct {
		name  string
		req   *workflowspb.UpdateWorkflowBuildStatusRequest
		mock  func(req *workflowspb.UpdateWorkflowBuildStatusRequest)
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.UpdateWorkflowBuildStatusRequest{
				Id:                  "workflow_id",
				UserId:              "user_id",
				BuildStatus:         "COMPLETED",
				Generation:          2,
				ResolvedImageRef:    "alpine:3.22",
				ResolvedImageDigest: "alpine@sha256:test",
			},
			mock: func(req *workflowspb.UpdateWorkflowBuildStatusRequest) {
				repo.EXPECT().UpdateWorkflowBuildStatus(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetBuildStatus(),
					req.GetGeneration(),
					req.GetResolvedImageRef(),
					req.GetResolvedImageDigest(),
				).Return(nil)
			},
			isErr: false,
		},
		{
			name: "error: missing workflow ID",
			req: &workflowspb.UpdateWorkflowBuildStatusRequest{
				Id:          "",
				UserId:      "user_id",
				BuildStatus: "COMPLETED",
			},
			mock:  func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {},
			isErr: true,
		},
		{
			name: "error: missing build status",
			req: &workflowspb.UpdateWorkflowBuildStatusRequest{
				Id:          "workflow_id",
				UserId:      "user_id",
				BuildStatus: "",
			},
			mock:  func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {},
			isErr: true,
		},
		{
			name: "error: invalid build status",
			req: &workflowspb.UpdateWorkflowBuildStatusRequest{
				Id:          "workflow_id",
				UserId:      "user_id",
				BuildStatus: "INVALID",
			},
			mock:  func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.UpdateWorkflowBuildStatusRequest{
				Id:                  "invalid_workflow_id",
				UserId:              "user_id",
				BuildStatus:         "COMPLETED",
				Generation:          1,
				ResolvedImageRef:    "alpine:3.22",
				ResolvedImageDigest: "alpine@sha256:test",
			},
			mock: func(req *workflowspb.UpdateWorkflowBuildStatusRequest) {
				repo.EXPECT().UpdateWorkflowBuildStatus(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetBuildStatus(),
					req.GetGeneration(),
					req.GetResolvedImageRef(),
					req.GetResolvedImageDigest(),
				).Return(status.Error(codes.NotFound, "workflow not found"))
			},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.UpdateWorkflowBuildStatusRequest{
				Id:                  "workflow_id",
				UserId:              "user_id",
				BuildStatus:         "COMPLETED",
				Generation:          1,
				ResolvedImageRef:    "alpine:3.22",
				ResolvedImageDigest: "alpine@sha256:test",
			},
			mock: func(req *workflowspb.UpdateWorkflowBuildStatusRequest) {
				repo.EXPECT().UpdateWorkflowBuildStatus(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetBuildStatus(),
					req.GetGeneration(),
					req.GetResolvedImageRef(),
					req.GetResolvedImageDigest(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			err := s.UpdateWorkflowBuildStatus(t.Context(), tt.req)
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
		})
	}
}

func TestGetWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	type want struct {
		*workflowsmodel.GetWorkflowResponse
	}

	var (
		createdAt    = time.Now()
		updatedAt    = time.Now()
		terminatedAt = sql.NullTime{
			Time:  time.Now(),
			Valid: true,
		}
	)

	tests := []struct {
		name  string
		req   *workflowspb.GetWorkflowRequest
		mock  func(req *workflowspb.GetWorkflowRequest)
		want  want
		isErr bool
	}{
		{
			name: "success: repository result",
			req: &workflowspb.GetWorkflowRequest{
				Id:     "workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.GetWorkflowRequest) {
				repo.EXPECT().GetWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        createdAt,
					UpdatedAt:                        updatedAt,
					TerminatedAt:                     terminatedAt,
					LogRetention:                     true,
				}, nil)
			},
			want: want{
				&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "workflow1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        createdAt,
					UpdatedAt:                        updatedAt,
					TerminatedAt:                     terminatedAt,
					LogRetention:                     true,
				},
			},
			isErr: false,
		},
		{
			name: "error: missing required fields in request",
			req: &workflowspb.GetWorkflowRequest{
				Id:     "",
				UserId: "",
			},
			mock:  func(_ *workflowspb.GetWorkflowRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: invalid user",
			req: &workflowspb.GetWorkflowRequest{
				Id:     "workflow_id",
				UserId: "invalid_user_id",
			},
			mock: func(req *workflowspb.GetWorkflowRequest) {
				repo.EXPECT().GetWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.NotFound, "invalid user"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.GetWorkflowRequest{
				Id:     "invalid_workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.GetWorkflowRequest) {
				repo.EXPECT().GetWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(nil, status.Error(codes.NotFound, "workflow not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.GetWorkflowRequest{
				Id:     "workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.GetWorkflowRequest) {
				repo.EXPECT().GetWorkflow(
					gomock.Any(),
					req.GetId(),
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
			workflow, err := s.GetWorkflow(t.Context(), tt.req)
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

			assert.Equal(t, workflow, tt.want.GetWorkflowResponse)
		})
	}
}

func TestGetWorkflowByID(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	type want struct {
		*workflowsmodel.GetWorkflowByIDResponse
	}

	var (
		createdAt    = time.Now()
		updatedAt    = time.Now()
		terminatedAt = sql.NullTime{
			Time:  time.Now(),
			Valid: true,
		}
	)

	tests := []struct {
		name  string
		req   *workflowspb.GetWorkflowByIDRequest
		mock  func(req *workflowspb.GetWorkflowByIDRequest)
		want  want
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.GetWorkflowByIDRequest{
				Id: "workflow_id",
			},
			mock: func(req *workflowspb.GetWorkflowByIDRequest) {
				repo.EXPECT().GetWorkflowByID(
					gomock.Any(),
					req.GetId(),
				).Return(&workflowsmodel.GetWorkflowByIDResponse{
					ID:                               "workflow_id",
					UserID:                           "user1",
					Name:                             "workflow1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        createdAt,
					UpdatedAt:                        updatedAt,
					TerminatedAt:                     terminatedAt,
					LogRetention:                     true,
				}, nil)
			},
			want: want{
				&workflowsmodel.GetWorkflowByIDResponse{
					ID:                               "workflow_id",
					UserID:                           "user1",
					Name:                             "workflow1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					WorkflowBuildStatus:              "COMPLETED",
					Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					ConsecutiveJobFailuresCount:      0,
					MaxConsecutiveJobFailuresAllowed: 5,
					CreatedAt:                        createdAt,
					UpdatedAt:                        updatedAt,
					TerminatedAt:                     terminatedAt,
					LogRetention:                     true,
				},
			},
			isErr: false,
		},
		{
			name: "error: missing workflow ID",
			req: &workflowspb.GetWorkflowByIDRequest{
				Id: "",
			},
			mock:  func(_ *workflowspb.GetWorkflowByIDRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.GetWorkflowByIDRequest{
				Id: "invalid_workflow_id",
			},
			mock: func(req *workflowspb.GetWorkflowByIDRequest) {
				repo.EXPECT().GetWorkflowByID(
					gomock.Any(),
					req.GetId(),
				).Return(nil, status.Error(codes.NotFound, "workflow not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.GetWorkflowByIDRequest{
				Id: "workflow_id",
			},
			mock: func(req *workflowspb.GetWorkflowByIDRequest) {
				repo.EXPECT().GetWorkflowByID(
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
			workflow, err := s.GetWorkflowByID(t.Context(), tt.req)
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

			assert.Equal(t, tt.want.GetWorkflowByIDResponse, workflow)
		})
	}
}

func TestIncrementWorkflowConsecutiveJobFailuresCount(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	type want struct {
		thresholdReached bool
	}

	tests := []struct {
		name  string
		req   *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest
		mock  func(req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest)
		want  want
		isErr bool
	}{
		{
			name: "success: threshold not reached",
			req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
				Id:         "workflow_id",
				UserId:     "user_id",
				JobId:      "job_id",
				Generation: 1,
			},
			mock: func(req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
					req.GetGeneration(),
				).Return(false, nil)
			},
			want: want{
				thresholdReached: false,
			},
			isErr: false,
		},
		{
			name: "success: threshold reached",
			req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
				Id:         "workflow_id",
				UserId:     "user_id",
				JobId:      "job_id",
				Generation: 1,
			},
			mock: func(req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
					req.GetGeneration(),
				).Return(true, nil)
			},
			want: want{
				thresholdReached: true,
			},
			isErr: false,
		},
		{
			name: "error: missing workflow ID",
			req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
				Id:         "",
				UserId:     "user_id",
				JobId:      "job_id",
				Generation: 1,
			},
			mock:  func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: missing generation",
			req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
				Id:     "workflow_id",
				UserId: "user_id",
				JobId:  "job_id",
			},
			mock:  func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
				Id:         "invalid_workflow_id",
				UserId:     "user_id",
				JobId:      "job_id",
				Generation: 1,
			},
			mock: func(req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
					req.GetGeneration(),
				).Return(false, status.Error(codes.NotFound, "workflow not found"))
			},
			want: want{
				thresholdReached: false,
			},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
				Id:         "workflow_id",
				UserId:     "user_id",
				JobId:      "job_id",
				Generation: 1,
			},
			mock: func(req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
					req.GetGeneration(),
				).Return(false, status.Error(codes.Internal, "internal server error"))
			},
			want: want{
				thresholdReached: false,
			},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			thresholdReached, err := s.IncrementWorkflowConsecutiveJobFailuresCount(t.Context(), tt.req)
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

			assert.Equal(t, thresholdReached, tt.want.thresholdReached)
		})
	}
}

func TestResetWorkflowConsecutiveJobFailuresCount(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	tests := []struct {
		name  string
		req   *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest
		mock  func(req *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest)
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
				Id:     "workflow_id",
				UserId: "user_id",
				JobId:  "job_id",
			},
			mock: func(req *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().ResetWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
				).Return(nil)
			},
			isErr: false,
		},
		{
			name: "error: missing workflow ID",
			req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
				Id:     "",
				UserId: "user_id",
				JobId:  "job_id",
			},
			mock:  func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
				Id:     "invalid_workflow_id",
				UserId: "user_id",
				JobId:  "job_id",
			},
			mock: func(req *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().ResetWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
				).Return(status.Error(codes.NotFound, "workflow not found"))
			},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
				Id:     "workflow_id",
				UserId: "user_id",
				JobId:  "job_id",
			},
			mock: func(req *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				repo.EXPECT().ResetWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
					req.GetJobId(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			err := s.ResetWorkflowConsecutiveJobFailuresCount(t.Context(), tt.req)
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
		})
	}
}

func TestTerminateWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	tests := []struct {
		name  string
		req   *workflowspb.TerminateWorkflowRequest
		mock  func(req *workflowspb.TerminateWorkflowRequest)
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.TerminateWorkflowRequest{
				Id:     "workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.TerminateWorkflowRequest) {
				repo.EXPECT().TerminateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(nil)
			},
			isErr: false,
		},
		{
			name: "error: missing workflow ID",
			req: &workflowspb.TerminateWorkflowRequest{
				Id: "",
			},
			mock:  func(_ *workflowspb.TerminateWorkflowRequest) {},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.TerminateWorkflowRequest{
				Id:     "invalid_workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.TerminateWorkflowRequest) {
				repo.EXPECT().TerminateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(status.Error(codes.NotFound, "workflow not found"))
			},
			isErr: true,
		},
		{
			name: "error: workflow not owned by user",
			req: &workflowspb.TerminateWorkflowRequest{
				Id:     "workflow_id",
				UserId: "invalid_user_id",
			},
			mock: func(req *workflowspb.TerminateWorkflowRequest) {
				repo.EXPECT().TerminateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(status.Error(codes.NotFound, "workflow not found or not owned by user"))
			},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.TerminateWorkflowRequest{
				Id:     "workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.TerminateWorkflowRequest) {
				repo.EXPECT().TerminateWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			err := s.TerminateWorkflow(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}
		})
	}
}

func TestDeleteWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	tests := []struct {
		name  string
		req   *workflowspb.DeleteWorkflowRequest
		mock  func(req *workflowspb.DeleteWorkflowRequest)
		isErr bool
	}{
		{
			name: "success",
			req: &workflowspb.DeleteWorkflowRequest{
				Id:     "workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.DeleteWorkflowRequest) {
				repo.EXPECT().DeleteWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(nil)
			},
			isErr: false,
		},
		{
			name: "error: missing workflow ID",
			req: &workflowspb.DeleteWorkflowRequest{
				Id:     "",
				UserId: "user_id",
			},
			mock:  func(_ *workflowspb.DeleteWorkflowRequest) {},
			isErr: true,
		},
		{
			name: "error: workflow not found",
			req: &workflowspb.DeleteWorkflowRequest{
				Id:     "invalid_workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.DeleteWorkflowRequest) {
				repo.EXPECT().DeleteWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(status.Error(codes.NotFound, "workflow not found"))
			},
			isErr: true,
		},
		{
			name: "error: workflow not owned by user",
			req: &workflowspb.DeleteWorkflowRequest{
				Id:     "workflow_id",
				UserId: "invalid_user_id",
			},
			mock: func(req *workflowspb.DeleteWorkflowRequest) {
				repo.EXPECT().DeleteWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(status.Error(codes.NotFound, "workflow not found or not owned by user"))
			},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.DeleteWorkflowRequest{
				Id:     "workflow_id",
				UserId: "user_id",
			},
			mock: func(req *workflowspb.DeleteWorkflowRequest) {
				repo.EXPECT().DeleteWorkflow(
					gomock.Any(),
					req.GetId(),
					req.GetUserId(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.req)
		t.Run(tt.name, func(t *testing.T) {
			err := s.DeleteWorkflow(t.Context(), tt.req)
			if tt.isErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}
		})
	}
}

func TestListWorkflows(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	type want struct {
		*workflowsmodel.ListWorkflowsResponse
	}

	var (
		createdAt    = time.Now()
		updatedAt    = time.Now()
		terminatedAt = sql.NullTime{
			Time:  time.Now(),
			Valid: true,
		}
	)

	tests := []struct {
		name  string
		req   *workflowspb.ListWorkflowsRequest
		mock  func(req *workflowspb.ListWorkflowsRequest)
		want  want
		isErr bool
	}{
		{
			name: "success: repository result",
			req: &workflowspb.ListWorkflowsRequest{
				UserId: "user1",
				Cursor: "",
			},
			mock: func(req *workflowspb.ListWorkflowsRequest) {
				repo.EXPECT().ListWorkflows(
					gomock.Any(),
					req.GetUserId(),
					req.GetCursor(),
					gomock.Any(),
				).Return(&workflowsmodel.ListWorkflowsResponse{
					Workflows: []*workflowsmodel.WorkflowByUserIDResponse{
						{
							ID:                               "workflow_id",
							Name:                             "workflow1",
							Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
							Kind:                             "HEARTBEAT",
							WorkflowBuildStatus:              "COMPLETED",
							Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
							ConsecutiveJobFailuresCount:      0,
							MaxConsecutiveJobFailuresAllowed: 5,
							CreatedAt:                        createdAt,
							UpdatedAt:                        updatedAt,
							TerminatedAt:                     terminatedAt,
							LogRetention:                     true,
						},
					},
					Cursor: "",
				}, nil)
			},
			want: want{
				&workflowsmodel.ListWorkflowsResponse{
					Workflows: []*workflowsmodel.WorkflowByUserIDResponse{
						{
							ID:                               "workflow_id",
							Name:                             "workflow1",
							Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
							Kind:                             "HEARTBEAT",
							WorkflowBuildStatus:              "COMPLETED",
							Schedule:                         workflowsmodel.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
							ConsecutiveJobFailuresCount:      0,
							MaxConsecutiveJobFailuresAllowed: 5,
							CreatedAt:                        createdAt,
							UpdatedAt:                        updatedAt,
							TerminatedAt:                     terminatedAt,
							LogRetention:                     true,
						},
					},
					Cursor: "",
				},
			},
			isErr: false,
		},
		{
			name: "error: missing user ID",
			req: &workflowspb.ListWorkflowsRequest{
				UserId: "",
				Cursor: "",
			},
			mock:  func(_ *workflowspb.ListWorkflowsRequest) {},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: user not found",
			req: &workflowspb.ListWorkflowsRequest{
				UserId: "invalid_user_id",
				Cursor: "",
			},
			mock: func(req *workflowspb.ListWorkflowsRequest) {
				repo.EXPECT().ListWorkflows(
					gomock.Any(),
					req.GetUserId(),
					req.GetCursor(),
					gomock.Any(),
				).Return(nil, status.Error(codes.NotFound, "user not found"))
			},
			want:  want{},
			isErr: true,
		},
		{
			name: "error: internal server error",
			req: &workflowspb.ListWorkflowsRequest{
				UserId: "user1",
				Cursor: "",
			},
			mock: func(req *workflowspb.ListWorkflowsRequest) {
				repo.EXPECT().ListWorkflows(
					gomock.Any(),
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
			workflows, err := s.ListWorkflows(t.Context(), tt.req)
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

			assert.Equal(t, len(workflows.Workflows), len(tt.want.ListWorkflowsResponse.Workflows))
			assert.Equal(t, workflows.Workflows, tt.want.ListWorkflowsResponse.Workflows)
			assert.Equal(t, workflows.Cursor, tt.want.ListWorkflowsResponse.Cursor)
		})
	}
}

func TestGetWorkflowMetadata(t *testing.T) {
	ctrl := gomock.NewController(t)

	repo := workflowsmock.NewMockRepository(ctrl)

	s := workflows.New(validator.New(), repo)

	want := &workflowsmodel.GetWorkflowMetadataResponse{
		ID:           "workflow_id",
		UserID:       "user1",
		Name:         "workflow1",
		Kind:         "CONTAINER",
		TerminatedAt: sql.NullTime{Time: time.Now(), Valid: true},
		LogRetention: true,
		Generation:   3,
	}
	repo.EXPECT().GetWorkflowMetadata(gomock.Any(), "workflow_id", gomock.Any()).Return(want, nil)

	got, err := s.GetWorkflowMetadata(t.Context(), &workflowspb.GetWorkflowMetadataRequest{Id: "workflow_id"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	assert.Equal(t, want, got)

	if _, err := s.GetWorkflowMetadata(t.Context(), &workflowspb.GetWorkflowMetadataRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing workflow ID code = %v, want InvalidArgument (err: %v)", status.Code(err), err)
	}
}

func TestSetWorkflowScheduleQuiesced(t *testing.T) {
	ctrl := gomock.NewController(t)
	repo := workflowsmock.NewMockRepository(ctrl)
	s := workflows.New(validator.New(), repo)
	repo.EXPECT().SetWorkflowScheduleQuiesced(gomock.Any(), "w1", "u1", int64(3), "key:automatic-job").Return(true, nil)
	applied, err := s.SetWorkflowScheduleQuiesced(t.Context(), &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id: "w1", UserId: "u1", Generation: 3, SchedulingIdempotencyKey: "key:automatic-job",
	})
	if err != nil || !applied {
		t.Fatalf("SetWorkflowScheduleQuiesced applied=%v err=%v, want true/nil", applied, err)
	}
	if _, err := s.SetWorkflowScheduleQuiesced(t.Context(), &workflowspb.SetWorkflowScheduleQuiescedRequest{
		Id: "w1", UserId: "u1", Generation: 0,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid generation code = %s, want InvalidArgument", status.Code(err))
	}
}
