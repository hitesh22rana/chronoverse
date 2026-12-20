package nooccurrencealert_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/nooccurrencealert"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

type fakeWorkflows struct {
	workflowspb.WorkflowsServiceClient
	applied      bool
	recordErr    error
	recordReq    *workflowspb.SetWorkflowScheduleQuiescedRequest
	current      *workflowspb.GetWorkflowMetadataResponse
	recheckErr   error
	recheckReq   *workflowspb.GetWorkflowMetadataRequest
	recheckCalls int
}

func (f *fakeWorkflows) SetWorkflowScheduleQuiesced(
	_ context.Context,
	req *workflowspb.SetWorkflowScheduleQuiescedRequest,
	_ ...grpc.CallOption,
) (*workflowspb.SetWorkflowScheduleQuiescedResponse, error) {
	f.recordReq = req
	if f.recordErr != nil {
		return nil, f.recordErr
	}
	return &workflowspb.SetWorkflowScheduleQuiescedResponse{Applied: f.applied}, nil
}

func (f *fakeWorkflows) GetWorkflowMetadata(
	_ context.Context,
	req *workflowspb.GetWorkflowMetadataRequest,
	_ ...grpc.CallOption,
) (*workflowspb.GetWorkflowMetadataResponse, error) {
	f.recheckCalls++
	f.recheckReq = req
	if f.recheckErr != nil {
		return nil, f.recheckErr
	}
	return f.current, nil
}

type fakeNotifications struct {
	notificationspb.NotificationsServiceClient
	err   error
	calls int
	req   *notificationspb.CreateNotificationRequest
}

func (f *fakeNotifications) CreateNotification(
	_ context.Context,
	req *notificationspb.CreateNotificationRequest,
	_ ...grpc.CallOption,
) (*notificationspb.CreateNotificationResponse, error) {
	f.calls++
	f.req = req
	if f.err != nil {
		return nil, f.err
	}
	return &notificationspb.CreateNotificationResponse{Id: "notification-1"}, nil
}

func testWorkflow() *workflowspb.GetWorkflowMetadataResponse {
	return &workflowspb.GetWorkflowMetadataResponse{
		Id: "workflow-1", UserId: "user-1", Name: "nightly",
		Schedule: &workflowspb.Schedule{CronExpression: "0 0 30 2 *", Timezone: "UTC"}, Generation: 7,
	}
}

func observedContext(t *testing.T) (context.Context, *observer.ObservedLogs) {
	t.Helper()
	provider := sdklog.NewLoggerProvider()
	t.Cleanup(func() {
		if err := provider.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("shutdown log provider: %v", err)
		}
	})
	ctx, logger := loggerpkg.Init(t.Context(), "nooccurrencealert-test", provider)
	core, entries := observer.New(zap.InfoLevel)
	*logger = *logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
	return ctx, entries
}

// alertParams builds Params with a counting lazy dispatcher over a
// real bounded dispatcher the test can Wait on.
func alertParams(workflows *fakeWorkflows, notifications *fakeNotifications) (nooccurrencealert.Params, *alertdispatch.Dispatcher, *int) {
	dispatcher := alertdispatch.New(32, 5*time.Second)
	dispatcherCalls := 0
	params := nooccurrencealert.Params{
		Workflows: workflows,
		Dispatcher: func() *alertdispatch.Dispatcher {
			dispatcherCalls++
			return dispatcher
		},
		Workflow:      testWorkflow(),
		Generation:    7,
		Site:          "workflow.test",
		SchedulingKey: "schedule-key",
		OccurrenceKey: "event-key",
	}
	if notifications != nil {
		params.Notifications = notifications
	}
	return params, dispatcher, &dispatcherCalls
}

func currentQuiesced() *workflowspb.GetWorkflowMetadataResponse {
	return &workflowspb.GetWorkflowMetadataResponse{
		Id: "workflow-1", UserId: "user-1", Generation: 7,
		ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
	}
}

