//nolint:testpackage // Exercises no-occurrence quiesce at the worker boundaries.
package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hitesh22rana/wallcron"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	notificationsmodel "github.com/hitesh22rana/chronoverse/internal/model/notifications"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/nooccurrencealert"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

const (
	noOccurrenceExpression = "0 0 30 2 *"
	noOccurrenceTitle      = "Workflow Schedule Has No Occurrence"
	noOccurrenceLogMessage = "cron schedule has no occurrence; automatic scheduling quiesced"
)

// observedLoggerContext returns a context carrying an observer logger, using
// the same Init-plus-WrapCore route as the diagnostics tests.
func observedLoggerContext(t *testing.T) (context.Context, *observer.ObservedLogs) {
	t.Helper()
	provider := sdklog.NewLoggerProvider()
	t.Cleanup(func() {
		if err := provider.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("shutdown log provider: %v", err)
		}
	})
	ctx, logger := loggerpkg.Init(t.Context(), "no-occurrence-quiesce-test", provider)
	core, entries := observer.New(zap.InfoLevel)
	*logger = *logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	return ctx, entries
}

func assertNoOccurrenceLog(t *testing.T, entries *observer.ObservedLogs, site, workflowID, expression string, generation int64) {
	t.Helper()
	logged := entries.All()
	if len(logged) < 1 || len(logged) > 2 {
		t.Fatalf("log entries = %d, want the quiesce warning plus at most the dropped-alert warning: %v", len(logged), logged)
	}
	if len(logged) == 2 {
		dropped := logged[1]
		if dropped.Level != zap.WarnLevel || dropped.Message != "no-occurrence alert failed; automatic scheduling remains quiesced" {
			t.Fatalf("dropped-alert log = %s %q, want the best-effort alert failure warning", dropped.Level, dropped.Message)
		}
		if got := dropped.ContextMap()["site"]; got != site {
			t.Errorf("dropped-alert log site = %v, want %q", got, site)
		}
	}
	entry := logged[0]
	if entry.Level != zap.WarnLevel || entry.Message != noOccurrenceLogMessage {
		t.Fatalf("log entry = %s %q, want Warn %q", entry.Level, entry.Message, noOccurrenceLogMessage)
	}
	fields := entry.ContextMap()
	for key, want := range map[string]any{
		"site":                site,
		"workflow_id":         workflowID,
		"cron_expression":     expression,
		"timezone":            "UTC",
		"workflow_generation": generation,
	} {
		if fields[key] != want {
			t.Errorf("log field %s = %v, want %v (all fields %v)", key, fields[key], want, fields)
		}
	}
}

func assertNoOccurrenceAlert(t *testing.T, req *notificationspb.CreateNotificationRequest, workflowID, userID, eventKey string) {
	t.Helper()
	if req.GetUserId() != userID || req.GetKind() != notificationsmodel.KindWebAlert.ToString() {
		t.Fatalf("alert identity/kind = %q/%q, want %q/%q", req.GetUserId(), req.GetKind(), userID, notificationsmodel.KindWebAlert)
	}
	if title := notificationTitle(req.GetPayload()); title != noOccurrenceTitle {
		t.Fatalf("alert title = %q, want %q", title, noOccurrenceTitle)
	}
	wantKey := idempotency.WorkflowNotificationEventKey(workflowID, noOccurrenceTitle, eventKey)
	if req.GetIdempotencyKey() != wantKey {
		t.Fatalf("alert idempotency key = %q, want deterministic %q", req.GetIdempotencyKey(), wantKey)
	}
}

func TestNextCronOccurrencePropagatesNoOccurrenceSentinel(t *testing.T) {
	t.Parallel()
	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	if _, err := nextCronOccurrence(&workflowspb.Schedule{CronExpression: noOccurrenceExpression, Timezone: "UTC"}, after); !errors.Is(err, wallcron.ErrNoOccurrence) {
		t.Fatalf("nextCronOccurrence(never) error = %v, want errors.Is ErrNoOccurrence", err)
	}
	if _, err := nextCronOccurrence(&workflowspb.Schedule{CronExpression: "not a cron expression", Timezone: "UTC"},
		after); status.Code(err) != codes.Internal || errors.Is(err, wallcron.ErrNoOccurrence) {
		t.Fatalf("nextCronOccurrence(invalid) error = %v, want non-sentinel Internal", err)
	}
	// A catalog-unknown stored timezone must surface in Chronoverse
	// wording, without library vocabulary.
	_, err := nextCronOccurrence(&workflowspb.Schedule{CronExpression: "0 9 * * *", Timezone: "America/New_Zone"}, after)
	if status.Code(err) != codes.Internal ||
		!strings.Contains(err.Error(), `timezone "America/New_Zone" is not a supported timezone`) ||
		strings.Contains(err.Error(), "wallcron") ||
		strings.Contains(err.Error(), "catalog (") {
		t.Fatalf("nextCronOccurrence(unknown timezone) error = %v, want translated Internal", err)
	}
	got, err := nextCronOccurrence(&workflowspb.Schedule{CronExpression: "0 9 * * *", Timezone: "UTC"}, after)
	if err != nil || got != "2026-01-01T09:00:00Z" {
		t.Fatalf("nextCronOccurrence(valid) = %q, %v", got, err)
	}
}

