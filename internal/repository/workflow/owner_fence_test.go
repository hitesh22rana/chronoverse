//nolint:testpackage // Exercises event owner fencing at the worker boundaries.
package workflow

import (
	"context"
	"testing"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// TestWorkflowEventOwnerFence proves every workflow-event handler that
// loads metadata by ID drops an event naming another user (or none)
// before any effect: no job scheduling, quiescence, cancellation,
// failure counting or notification for the stored owner.
func TestWorkflowEventOwnerFence(t *testing.T) {
	t.Parallel()
	for _, eventUser := range []string{"user-2", ""} {
		for _, action := range []workflowsmodel.Action{
			workflowsmodel.ActionBuild,
			workflowsmodel.ActionTerminate,
			workflowsmodel.ActionJobCompleted,
			workflowsmodel.ActionJobFailed,
		} {
			t.Run(action.ToString()+"/"+eventUser, func(t *testing.T) {
				t.Parallel()
				workflow := lifecycleWorkflow()
				workflow.CronExpression = noOccurrenceExpression
				repo, lock := lifecycleRepository(workflow)
				client, ok := repo.svc.Workflows.(*testWorkflowsClient)
				if !ok {
					t.Fatal("workflows client is not the test fake")
				}
				effects := 0
				client.incrementFailures = func(context.Context, *workflowspb.IncrementWorkflowConsecutiveJobFailuresCountRequest) (*workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse, error) {
					effects++
					return &workflowspb.IncrementWorkflowConsecutiveJobFailuresCountResponse{}, nil
				}
				repo.svc.Jobs = &testJobsClient{
					scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
						effects++
						return &jobspb.ScheduleJobResponse{}, nil
					},
					listJobs: func(context.Context, *jobspb.ListJobsRequest) (*jobspb.ListJobsResponse, error) {
						effects++
						return &jobspb.ListJobsResponse{}, nil
					},
					cancelJob: func(context.Context, *jobspb.CancelJobRequest) error {
						effects++
						return nil
					},
				}
				repo.svc.Notifications = testNotificationsClient{createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
					effects++
					return &notificationspb.CreateNotificationResponse{}, nil
				}}
				event := lifecycleEvent(action)
				event.UserID = eventUser
				event.JobID = "job-1"
				if err := repo.runTargetWorkflow(t.Context(), event); err != nil {
					t.Fatalf("runTargetWorkflow() error = %v, want nil (dropped like stale work)", err)
				}
				repo.alertDispatcherFor().Wait()
				if effects != 0 || len(client.quiescedCalls) != 0 || len(lock.keys) != 0 {
					t.Fatalf("effects/quiesced/locks = %d/%d/%d, want all zero",
						effects, len(client.quiescedCalls), len(lock.keys))
				}
			})
		}
	}
}
