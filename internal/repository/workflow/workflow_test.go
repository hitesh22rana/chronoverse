//nolint:testpackage // Tests unexported workflow helpers without widening production API.
package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

func TestIsStaleWorkflowEvent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		current       int64
		event         int64
		expectedStale bool
	}{
		{
			name:          "current generation",
			current:       3,
			event:         3,
			expectedStale: false,
		},
		{
			name:          "stale generation",
			current:       3,
			event:         2,
			expectedStale: true,
		},
		{
			name:          "future generation",
			current:       3,
			event:         4,
			expectedStale: true,
		},
		{
			name:          "missing generation",
			current:       3,
			event:         0,
			expectedStale: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow := &workflowspb.GetWorkflowByIDResponse{
				Schedule:   &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
				Generation: tt.current,
			}
			event := workflowsmodel.WorkflowEvent{
				Generation: tt.event,
			}

			if got := isStaleWorkflowEvent(workflow, &event); got != tt.expectedStale {
				t.Fatalf("isStaleWorkflowEvent() = %v, want %v", got, tt.expectedStale)
			}
		})
	}
}

func TestDeleteWorkflowLogsClickHouseQueryUsesClickHousePlaceholders(t *testing.T) {
	t.Parallel()

	query := deleteWorkflowLogsClickHouseQuery()
	if strings.Contains(query, "$1") || strings.Contains(query, "$2") {
		t.Fatalf("deleteWorkflowLogsClickHouseQuery() uses PostgreSQL placeholders: %s", query)
	}
	if got := strings.Count(query, "?"); got != 2 {
		t.Fatalf("deleteWorkflowLogsClickHouseQuery() placeholder count = %d, want 2: %s", got, query)
	}
	if !strings.Contains(query, "mutations_sync = 2") {
		t.Fatalf("deleteWorkflowLogsClickHouseQuery() must wait for mutation completion: %s", query)
	}
}

func TestBuildWorkflowTransientBuildErrorsDoNotFailWorkflow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		code codes.Code
	}{
		{
			name: "image lock wait timeout",
			code: codes.ResourceExhausted,
		},
		{
			name: "redis acquire error",
			code: codes.Internal,
		},
		{
			name: "lock service unavailable",
			code: codes.Unavailable,
		},
		{
			name: "workflow context deadline",
			code: codes.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			statusUpdates := &orderedEvents{}
			notifications := &orderedEvents{}
			buildErr := status.Error(tt.code, "transient build error")
			repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
				workflow: &workflowspb.GetWorkflowByIDResponse{
					Schedule:    &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					Id:          "workflow-1",
					UserId:      "user-1",
					Name:        "workflow",
					Kind:        workflowsmodel.KindContainer.ToString(),
					BuildStatus: workflowsmodel.WorkflowBuildStatusQueued.ToString(),
					Payload:     `{"image":"alpine:3.22","cmd":["echo","hello"]}`,
					Generation:  1,
				},
				buildErr:      buildErr,
				statusUpdates: statusUpdates,
				notifications: notifications,
			})

			err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
				ID:         "workflow-1",
				UserID:     "user-1",
				Action:     workflowsmodel.ActionBuild,
				Generation: 1,
			})
			if status.Code(err) != tt.code {
				t.Fatalf("buildWorkflow() code = %s, want %s: %v", status.Code(err), tt.code, err)
			}

			assertEvents(t, statusUpdates.items(), []string{workflowsmodel.WorkflowBuildStatusStarted.ToString()})
			if got := notifications.items(); containsEvent(got, "Workflow Build Failed") {
				t.Fatalf("failure notification sent for transient build error: %v", got)
			}
		})
	}
}

func TestBuildWorkflowStartedStatusRetriesBuild(t *testing.T) {
	t.Parallel()

	builds := &orderedEvents{}
	statusUpdates := &orderedEvents{}
	repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
		workflow: &workflowspb.GetWorkflowByIDResponse{
			Schedule:    &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:          "workflow-1",
			UserId:      "user-1",
			Name:        "workflow",
			Kind:        workflowsmodel.KindContainer.ToString(),
			BuildStatus: workflowsmodel.WorkflowBuildStatusStarted.ToString(),
			Payload:     `{"image":"alpine:3.22","cmd":["echo","hello"]}`,
			Generation:  1,
		},
		builds:        builds,
		statusUpdates: statusUpdates,
	})

	err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
		ID:         "workflow-1",
		UserID:     "user-1",
		Action:     workflowsmodel.ActionBuild,
		Generation: 1,
	})
	if err != nil {
		t.Fatalf("buildWorkflow() error = %v", err)
	}

	assertEvents(t, builds.items(), []string{"alpine:3.22"})
	assertEvents(t, statusUpdates.items(), []string{workflowsmodel.WorkflowBuildStatusCompleted.ToString()})
}

func TestBuildWorkflowNonTransientBuildErrorsFailWorkflow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		code codes.Code
	}{
		{
			name: "missing image",
			code: codes.NotFound,
		},
		{
			name: "docker inspect aborted",
			code: codes.Aborted,
		},
		{
			name: "invalid image name",
			code: codes.InvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			statusUpdates := &orderedEvents{}
			notifications := &orderedEvents{}
			buildErr := status.Error(tt.code, "non-transient build error")
			repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
				workflow: &workflowspb.GetWorkflowByIDResponse{
					Schedule:    &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					Id:          "workflow-1",
					UserId:      "user-1",
					Name:        "workflow",
					Kind:        workflowsmodel.KindContainer.ToString(),
					BuildStatus: workflowsmodel.WorkflowBuildStatusQueued.ToString(),
					Payload:     `{"image":"missing:latest","cmd":["echo","hello"]}`,
					Generation:  1,
				},
				buildErr:      buildErr,
				statusUpdates: statusUpdates,
				notifications: notifications,
			})

			err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
				ID:         "workflow-1",
				UserID:     "user-1",
				Action:     workflowsmodel.ActionBuild,
				Generation: 1,
			})
			if status.Code(err) != tt.code {
				t.Fatalf("buildWorkflow() code = %s, want %s: %v", status.Code(err), tt.code, err)
			}

			assertEvents(t, statusUpdates.items(), []string{
				workflowsmodel.WorkflowBuildStatusStarted.ToString(),
				workflowsmodel.WorkflowBuildStatusFailed.ToString(),
			})
			if !eventuallyContainsEvent(notifications, "Workflow Build Failed") {
				t.Fatalf("failure notification was not sent for non-transient build error: %v", notifications.items())
			}
		})
	}
}

func TestBuildWorkflowFullFetchErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		fetchErr    error
		wantCode    codes.Code
		wantUpdates []string
	}{
		{
			name:        "undecryptable payload fails build durably",
			fetchErr:    status.Error(codes.DataLoss, "failed to decrypt data at rest: failed to authenticate ciphertext"),
			wantCode:    codes.DataLoss,
			wantUpdates: []string{workflowsmodel.WorkflowBuildStatusFailed.ToString()},
		},
		{
			name:     "transient fetch failure retries without failing build",
			fetchErr: status.Error(codes.Unavailable, "workflows unavailable"),
			wantCode: codes.Unavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			statusUpdates := &orderedEvents{}
			notifications := &orderedEvents{}
			builds := &orderedEvents{}
			repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
				workflow: &workflowspb.GetWorkflowByIDResponse{
					Schedule:    &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					Id:          "workflow-1",
					UserId:      "user-1",
					Name:        "workflow",
					Kind:        workflowsmodel.KindContainer.ToString(),
					BuildStatus: workflowsmodel.WorkflowBuildStatusQueued.ToString(),
					Payload:     `{"image":"alpine:3.22","cmd":["echo","hello"]}`,
					Generation:  1,
				},
				getByIDErr:    tt.fetchErr,
				builds:        builds,
				statusUpdates: statusUpdates,
				notifications: notifications,
			})

			err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
				ID:         "workflow-1",
				UserID:     "user-1",
				Action:     workflowsmodel.ActionBuild,
				Generation: 1,
			})
			if status.Code(err) != tt.wantCode {
				t.Fatalf("buildWorkflow() code = %s, want %s: %v", status.Code(err), tt.wantCode, err)
			}
			if tt.wantUpdates != nil {
				assertEvents(t, statusUpdates.items(), tt.wantUpdates)
				if !eventuallyContainsEvent(notifications, "Workflow Build Failed") {
					t.Fatalf("failure notification was not sent for undecryptable payload: %v", notifications.items())
				}

				// The redelivery observes the durable FAILED status and
				// commits without retrying the undecryptable payload, so
				// the partition can progress past this record.
				err = repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
					ID:         "workflow-1",
					UserID:     "user-1",
					Action:     workflowsmodel.ActionBuild,
					Generation: 1,
				})
				if err != nil {
					t.Fatalf("buildWorkflow() redelivery error = %v, want nil", err)
				}
				assertEvents(t, statusUpdates.items(), tt.wantUpdates)
			} else if len(statusUpdates.items()) != 0 {
				t.Fatalf("statusUpdates = %v, want none for transient fetch failure", statusUpdates.items())
			}
			if len(builds.items()) != 0 {
				t.Fatalf("builds = %v, want none", builds.items())
			}
		})
	}
}

func TestBuildWorkflowRefreshGates(t *testing.T) {
	t.Parallel()

	queuedMetadata := func(generation int64) *workflowspb.GetWorkflowMetadataResponse {
		return &workflowspb.GetWorkflowMetadataResponse{
			Id:                               "workflow-1",
			UserId:                           "user-1",
			Name:                             "workflow",
			Kind:                             workflowsmodel.KindContainer.ToString(),
			Generation:                       generation,
			BuildStatus:                      workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 3,
		}
	}
	baseWorkflow := func() *workflowspb.GetWorkflowByIDResponse {
		return &workflowspb.GetWorkflowByIDResponse{
			Schedule:    &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:          "workflow-1",
			UserId:      "user-1",
			Name:        "workflow",
			Kind:        workflowsmodel.KindContainer.ToString(),
			BuildStatus: workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			Payload:     `{"image":"alpine:3.22","cmd":["echo","hello"]}`,
			Generation:  1,
		}
	}
	terminatedAt := "2026-12-15T00:00:00Z"

	tests := []struct {
		name              string
		queue             []*workflowspb.GetWorkflowMetadataResponse
		workflow          *workflowspb.GetWorkflowByIDResponse
		wantCode          codes.Code
		wantScheduleCalls int
	}{
		{
			name: "terminated at refresh",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				func() *workflowspb.GetWorkflowMetadataResponse {
					m := queuedMetadata(1)
					m.TerminatedAt = terminatedAt
					return m
				}(),
			},
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "stale at refresh",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				queuedMetadata(2),
			},
			wantCode: codes.OK,
		},
		{
			name: "completed at refresh reschedules without building",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				func() *workflowspb.GetWorkflowMetadataResponse {
					m := queuedMetadata(1)
					m.BuildStatus = workflowsmodel.WorkflowBuildStatusCompleted.ToString()
					return m
				}(),
			},
			wantCode:          codes.OK,
			wantScheduleCalls: 1,
		},
		{
			name: "completed at refresh with invalid stored schedule fails without scheduling",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				func() *workflowspb.GetWorkflowMetadataResponse {
					m := queuedMetadata(1)
					m.BuildStatus = workflowsmodel.WorkflowBuildStatusCompleted.ToString()
					m.Schedule.CronExpression = "not a cron expression"
					return m
				}(),
			},
			wantCode: codes.Internal,
		},
		{
			name: "failed status at refresh stops",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				func() *workflowspb.GetWorkflowMetadataResponse {
					m := queuedMetadata(1)
					m.BuildStatus = workflowsmodel.WorkflowBuildStatusFailed.ToString()
					return m
				}(),
			},
			wantCode: codes.OK,
		},
		{
			name: "terminated at full fetch",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				queuedMetadata(1),
			},
			workflow: func() *workflowspb.GetWorkflowByIDResponse {
				w := baseWorkflow()
				w.TerminatedAt = terminatedAt
				return w
			}(),
			wantCode: codes.FailedPrecondition,
		},
		{
			name: "stale at full fetch",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				queuedMetadata(1),
			},
			workflow: func() *workflowspb.GetWorkflowByIDResponse { w := baseWorkflow(); w.Generation = 2; return w }(),
			wantCode: codes.OK,
		},
		{
			name: "failed status at full fetch",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				queuedMetadata(1),
			},
			workflow: func() *workflowspb.GetWorkflowByIDResponse {
				w := baseWorkflow()
				w.BuildStatus = workflowsmodel.WorkflowBuildStatusFailed.ToString()
				return w
			}(),
			wantCode: codes.OK,
		},
		{
			name: "completed at full fetch reschedules without building",
			queue: []*workflowspb.GetWorkflowMetadataResponse{
				queuedMetadata(1),
				queuedMetadata(1),
			},
			workflow: func() *workflowspb.GetWorkflowByIDResponse {
				w := baseWorkflow()
				w.BuildStatus = workflowsmodel.WorkflowBuildStatusCompleted.ToString()
				return w
			}(),
			wantCode:          codes.OK,
			wantScheduleCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow := tt.workflow
			if workflow == nil {
				workflow = baseWorkflow()
			}
			statusUpdates := &orderedEvents{}
			builds := &orderedEvents{}
			scheduleCalls := &orderedEvents{}
			repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
				workflow:      workflow,
				metadataQueue: tt.queue,
				builds:        builds,
				statusUpdates: statusUpdates,
				scheduleCalls: scheduleCalls,
			})

			err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
				ID:         "workflow-1",
				UserID:     "user-1",
				Action:     workflowsmodel.ActionBuild,
				Generation: 1,
			})
			if status.Code(err) != tt.wantCode {
				t.Fatalf("buildWorkflow() code = %s, want %s: %v", status.Code(err), tt.wantCode, err)
			}
			if len(builds.items()) != 0 {
				t.Fatalf("builds = %v, want none at lifecycle gates", builds.items())
			}
			if len(statusUpdates.items()) != 0 {
				t.Fatalf("statusUpdates = %v, want none at lifecycle gates", statusUpdates.items())
			}
			if got := len(scheduleCalls.items()); got != tt.wantScheduleCalls {
				t.Fatalf("schedule calls = %d, want %d", got, tt.wantScheduleCalls)
			}
		})
	}
}

