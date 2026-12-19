//nolint:testpackage // Behavioral tests drive the unexported best-effort alert.
package executor

import (
	"context"
	"testing"

	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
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

func runNoOccurrenceAlertCase(t *testing.T, tc *noOccurrenceAlertCase) {
	t.Helper()

	workflow := &workflowspb.GetWorkflowMetadataResponse{
		Id:             claimedWorkflowID,
		UserId:         "user-1",
		Name:           "nightly-report",
		CronExpression: "0 0 30 2 *",
		Timezone:       "UTC",
		Generation:     7,
	}
	notifications := &scriptedNotificationsClient{}
	if tc.notifyErr != nil {
		notifications.create = func(context.Context, *notificationspb.CreateNotificationRequest) error {
			return tc.notifyErr
		}
	}
	repo := &Repository{}
	if !tc.svcNil {
		repo.svc = &Services{}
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

	repo.alertNoOccurrenceSchedule(ctx, claimedJobID, workflow)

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
	if tc.wantMessage == "" {
		if len(logged) != 0 {
			t.Fatalf("log entries = %d, want none on alert success: %v", len(logged), logged)
		}
		return
	}
	if len(logged) != 1 {
		t.Fatalf("log entries = %d, want exactly the dropped-alert warning: %v", len(logged), logged)
	}
	entry := logged[0]
	if entry.Level != zap.WarnLevel || entry.Message != tc.wantMessage {
		t.Fatalf("log entry = %s %q, want Warn %q", entry.Level, entry.Message, tc.wantMessage)
	}
	fields := entry.ContextMap()
	if fields["workflow_id"] != claimedWorkflowID || fields["job_id"] != claimedJobID {
		t.Fatalf("log identity fields = %v, want workflow %q job %q", fields, claimedWorkflowID, claimedJobID)
	}
}
