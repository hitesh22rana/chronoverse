//nolint:testpackage // Behavioral tests drive the unexported best-effort alert.
package executor

import (
	"context"
	"testing"
	"time"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/alertdispatch"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	"github.com/hitesh22rana/chronoverse/internal/pkg/nooccurrencealert"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// TestAlertNoOccurrenceScheduleBestEffort proves the executor quiesce
// alert is one direct, deterministic attempt and nothing more: success
// (or an already-recorded alert) logs nothing, while a direct failure
// or a missing notifications client is logged with the schedule
// identity and dropped — no event is published for a retry, matching
// the best-effort notification contract on the build/reschedule paths.
func TestAlertNoOccurrenceScheduleBestEffort(t *testing.T) {
	t.Parallel()

	cases := []noOccurrenceAlertCase{
		{name: "direct success", configured: true, wantDirect: 1},
		{
			name:       "already recorded alert deduplicates",
			configured: true,
			notifyErr:  status.Error(codes.AlreadyExists, "idempotency key was already used with a different request"),
			wantDirect: 1,
		},
		{
			name:        "direct failure is logged and dropped",
			configured:  true,
			notifyErr:   status.Error(codes.Unavailable, "notifications unavailable"),
			wantDirect:  1,
			wantMessage: "no-occurrence alert failed; automatic scheduling remains quiesced",
		},
		{
			name:        "notifications not configured is logged and dropped",
			wantMessage: "no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced",
		},
		{
			name:        "no services is logged and dropped",
			svcNil:      true,
			wantMessage: "no-occurrence alert not sent: notifications service is not configured; automatic scheduling remains quiesced",
		},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runNoOccurrenceAlertCase(t, tc)
		})
	}
}

// noOccurrenceAlertCase is one best-effort alert scenario: the direct
// attempt's configuration and outcome, and the log it must produce.
type noOccurrenceAlertCase struct {
	name        string
	svcNil      bool
	configured  bool
	notifyErr   error
	wantDirect  int
	wantMessage string
}

//nolint:gocyclo // Table-driven alert outcomes.
func runNoOccurrenceAlertCase(t *testing.T, tc *noOccurrenceAlertCase) {
	t.Helper()

	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id:         claimedWorkflowID,
		UserId:     "user-1",
		Name:       "nightly-report",
		Schedule:   &workflowspb.Schedule{CronExpression: "0 0 30 2 *", Timezone: "UTC"},
		Generation: 7,
	}
	notifications := &scriptedNotificationsClient{}
	if tc.notifyErr != nil {
		notifications.create = func(context.Context, *notificationspb.CreateNotificationRequest) error {
			return tc.notifyErr
		}
	}
	current := &workflowspb.GetWorkflowMetadataResponse{
		Id: workflow.GetId(), UserId: workflow.GetUserId(), Generation: workflow.GetGeneration(),
		ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
	}
	repo := &Repository{svc: &Services{Workflows: &scriptedWorkflowsClient{metadataFlow: current}}}
	if !tc.svcNil {
		if tc.configured {
			repo.svc.Notifications = notifications
		}
	}

	provider := sdklog.NewLoggerProvider()
	t.Cleanup(func() {
		if err := provider.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("shutdown log provider: %v", err)
		}
	})
	ctx, logger := loggerpkg.Init(t.Context(), "executor-no-occurrence-alert-test", provider)
	core, entries := observer.New(zap.InfoLevel)
	*logger = *logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))

	if err := repo.alertNoOccurrenceSchedule(ctx, claimedJobID, workflow, workflow.GetGeneration()); err != nil {
		t.Fatalf("alertNoOccurrenceSchedule() error = %v, want nil", err)
	}
	repo.alertDispatcherFor().Wait()

	alerts := notifications.recorded()
	if len(alerts) != tc.wantDirect {
		t.Fatalf("direct alert attempts = %d, want %d", len(alerts), tc.wantDirect)
	}
	if tc.wantDirect == 1 {
		wantKey := idempotency.WorkflowNotificationEventKey(claimedWorkflowID, noOccurrenceAlertTitle, "job:"+claimedJobID)
		if got := alerts[0].GetIdempotencyKey(); got != wantKey {
			t.Fatalf("direct alert idempotency key = %q, want deterministic %q", got, wantKey)
		}
	}

	logged := entries.All()
	if len(logged) == 0 || logged[0].Message != "cron schedule has no occurrence; automatic scheduling quiesced" {
		t.Fatalf("first log = %v, want applied quiescence warning", logged)
	}
	if tc.wantMessage == "" {
		if len(logged) != 1 {
			t.Fatalf("log entries = %d, want only quiescence warning: %v", len(logged), logged)
		}
		return
	}
	if len(logged) != 2 {
		t.Fatalf("log entries = %d, want quiescence + dropped-alert warnings: %v", len(logged), logged)
	}
	entry := logged[1]
	if entry.Level != zap.WarnLevel || entry.Message != tc.wantMessage {
		t.Fatalf("log entry = %s %q, want Warn %q", entry.Level, entry.Message, tc.wantMessage)
	}
	fields := entry.ContextMap()
	if fields["workflow_id"] != claimedWorkflowID || fields["job_id"] != claimedJobID {
		t.Fatalf("log identity fields = %v, want workflow %q job %q", fields, claimedWorkflowID, claimedJobID)
	}
}