// TestHeartbeatBuildIgnoresPayloadFetchFailure proves the skipped-build
// path (complete, schedule, notify) runs on metadata alone: with the
// payload-bearing fetch failing DataLoss, the build still completes,
// schedules exactly once, and notifies.
func TestHeartbeatBuildIgnoresPayloadFetchFailure(t *testing.T) {
	t.Parallel()

	heartbeatMetadata := func() *workflowspb.GetWorkflowMetadataResponse {
		return &workflowspb.GetWorkflowMetadataResponse{
			Id:                               "workflow-1",
			UserId:                           "user-1",
			Name:                             "workflow",
			Kind:                             workflowsmodel.KindHeartbeat.ToString(),
			Generation:                       1,
			BuildStatus:                      workflowsmodel.WorkflowBuildStatusQueued.ToString(),
			Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 3,
		}
	}
	workflow := &workflowspb.GetWorkflowByIDResponse{
		Schedule:    &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
		Id:          "workflow-1",
		UserId:      "user-1",
		Name:        "workflow",
		Kind:        workflowsmodel.KindHeartbeat.ToString(),
		BuildStatus: workflowsmodel.WorkflowBuildStatusQueued.ToString(),
		Generation:  1,
	}
	statusUpdates := &orderedEvents{}
	notifications := &orderedEvents{}
	scheduleCalls := &orderedEvents{}
	repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
		workflow: workflow,
		// Pre-lock gate, in-lock refresh, post-completion scheduling lookup.
		metadataQueue: []*workflowspb.GetWorkflowMetadataResponse{heartbeatMetadata(), heartbeatMetadata(), heartbeatMetadata()},
		getByIDErr:    status.Error(codes.DataLoss, "failed to decrypt data at rest"),
		statusUpdates: statusUpdates,
		notifications: notifications,
		scheduleCalls: scheduleCalls,
	})

	err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
		ID:         "workflow-1",
		UserID:     "user-1",
		Action:     workflowsmodel.ActionBuild,
		Generation: 1,
	})
	if err != nil {
		t.Fatalf("buildWorkflow() = %v, want nil despite the payload fetch failure", err)
	}
	if !containsEvent(statusUpdates.items(), workflowsmodel.WorkflowBuildStatusCompleted.ToString()) {
		t.Fatalf("status updates = %v, want COMPLETED recorded", statusUpdates.items())
	}
	if got := len(scheduleCalls.items()); got != 1 {
		t.Fatalf("schedule calls = %d, want 1", got)
	}
	if !eventuallyContainsEvent(notifications, "Workflow Build Skipped") {
		t.Fatalf("notifications = %v, want Workflow Build Skipped", notifications.items())
	}
}