func TestRecord(t *testing.T) {
	t.Parallel()
	if _, err := nooccurrencealert.Record(t.Context(), nil, "workflow-1", "user-1", 7, "key"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Record(nil client) code = %s, want FailedPrecondition", status.Code(err))
	}

	recordErr := status.Error(codes.Unavailable, "workflows unavailable")
	workflows := &fakeWorkflows{recordErr: recordErr}
	applied, err := nooccurrencealert.Record(t.Context(), workflows, "workflow-1", "user-1", 7, "schedule-key")
	if applied || !errors.Is(err, recordErr) {
		t.Fatalf("Record(error) = %v, %v; want false, propagated error", applied, err)
	}
	req := workflows.recordReq
	if req.GetId() != "workflow-1" || req.GetUserId() != "user-1" || req.GetGeneration() != 7 ||
		req.GetSchedulingIdempotencyKey() != "schedule-key" {
		t.Fatalf("record request = %v, want exact identity and key", req)
	}

	for _, want := range []bool{true, false} {
		applied, err := nooccurrencealert.Record(t.Context(), &fakeWorkflows{applied: want}, "workflow-1", "user-1", 7, "key")
		if err != nil || applied != want {
			t.Fatalf("Record(applied=%v) = %v, %v", want, applied, err)
		}
	}
}

func TestAlertRecordFailureAndNotApplied(t *testing.T) {
	t.Parallel()
	ctx, entries := observedContext(t)
	recordErr := status.Error(codes.Unavailable, "workflows unavailable")
	notifications := &fakeNotifications{}
	params, _, dispatcherCalls := alertParams(&fakeWorkflows{recordErr: recordErr}, notifications)
	if err := nooccurrencealert.Alert(ctx, &params); !errors.Is(err, recordErr) {
		t.Fatalf("Alert(record error) = %v, want propagated", err)
	}
	if *dispatcherCalls != 0 || notifications.calls != 0 || entries.Len() != 0 {
		t.Fatalf("record failure dispatched/logged: dispatcher=%d notifications=%d logs=%d",
			*dispatcherCalls, notifications.calls, entries.Len())
	}

	params, _, dispatcherCalls = alertParams(&fakeWorkflows{applied: false}, notifications)
	if err := nooccurrencealert.Alert(ctx, &params); err != nil {
		t.Fatalf("Alert(not applied) = %v, want nil", err)
	}
	if *dispatcherCalls != 0 || notifications.calls != 0 {
		t.Fatalf("not-applied alert dispatched: dispatcher=%d notifications=%d", *dispatcherCalls, notifications.calls)
	}
	logged := entries.All()
	if len(logged) != 1 || logged[0].Message != "no-occurrence quiescence not applied; alert not sent" {
		t.Fatalf("logs = %v, want one not-applied line", logged)
	}
	fields := logged[0].ContextMap()
	if fields["site"] != "workflow.test" || fields["workflow_id"] != "workflow-1" ||
		fields["workflow_generation"] != int64(7) {
		t.Fatalf("not-applied fields = %v, want site/workflow/generation", fields)
	}
	if _, ok := fields["job_id"]; ok {
		t.Fatalf("workflow-site log carries job_id: %v", fields)
	}
}