func TestScheduleOrQuiesceQuiescesNoOccurrenceWithoutScheduling(t *testing.T) {
	t.Parallel()
	workflow := buildContractWorkflow()
	workflow.Schedule.CronExpression = noOccurrenceExpression
	schedules := 0
	workflows := &testWorkflowsClient{workflow: workflow}
	repo := &Repository{svc: &Services{
		Workflows: workflows,
		Jobs: &testJobsClient{scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
			schedules++
			return &jobspb.ScheduleJobResponse{}, nil
		}},
		Notifications: testNotificationsClient{},
	}}
	schedulingKey := idempotency.AutomaticScheduleEventKey("event-key")
	scheduled, err := repo.scheduleOrQuiesce(t.Context(), workflow, workflow.GetId(), workflow.GetUserId(), workflow.GetGeneration(),
		"workflow.test", "event-key", schedulingKey)
	repo.alertDispatcherFor().Wait()
	if err != nil || scheduled {
		t.Fatalf("scheduleOrQuiesce() = %v, %v; want false, nil (quiesced)", scheduled, err)
	}
	if schedules != 0 {
		t.Fatalf("schedule calls = %d, want 0", schedules)
	}
	if len(workflows.quiescedCalls) != 1 {
		t.Fatalf("quiesced calls = %d, want 1", len(workflows.quiescedCalls))
	}
	req := workflows.quiescedCalls[0]
	if req.GetId() != workflow.GetId() || req.GetUserId() != workflow.GetUserId() ||
		req.GetGeneration() != workflow.GetGeneration() || req.GetSchedulingIdempotencyKey() != schedulingKey {
		t.Fatalf("quiesced request = %v, want workflow identity and scheduling key %q", req, schedulingKey)
	}
}

// TestBuildCheckLifecycleQuiescesNoOccurrence proves a completed build whose
// schedule can never fire commits (proceed=false, nil) after one alert, that
// an alert failure is logged and dropped (the record still commits, so a
// notifications outage cannot stall scheduling), and that a malformed
// stored schedule stays Internal with no alert.
func TestBuildCheckLifecycleQuiescesNoOccurrence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		expression string
		notifyErr  error
		wantCode   codes.Code
		wantAlerts int
		wantLogs   int
	}{
		{name: "never occurring quiesces", expression: noOccurrenceExpression, wantAlerts: 1, wantLogs: 1},
		{name: "alert failure is logged and dropped", expression: noOccurrenceExpression, notifyErr: status.Error(codes.Unavailable, "notifications unavailable"), wantAlerts: 1, wantLogs: 2},
		{name: "invalid stored schedule stays internal", expression: "not a cron expression", wantCode: codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflow := buildContractWorkflow()
			workflow.Schedule.CronExpression = tc.expression
			workflow.BuildStatus = workflowsmodel.WorkflowBuildStatusCompleted.ToString()
			event := buildContractEvent()
			schedules := 0
			var alerts []*notificationspb.CreateNotificationRequest
			repo := &Repository{svc: &Services{
				Workflows: &testWorkflowsClient{workflow: workflow},
				Jobs: &testJobsClient{scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
					schedules++
					return &jobspb.ScheduleJobResponse{}, nil
				}},
				Notifications: testNotificationsClient{createNotification: func(_ context.Context, req *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
					alerts = append(alerts, req)
					if tc.notifyErr != nil {
						return nil, tc.notifyErr
					}
					return &notificationspb.CreateNotificationResponse{}, nil
				}},
			}}
			ctx, entries := observedLoggerContext(t)
			_, proceed, err := repo.checkBuildLifecycle(ctx, workflow.GetId(), event, idempotency.AutomaticScheduleEventKey(event.EventKey))
			repo.alertDispatcherFor().Wait()
			if proceed || status.Code(err) != tc.wantCode {
				t.Fatalf("checkBuildLifecycle() proceed=%v error=%v, want proceed=false code=%s", proceed, err, tc.wantCode)
			}
			if schedules != 0 || len(alerts) != tc.wantAlerts || len(entries.All()) != tc.wantLogs {
				t.Fatalf("schedules/alerts/logs = %d/%d/%d, want 0/%d/%d", schedules, len(alerts), len(entries.All()), tc.wantAlerts, tc.wantLogs)
			}
			if tc.wantAlerts == 1 {
				assertNoOccurrenceAlert(t, alerts[0], workflow.GetId(), workflow.GetUserId(), event.EventKey)
				assertNoOccurrenceLog(t, entries, "workflow.build_check_lifecycle", workflow.GetId(), tc.expression, workflow.GetGeneration())
			}
		})
	}
}