func TestPrefetchImageToNodesSkipsWarmedNode(t *testing.T) {
	t.Parallel()

	builds := &orderedEvents{}
	factories := &orderedEvents{}
	repo := &Repository{
		auth: testAuth{},
		svc: &Services{
			Jobs: &testJobsClient{
				listReadyRuntimeNodes: func(context.Context, *jobspb.ListReadyRuntimeNodesRequest) (*jobspb.ListReadyRuntimeNodesResponse, error) {
					return &jobspb.ListReadyRuntimeNodesResponse{
						Nodes: []*jobspb.GetReadyRuntimeNodeResponse{
							{RuntimeNodeId: "runtime-1", RuntimeEndpoint: "tcp://node-1:2376"},
							{RuntimeNodeId: "runtime-2", RuntimeEndpoint: "tcp://node-2:2376"},
							{RuntimeNodeId: "runtime-3", RuntimeEndpoint: "tcp://node-3:2376"},
						},
					}, nil
				},
			},
			CsvcForEndpoint: func(nodeID, _ string) (ContainerSvc, error) {
				factories.add(nodeID)
				return &testContainerSvc{builds: builds}, nil
			},
			ImagePrefetch: ImagePrefetchConfig{Enabled: true, MaxFanout: 2},
		},
	}

	repo.prefetchImageToNodes(t.Context(), "img:test", "runtime-1")

	for _, node := range []string{"runtime-2", "runtime-3"} {
		if !containsEvent(factories.items(), node) {
			t.Fatalf("prefetch missed node %s, factories = %v", node, factories.items())
		}
	}
	if containsEvent(factories.items(), "runtime-1") {
		t.Fatalf("prefetch hit warmed node, factories = %v", factories.items())
	}
	if got := builds.items(); len(got) != 2 {
		t.Fatalf("builds = %v, want 2 prefetch builds", got)
	}

	// MaxFanout caps the total warmed, not just concurrency: first node in list order wins.
	cappedBuilds := &orderedEvents{}
	cappedFactories := &orderedEvents{}
	capped := &Repository{
		auth: testAuth{},
		svc: &Services{
			Jobs: &testJobsClient{
				listReadyRuntimeNodes: func(context.Context, *jobspb.ListReadyRuntimeNodesRequest) (*jobspb.ListReadyRuntimeNodesResponse, error) {
					return &jobspb.ListReadyRuntimeNodesResponse{
						Nodes: []*jobspb.GetReadyRuntimeNodeResponse{
							{RuntimeNodeId: "runtime-1", RuntimeEndpoint: "tcp://node-1:2376"},
							{RuntimeNodeId: "runtime-2", RuntimeEndpoint: "tcp://node-2:2376"},
							{RuntimeNodeId: "runtime-3", RuntimeEndpoint: "tcp://node-3:2376"},
						},
					}, nil
				},
			},
			CsvcForEndpoint: func(nodeID, _ string) (ContainerSvc, error) {
				cappedFactories.add(nodeID)
				return &testContainerSvc{builds: cappedBuilds}, nil
			},
			ImagePrefetch: ImagePrefetchConfig{Enabled: true, MaxFanout: 1},
		},
	}

	capped.prefetchImageToNodes(t.Context(), "img:test", "runtime-1")

	assertEvents(t, cappedFactories.items(), []string{"runtime-2"})
	if got := cappedBuilds.items(); len(got) != 1 {
		t.Fatalf("capped builds = %v, want 1 prefetch build", got)
	}

	// Empty image pulls nothing.
	empty := &Repository{auth: testAuth{}, svc: &Services{Jobs: &testJobsClient{}}}
	empty.prefetchImageToNodes(t.Context(), "", "runtime-1")
}

func TestCancelJobsMarksAllJobsCanceledBeforeContainerCleanup(t *testing.T) {
	t.Parallel()

	events := &orderedEvents{}
	workflow := &workflowspb.GetWorkflowByIDResponse{
		Schedule: &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
		Id:       "workflow-1",
		UserId:   "user-1",
		Kind:     workflowsmodel.KindContainer.ToString(),
	}
	repo := &Repository{
		auth: testAuth{},
		svc: &Services{
			Jobs: &testJobsClient{
				cancelJob: func(_ context.Context, req *jobspb.CancelJobRequest) error {
					if req.GetId() != "job-1" && req.GetId() != "job-2" {
						t.Fatalf("CancelJob job id = %q, want job-1 or job-2", req.GetId())
					}
					events.add("cancel-" + req.GetId())
					return nil
				},
			},
			Notifications: testNotificationsClient{},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) {
				return &testContainerSvc{events: events}, nil
			},
		},
	}

	cleanupJobs, err := repo.cancelJobs(
		t.Context(),
		workflow,
		"user-1",
		&jobspb.ListJobsResponse{
			Jobs: []*jobspb.JobsResponse{
				{
					Id:              "job-1",
					ContainerId:     "container-1",
					RuntimeEndpoint: "tcp://docker-proxy:2375",
				},
				{
					Id:              "job-2",
					ContainerId:     "container-2",
					RuntimeEndpoint: "tcp://docker-proxy:2375",
				},
			},
		},
		nil,
	)
	if err != nil {
		t.Fatalf("cancelJobs() error = %v", err)
	}

	if got := events.items(); len(got) != 2 || got[0] != "cancel-job-1" || got[1] != "cancel-job-2" {
		t.Fatalf("event order before cleanup = %v, want all cancel updates before container cleanup", got)
	}
	if len(cleanupJobs) != 2 {
		t.Fatalf("cleanup jobs count = %d, want 2", len(cleanupJobs))
	}

	if err := repo.cleanupCanceledJobContainers(t.Context(), workflow, cleanupJobs); err != nil {
		t.Fatalf("cleanupCanceledJobContainers() error = %v", err)
	}

	if got := events.items(); len(got) < 4 || got[0] != "cancel-job-1" || got[1] != "cancel-job-2" || got[2] != "terminate" {
		t.Fatalf("event order after cleanup = %v, want all cancel updates before container cleanup", got)
	}
}

func TestCancelJobsSkipsCleanupWhenJobAlreadyTerminal(t *testing.T) {
	t.Parallel()

	events := &orderedEvents{}
	repo := &Repository{
		auth: testAuth{},
		svc: &Services{
			Jobs: &testJobsClient{
				cancelJob: func(context.Context, *jobspb.CancelJobRequest) error {
					events.add("cancel")
					return status.Error(codes.FailedPrecondition, "job not cancellable")
				},
			},
			Notifications: testNotificationsClient{},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) {
				return &testContainerSvc{events: events}, nil
			},
		},
	}

	cleanupJobs, err := repo.cancelJobs(
		t.Context(),
		&workflowspb.GetWorkflowByIDResponse{
			Schedule: &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:       "workflow-1",
			UserId:   "user-1",
			Kind:     workflowsmodel.KindContainer.ToString(),
		},
		"user-1",
		&jobspb.ListJobsResponse{
			Jobs: []*jobspb.JobsResponse{{
				Id:              "job-1",
				ContainerId:     "container-1",
				RuntimeEndpoint: "tcp://docker-proxy:2375",
			}},
		},
		nil,
	)
	if err != nil {
		t.Fatalf("cancelJobs() error = %v", err)
	}

	if len(cleanupJobs) != 0 {
		t.Fatalf("cleanup jobs count = %d, want 0", len(cleanupJobs))
	}
	if got := events.items(); len(got) != 1 || got[0] != "cancel" {
		t.Fatalf("event order = %v, want only cancel attempt", got)
	}
}