func TestAlertWithoutNotificationsExecutorIdentity(t *testing.T) {
	t.Parallel()
	ctx, entries := observedContext(t)
	params, _, dispatcherCalls := alertParams(&fakeWorkflows{applied: true}, nil)
	params.Site = "executor.schedule_next_automatic_job"
	params.JobID = "job-1"
	if err := nooccurrencealert.Alert(ctx, &params); err != nil {
		t.Fatalf("Alert(no notifications) = %v, want nil", err)
	}
	if *dispatcherCalls != 0 {
		t.Fatalf("dispatcher resolved %d times without notifications, want lazy 0", *dispatcherCalls)
	}
	logged := entries.All()
	if len(logged) != 2 {
		t.Fatalf("logs = %v, want quiesced + not-configured warnings", logged)
	}
	quiesced := logged[0].ContextMap()
	if logged[0].Message != "cron schedule has no occurrence; automatic scheduling quiesced" ||
		quiesced["job_id"] != "job-1" || quiesced["workflow_generation"] != int64(7) ||
		quiesced["cron_expression"] != "0 0 30 2 *" || quiesced["timezone"] != "UTC" {
		t.Fatalf("quiesced log = %q %v", logged[0].Message, quiesced)
	}
	if _, ok := quiesced["error"]; ok {
		t.Fatalf("executor quiesced log carries cause error: %v", quiesced)
	}
	notConfigured := logged[1].ContextMap()
	if logged[1].Message != "no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced" ||
		notConfigured["job_id"] != "job-1" || notConfigured["cron_expression"] != "0 0 30 2 *" {
		t.Fatalf("not-configured log = %q %v", logged[1].Message, notConfigured)
	}
	if _, ok := notConfigured["workflow_generation"]; ok {
		t.Fatalf("executor not-configured log carries generation: %v", notConfigured)
	}
}

func TestAlertSaturatedDispatcher(t *testing.T) {
	t.Parallel()
	ctx, entries := observedContext(t)
	notifications := &fakeNotifications{}
	params, _, _ := alertParams(&fakeWorkflows{applied: true, current: currentQuiesced()}, notifications)
	params.Dispatcher = func() *alertdispatch.Dispatcher { return alertdispatch.New(0, time.Second) }
	params.Cause = errors.New("no occurrence")
	if err := nooccurrencealert.Alert(ctx, &params); err != nil {
		t.Fatalf("Alert(saturated) = %v, want nil", err)
	}
	if notifications.calls != 0 {
		t.Fatalf("saturated dispatcher sent %d notifications, want 0", notifications.calls)
	}
	logged := entries.All()
	if len(logged) != 2 || logged[1].Message != "no-occurrence alert dropped: alert dispatcher saturated; automatic scheduling remains quiesced" {
		t.Fatalf("logs = %v, want quiesced + dropped warnings", logged)
	}
	if got := logged[0].ContextMap()["error"]; got != "no occurrence" {
		t.Fatalf("quiesced log error = %v, want cause", got)
	}
}

func TestAlertSendsDeterministicNotification(t *testing.T) {
	t.Parallel()
	ctx, entries := observedContext(t)
	workflows := &fakeWorkflows{applied: true, current: currentQuiesced()}
	notifications := &fakeNotifications{}
	params, dispatcher, dispatcherCalls := alertParams(workflows, notifications)
	if err := nooccurrencealert.Alert(ctx, &params); err != nil {
		t.Fatalf("Alert = %v, want nil", err)
	}
	dispatcher.Wait()
	if *dispatcherCalls != 1 || workflows.recheckCalls != 1 || notifications.calls != 1 {
		t.Fatalf("dispatcher=%d recheck=%d notifications=%d, want 1 each",
			*dispatcherCalls, workflows.recheckCalls, notifications.calls)
	}
	if workflows.recheckReq.GetId() != "workflow-1" || workflows.recheckReq.GetUserId() != "user-1" {
		t.Fatalf("recheck request = %v, want workflow identity", workflows.recheckReq)
	}
	assertNotificationRequest(t, notifications.req)
	if entries.Len() != 1 {
		t.Fatalf("logs = %v, want only the quiesced warning", entries.All())
	}
}