// TestCompleteSkippedBuildQuiescesNoOccurrenceWithoutScheduledNotice proves
// the heartbeat completion path records COMPLETED, sends only the alert, and
// suppresses the "scheduled to run" notice.
func TestCompleteSkippedBuildQuiescesNoOccurrenceWithoutScheduledNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workflow := buildContractWorkflow()
		workflow.BuildStatus = workflowsmodel.WorkflowBuildStatusQueued.ToString()
		workflow.Schedule.CronExpression = noOccurrenceExpression
		event := buildContractEvent()
		updates, gets, schedules := 0, 0, 0
		notifications := make(chan *notificationspb.CreateNotificationRequest, 2)
		quiescedAt := ""
		client := buildContractClient{
			quiescedAt: &quiescedAt,
			update: func(context.Context, *workflowspb.UpdateWorkflowBuildStatusRequest) error {
				updates++
				return nil
			},
			get: func(context.Context, *workflowspb.GetWorkflowByIDRequest) (*workflowspb.GetWorkflowByIDResponse, error) {
				gets++
				refreshed := buildContractWorkflow()
				refreshed.Schedule.CronExpression = noOccurrenceExpression
				return refreshed, nil
			},
		}
		repo := &Repository{svc: &Services{
			Workflows: client,
			Jobs: &testJobsClient{scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
				schedules++
				return &jobspb.ScheduleJobResponse{}, nil
			}},
			Notifications: testNotificationsClient{createNotification: func(_ context.Context, req *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				notifications <- req
				return &notificationspb.CreateNotificationResponse{}, nil
			}},
		}}
		ctx, entries := observedLoggerContext(t)
		err := repo.completeSkippedWorkflowBuild(ctx, ctx, workflow, event, idempotency.AutomaticScheduleEventKey(event.EventKey), event.EventKey)
		if err != nil {
			t.Fatalf("completeSkippedWorkflowBuild() error = %v, want nil so the record commits", err)
		}
		synctest.Wait()
		if updates != 1 || gets != 2 || schedules != 0 || len(notifications) != 1 {
			t.Fatalf("updates/gets/schedules/notifications = %d/%d/%d/%d, want 1/2/0/1 (second get is the alert recheck)", updates, gets, schedules, len(notifications))
		}
		assertNoOccurrenceAlert(t, <-notifications, workflow.GetId(), workflow.GetUserId(), event.EventKey)
		assertNoOccurrenceLog(t, entries, "workflow.build_complete_and_schedule", workflow.GetId(), noOccurrenceExpression, workflow.GetGeneration())
	})
}

// TestContainerBuildQuiescesNoOccurrenceWithoutPrefetchOrCompletedNotice
// proves scheduled=false also suppresses image prefetch and the completed
// notice on the container path.
func TestContainerBuildQuiescesNoOccurrenceWithoutPrefetchOrCompletedNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workflow := buildContractWorkflow()
		workflow.Kind = workflowsmodel.KindContainer.ToString()
		workflow.BuildStatus = workflowsmodel.WorkflowBuildStatusStarted.ToString()
		workflow.Payload = `{"image":"alpine:3.22","cmd":["echo","hello"]}`
		workflow.Schedule.CronExpression = noOccurrenceExpression
		event := buildContractEvent()
		schedules, prefetches := 0, 0
		notifications := make(chan *notificationspb.CreateNotificationRequest, 3)
		quiescedAt := ""
		client := buildContractClient{
			quiescedAt: &quiescedAt,
			update:     func(context.Context, *workflowspb.UpdateWorkflowBuildStatusRequest) error { return nil },
			get: func(context.Context, *workflowspb.GetWorkflowByIDRequest) (*workflowspb.GetWorkflowByIDResponse, error) {
				return workflow, nil
			},
		}
		repo := &Repository{auth: testAuth{}, svc: &Services{
			Workflows: client,
			Jobs: &testJobsClient{
				getReadyRuntimeNode: func(context.Context, *jobspb.GetReadyRuntimeNodeRequest) (*jobspb.GetReadyRuntimeNodeResponse, error) {
					return &jobspb.GetReadyRuntimeNodeResponse{RuntimeNodeId: "runtime-node", RuntimeEndpoint: "tcp://runtime:2376"}, nil
				},
				scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
					schedules++
					return &jobspb.ScheduleJobResponse{}, nil
				},
				listReadyRuntimeNodes: func(context.Context, *jobspb.ListReadyRuntimeNodesRequest) (*jobspb.ListReadyRuntimeNodesResponse, error) {
					prefetches++
					return &jobspb.ListReadyRuntimeNodesResponse{}, nil
				},
			},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) { return &testContainerSvc{}, nil },
			ImagePrefetch:   ImagePrefetchConfig{Enabled: true, MaxFanout: 2},
			Notifications: testNotificationsClient{createNotification: func(_ context.Context, req *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				notifications <- req
				return &notificationspb.CreateNotificationResponse{}, nil
			}},
		}}
		ctx, entries := observedLoggerContext(t)
		err := repo.buildContainerWorkflow(ctx, ctx, ctx, workflow, event, idempotency.AutomaticScheduleEventKey(event.EventKey), event.EventKey)
		if err != nil {
			t.Fatalf("buildContainerWorkflow() error = %v, want nil so the record commits", err)
		}
		synctest.Wait()
		if schedules != 0 || prefetches != 0 {
			t.Fatalf("schedules/prefetch listings = %d/%d, want 0/0", schedules, prefetches)
		}
		var titles []string
		var alert *notificationspb.CreateNotificationRequest
		for len(notifications) > 0 {
			req := <-notifications
			titles = append(titles, notificationTitle(req.GetPayload()))
			if notificationTitle(req.GetPayload()) == noOccurrenceTitle {
				alert = req
			}
		}
		if alert == nil || containsEvent(titles, "Workflow Build Completed") {
			t.Fatalf("notification titles = %v, want build-started plus the no-occurrence alert and no completed notice", titles)
		}
		assertNoOccurrenceAlert(t, alert, workflow.GetId(), workflow.GetUserId(), event.EventKey)
		assertNoOccurrenceLog(t, entries, "workflow.build_complete_and_schedule", workflow.GetId(), noOccurrenceExpression, workflow.GetGeneration())
	})
}