// TestAlertHungNotificationDoesNotBlockCaller proves dispatch is async:
// alertNoOccurrenceSchedule returns while CreateNotification hangs, and
// the recorded quiescence call already landed.
func TestAlertHungNotificationDoesNotBlockCaller(t *testing.T) {
	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Name: "nightly-report",
		Schedule: &workflowspb.Schedule{CronExpression: "0 0 30 2 *", Timezone: "UTC"}, Generation: 7,
	}
	release := make(chan struct{})
	notifications := &scriptedNotificationsClient{create: func(ctx context.Context, _ *notificationspb.CreateNotificationRequest) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	workflows := &scriptedWorkflowsClient{}
	repo := &Repository{svc: &Services{Workflows: workflows, Notifications: notifications}}
	done := make(chan error, 1)
	go func() { done <- repo.alertNoOccurrenceSchedule(t.Context(), claimedJobID, workflow, 7) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("alertNoOccurrenceSchedule() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("alert blocked caller on hung notification")
	}
	if len(workflows.quiescedCalls) != 1 || workflows.quiescedCalls[0].GetSchedulingIdempotencyKey() == "" {
		t.Fatalf("quiesced calls = %v, want one record", workflows.quiescedCalls)
	}
	close(release)
	repo.alertDispatcherFor().Wait()
}

// TestRecordScheduleQuiescedGuards covers executor state RPC
// guards and the applied outcome that gates the alert.
func TestRecordScheduleQuiescedGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	workflow := &workflowspb.GetWorkflowMetadataResponse{Id: claimedWorkflowID, UserId: "user-1", Generation: 7, ScheduleQuiescedAt: "2026-01-01T00:00:00Z"}
	repo := &Repository{}
	if _, err := nooccurrencealert.Record(
		ctx,
		repo.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		7,
		idempotency.AutomaticScheduleEventKey("job:"+idempotency.CanonicalUUIDText(claimedJobID)),
	); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unconfigured record code = %s", status.Code(err))
	}
	if err := repo.alertNoOccurrenceSchedule(ctx, claimedJobID, workflow, 7); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unconfigured alert code = %s", status.Code(err))
	}
	client := &scriptedWorkflowsClient{quiescedErr: status.Error(codes.Unavailable, "down")}
	repo = &Repository{svc: &Services{Workflows: client}}
	if _, err := nooccurrencealert.Record(
		ctx,
		repo.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		7,
		idempotency.AutomaticScheduleEventKey("job:"+idempotency.CanonicalUUIDText(claimedJobID)),
	); status.Code(err) != codes.Unavailable {
		t.Fatalf("record error code = %s", status.Code(err))
	}
	client.quiescedErr = nil
	client.quiescedNotApplied = true
	applied, err := nooccurrencealert.Record(
		ctx,
		repo.workflowsClient(),
		workflow.GetId(),
		workflow.GetUserId(),
		7,
		idempotency.AutomaticScheduleEventKey("job:"+idempotency.CanonicalUUIDText(claimedJobID)),
	)
	if err != nil || applied {
		t.Fatalf("fenced record applied=%v err=%v, want false/nil", applied, err)
	}
	wantKey := idempotency.AutomaticScheduleEventKey("job:" + idempotency.CanonicalUUIDText(claimedJobID))
	if got := client.quiescedCalls[len(client.quiescedCalls)-1].GetSchedulingIdempotencyKey(); got != wantKey {
		t.Fatalf("scheduling key = %q, want %q", got, wantKey)
	}
}