func TestCleanupCanceledJobContainerRetainsContainerWhenLogPublishFails(t *testing.T) {
	t.Parallel()

	events := &orderedEvents{}
	repo := &Repository{
		auth: testAuth{},
		svc: &Services{
			Jobs: &testJobsClient{},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) {
				return &testContainerSvc{
					events: events,
					logs: []*jobsmodel.JobLog{{
						Message:     "canceled log",
						Stream:      "stdout",
						SequenceNum: 1,
					}},
				}, nil
			},
		},
	}

	err := repo.cleanupCanceledJobContainer(
		t.Context(),
		&workflowspb.GetWorkflowByIDResponse{
			Schedule:     &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:           "workflow-1",
			Kind:         workflowsmodel.KindContainer.ToString(),
			LogRetention: true,
		},
		&jobspb.JobsResponse{
			RuntimeInstance: "test-daemon", IntentId: "00000000-0000-4000-8000-000000000015",
			Id:              "job-1",
			ContainerId:     "container-1",
			RuntimeEndpoint: "tcp://docker-proxy:2375",
		},
	)
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cleanupCanceledJobContainer() error = %v", err)
	}

	if got := events.items(); len(got) != 1 || got[0] != "terminate" {
		t.Fatalf("cleanup events = %v, want terminate without removal", got)
	}
}

func TestCleanupCanceledJobContainerRejectsContainerWithoutRuntimeEndpoint(t *testing.T) {
	t.Parallel()

	called := false
	repo := &Repository{
		auth: testAuth{},
		svc: &Services{
			Jobs: &testJobsClient{},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) {
				called = true
				return &testContainerSvc{}, nil
			},
		},
	}

	err := repo.cleanupCanceledJobContainer(
		t.Context(),
		&workflowspb.GetWorkflowByIDResponse{
			Schedule: &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:       "workflow-1",
			Kind:     workflowsmodel.KindContainer.ToString(),
		},
		&jobspb.JobsResponse{
			RuntimeInstance: "test-daemon", IntentId: "00000000-0000-4000-8000-000000000015",
			Id:          "job-1",
			ContainerId: "container-1",
		},
	)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("cleanupCanceledJobContainer() error = %v, want Unavailable", err)
	}
	if called {
		t.Fatal("container service factory called for job without runtime endpoint")
	}
}

func TestCancelJobsIgnoresNotificationAuthorizationFailure(t *testing.T) {
	issueTokenCalls := 0
	repo := &Repository{
		auth: testAuth{
			issueToken: func(context.Context, string) (string, error) {
				issueTokenCalls++
				if issueTokenCalls == 1 {
					return "token", nil
				}
				return "", status.Error(codes.Unavailable, "auth unavailable")
			},
		},
		svc: &Services{
			Jobs: &testJobsClient{
				cancelJob: func(context.Context, *jobspb.CancelJobRequest) error {
					return nil
				},
			},
			Notifications: testNotificationsClient{},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) {
				return &testContainerSvc{events: &orderedEvents{}}, nil
			},
		},
	}

	cleanupJobs, err := repo.cancelJobs(
		t.Context(),
		&workflowspb.GetWorkflowByIDResponse{
			Schedule: &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:       "workflow-1",
			UserId:   "user-1",
			Kind:     workflowsmodel.KindContainer.ToString(),
		},
		"user-1",
		&jobspb.ListJobsResponse{
			Jobs: []*jobspb.JobsResponse{{
				Id:              "job-1",
				ContainerId:     "container-1",
				RuntimeEndpoint: "tcp://docker-proxy:2375",
			}},
		},
		nil,
	)
	if err != nil {
		t.Fatalf("cancelJobs() error = %v", err)
	}
	if len(cleanupJobs) != 1 {
		t.Fatalf("cleanup jobs count = %d, want 1", len(cleanupJobs))
	}
}

func TestSendWorkflowTerminatedNotificationIgnoresAuthorizationFailure(t *testing.T) {
	t.Parallel()

	repo := &Repository{
		auth: testAuth{
			issueToken: func(context.Context, string) (string, error) {
				return "", status.Error(codes.Unavailable, "auth unavailable")
			},
		},
		svc: &Services{
			Notifications: testNotificationsClient{
				createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
					t.Fatal("CreateNotification should not be called when authorization fails")
					return nil, status.Error(codes.Internal, "unexpected notification call")
				},
			},
		},
	}

	repo.sendWorkflowTerminatedNotification(
		t.Context(),
		"user-1",
		&workflowspb.GetWorkflowByIDResponse{
			Schedule: &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
			Id:       "workflow-1",
			Name:     "workflow",
		},
		&workflowsmodel.WorkflowEvent{
			ID:         "workflow-1",
			UserID:     "user-1",
			Action:     workflowsmodel.ActionTerminate,
			Generation: 1,
		},
	)
}