// TestContainerBuildFencedScheduleSkipsPrefetchAndCompletedNotice proves a
// generation-fenced ScheduleJob is acknowledged without claiming scheduled.
func TestContainerBuildFencedScheduleSkipsPrefetchAndCompletedNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		workflow := buildContractWorkflow()
		workflow.Kind = workflowsmodel.KindContainer.ToString()
		workflow.BuildStatus = workflowsmodel.WorkflowBuildStatusStarted.ToString()
		workflow.Payload = `{"image":"alpine:3.22","cmd":["echo","hello"]}`
		event := buildContractEvent()
		schedules, prefetches := 0, 0
		notifications := make(chan *notificationspb.CreateNotificationRequest, 3)
		client := buildContractClient{
			update: func(context.Context, *workflowspb.UpdateWorkflowBuildStatusRequest) error { return nil },
			get: func(context.Context, *workflowspb.GetWorkflowByIDRequest) (*workflowspb.GetWorkflowByIDResponse, error) {
				return workflow, nil
			},
		}
		repo := &Repository{auth: testAuth{}, svc: &Services{
			Workflows: client,
			Jobs: &testJobsClient{
				getReadyRuntimeNode: func(context.Context, *jobspb.GetReadyRuntimeNodeRequest) (*jobspb.GetReadyRuntimeNodeResponse, error) {
					return &jobspb.GetReadyRuntimeNodeResponse{RuntimeNodeId: "runtime-node", RuntimeEndpoint: "tcp://runtime:2376"}, nil
				},
				scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
					schedules++
					return nil, status.Error(codes.FailedPrecondition, "generation changed")
				},
				listReadyRuntimeNodes: func(context.Context, *jobspb.ListReadyRuntimeNodesRequest) (*jobspb.ListReadyRuntimeNodesResponse, error) {
					prefetches++
					return &jobspb.ListReadyRuntimeNodesResponse{}, nil
				},
			},
			CsvcForEndpoint: func(string, string) (ContainerSvc, error) { return &testContainerSvc{}, nil },
			ImagePrefetch:   ImagePrefetchConfig{Enabled: true, MaxFanout: 2},
			Notifications: testNotificationsClient{createNotification: func(_ context.Context, req *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				notifications <- req
				return &notificationspb.CreateNotificationResponse{}, nil
			}},
		}}
		err := repo.buildContainerWorkflow(t.Context(), t.Context(), t.Context(), workflow, event, idempotency.AutomaticScheduleEventKey(event.EventKey), event.EventKey)
		if err != nil {
			t.Fatalf("buildContainerWorkflow() error = %v, want nil so the stale record commits", err)
		}
		synctest.Wait()
		if schedules != 1 || prefetches != 0 {
			t.Fatalf("schedules/prefetch listings = %d/%d, want 1/0", schedules, prefetches)
		}
		for len(notifications) > 0 {
			if title := notificationTitle((<-notifications).GetPayload()); title == "Workflow Build Completed" {
				t.Fatal("fenced build sent the scheduled completion notice")
			}
		}
	})
}

// TestBuildWorkflowNoOccurrenceAtCompletedGates covers the two remaining
// build entries through buildWorkflow: completion observed at the in-lock
// refresh, and completion observed only at the full fetch. A malformed
// schedule at the full fetch stays Internal.
func TestBuildWorkflowNoOccurrenceAtCompletedGates(t *testing.T) {
	t.Parallel()
	metadata := func(buildStatus, expression string) *workflowspb.GetWorkflowMetadataResponse {
		return &workflowspb.GetWorkflowMetadataResponse{
			Id: "workflow-1", UserId: "user-1", Name: "workflow",
			Kind: workflowsmodel.KindContainer.ToString(), Generation: 1,
			BuildStatus: buildStatus, Schedule: &workflowspb.Schedule{CronExpression: expression, Timezone: "UTC"},
			MaxConsecutiveJobFailuresAllowed: 3,
		}
	}
	queued := workflowsmodel.WorkflowBuildStatusQueued.ToString()
	completed := workflowsmodel.WorkflowBuildStatusCompleted.ToString()
	for _, tc := range []struct {
		name       string
		queue      []*workflowspb.GetWorkflowMetadataResponse
		expression string
		wantCode   codes.Code
		wantTitles []string
	}{
		{
			name:       "completed at refresh quiesces",
			queue:      []*workflowspb.GetWorkflowMetadataResponse{metadata(queued, noOccurrenceExpression), metadata(completed, noOccurrenceExpression)},
			expression: noOccurrenceExpression,
			wantTitles: []string{noOccurrenceTitle},
		},
		{
			name:       "completed at full fetch quiesces",
			queue:      []*workflowspb.GetWorkflowMetadataResponse{metadata(queued, noOccurrenceExpression), metadata(queued, noOccurrenceExpression)},
			expression: noOccurrenceExpression,
			wantTitles: []string{noOccurrenceTitle},
		},
		{
			name:       "invalid at full fetch stays internal",
			queue:      []*workflowspb.GetWorkflowMetadataResponse{metadata(queued, "not a cron expression"), metadata(queued, "not a cron expression")},
			expression: "not a cron expression",
			wantCode:   codes.Internal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workflow := &workflowspb.GetWorkflowByIDResponse{
				Id: "workflow-1", UserId: "user-1", Name: "workflow",
				Kind: workflowsmodel.KindContainer.ToString(), Generation: 1,
				BuildStatus: completed, Schedule: &workflowspb.Schedule{CronExpression: tc.expression, Timezone: "UTC"},
				Payload: `{"image":"alpine:3.22","cmd":["echo","hello"]}`,
			}
			notifications := &orderedEvents{}
			scheduleCalls := &orderedEvents{}
			builds := &orderedEvents{}
			repo := newBuildWorkflowTestRepository(t, &buildWorkflowTestOptions{
				workflow:      workflow,
				metadataQueue: tc.queue,
				builds:        builds,
				notifications: notifications,
				scheduleCalls: scheduleCalls,
			})
			err := repo.buildWorkflow(t.Context(), &workflowsmodel.WorkflowEvent{
				EventKey:   idempotency.WorkflowEventKey("workflow-1", workflowsmodel.ActionBuild.ToString(), 1),
				ID:         "workflow-1",
				UserID:     "user-1",
				Action:     workflowsmodel.ActionBuild,
				Generation: 1,
			})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("buildWorkflow() code = %s, want %s: %v", status.Code(err), tc.wantCode, err)
			}
			if len(scheduleCalls.items()) != 0 || len(builds.items()) != 0 {
				t.Fatalf("schedule calls/builds = %v/%v, want none", scheduleCalls.items(), builds.items())
			}
			// The alert is asynchronous; any scheduled notice would be a
			// goroutine, so poll briefly before asserting the exact set.
			if len(tc.wantTitles) == 1 && !eventuallyContainsEvent(notifications, tc.wantTitles[0]) {
				t.Fatalf("notifications = %v, want %v", notifications.items(), tc.wantTitles)
			}
			assertEvents(t, notifications.items(), tc.wantTitles)
		})
	}
}

