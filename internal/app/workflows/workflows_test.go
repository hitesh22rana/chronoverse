package workflows_test

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/hitesh22rana/chronoverse/internal/app/workflows"
	workflowsmock "github.com/hitesh22rana/chronoverse/internal/app/workflows/mock"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	authmock "github.com/hitesh22rana/chronoverse/internal/pkg/auth/mock"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

func boolPtr(b bool) *bool { return new(b) }

func initClient(server *grpc.Server) (client workflowspb.WorkflowsServiceClient, _close func()) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	buffer := 1024 * 1024
	lis := bufconn.Listen(buffer)

	go func() {
		if err := server.Serve(lis); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to serve gRPC server: %v\n", err)
		}
	}()

	//nolint:staticcheck,nolintlint // SA1019: This is required for testing.
	conn, err := grpc.DialContext(
		ctx,
		"bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to connect to gRPC server: %v\n", err)
		return nil, nil
	}

	_close = func() {
		err := lis.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to close listener: %v\n", err)
		}

		server.Stop()
	}

	return workflowspb.NewWorkflowsServiceClient(conn), _close
}

func TestCreateWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	principal := auth.WithRole(t.Context(), auth.RoleUser.String())
	principal = auth.WithAudience(principal, auth.ServiceNameWorkflows)
	principal = auth.WithSubject(principal, "00000000-0000-4000-8000-000000000321")

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.CreateWorkflowRequest
	}

	tests := []struct {
		name            string
		args            args
		mock            func(*workflowspb.CreateWorkflowRequest)
		res             *workflowspb.CreateWorkflowResponse
		isErr           bool
		wantOwnerDenial bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.CreateWorkflowRequest{
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
					LogRetention:                     boolPtr(true),
				},
			},
			mock: func(_ *workflowspb.CreateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(
					gomock.Any(),
					gomock.Eq(auth.ServiceNameWorkflows),
				).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().CreateWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(&workflowsmodel.GetWorkflowResponse{ID: "workflow_id", ConfigRevision: 1}, nil)
			},
			res: &workflowspb.CreateWorkflowResponse{
				Id:             "workflow_id",
				ConfigRevision: 1,
			},
			isErr: false,
		},
		{
			name: "error: request owner differs from token subject",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(t.Context(), "token")
				},
				req: &workflowspb.CreateWorkflowRequest{UserId: "00000000-0000-4000-8000-000000000322"},
			},
			mock: func(_ *workflowspb.CreateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), auth.ServiceNameWorkflows).Return(principal, &jwt.Token{}, nil)
			},
			isErr:           true,
			wantOwnerDenial: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.CreateWorkflowRequest{
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
					LogRetention:                     boolPtr(true),
				},
			},
			mock: func(_ *workflowspb.CreateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.CreateWorkflowRequest{
					UserId:       "",
					Name:         "",
					Payload:      "",
					Kind:         "",
					Schedule:     &workflowspb.Schedule{CronExpression: "", Timezone: "UTC"},
					LogRetention: boolPtr(false),
				},
			},
			mock: func(_ *workflowspb.CreateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.CreateWorkflowRequest{
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
					LogRetention:                     boolPtr(true),
				},
			},
			mock:  func(_ *workflowspb.CreateWorkflowRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.CreateWorkflowRequest{
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Kind:                             "HEARTBEAT",
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
					LogRetention:                     boolPtr(true),
				},
			},
			mock: func(_ *workflowspb.CreateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().CreateWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.CreateWorkflow(tt.args.getCtx(), tt.args.req)
			if tt.wantOwnerDenial && status.Code(err) != codes.PermissionDenied {
				t.Errorf("authorization result = %v, want PermissionDenied", err)
			}
			if (err != nil) != tt.isErr {
				t.Errorf("CreateWorkflow() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("CreateWorkflow() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestUpdateWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	principal := auth.WithRole(t.Context(), auth.RoleUser.String())
	principal = auth.WithAudience(principal, auth.ServiceNameWorkflows)
	principal = auth.WithSubject(principal, "00000000-0000-4000-8000-000000000321")

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.UpdateWorkflowRequest
	}

	tests := []struct {
		name            string
		args            args
		mock            func(*workflowspb.UpdateWorkflowRequest)
		res             *workflowspb.UpdateWorkflowResponse
		isErr           bool
		wantOwnerDenial bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowRequest{
					Id:                               "workflow_id",
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
					ExpectedConfigRevision:           3,
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().UpdateWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(int64(4), nil)
			},
			res:   &workflowspb.UpdateWorkflowResponse{ConfigRevision: 4},
			isErr: false,
		},
		{
			name: "error: request owner differs from token subject",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(t.Context(), "token")
				},
				req: &workflowspb.UpdateWorkflowRequest{UserId: "00000000-0000-4000-8000-000000000322"},
			},
			mock: func(_ *workflowspb.UpdateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), auth.ServiceNameWorkflows).Return(principal, &jwt.Token{}, nil)
			},
			isErr:           true,
			wantOwnerDenial: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.UpdateWorkflowRequest{
					Id:                               "workflow_id",
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowRequest{
					Id:       "",
					UserId:   "",
					Name:     "",
					Payload:  "",
					Schedule: &workflowspb.Schedule{CronExpression: "", Timezone: "UTC"},
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.UpdateWorkflowRequest{
					Id:                               "workflow_id",
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
				},
			},
			mock:  func(_ *workflowspb.UpdateWorkflowRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowRequest{
					Id:                               "workflow_id",
					UserId:                           "00000000-0000-4000-8000-000000000321",
					Name:                             "job1",
					Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					MaxConsecutiveJobFailuresAllowed: 5,
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().UpdateWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(int64(0), status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.UpdateWorkflow(tt.args.getCtx(), tt.args.req)
			if tt.wantOwnerDenial && status.Code(err) != codes.PermissionDenied {
				t.Errorf("authorization result = %v, want PermissionDenied", err)
			}
			if (err != nil) != tt.isErr {
				t.Errorf("UpdateWorkflow() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("UpdateWorkflow() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestUpdateWorkflowBuildStatus(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.UpdateWorkflowBuildStatusRequest
	}

	tests := []struct {
		name  string
		args  args
		mock  func(*workflowspb.UpdateWorkflowBuildStatusRequest)
		res   *workflowspb.UpdateWorkflowBuildStatusResponse
		isErr bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowBuildStatusRequest{
					Id:          "workflow_id",
					UserId:      "user1",
					BuildStatus: "COMPLETED",
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().UpdateWorkflowBuildStatus(
					gomock.Any(),
					gomock.Any(),
				).Return(nil)
			},
			res:   &workflowspb.UpdateWorkflowBuildStatusResponse{},
			isErr: false,
		},
		{
			name: "error: unauthorized access (invalid role)",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowBuildStatusRequest{
					Id:          "workflow_id",
					UserId:      "user1",
					BuildStatus: "COMPLETED",
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.UpdateWorkflowBuildStatusRequest{
					Id:          "workflow_id",
					UserId:      "user1",
					BuildStatus: "COMPLETED",
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowBuildStatusRequest{
					Id:          "",
					UserId:      "",
					BuildStatus: "",
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().UpdateWorkflowBuildStatus(
					gomock.Any(),
					gomock.Any(),
				).Return(status.Error(codes.InvalidArgument, "id and build_status are required"))
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.UpdateWorkflowBuildStatusRequest{
					Id:          "workflow_id",
					UserId:      "user1",
					BuildStatus: "COMPLETED",
				},
			},
			mock:  func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.UpdateWorkflowBuildStatusRequest{
					Id:          "workflow_id",
					UserId:      "user1",
					BuildStatus: "COMPLETED",
				},
			},
			mock: func(_ *workflowspb.UpdateWorkflowBuildStatusRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().UpdateWorkflowBuildStatus(
					gomock.Any(),
					gomock.Any(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.UpdateWorkflowBuildStatus(tt.args.getCtx(), tt.args.req)
			if (err != nil) != tt.isErr {
				t.Errorf("UpdateWorkflowBuildStatus() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("UpdateWorkflowBuildStatus() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestGetWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	principal := auth.WithRole(t.Context(), auth.RoleUser.String())
	principal = auth.WithAudience(principal, auth.ServiceNameWorkflows)
	principal = auth.WithSubject(principal, "00000000-0000-4000-8000-000000000321")

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.GetWorkflowRequest
	}

	tests := []struct {
		name  string
		args  args
		mock  func(*workflowspb.GetWorkflowRequest)
		res   *workflowspb.GetWorkflowResponse
		isErr bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().GetWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(&workflowsmodel.GetWorkflowResponse{
					ID:                               "workflow_id",
					Name:                             "job1",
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
					LogRetention: true,
				}, nil)
			},
			res: &workflowspb.GetWorkflowResponse{
				Id:                               "workflow_id",
				Name:                             "job1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				BuildStatus:                      "COMPLETED",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				ConsecutiveJobFailuresCount:      0,
				MaxConsecutiveJobFailuresAllowed: 5,
				CreatedAt:                        time.Now().Format(time.RFC3339Nano),
				UpdatedAt:                        time.Now().Format(time.RFC3339Nano),
				TerminatedAt:                     time.Now().Format(time.RFC3339Nano),
				LogRetention:                     true,
			},
			isErr: false,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.GetWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowRequest{
					Id:     "",
					UserId: "",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.GetWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock:  func(_ *workflowspb.GetWorkflowRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().GetWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.GetWorkflow(tt.args.getCtx(), tt.args.req)
			if (err != nil) != tt.isErr {
				t.Errorf("GetWorkflow() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("GetWorkflow() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestGetWorkflowByID(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.GetWorkflowByIDRequest
	}

	tests := []struct {
		name  string
		args  args
		mock  func(*workflowspb.GetWorkflowByIDRequest)
		res   *workflowspb.GetWorkflowByIDResponse
		isErr bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowByIDRequest{
					Id: "workflow_id",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowByIDRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().GetWorkflowByID(
					gomock.Any(),
					gomock.Any(),
				).Return(&workflowsmodel.GetWorkflowByIDResponse{
					ID:                               "workflow_id",
					UserID:                           "user1",
					Name:                             "job1",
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
					LogRetention: true,
				}, nil)
			},
			res: &workflowspb.GetWorkflowByIDResponse{
				Id:                               "workflow_id",
				UserId:                           "user1",
				Name:                             "job1",
				Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
				Kind:                             "HEARTBEAT",
				BuildStatus:                      "COMPLETED",
				Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				ConsecutiveJobFailuresCount:      0,
				MaxConsecutiveJobFailuresAllowed: 5,
				CreatedAt:                        time.Now().Format(time.RFC3339Nano),
				UpdatedAt:                        time.Now().Format(time.RFC3339Nano),
				TerminatedAt:                     time.Now().Format(time.RFC3339Nano),
				LogRetention:                     true,
			},
			isErr: false,
		},
		{
			name: "error: unauthorized access (invalid role)",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowByIDRequest{
					Id: "workflow_id",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowByIDRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.GetWorkflowByIDRequest{
					Id: "workflow_id",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowByIDRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowByIDRequest{
					Id: "",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowByIDRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().GetWorkflowByID(
					gomock.Any(),
					gomock.Any(),
				).Return(nil, status.Error(codes.InvalidArgument, "id is required"))
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.GetWorkflowByIDRequest{
					Id: "workflow_id",
				},
			},
			mock:  func(_ *workflowspb.GetWorkflowByIDRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.GetWorkflowByIDRequest{
					Id: "workflow_id",
				},
			},
			mock: func(_ *workflowspb.GetWorkflowByIDRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().GetWorkflowByID(
					gomock.Any(),
					gomock.Any(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.GetWorkflowByID(tt.args.getCtx(), tt.args.req)
			if (err != nil) != tt.isErr {
				t.Errorf("GetWorkflowByID() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("GetWorkflowByID() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestIncrementWorkflowConsecutiveJobFailuresCount(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest
	}

	tests := []struct {
		name  string
		args  args
		mock  func(*workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest)
		res   *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse
		isErr bool
	}{
		{
			name: "success: threshold not reached",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(false, nil)
			},
			res: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse{
				ThresholdReached: false,
			},
			isErr: false,
		},
		{
			name: "success: threshold reached",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(true, nil)
			},
			res: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse{
				ThresholdReached: true,
			},
			isErr: false,
		},
		{
			name: "error: unauthorized access (invalid role)",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(false, status.Error(codes.InvalidArgument, "id is required"))
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock:  func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().IncrementWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(false, status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.IncrementWorkflowConsecutiveJobFailuresCount(tt.args.getCtx(), tt.args.req)
			if (err != nil) != tt.isErr {
				t.Errorf("IncrementWorkflowConsecutiveJobFailuresCount() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("IncrementWorkflowConsecutiveJobFailuresCount() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestResetWorkflowConsecutiveJobFailuresCount(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest
	}

	tests := []struct {
		name  string
		args  args
		mock  func(*workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest)
		res   *workflowspb.ResetWorkflowConsecutiveJobFailuresCountResponse
		isErr bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().ResetWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(nil)
			},
			res:   &workflowspb.ResetWorkflowConsecutiveJobFailuresCountResponse{},
			isErr: false,
		},
		{
			name: "error: unauthorized access (invalid role)",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "workflow_id",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
					Id:     "",
					UserId: "user1",
				},
			},
			mock: func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().ResetWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(status.Error(codes.InvalidArgument, "id is required"))
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
					Id: "workflow_id",
				},
			},
			mock:  func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest{
					Id: "workflow_id",
				},
			},
			mock: func(_ *workflowspb.ResetWorkflowConsecutiveJobFailuresCountRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
				svc.EXPECT().ResetWorkflowConsecutiveJobFailuresCount(
					gomock.Any(),
					gomock.Any(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.ResetWorkflowConsecutiveJobFailuresCount(tt.args.getCtx(), tt.args.req)
			if (err != nil) != tt.isErr {
				t.Errorf("ResetWorkflowConsecutiveJobFailuresCount() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("ResetWorkflowConsecutiveJobFailuresCount() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestTerminateWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	principal := auth.WithRole(t.Context(), auth.RoleUser.String())
	principal = auth.WithAudience(principal, auth.ServiceNameWorkflows)
	principal = auth.WithSubject(principal, "00000000-0000-4000-8000-000000000321")

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.TerminateWorkflowRequest
	}

	tests := []struct {
		name            string
		args            args
		mock            func(*workflowspb.TerminateWorkflowRequest)
		res             *workflowspb.TerminateWorkflowResponse
		isErr           bool
		wantOwnerDenial bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.TerminateWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.TerminateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().TerminateWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(nil)
			},
			res:   &workflowspb.TerminateWorkflowResponse{},
			isErr: false,
		},
		{
			name: "error: request owner differs from token subject",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(t.Context(), "token")
				},
				req: &workflowspb.TerminateWorkflowRequest{UserId: "00000000-0000-4000-8000-000000000322"},
			},
			mock: func(_ *workflowspb.TerminateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), auth.ServiceNameWorkflows).Return(principal, &jwt.Token{}, nil)
			},
			isErr:           true,
			wantOwnerDenial: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.TerminateWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.TerminateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.TerminateWorkflowRequest{
					Id:     "",
					UserId: "",
				},
			},
			mock: func(_ *workflowspb.TerminateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.TerminateWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock:  func(_ *workflowspb.TerminateWorkflowRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.TerminateWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.TerminateWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().TerminateWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.TerminateWorkflow(tt.args.getCtx(), tt.args.req)
			if tt.wantOwnerDenial && status.Code(err) != codes.PermissionDenied {
				t.Errorf("authorization result = %v, want PermissionDenied", err)
			}
			if (err != nil) != tt.isErr {
				t.Errorf("TerminateWorkflow() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("TerminateWorkflow() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestDeleteWorkflow(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	principal := auth.WithRole(t.Context(), auth.RoleUser.String())
	principal = auth.WithAudience(principal, auth.ServiceNameWorkflows)
	principal = auth.WithSubject(principal, "00000000-0000-4000-8000-000000000321")

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.DeleteWorkflowRequest
	}

	tests := []struct {
		name            string
		args            args
		mock            func(*workflowspb.DeleteWorkflowRequest)
		res             *workflowspb.DeleteWorkflowResponse
		isErr           bool
		wantOwnerDenial bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.DeleteWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.DeleteWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().DeleteWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(nil)
			},
			res:   &workflowspb.DeleteWorkflowResponse{},
			isErr: false,
		},
		{
			name: "error: request owner differs from token subject",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(t.Context(), "token")
				},
				req: &workflowspb.DeleteWorkflowRequest{UserId: "00000000-0000-4000-8000-000000000322"},
			},
			mock: func(_ *workflowspb.DeleteWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), auth.ServiceNameWorkflows).Return(principal, &jwt.Token{}, nil)
			},
			isErr:           true,
			wantOwnerDenial: true,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.DeleteWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.DeleteWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.DeleteWorkflowRequest{
					Id:     "",
					UserId: "",
				},
			},
			mock: func(_ *workflowspb.DeleteWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.DeleteWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock:  func(_ *workflowspb.DeleteWorkflowRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.DeleteWorkflowRequest{
					Id:     "workflow_id",
					UserId: "00000000-0000-4000-8000-000000000321",
				},
			},
			mock: func(_ *workflowspb.DeleteWorkflowRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().DeleteWorkflow(
					gomock.Any(),
					gomock.Any(),
				).Return(status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			_, err := client.DeleteWorkflow(tt.args.getCtx(), tt.args.req)
			if tt.wantOwnerDenial && status.Code(err) != codes.PermissionDenied {
				t.Errorf("authorization result = %v, want PermissionDenied", err)
			}
			if (err != nil) != tt.isErr {
				t.Errorf("DeleteWorkflow() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("DeleteWorkflow() error = nil, want error")
				}
				return
			}
		})
	}
}

func TestListWorkflows(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	principal := auth.WithRole(t.Context(), auth.RoleUser.String())
	principal = auth.WithAudience(principal, auth.ServiceNameWorkflows)
	principal = auth.WithSubject(principal, "00000000-0000-4000-8000-000000000321")

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	type args struct {
		getCtx func() context.Context
		req    *workflowspb.ListWorkflowsRequest
	}

	tests := []struct {
		name  string
		args  args
		mock  func(*workflowspb.ListWorkflowsRequest)
		res   *workflowspb.ListWorkflowsResponse
		isErr bool
	}{
		{
			name: "success",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ListWorkflowsRequest{
					UserId: "00000000-0000-4000-8000-000000000321",
					Cursor: "",
				},
			},
			mock: func(_ *workflowspb.ListWorkflowsRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().ListWorkflows(
					gomock.Any(),
					gomock.Any(),
				).Return(&workflowsmodel.ListWorkflowsResponse{
					Workflows: []*workflowsmodel.WorkflowByUserIDResponse{
						{
							ID:                               "workflow_id",
							Name:                             "job1",
							Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
							Kind:                             "HEARTBEAT",
							WorkflowBuildStatus:              "COMPLETED",
							Schedule:                         workflowsmodel.Schedule{CronExpression: "0 9 * * MON-FRI", Timezone: "America/New_York"},
							ConsecutiveJobFailuresCount:      2,
							MaxConsecutiveJobFailuresAllowed: 5,
							CreatedAt:                        time.Date(2026, 12, 21, 1, 2, 3, 4, time.UTC),
							UpdatedAt:                        time.Date(2026, 12, 21, 2, 3, 4, 5, time.UTC),
							TerminatedAt: sql.NullTime{
								Time:  time.Date(2026, 12, 21, 3, 4, 5, 6, time.UTC),
								Valid: true,
							},
							LogRetention:        true,
							Generation:          4,
							ResolvedImageRef:    sql.NullString{String: "registry.example.com/job1:latest", Valid: true},
							ResolvedImageDigest: sql.NullString{String: "sha256:0123456789abcdef", Valid: true},
							ConfigRevision:      7,
							ScheduleQuiescedAt: sql.NullTime{
								Time:  time.Date(2026, 12, 21, 4, 5, 6, 7, time.UTC),
								Valid: true,
							},
						},
					},
					Cursor: "next-page",
				}, nil)
			},
			res: &workflowspb.ListWorkflowsResponse{
				Workflows: []*workflowspb.WorkflowsByUserIDResponse{
					{
						Id:                               "workflow_id",
						Name:                             "job1",
						Payload:                          `{"headers": {"Content-Type": "application/json"}, "endpoint": "https://dummyjson.com/test"}`,
						Kind:                             "HEARTBEAT",
						BuildStatus:                      "COMPLETED",
						Schedule:                         &workflowspb.Schedule{CronExpression: "0 9 * * MON-FRI", Timezone: "America/New_York"},
						ConsecutiveJobFailuresCount:      2,
						MaxConsecutiveJobFailuresAllowed: 5,
						CreatedAt:                        "2026-12-21T01:02:03.000000004Z",
						UpdatedAt:                        "2026-12-21T02:03:04.000000005Z",
						TerminatedAt:                     "2026-12-21T03:04:05.000000006Z",
						LogRetention:                     true,
						ResolvedImageRef:                 "registry.example.com/job1:latest",
						ResolvedImageDigest:              "sha256:0123456789abcdef",
						ConfigRevision:                   7,
						ScheduleQuiescedAt:               "2026-12-21T04:05:06.000000007Z",
					},
				},
				Cursor: "next-page",
			},
			isErr: false,
		},
		{
			name: "error: invalid token",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"invalid-token",
					)
				},
				req: &workflowspb.ListWorkflowsRequest{
					UserId: "00000000-0000-4000-8000-000000000321",
					Cursor: "",
				},
			},
			mock: func(_ *workflowspb.ListWorkflowsRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, status.Error(codes.Unauthenticated, "invalid token")) //nolint:lll // mock setup line length
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required fields in request",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ListWorkflowsRequest{
					UserId: "",
					Cursor: "",
				},
			},
			mock: func(_ *workflowspb.ListWorkflowsRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
			},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: missing required headers in metadata",
			args: args{
				getCtx: func() context.Context {
					return metadata.AppendToOutgoingContext(
						t.Context(),
					)
				},
				req: &workflowspb.ListWorkflowsRequest{
					UserId: "00000000-0000-4000-8000-000000000321",
					Cursor: "",
				},
			},
			mock:  func(_ *workflowspb.ListWorkflowsRequest) {},
			res:   nil,
			isErr: true,
		},
		{
			name: "error: internal server error",
			args: args{
				getCtx: func() context.Context {
					return auth.WithAuthorizationTokenInMetadata(
						t.Context(),
						"token",
					)
				},
				req: &workflowspb.ListWorkflowsRequest{
					UserId: "00000000-0000-4000-8000-000000000321",
					Cursor: "",
				},
			},
			mock: func(_ *workflowspb.ListWorkflowsRequest) {
				_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(principal, &jwt.Token{}, nil)
				svc.EXPECT().ListWorkflows(
					gomock.Any(),
					gomock.Any(),
				).Return(nil, status.Error(codes.Internal, "internal server error"))
			},
			res:   nil,
			isErr: true,
		},
	}

	defer ctrl.Finish()

	for _, tt := range tests {
		tt.mock(tt.args.req)
		t.Run(tt.name, func(t *testing.T) {
			got, err := client.ListWorkflows(tt.args.getCtx(), tt.args.req)
			if (err != nil) != tt.isErr {
				t.Errorf("ListWorkflows() error = %v, wantErr %v", err, tt.isErr)
				return
			}

			if tt.isErr {
				if err == nil {
					t.Error("ListWorkflows() error = nil, want error")
				}
				return
			}
			if !proto.Equal(got, tt.res) {
				t.Errorf("ListWorkflows() = %v, want %v", got, tt.res)
			}
		})
	}
}

func TestGetWorkflowMetadata(t *testing.T) {
	ctrl := gomock.NewController(t)

	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)

	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	terminatedAt := time.Date(2026, 12, 21, 3, 4, 5, 6, time.UTC)
	quiescedAt := time.Date(2026, 12, 21, 4, 5, 6, 7, time.UTC)
	_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
	svc.EXPECT().GetWorkflowMetadata(
		gomock.Any(),
		gomock.Any(),
	).Return(&workflowsmodel.GetWorkflowMetadataResponse{
		ID:                               "workflow_id",
		UserID:                           "user1",
		Name:                             "job1",
		Kind:                             "CONTAINER",
		TerminatedAt:                     sql.NullTime{Time: terminatedAt, Valid: true},
		LogRetention:                     true,
		Generation:                       3,
		WorkflowBuildStatus:              "COMPLETED",
		Schedule:                         workflowsmodel.Schedule{CronExpression: "0 9 * * MON-FRI", Timezone: "America/New_York"},
		MaxConsecutiveJobFailuresAllowed: 5,
		ConfigRevision:                   7,
		ScheduleQuiescedAt:               sql.NullTime{Time: quiescedAt, Valid: true},
	}, nil)

	res, err := client.GetWorkflowMetadata(
		auth.WithAuthorizationTokenInMetadata(t.Context(), "token"),
		&workflowspb.GetWorkflowMetadataRequest{Id: "workflow_id"},
	)
	if err != nil {
		t.Fatalf("GetWorkflowMetadata() error = %v", err)
	}
	want := &workflowspb.GetWorkflowMetadataResponse{
		Id:                               "workflow_id",
		UserId:                           "user1",
		Name:                             "job1",
		Kind:                             "CONTAINER",
		TerminatedAt:                     "2026-12-21T03:04:05.000000006Z",
		LogRetention:                     true,
		Generation:                       3,
		BuildStatus:                      "COMPLETED",
		Schedule:                         &workflowspb.Schedule{CronExpression: "0 9 * * MON-FRI", Timezone: "America/New_York"},
		MaxConsecutiveJobFailuresAllowed: 5,
		ConfigRevision:                   7,
		ScheduleQuiescedAt:               "2026-12-21T04:05:06.000000007Z",
	}
	if !proto.Equal(res, want) {
		t.Fatalf("GetWorkflowMetadata() = %v, want %v", res, want)
	}

	_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"), &jwt.Token{}, nil)
	svc.EXPECT().GetWorkflowMetadata(
		gomock.Any(),
		gomock.Any(),
	).Return(nil, status.Error(codes.Internal, "metadata unavailable"))

	if _, err := client.GetWorkflowMetadata(
		auth.WithAuthorizationTokenInMetadata(t.Context(), "token"),
		&workflowspb.GetWorkflowMetadataRequest{Id: "workflow_id"},
	); status.Code(err) != codes.Internal {
		t.Fatalf("GetWorkflowMetadata() service error code = %v, want Internal (err: %v)", status.Code(err), err)
	}

	// The RPC is internal-only: a non-admin principal is refused before the
	// service (and therefore the payload-free repository read) is reached.
	_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleUser)), "users-service"), &jwt.Token{}, nil)
	if _, err := client.GetWorkflowMetadata(
		auth.WithAuthorizationTokenInMetadata(t.Context(), "token"),
		&workflowspb.GetWorkflowMetadataRequest{Id: "workflow_id"},
	); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("GetWorkflowMetadata() non-admin code = %v, want PermissionDenied (err: %v)", status.Code(err), err)
	}
}

func TestSetWorkflowScheduleQuiesced(t *testing.T) {
	ctrl := gomock.NewController(t)
	svc := workflowsmock.NewMockService(ctrl)
	_auth := authmock.NewMockIAuth(ctrl)
	client, _close := initClient(workflows.New(t.Context(), &workflows.Config{
		Deadline: 500 * time.Millisecond,
	}, _auth, svc))
	defer _close()

	for _, tc := range []struct {
		name   string
		svcErr error
		isErr  bool
	}{
		{name: "success"},
		{name: "service error", svcErr: status.Error(codes.Unavailable, "down"), isErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_auth.EXPECT().ValidateToken(gomock.Any(), gomock.Any()).Return(
				auth.WithAudience(auth.WithRole(context.Background(), string(auth.RoleAdmin)), "users-service"),
				&jwt.Token{}, nil,
			)
			svc.EXPECT().SetWorkflowScheduleQuiesced(gomock.Any(), gomock.Any()).Return(!tc.isErr, tc.svcErr)
			ctx := auth.WithAuthorizationTokenInMetadata(t.Context(), "token")
			res, err := client.SetWorkflowScheduleQuiesced(ctx, &workflowspb.SetWorkflowScheduleQuiescedRequest{
				Id: "workflow_id", UserId: "user1", Generation: 3,
			})
			if err == nil && res.GetApplied() != !tc.isErr {
				t.Fatalf("applied = %v, want %v", res.GetApplied(), !tc.isErr)
			}
			if (err != nil) != tc.isErr {
				t.Fatalf("SetWorkflowScheduleQuiesced error = %v, want isErr=%v", err, tc.isErr)
			}
		})
	}
}