// TestScheduleNextDoesNotClearRecordedQuiescence proves the executor
// never clears authoritative state itself: only a fresh successor
// insert clears, inside the ScheduleJob transaction.
func TestScheduleNextDoesNotClearRecordedQuiescence(t *testing.T) {
	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Schedule: &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"}, Generation: 7, ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
	}
	workflows := &scriptedWorkflowsClient{}
	repo := &Repository{svc: &Services{
		Workflows: workflows,
		Jobs:      &scriptedJobsClient{log: &jobsCallLog{}},
	}}
	claim := claimedJob(1)
	if err := repo.scheduleNextAutomaticJob(t.Context(), claim, workflow, time.Now(), 7); err != nil {
		t.Fatalf("scheduleNextAutomaticJob: %v", err)
	}
	if len(workflows.quiescedCalls) != 0 {
		t.Fatalf("quiesced calls = %v, want no worker-side clear", workflows.quiescedCalls)
	}
}

// TestAlertNoOccurrenceScheduleOutcomes covers the branches around the
// authoritative record: a record failure propagates (claim retries, no
// alert), a fenced/already-accepted outcome suppresses the alert, and a
// saturated dispatcher drops it with a warning.
func TestAlertNoOccurrenceScheduleOutcomes(t *testing.T) {
	t.Parallel()
	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Name: "nightly-report",
		Schedule: &workflowspb.Schedule{CronExpression: "0 0 30 2 *", Timezone: "UTC"}, Generation: 7,
	}

	t.Run("record failure propagates without alert", func(t *testing.T) {
		t.Parallel()
		notifications := &scriptedNotificationsClient{}
		repo := &Repository{svc: &Services{
			Workflows:     &scriptedWorkflowsClient{quiescedErr: status.Error(codes.Unavailable, "down")},
			Notifications: notifications,
		}}
		err := repo.alertNoOccurrenceSchedule(t.Context(), claimedJobID, workflow, 7)
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("code = %s, want Unavailable propagated", status.Code(err))
		}
		repo.alertDispatcherFor().Wait()
		if len(notifications.recorded()) != 0 {
			t.Fatal("alert dispatched despite record failure")
		}
	})

	t.Run("not applied suppresses alert", func(t *testing.T) {
		t.Parallel()
		notifications := &scriptedNotificationsClient{}
		repo := &Repository{svc: &Services{
			Workflows:     &scriptedWorkflowsClient{quiescedNotApplied: true},
			Notifications: notifications,
		}}
		if err := repo.alertNoOccurrenceSchedule(t.Context(), claimedJobID, workflow, 7); err != nil {
			t.Fatalf("alertNoOccurrenceSchedule: %v", err)
		}
		repo.alertDispatcherFor().Wait()
		if len(notifications.recorded()) != 0 {
			t.Fatal("alert dispatched for a fenced/already-accepted outcome")
		}
	})

	t.Run("saturated dispatcher drops alert", func(t *testing.T) {
		t.Parallel()
		notifications := &scriptedNotificationsClient{}
		repo := &Repository{svc: &Services{
			Workflows:     &scriptedWorkflowsClient{},
			Notifications: notifications,
		}}
		repo.alertDispatcher = alertdispatch.New(0, time.Second)
		repo.alertDispatcherOnce.Do(func() {})
		if err := repo.alertNoOccurrenceSchedule(t.Context(), claimedJobID, workflow, 7); err != nil {
			t.Fatalf("alertNoOccurrenceSchedule: %v", err)
		}
		if len(notifications.recorded()) != 0 {
			t.Fatal("alert dispatched despite saturated dispatcher")
		}
	})
}