// TestRescheduleWorkflowQuiescesNoOccurrence proves the reschedule record
// commits after one alert keyed by the event key, an alert failure is
// logged and dropped (the record still commits), and a malformed stored
// schedule stays Internal with no alert.
func TestRescheduleWorkflowQuiescesNoOccurrence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		expression string
		notifyErr  error
		wantCode   codes.Code
		wantAlerts int
		wantLogs   int
	}{
		{name: "never occurring quiesces", expression: noOccurrenceExpression, wantAlerts: 1, wantLogs: 1},
		{name: "alert failure is logged and dropped", expression: noOccurrenceExpression, notifyErr: status.Error(codes.Unavailable, "notifications unavailable"), wantAlerts: 1, wantLogs: 2},
		{name: "invalid stored schedule stays internal", expression: "not a cron expression", wantCode: codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflow := lifecycleWorkflow()
			workflow.Schedule.CronExpression = tc.expression
			repo, lock := lifecycleRepository(workflow)
			event := lifecycleEvent(workflowsmodel.ActionReschedule)
			schedules := 0
			var alerts []*notificationspb.CreateNotificationRequest
			repo.svc.Jobs = &testJobsClient{scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
				schedules++
				return &jobspb.ScheduleJobResponse{}, nil
			}}
			repo.svc.Notifications = testNotificationsClient{createNotification: func(_ context.Context, req *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				alerts = append(alerts, req)
				if tc.notifyErr != nil {
					return nil, tc.notifyErr
				}
				return &notificationspb.CreateNotificationResponse{}, nil
			}}
			ctx, entries := observedLoggerContext(t)
			err := repo.rescheduleWorkflow(ctx, event)
			repo.alertDispatcherFor().Wait()
			if status.Code(err) != tc.wantCode {
				t.Fatalf("rescheduleWorkflow() code = %s, want %s: %v", status.Code(err), tc.wantCode, err)
			}
			if schedules != 0 || len(alerts) != tc.wantAlerts || len(entries.All()) != tc.wantLogs {
				t.Fatalf("schedules/alerts/logs = %d/%d/%d, want 0/%d/%d", schedules, len(alerts), len(entries.All()), tc.wantAlerts, tc.wantLogs)
			}
			assertLockReleased(t, lock, 1)
			if tc.wantAlerts == 1 {
				assertNoOccurrenceAlert(t, alerts[0], workflow.GetId(), workflow.GetUserId(), event.EventKey)
				assertNoOccurrenceLog(t, entries, "workflow.reschedule", workflow.GetId(), tc.expression, workflow.GetGeneration())
			}
		})
	}
}

// TestRescheduleWorkflowRejectsMismatchedEventOwner proves the event
// ownership fence runs before either scheduling outcome: a reschedule
// event naming another user (or none) creates no job, records no
// quiescence marker and sends no alert, whether or not the schedule
// has a future occurrence.
func TestRescheduleWorkflowRejectsMismatchedEventOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		expression string
		eventUser  string
	}{
		{name: "wrong owner with occurrence", expression: "*/5 * * * *", eventUser: "user-2"},
		{name: "wrong owner without occurrence", expression: noOccurrenceExpression, eventUser: "user-2"},
		{name: "empty owner with occurrence", expression: "*/5 * * * *"},
		{name: "empty owner without occurrence", expression: noOccurrenceExpression},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workflow := lifecycleWorkflow()
			workflow.Schedule.CronExpression = tc.expression
			repo, lock := lifecycleRepository(workflow)
			client, ok := repo.svc.Workflows.(*testWorkflowsClient)
			if !ok {
				t.Fatal("workflows client is not the test fake")
			}
			schedules, alerts := 0, 0
			repo.svc.Jobs = &testJobsClient{scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
				schedules++
				return &jobspb.ScheduleJobResponse{}, nil
			}}
			repo.svc.Notifications = testNotificationsClient{createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				alerts++
				return &notificationspb.CreateNotificationResponse{}, nil
			}}
			event := lifecycleEvent(workflowsmodel.ActionReschedule)
			event.UserID = tc.eventUser
			if err := repo.rescheduleWorkflow(t.Context(), event); err != nil {
				t.Fatalf("rescheduleWorkflow() error = %v, want nil (dropped like stale work)", err)
			}
			repo.alertDispatcherFor().Wait()
			if schedules != 0 || alerts != 0 || len(client.quiescedCalls) != 0 || len(lock.keys) != 0 {
				t.Fatalf("schedules/alerts/quiesced/locks = %d/%d/%d/%d, want all zero",
					schedules, alerts, len(client.quiescedCalls), len(lock.keys))
			}
		})
	}
}