func TestHandleJobFailedContinuesAfterExistingNotificationDrift(t *testing.T) {
	t.Parallel()

	notificationCalls := &orderedEvents{}
	repo := &Repository{
		auth: testAuth{},
		svc: &Services{
			Workflows: &testWorkflowsClient{
				workflow: &workflowspb.GetWorkflowByIDResponse{
					Schedule:                         &workflowspb.Schedule{CronExpression: "* * * * *", Timezone: "UTC"},
					Id:                               "workflow-1",
					UserId:                           "user-1",
					Name:                             "renamed workflow",
					MaxConsecutiveJobFailuresAllowed: 3,
				},
				incrementFailures: func(context.Context, *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) (*workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse, error) {
					return &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse{ThresholdReached: true}, nil
				},
			},
			Notifications: testNotificationsClient{
				createNotification: func(_ context.Context, req *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
					notificationCalls.add(notificationTitle(req.GetPayload()))
					if notificationTitle(req.GetPayload()) == "Job Execution Failed" {
						return nil, status.Error(codes.AlreadyExists, "notification payload changed after replay")
					}
					return &notificationspb.CreateNotificationResponse{Id: "termination-notification"}, nil
				},
			},
		},
	}

	err := repo.handleJobFailed(t.Context(), &workflowsmodel.WorkflowEvent{
		ID:         "workflow-1",
		UserID:     "user-1",
		Action:     workflowsmodel.ActionJobFailed,
		JobID:      "job-1",
		Generation: 1,
	})
	if err != nil {
		t.Fatalf("handleJobFailed() error = %v", err)
	}
	assertEvents(t, notificationCalls.items(), []string{"Job Execution Failed", "Workflow Terminated"})
}

func TestSendNotificationReturnsTransientFailure(t *testing.T) {
	t.Parallel()

	repo := &Repository{
		svc: &Services{
			Notifications: testNotificationsClient{
				createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
					return nil, status.Error(codes.Unavailable, "notification service unavailable")
				},
			},
		},
	}

	err := repo.sendNotification(
		t.Context(), "user-1", "workflow-1", "job-1", "Job Execution Failed", "message",
		"WEB_ERROR", "JOB", "",
	)
	if code := status.Code(err); code != codes.Unavailable {
		t.Fatalf("sendNotification() code = %s, want %s", code, codes.Unavailable)
	}
}

type orderedEvents struct {
	mu     sync.Mutex
	events []string
}

func (e *orderedEvents) add(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *orderedEvents) items() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.events...)
}

func assertEvents(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %v, want %v", got, want)
		}
	}
}

func containsEvent(events []string, event string) bool {
	for _, item := range events {
		if item == event {
			return true
		}
	}
	return false
}

func eventuallyContainsEvent(events *orderedEvents, event string) bool {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if containsEvent(events.items(), event) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return containsEvent(events.items(), event)
}

type buildWorkflowTestOptions struct {
	workflow      *workflowspb.GetWorkflowByIDResponse
	metadataQueue []*workflowspb.GetWorkflowMetadataResponse
	getByIDErr    error
	buildErr      error
	builds        *orderedEvents
	statusUpdates *orderedEvents
	notifications *orderedEvents
	scheduleCalls *orderedEvents
}

func newBuildWorkflowTestRepository(t *testing.T, opts *buildWorkflowTestOptions) *Repository {
	t.Helper()
	if opts == nil {
		opts = &buildWorkflowTestOptions{}
	}
	if opts.builds == nil {
		opts.builds = &orderedEvents{}
	}
	if opts.statusUpdates == nil {
		opts.statusUpdates = &orderedEvents{}
	}
	if opts.notifications == nil {
		opts.notifications = &orderedEvents{}
	}

	return &Repository{
		auth: testAuth{},
		rdb:  &testWorkflowLockStore{},
		kfk:  testKafkaProducer{},
		svc: &Services{
			Workflows: &testWorkflowsClient{
				workflow:      opts.workflow,
				metadataQueue: opts.metadataQueue,
				getByIDErr:    opts.getByIDErr,
				statusUpdates: opts.statusUpdates,
			},
			Jobs: &testJobsClient{
				scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
					if opts.scheduleCalls != nil {
						opts.scheduleCalls.add("scheduled")
					}
					return &jobspb.ScheduleJobResponse{Id: "job-1"}, nil
				},
			},
			Notifications: testNotificationsClient{events: opts.notifications},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) {
				return &testContainerSvc{
					buildErr: opts.buildErr,
					builds:   opts.builds,
				}, nil
			},
		},
	}
}

type testAuth struct {
	issueToken func(context.Context, string) (string, error)
}

func (a testAuth) IssueToken(ctx context.Context, subject string, _ ...string) (string, error) {
	if a.issueToken != nil {
		return a.issueToken(ctx, subject)
	}
	return "token", nil
}

func (testAuth) ValidateToken(context.Context, string) (context.Context, *jwt.Token, error) {
	return context.Background(), &jwt.Token{Valid: true}, nil
}

type testJobsClient struct {
	beginCleanup    func(context.Context, *jobspb.ContainerCleanupAttemptRequest) (*jobspb.ContainerCleanupAttemptResponse, error)
	failCleanup     func(context.Context, *jobspb.ContainerCleanupAttemptRequest) (*jobspb.ContainerCleanupAttemptResponse, error)
	cleanupReceipts sync.Map
	getReceipt      func(context.Context, *jobspb.ContainerCleanupReceiptRequest) (*jobspb.GetContainerCleanupReceiptResponse, error)
	recordReceipt   func(context.Context, *jobspb.ContainerCleanupReceiptRequest) error
	jobspb.JobsServiceClient
	cancelJob             func(context.Context, *jobspb.CancelJobRequest) error
	scheduleJob           func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error)
	listJobs              func(context.Context, *jobspb.ListJobsRequest) (*jobspb.ListJobsResponse, error)
	getReadyRuntimeNode   func(context.Context, *jobspb.GetReadyRuntimeNodeRequest) (*jobspb.GetReadyRuntimeNodeResponse, error)
	listReadyRuntimeNodes func(context.Context, *jobspb.ListReadyRuntimeNodesRequest) (*jobspb.ListReadyRuntimeNodesResponse, error)
}

func (c *testJobsClient) CancelJob(
	ctx context.Context,
	req *jobspb.CancelJobRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.CancelJobResponse,
	error,
) {
	if c.cancelJob != nil {
		if err := c.cancelJob(ctx, req); err != nil {
			return nil, err
		}
	}
	return &jobspb.CancelJobResponse{
		Id:              req.GetId(),
		PreviousStatus:  jobsmodel.JobStatusRunning.ToString(),
		ContainerId:     "container-" + strings.TrimPrefix(req.GetId(), "job-"),
		RuntimeEndpoint: "tcp://docker-proxy:2375",
	}, nil
}