// TestScheduleNextAlreadyExistsDoesNotClear proves the already-accepted
// successor path neither clears quiescence nor fails: a replay creates
// no job, so recorded stopped state must survive it.
func TestScheduleNextAlreadyExistsDoesNotClear(t *testing.T) {
	t.Parallel()
	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Schedule: &workflowspb.Schedule{CronExpression: "*/5 * * * *", Timezone: "UTC"}, Generation: 7, ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
	}
	repo := &Repository{svc: &Services{
		Workflows: &scriptedWorkflowsClient{quiescedErr: status.Error(codes.Unavailable, "down")},
		Jobs: &scriptedJobsClient{log: &jobsCallLog{}, scheduleJob: func(context.Context, *jobspb.ScheduleJobRequest) error {
			return status.Error(codes.AlreadyExists, "successor already accepted")
		}},
	}}
	workflows, ok := repo.svc.Workflows.(*scriptedWorkflowsClient)
	if !ok {
		t.Fatal("workflows client is not the scripted fake")
	}
	err := repo.scheduleNextAutomaticJob(t.Context(), claimedJob(1), workflow, time.Now(), 7)
	if err != nil {
		t.Fatalf("scheduleNextAutomaticJob: %v, want nil for already-accepted successor", err)
	}
	if len(workflows.quiescedCalls) != 0 {
		t.Fatalf("quiesced calls = %v, want no worker-side clear", workflows.quiescedCalls)
	}
}

// TestAlertNoOccurrenceScheduleSuppressedAfterRecovery covers scheduling
// restored between the quiescence write and the async dispatch.
func TestAlertNoOccurrenceScheduleSuppressedAfterRecovery(t *testing.T) {
	t.Parallel()
	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Name: "nightly-report",
		Schedule: &workflowspb.Schedule{CronExpression: "0 0 30 2 *", Timezone: "UTC"}, Generation: 7,
		ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
	}
	notifications := &scriptedNotificationsClient{}
	recovered := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Generation: 8,
	}
	repo := &Repository{svc: &Services{
		Workflows:     &scriptedWorkflowsClient{metadataFlow: recovered},
		Notifications: notifications,
	}}
	if err := repo.alertNoOccurrenceSchedule(t.Context(), claimedJobID, workflow, 7); err != nil {
		t.Fatalf("alertNoOccurrenceSchedule: %v", err)
	}
	repo.alertDispatcherFor().Wait()
	if len(notifications.recorded()) != 0 {
		t.Fatal("obsolete alert sent after scheduling recovered")
	}
}

func TestAlertNoOccurrenceScheduleSuppressedWhenTerminatedOrDeleted(t *testing.T) {
	t.Parallel()
	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Name: "nightly",
		Schedule: &workflowspb.Schedule{CronExpression: "0 0 30 2 *", Timezone: "UTC"}, Generation: 7,
		ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
	}
	terminated := &workflowspb.GetWorkflowMetadataResponse{
		Id: claimedWorkflowID, UserId: "user-1", Generation: 7,
		ScheduleQuiescedAt: "2026-01-01T00:00:00Z",
		TerminatedAt:       "2026-01-02T00:00:00Z",
	}
	cases := []struct {
		name   string
		client *scriptedWorkflowsClient
		want   int
	}{
		{"terminated", &scriptedWorkflowsClient{metadataFlow: terminated}, 0},
		{"deleted", &scriptedWorkflowsClient{failure: status.Error(codes.NotFound, "gone")}, 0},
		{"transient fails open", &scriptedWorkflowsClient{failure: status.Error(codes.Unavailable, "down")}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			notifications := &scriptedNotificationsClient{}
			repo := &Repository{svc: &Services{Workflows: tc.client, Notifications: notifications}}
			if err := repo.alertNoOccurrenceSchedule(t.Context(), claimedJobID, workflow, 7); err != nil {
				t.Fatalf("alertNoOccurrenceSchedule: %v", err)
			}
			repo.alertDispatcherFor().Wait()
			if got := len(notifications.recorded()); got != tc.want {
				t.Fatalf("alerts = %d, want %d", got, tc.want)
			}
		})
	}
}