// TestAlertNoOccurrenceScheduleWithoutNotificationsClient proves the
// best-effort alert logs and drops instead of panicking or failing the
// caller when no notifications client is configured.
func TestAlertNoOccurrenceScheduleWithoutNotificationsClient(t *testing.T) {
	t.Parallel()
	for _, repo := range []*Repository{
		{svc: &Services{Workflows: &testWorkflowsClient{workflow: buildContractWorkflow()}}},
		{svc: &Services{Workflows: &testWorkflowsClient{workflow: buildContractWorkflow()}}},
	} {
		workflow := buildContractWorkflow()
		workflow.Schedule.CronExpression = noOccurrenceExpression
		ctx, entries := observedLoggerContext(t)
		if err := repo.alertNoOccurrenceSchedule(ctx, workflow, "workflow.reschedule", "event-key", wallcron.ErrNoOccurrence); err != nil {
			t.Fatalf("alertNoOccurrenceSchedule() error = %v, want nil (best-effort alert, recorded state)", err)
		}
		logged := entries.All()
		if len(logged) != 2 {
			t.Fatalf("log entries = %d, want quiesce plus not-configured warnings: %v", len(logged), logged)
		}
		if logged[0].Message != noOccurrenceLogMessage {
			t.Fatalf("first log = %q, want the quiesce warning", logged[0].Message)
		}
		dropped := logged[1]
		want := "no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced"
		if dropped.Level != zap.WarnLevel || dropped.Message != want {
			t.Fatalf("dropped-alert log = %s %q, want Warn %q", dropped.Level, dropped.Message, want)
		}
		if got := dropped.ContextMap()["workflow_id"]; got != workflow.GetId() {
			t.Errorf("dropped-alert log workflow_id = %v, want %q", got, workflow.GetId())
		}
	}
}