func (c *testJobsClient) ScheduleJob(
	ctx context.Context,
	req *jobspb.ScheduleJobRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ScheduleJobResponse,
	error,
) {
	if c.scheduleJob != nil {
		return c.scheduleJob(ctx, req)
	}
	return &jobspb.ScheduleJobResponse{Id: "job-1"}, nil
}

func (c *testJobsClient) ListJobs(
	ctx context.Context,
	req *jobspb.ListJobsRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ListJobsResponse,
	error,
) {
	if c.listJobs != nil {
		result, err := c.listJobs(ctx, req)
		if result != nil {
			for _, job := range result.Jobs {
				job.RuntimeInstance = "test-daemon"
				job.IntentId = "00000000-0000-4000-8000-000000000015"
			}
		}
		return result, err
	}
	return &jobspb.ListJobsResponse{}, nil
}

func (c *testJobsClient) GetReadyRuntimeNode(
	ctx context.Context,
	req *jobspb.GetReadyRuntimeNodeRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.GetReadyRuntimeNodeResponse,
	error,
) {
	if c.getReadyRuntimeNode != nil {
		return c.getReadyRuntimeNode(ctx, req)
	}
	return &jobspb.GetReadyRuntimeNodeResponse{
		RuntimeNodeId:   "runtime-1",
		RuntimeEndpoint: "tcp://docker-proxy:2375",
	}, nil
}

func (c *testJobsClient) ListReadyRuntimeNodes(
	ctx context.Context,
	req *jobspb.ListReadyRuntimeNodesRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ListReadyRuntimeNodesResponse,
	error,
) {
	if c.listReadyRuntimeNodes != nil {
		return c.listReadyRuntimeNodes(ctx, req)
	}
	return &jobspb.ListReadyRuntimeNodesResponse{}, nil
}

type testWorkflowsClient struct {
	workflowspb.WorkflowsServiceClient
	workflow           *workflowspb.GetWorkflowByIDResponse
	metadataQueue      []*workflowspb.GetWorkflowMetadataResponse
	getByIDErr         error
	statusUpdates      *orderedEvents
	incrementFailures  func(context.Context, *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) (*workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse, error)
	quiescedCalls      []*workflowspb.SetWorkflowScheduleQuiescedRequest
	quiescedErr        error
	quiescedNotApplied bool
	// recoveredAfterQuiesce simulates a save restoring scheduling
	// between the quiescence write and the async alert dispatch.
	recoveredAfterQuiesce   bool
	terminatedAfterQuiesce  bool
	deletedAfterQuiesce     bool
	metadataErrAfterQuiesce error
}