func TestAlertRecheckSuppressesStaleQuiescence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		current    *workflowspb.GetWorkflowMetadataResponse
		recheckErr error
	}{
		{name: "deleted", recheckErr: status.Error(codes.NotFound, "workflow not found")},
		{name: "generation moved", current: &workflowspb.GetWorkflowMetadataResponse{Generation: 8, ScheduleQuiescedAt: "2026-01-01T00:00:00Z"}},
		{name: "marker cleared", current: &workflowspb.GetWorkflowMetadataResponse{Generation: 7}},
		{name: "terminated", current: &workflowspb.GetWorkflowMetadataResponse{Generation: 7, ScheduleQuiescedAt: "2026-01-01T00:00:00Z", TerminatedAt: "2026-01-02T00:00:00Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, entries := observedContext(t)
			notifications := &fakeNotifications{}
			params, dispatcher, _ := alertParams(
				&fakeWorkflows{applied: true, current: tc.current, recheckErr: tc.recheckErr}, notifications,
			)
			if err := nooccurrencealert.Alert(ctx, &params); err != nil {
				t.Fatalf("Alert = %v, want nil", err)
			}
			dispatcher.Wait()
			if notifications.calls != 0 {
				t.Fatalf("stale quiescence sent %d notifications, want 0", notifications.calls)
			}
			logged := entries.All()
			if len(logged) != 2 || logged[1].Message != "no-occurrence alert not sent: quiesced state no longer current" {
				t.Fatalf("logs = %v, want quiesced + not-sent lines", logged)
			}
		})
	}
}

func TestAlertSendOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		recheckErr error
		sendErr    error
		wantLogs   int
	}{
		// A failed recheck does not suppress: the alert is
		// historical-worded and best-effort.
		{name: "recheck failure still sends", recheckErr: status.Error(codes.Unavailable, "workflows unavailable"), wantLogs: 1},
		{name: "already exists is complete", sendErr: status.Error(codes.AlreadyExists, "already recorded"), wantLogs: 1},
		{name: "send failure logged and dropped", sendErr: status.Error(codes.Unavailable, "notifications unavailable"), wantLogs: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, entries := observedContext(t)
			notifications := &fakeNotifications{err: tc.sendErr}
			params, dispatcher, _ := alertParams(
				&fakeWorkflows{applied: true, current: currentQuiesced(), recheckErr: tc.recheckErr}, notifications,
			)
			if err := nooccurrencealert.Alert(ctx, &params); err != nil {
				t.Fatalf("Alert = %v, want nil", err)
			}
			dispatcher.Wait()
			if notifications.calls != 1 {
				t.Fatalf("notifications = %d, want 1 attempt", notifications.calls)
			}
			logged := entries.All()
			if len(logged) != tc.wantLogs {
				t.Fatalf("logs = %v, want %d lines", logged, tc.wantLogs)
			}
			if tc.wantLogs == 2 {
				fields := logged[1].ContextMap()
				if logged[1].Message != "no-occurrence alert failed; automatic scheduling remains quiesced" ||
					fields["error_code"] != "Unavailable" || fields["workflow_generation"] != int64(7) {
					t.Fatalf("failure log = %q %v", logged[1].Message, fields)
				}
			}
		})
	}
}

func assertNotificationRequest(t *testing.T, req *notificationspb.CreateNotificationRequest) {
	t.Helper()
	wantKey := idempotency.WorkflowNotificationEventKey("workflow-1", nooccurrencealert.Title, "event-key")
	if req.GetUserId() != "user-1" || req.GetKind() != "WEB_ALERT" || req.GetIdempotencyKey() != wantKey {
		t.Fatalf("notification = %v, want user/kind/key %q", req, wantKey)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(req.GetPayload()), &payload); err != nil {
		t.Fatalf("payload not JSON: %v", err)
	}
	wantMessage := "Workflow 'nightly' had a cron schedule (0 0 30 2 * in UTC) with no future occurrence, so automatic scheduling stopped at that time. " +
		"Check the workflow's current status; if it is still stopped, update the schedule to resume automatic runs."
	if payload["title"] != nooccurrencealert.Title || payload["message"] != wantMessage ||
		payload["entity_id"] != "workflow-1" || payload["entity_type"] != "WORKFLOW" {
		t.Fatalf("payload = %v, want title/message/entity preserved", payload)
	}
}