// TestRescheduleHungNotificationDoesNotBlockLaterWork proves the alert is
// off the scheduling path: with CreateNotification held open, the
// quiescing reschedule returns, its lifecycle lock is released, and a
// later workflow event completes before the alert is released.
func TestRescheduleHungNotificationDoesNotBlockLaterWork(t *testing.T) {
	workflow := lifecycleWorkflow()
	workflow.Schedule.CronExpression = noOccurrenceExpression
	repo, lock := lifecycleRepository(workflow)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	repo.svc.Notifications = testNotificationsClient{createNotification: func(ctx context.Context, _ *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
		started <- struct{}{}
		select {
		case <-release:
			return &notificationspb.CreateNotificationResponse{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	ctx, _ := observedLoggerContext(t)
	done := make(chan error, 1)
	go func() { done <- repo.rescheduleWorkflow(ctx, lifecycleEvent(workflowsmodel.ActionReschedule)) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("rescheduleWorkflow() error = %v, want nil despite hung notification", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reschedule blocked on hung notification")
	}
	assertLockReleased(t, lock, 1)
	<-started
	// Later work on the same lane proceeds while the alert hangs: a
	// second reschedule (now recorded quiesced) also returns.
	workflow.ScheduleQuiescedAt = "2026-01-01T00:00:00Z"
	done2 := make(chan error, 1)
	go func() { done2 <- repo.rescheduleWorkflow(ctx, lifecycleEvent(workflowsmodel.ActionReschedule)) }()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("later rescheduleWorkflow() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("later work blocked behind hung notification")
	}
	close(release)
	repo.alertDispatcherFor().Wait()
}

// TestRecordScheduleQuiescedGuards covers unconfigured and
// error propagation for the authoritative state RPC, plus the applied
// outcome that gates the alert.
func TestRecordScheduleQuiescedGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	workflow := buildContractWorkflow()
	repo := &Repository{}
	if _, err := nooccurrencealert.Record(
		ctx,
		repo.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		workflow.GetGeneration(),
		"key:automatic-job",
	); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unconfigured record code = %s, want FailedPrecondition", status.Code(err))
	}
	if err := repo.alertNoOccurrenceSchedule(ctx, workflow, "workflow.test", "event-key", wallcron.ErrNoOccurrence); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unconfigured alert code = %s, want FailedPrecondition", status.Code(err))
	}
	client := &testWorkflowsClient{workflow: workflow, quiescedErr: status.Error(codes.Unavailable, "down")}
	repo = &Repository{svc: &Services{Workflows: client}}
	if _, err := nooccurrencealert.Record(
		ctx,
		repo.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		workflow.GetGeneration(),
		"key:automatic-job",
	); status.Code(err) != codes.Unavailable {
		t.Fatalf("record error code = %s, want Unavailable propagated", status.Code(err))
	}
	if len(client.quiescedCalls) != 1 {
		t.Fatalf("quiesced calls = %d, want 1", len(client.quiescedCalls))
	}
	if got := client.quiescedCalls[0].GetSchedulingIdempotencyKey(); got != "key:automatic-job" {
		t.Fatalf("scheduling key = %q, want identity passed through", got)
	}
	// Fenced outcome propagates as applied=false with no error.
	client.quiescedErr = nil
	client.quiescedNotApplied = true
	applied, err := nooccurrencealert.Record(
		ctx,
		repo.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		workflow.GetGeneration(),
		"key:automatic-job",
	)
	if err != nil || applied {
		t.Fatalf("fenced record applied=%v err=%v, want false/nil", applied, err)
	}
}

// TestRescheduleDoesNotClearRecordedQuiescence proves the worker never
// clears authoritative state itself: only a fresh automatic job insert
// clears, inside the ScheduleJob transaction, so a replayed schedule
// cannot hide a stopped chain.
func TestRescheduleDoesNotClearRecordedQuiescence(t *testing.T) {
	workflow := lifecycleWorkflow()
	workflow.ScheduleQuiescedAt = "2026-01-01T00:00:00Z"
	repo, _ := lifecycleRepository(workflow)
	client, ok := repo.svc.Workflows.(*testWorkflowsClient)
	if !ok {
		t.Fatal("workflows client is not the test fake")
	}
	repo.svc.Jobs = &testJobsClient{scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) (*jobspb.ScheduleJobResponse, error) {
		return &jobspb.ScheduleJobResponse{}, nil
	}}
	if err := repo.rescheduleWorkflow(t.Context(), lifecycleEvent(workflowsmodel.ActionReschedule)); err != nil {
		t.Fatalf("rescheduleWorkflow: %v", err)
	}
	if len(client.quiescedCalls) != 0 {
		t.Fatalf("quiesced calls = %v, want no worker-side clear", client.quiescedCalls)
	}
}

// TestAlertNoOccurrenceScheduleOutcomes covers the branches around the
// authoritative record: a record failure propagates (record retries, no
// alert), a fenced/already-accepted outcome suppresses the alert, and a
// saturated dispatcher drops it with a warning.
func TestAlertNoOccurrenceScheduleOutcomes(t *testing.T) {
	t.Parallel()
	t.Run("record failure propagates without alert", func(t *testing.T) {
		t.Parallel()
		workflow := buildContractWorkflow()
		workflow.Schedule.CronExpression = noOccurrenceExpression
		alerts := 0
		repo := &Repository{svc: &Services{
			Workflows: &testWorkflowsClient{workflow: workflow, quiescedErr: status.Error(codes.Unavailable, "down")},
			Notifications: testNotificationsClient{createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				alerts++
				return &notificationspb.CreateNotificationResponse{}, nil
			}},
		}}
		ctx, _ := observedLoggerContext(t)
		err := repo.alertNoOccurrenceSchedule(ctx, workflow, "workflow.reschedule", "event-key", wallcron.ErrNoOccurrence)
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %s, want Unavailable propagated", status.Code(err))
		}
		repo.alertDispatcherFor().Wait()
		if alerts != 0 {
			t.Fatal("alert dispatched despite record failure")
		}
	})

	t.Run("not applied suppresses alert", func(t *testing.T) {
		t.Parallel()
		workflow := buildContractWorkflow()
		workflow.Schedule.CronExpression = noOccurrenceExpression
		alerts := 0
		repo := &Repository{svc: &Services{
			Workflows: &testWorkflowsClient{workflow: workflow, quiescedNotApplied: true},
			Notifications: testNotificationsClient{createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				alerts++
				return &notificationspb.CreateNotificationResponse{}, nil
			}},
		}}
		ctx, entries := observedLoggerContext(t)
		if err := repo.alertNoOccurrenceSchedule(ctx, workflow, "workflow.reschedule", "event-key", wallcron.ErrNoOccurrence); err != nil {
			t.Fatalf("alertNoOccurrenceSchedule: %v", err)
		}
		repo.alertDispatcherFor().Wait()
		if alerts != 0 {
			t.Fatal("alert dispatched for a fenced/already-accepted outcome")
		}
		found := false
		for _, entry := range entries.All() {
			if entry.Message == "no-occurrence quiescence not applied; alert not sent" {
				found = true
			}
		}
		if !found {
			t.Fatal("not-applied alert log not found")
		}
	})

	t.Run("saturated dispatcher drops alert", func(t *testing.T) {
		t.Parallel()
		workflow := buildContractWorkflow()
		workflow.Schedule.CronExpression = noOccurrenceExpression
		alerts := 0
		repo := &Repository{svc: &Services{
			Workflows: &testWorkflowsClient{workflow: workflow},
			Notifications: testNotificationsClient{createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
				alerts++
				return &notificationspb.CreateNotificationResponse{}, nil
			}},
		}}
		repo.alertDispatcher = alertdispatch.New(0, time.Second)
		repo.alertDispatcherOnce.Do(func() {})
		ctx, entries := observedLoggerContext(t)
		if err := repo.alertNoOccurrenceSchedule(ctx, workflow, "workflow.reschedule", "event-key", wallcron.ErrNoOccurrence); err != nil {
			t.Fatalf("alertNoOccurrenceSchedule: %v", err)
		}
		if alerts != 0 {
			t.Fatal("alert dispatched despite saturated dispatcher")
		}
		found := false
		for _, entry := range entries.All() {
			if entry.Message == "no-occurrence alert dropped: alert dispatcher saturated; automatic scheduling remains quiesced" {
				found = true
			}
		}
		if !found {
			t.Fatal("saturation drop not logged")
		}
	})
}