func (c *testWorkflowsClient) GetWorkflowByID(
	context.Context,
	*workflowspb.GetWorkflowByIDRequest,
	...grpc.CallOption,
) (
	*workflowspb.GetWorkflowByIDResponse,
	error,
) {
	if c.getByIDErr != nil {
		return nil, c.getByIDErr
	}
	if c.workflow == nil {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	return c.workflow, nil
}

func (c *testWorkflowsClient) GetWorkflowMetadata(
	context.Context,
	*workflowspb.GetWorkflowMetadataRequest,
	...grpc.CallOption,
) (
	*workflowspb.GetWorkflowMetadataResponse,
	error,
) {
	if c.deletedAfterQuiesce && len(c.quiescedCalls) > 0 {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	if c.metadataErrAfterQuiesce != nil && len(c.quiescedCalls) > 0 {
		return nil, c.metadataErrAfterQuiesce
	}
	if len(c.metadataQueue) > 0 {
		metadata := c.metadataQueue[0]
		c.metadataQueue = c.metadataQueue[1:]
		return metadata, nil
	}
	if c.workflow == nil {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	return &workflowspb.GetWorkflowMetadataResponse{
		Id:                               c.workflow.GetId(),
		UserId:                           c.workflow.GetUserId(),
		Name:                             c.workflow.GetName(),
		Kind:                             c.workflow.GetKind(),
		TerminatedAt:                     c.workflow.GetTerminatedAt(),
		LogRetention:                     c.workflow.GetLogRetention(),
		Generation:                       c.workflow.GetGeneration(),
		BuildStatus:                      c.workflow.GetBuildStatus(),
		Schedule:                         &workflowspb.Schedule{CronExpression: c.workflow.GetSchedule().GetCronExpression(), Timezone: c.workflow.GetSchedule().GetTimezone()},
		MaxConsecutiveJobFailuresAllowed: c.workflow.GetMaxConsecutiveJobFailuresAllowed(),
		ScheduleQuiescedAt:               c.workflow.GetScheduleQuiescedAt(),
	}, nil
}

func (c *testWorkflowsClient) SetWorkflowScheduleQuiesced(
	_ context.Context,
	req *workflowspb.SetWorkflowScheduleQuiescedRequest,
	_ ...grpc.CallOption,
) (*workflowspb.SetWorkflowScheduleQuiescedResponse, error) {
	c.quiescedCalls = append(c.quiescedCalls, req)
	if c.quiescedErr != nil {
		return nil, c.quiescedErr
	}
	if c.workflow != nil {
		c.workflow.ScheduleQuiescedAt = "2026-01-01T00:00:00Z"
		if c.recoveredAfterQuiesce {
			c.workflow.Generation++
			c.workflow.ScheduleQuiescedAt = ""
		}
		if c.terminatedAfterQuiesce {
			c.workflow.TerminatedAt = "2026-01-02T00:00:00Z"
		}
	}
	return &workflowspb.SetWorkflowScheduleQuiescedResponse{Applied: !c.quiescedNotApplied}, nil
}

func (c *testWorkflowsClient) UpdateWorkflowBuildStatus(
	_ context.Context,
	req *workflowspb.UpdateWorkflowBuildStatusRequest,
	_ ...grpc.CallOption,
) (*workflowspb.UpdateWorkflowBuildStatusResponse, error) {
	if c.statusUpdates != nil {
		c.statusUpdates.add(req.GetBuildStatus())
	}
	if c.workflow != nil {
		c.workflow.BuildStatus = req.GetBuildStatus()
	}
	return &workflowspb.UpdateWorkflowBuildStatusResponse{}, nil
}

func (c *testWorkflowsClient) IncrementWorkflowConsecutiveJobFailuresCount(
	ctx context.Context,
	req *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest,
	_ ...grpc.CallOption,
) (*workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse, error) {
	if c.incrementFailures != nil {
		return c.incrementFailures(ctx, req)
	}
	return &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse{}, nil
}

type testNotificationsClient struct {
	notificationspb.NotificationsServiceClient
	createNotification func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error)
	events             *orderedEvents
}

func (c testNotificationsClient) CreateNotification(
	ctx context.Context,
	req *notificationspb.CreateNotificationRequest,
	_ ...grpc.CallOption,
) (
	*notificationspb.CreateNotificationResponse,
	error,
) {
	if c.createNotification != nil {
		return c.createNotification(ctx, req)
	}
	if c.events != nil {
		c.events.add(notificationTitle(req.GetPayload()))
	}
	return &notificationspb.CreateNotificationResponse{Id: "notification-1"}, nil
}

func notificationTitle(payload string) string {
	var data map[string]any
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		return payload
	}
	title, ok := data["title"].(string)
	if !ok {
		return payload
	}
	return title
}

type testContainerSvc struct {
	events      *orderedEvents
	logs        []*jobsmodel.JobLog
	imageExists bool
	dockerHost  string
	buildErr    error
	builds      *orderedEvents
	// targets records "terminate:<container>", "logs:<container>" and
	// "remove:<container>", so a test can assert which container each cleanup
	// operation acted on. Kept apart from events because operation order is
	// already asserted without container identity.
	targets *orderedEvents
}

func (s *testContainerSvc) Build(_ context.Context, image string) error {
	if s.builds != nil {
		s.builds.add(image)
	}
	return s.buildErr
}

func (s *testContainerSvc) ResolveImageDigest(ctx context.Context, image string) (resolvedImageRef, resolvedImageDigest string, err error) {
	if err := s.Build(ctx, image); err != nil {
		return "", "", err
	}
	return image, image + "@sha256:test", nil
}

func (s *testContainerSvc) ImageExists(context.Context, string) (bool, error) {
	return s.imageExists, nil
}

func (s *testContainerSvc) DockerHost() string {
	if s.dockerHost != "" {
		return s.dockerHost
	}
	return "tcp://docker-proxy:2375"
}

func (s *testContainerSvc) Logs(_ context.Context, containerID string) (logs <-chan *jobsmodel.JobLog, errs <-chan error, err error) {
	if s.targets != nil {
		s.targets.add("logs:" + containerID)
	}
	logsCh := make(chan *jobsmodel.JobLog)
	errsCh := make(chan error)
	go func() {
		defer close(logsCh)
		defer close(errsCh)
		for _, log := range s.logs {
			logsCh <- log
		}
	}()
	return logsCh, errsCh, nil
}

func (s *testContainerSvc) Remove(_ context.Context, containerID string) error {
	if s.targets != nil {
		s.targets.add("remove:" + containerID)
	}
	if s.events != nil {
		s.events.add("remove")
	}
	return nil
}

func (s *testContainerSvc) Terminate(_ context.Context, containerID string) error {
	if s.targets != nil {
		s.targets.add("terminate:" + containerID)
	}
	if s.events != nil {
		s.events.add("terminate")
	}
	return nil
}

type testWorkflowLockStore struct{}

func (*testWorkflowLockStore) AcquireDistributedLockWithToken(
	context.Context,
	string,
	time.Duration,
) (
	token string,
	acquired bool,
	err error,
) {
	return "owner-token", true, nil
}

func (*testWorkflowLockStore) ReleaseDistributedLockWithToken(context.Context, string, string) error {
	return nil
}

type testKafkaProducer struct{}

func (testKafkaProducer) ProduceSync(context.Context, ...*kgo.Record) kgo.ProduceResults {
	return nil
}

func (*testWorkflowLockStore) ExtendDistributedLockWithToken(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}

func (c *testJobsClient) GetContainerCleanupReceipt(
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

func (c *testJobsClient) RecordContainerCleanupReceipt(
	ctx context.Context,
	req *jobspb.ContainerCleanupReceiptRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.RecordContainerCleanupReceiptResponse,
	error,
) {
	if c.recordReceipt != nil {
		if err := c.recordReceipt(ctx, req); err != nil {
			return nil, err
		}
	}
	c.cleanupReceipts.Store(req.GetJobId()+":"+req.GetContainerId(), true)
	return &jobspb.RecordContainerCleanupReceiptResponse{}, nil
}

func (c *testJobsClient) BeginContainerCleanupAttempt(
	ctx context.Context,
	req *jobspb.ContainerCleanupAttemptRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ContainerCleanupAttemptResponse,
	error,
) {
	if c.beginCleanup != nil {
		return c.beginCleanup(ctx, req)
	}
	return &jobspb.ContainerCleanupAttemptResponse{State: "PROCESSING", Token: "owner", Generation: req.Generation, Attempts: 1}, nil
}

func (c *testJobsClient) FailContainerCleanupAttempt(
	ctx context.Context,
	req *jobspb.ContainerCleanupAttemptRequest,
	_ ...grpc.CallOption,
) (
	*jobspb.ContainerCleanupAttemptResponse,
	error,
) {
	if c.failCleanup != nil {
		return c.failCleanup(ctx, req)
	}
	state := "RETRY"
	if _, completed := c.cleanupReceipts.Load(req.GetJobId() + ":" + req.GetContainerId()); completed {
		state = "COMPLETED"
	}
	return &jobspb.ContainerCleanupAttemptResponse{State: state, Generation: req.Generation, Attempts: 1}, nil
}

func (*testContainerSvc) RuntimeInstance(context.Context) (string, error) { return "test-daemon", nil }