// TestAlertSuppressedWhenSchedulingRecoveredBeforeDispatch covers a
// save restoring scheduling between the applied quiescence write and
// the async alert send: the callback recheck suppresses the obsolete
// alert.
func TestAlertSuppressedWhenSchedulingRecoveredBeforeDispatch(t *testing.T) {
	t.Parallel()
	workflow := buildContractWorkflow()
	workflow.Schedule.CronExpression = noOccurrenceExpression
	alerts := 0
	repo := &Repository{svc: &Services{
		Workflows: &testWorkflowsClient{workflow: workflow, recoveredAfterQuiesce: true},
		Notifications: testNotificationsClient{createNotification: func(context.Context, *notificationspb.CreateNotificationRequest) (*notificationspb.CreateNotificationResponse, error) {
			alerts++
			return &notificationspb.CreateNotificationResponse{}, nil
		}},
	}}
	ctx, _ := observedLoggerContext(t)
	if err := repo.alertNoOccurrenceSchedule(ctx, workflow, "workflow.reschedule", "event-key", wallcron.ErrNoOccurrence); err != nil {
		t.Fatalf("alertNoOccurrenceSchedule: %v", err)
	}
	repo.alertDispatcherFor().Wait()
	if alerts != 0 {
		t.Fatal("obsolete alert sent after scheduling recovered")
	}
}

func alertCountingRepo(client *testWorkflowsClient, alerts *int) *Repository {
	return &Repository{svc: &Services{
		Workflows: client,
		Notifications: testNotificationsClient{
			createNotification: func(
				context.Context,
				*notificationspb.CreateNotificationRequest,
			) (*notificationspb.CreateNotificationResponse, error) {
				*alerts++
				return &notificationspb.CreateNotificationResponse{}, nil
			},
		},
	}}
}

func TestAlertSuppressedWhenTerminatedOrDeletedBeforeDispatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		client *testWorkflowsClient
		want   int
	}{
		{"terminated", &testWorkflowsClient{terminatedAfterQuiesce: true}, 0},
		{"deleted", &testWorkflowsClient{deletedAfterQuiesce: true}, 0},
		{
			"transient fails open",
			&testWorkflowsClient{metadataErrAfterQuiesce: status.Error(codes.Unavailable, "down")},
			1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workflow := buildContractWorkflow()
			workflow.Schedule.CronExpression = noOccurrenceExpression
			tc.client.workflow = workflow
			alerts := 0
			repo := alertCountingRepo(tc.client, &alerts)
			ctx, _ := observedLoggerContext(t)
			err := repo.alertNoOccurrenceSchedule(
				ctx, workflow, "workflow.reschedule", "event-key", wallcron.ErrNoOccurrence,
			)
			if err != nil {
				t.Fatalf("alertNoOccurrenceSchedule: %v", err)
			}
			repo.alertDispatcherFor().Wait()
			if alerts != tc.want {
				t.Fatalf("alerts = %d, want %d", alerts, tc.want)
			}
		})
	}
}

// TestNextCronOccurrencePinsWallcronSeam pins the occurrence instants
// Chronoverse depends on at the wallcron seam, so a dependency bump
// that changes fold, gap or calendar behavior fails here even though
// wallcron's own tests do not run in this repository.
func TestNextCronOccurrencePinsWallcronSeam(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		expression string
		timezone   string
		after      string
		want       string
	}{
		{"fixed time in fold runs once", "30 1 * * *", "America/New_York", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z"},
		{"cadence in fold runs in both passes", "*/5 1 * * *", "America/New_York", "2026-11-01T05:59:00Z", "2026-11-01T06:00:00Z"},
		{"gap time is skipped", "30 2 * * *", "Australia/Sydney", "2026-10-03T15:00:00Z", "2026-10-04T15:30:00Z"},
		{"skipped calendar date is omitted", "0 0 30 12 *", "Pacific/Apia", "2011-12-29T11:00:00Z", "2012-12-29T10:00:00Z"},
		{"fixed time in half-hour fold runs once", "45 1 * * *", "Australia/Lord_Howe", "2026-04-04T14:45:00Z", "2026-04-05T15:15:00Z"},
		{"cadence in half-hour fold runs in both passes", "*/15 1 * * *", "Australia/Lord_Howe", "2026-04-04T14:59:00Z", "2026-04-04T15:00:00Z"},
		{"leap day crosses non-leap century", "0 0 29 2 *", "UTC", "2096-03-01T00:00:00Z", "2104-02-29T00:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			after, err := time.Parse(time.RFC3339, tc.after)
			if err != nil {
				t.Fatalf("parse after: %v", err)
			}
			got, err := nextCronOccurrence(
				&workflowspb.Schedule{CronExpression: tc.expression, Timezone: tc.timezone}, after,
			)
			if err != nil || got != tc.want {
				t.Fatalf("nextCronOccurrence(%q, %q, %s) = %q, %v; want %q",
					tc.expression, tc.timezone, tc.after, got, err, tc.want)
			}
		})
	}
}
