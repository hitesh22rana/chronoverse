//nolint:testpackage // Behavioral tests drive the unexported alert fallback.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/twmb/franz-go/pkg/kgo"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	"github.com/hitesh22rana/chronoverse/internal/pkg/kafka"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	notificationspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/notifications"
	workflowspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/workflows"
)

// recordingWorkflowProducer records every record the alert fallback
// publishes and leaves the broker outcome to the test.
type recordingWorkflowProducer struct {
	mu            sync.Mutex
	records       []*kgo.Record
	err           error
	sawDeadline   bool
	publishCtxErr error
}

func (p *recordingWorkflowProducer) ProduceSync(ctx context.Context, records ...*kgo.Record) kgo.ProduceResults {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, p.sawDeadline = ctx.Deadline()
	p.publishCtxErr = ctx.Err()
	p.records = append(p.records, records...)
	results := make(kgo.ProduceResults, len(records))
	for i, record := range records {
		results[i] = kgo.ProduceResult{Record: record, Err: p.err}
	}
	return results
}

func (p *recordingWorkflowProducer) recorded() []*kgo.Record {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*kgo.Record(nil), p.records...)
}

// assertRescheduleRecord proves exactly one deterministic RESCHEDULE
// event was published to the workflows topic, keyed by workflow ID,
// carrying the job occurrence identity as its event key (so the
// workflow worker's alert and automatic-schedule keys coincide with
// the executor's direct attempt) and the workflow generation (so a
// superseding update fences the retry off as stale).
func assertRescheduleRecord(t *testing.T, records []*kgo.Record, wantGeneration int64) {
	t.Helper()

	if len(records) != 1 {
		t.Fatalf("published records = %d, want exactly 1 reschedule event", len(records))
	}
	record := records[0]
	if record.Topic != kafka.TopicWorkflows {
		t.Fatalf("record topic = %q, want %q", record.Topic, kafka.TopicWorkflows)
	}
	if string(record.Key) != claimedWorkflowID {
		t.Fatalf("record key = %q, want workflow id %q", record.Key, claimedWorkflowID)
	}
	var event workflowsmodel.WorkflowEvent
	if err := json.Unmarshal(record.Value, &event); err != nil {
		t.Fatalf("record value is not a workflow event JSON payload: %v", err)
	}
	want := workflowsmodel.WorkflowEvent{
		EventKey:   "job:" + claimedJobID,
		ID:         claimedWorkflowID,
		UserID:     "user-1",
		Action:     workflowsmodel.ActionReschedule,
		Generation: wantGeneration,
		JobID:      claimedJobID,
	}
	if event != want {
		t.Fatalf("published event = %+v, want %+v", event, want)
	}
}

// TestAlertNoOccurrenceScheduleFallback proves the executor quiesce
// alert is durable on every path short of a double failure: a direct
// success (or an already-recorded alert) publishes nothing, while a
// direct failure or a missing notifications client publishes the
// deterministic RESCHEDULE event the workflow worker retries the
// alert from. Only a publish failure on top of the direct failure
// loses the alert, and that is logged at error level.
func TestAlertNoOccurrenceScheduleFallback(t *testing.T) {
	t.Parallel()

	cases := []noOccurrenceAlertCase{
		{
			name: "direct success publishes nothing", configured: true, generation: 7,
			wantDirect: 1,
		},
		{
			name:       "already recorded alert publishes nothing",
			configured: true,
			notifyErr:  status.Error(codes.AlreadyExists, "idempotency key was already used with a different request"),
			generation: 7,
			wantDirect: 1,
		},
		{
			name:           "direct failure publishes reschedule for durable retry",
			configured:     true,
			notifyErr:      status.Error(codes.Unavailable, "notifications unavailable"),
			cancelParent:   true,
			generation:     7,
			wantDirect:     1,
			wantPublishes:  1,
			wantGeneration: 7,
			wantMessages: []string{
				"no-occurrence alert failed; publishing reschedule event for durable retry",
				"published reschedule event to retry no-occurrence alert durably",
			},
			wantLevels: []zapcore.Level{zap.WarnLevel, zap.InfoLevel},
		},
		{
			name:           "direct failure and publish failure logs the lost alert",
			configured:     true,
			notifyErr:      status.Error(codes.Unavailable, "notifications unavailable"),
			producerErr:    errors.New("broker unavailable"),
			generation:     7,
			wantDirect:     1,
			wantPublishes:  1,
			wantGeneration: 7,
			wantMessages: []string{
				"no-occurrence alert failed; publishing reschedule event for durable retry",
				"no-occurrence alert could not be recorded or queued for retry; current job still executes",
			},
			wantLevels: []zapcore.Level{zap.WarnLevel, zap.ErrorLevel},
		},
		{
			name:           "notifications not configured publishes reschedule with metadata generation",
			generation:     0,
			wantPublishes:  1,
			wantGeneration: 7,
			wantMessages: []string{
				"no-occurrence alert not sent directly: notifications service is not configured; publishing reschedule event for durable retry",
				"published reschedule event to retry no-occurrence alert durably",
			},
			wantLevels: []zapcore.Level{zap.WarnLevel, zap.InfoLevel},
		},
		{
			name:        "no services and no kafka client logs the lost alert",
			svcNil:      true,
			producerNil: true,
			generation:  7,
			wantMessages: []string{
				"no-occurrence alert not sent directly: notifications service is not configured; publishing reschedule event for durable retry",
				"no-occurrence alert could not be recorded or queued for retry; current job still executes",
			},
			wantLevels: []zapcore.Level{zap.WarnLevel, zap.ErrorLevel},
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

// noOccurrenceAlertCase is one alert-fallback scenario: the direct
// attempt's configuration and outcome, the broker outcome, and the
// publishes and logs the fallback must produce.
type noOccurrenceAlertCase struct {
	name           string
	svcNil         bool
	configured     bool
	notifyErr      error
	producerNil    bool
	producerErr    error
	cancelParent   bool
	generation     int64
	wantDirect     int
	wantPublishes  int
	wantGeneration int64
	wantMessages   []string
	wantLevels     []zapcore.Level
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
	producer := &recordingWorkflowProducer{err: tc.producerErr}
	repo := &Repository{}
	if !tc.producerNil {
		repo.kfk = producer
	}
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
	if tc.cancelParent {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		cancel()
	}

	repo.alertNoOccurrenceSchedule(ctx, claimedJobID, workflow, tc.generation)

	assertDirectAlertAttempts(t, notifications.recorded(), tc.wantDirect)
	assertAlertPublishes(t, producer, tc)
	assertAlertLogs(t, entries.All(), tc)
}

func assertDirectAlertAttempts(
	t *testing.T,
	alerts []*notificationspb.CreateNotificationRequest,
	want int,
) {
	t.Helper()

	if len(alerts) != want {
		t.Fatalf("direct alert attempts = %d, want %d", len(alerts), want)
	}
	if want == 1 {
		wantKey := idempotency.WorkflowNotificationEventKey(claimedWorkflowID, noOccurrenceAlertTitle, "job:"+claimedJobID)
		if got := alerts[0].GetIdempotencyKey(); got != wantKey {
			t.Fatalf("direct alert idempotency key = %q, want %q", got, wantKey)
		}
	}
}

func assertAlertPublishes(t *testing.T, producer *recordingWorkflowProducer, tc *noOccurrenceAlertCase) {
	t.Helper()

	records := producer.recorded()
	if len(records) != tc.wantPublishes {
		t.Fatalf("published records = %d, want %d", len(records), tc.wantPublishes)
	}
	if tc.wantPublishes != 1 {
		return
	}
	assertRescheduleRecord(t, records, tc.wantGeneration)
	if !producer.sawDeadline {
		t.Fatal("publish context has no deadline, want the bounded alert timeout")
	}
	if producer.publishCtxErr != nil {
		t.Fatalf("publish context error = %v, want detached from claim cancellation", producer.publishCtxErr)
	}
}

func assertAlertLogs(t *testing.T, logged []observer.LoggedEntry, tc *noOccurrenceAlertCase) {
	t.Helper()

	if len(logged) != len(tc.wantMessages) {
		t.Fatalf("log entries = %d, want %d: %v", len(logged), len(tc.wantMessages), logged)
	}
	for i := range logged {
		entry := &logged[i]
		if entry.Level != tc.wantLevels[i] || entry.Message != tc.wantMessages[i] {
			t.Fatalf("log entry %d = %s %q, want %s %q", i, entry.Level, entry.Message, tc.wantLevels[i], tc.wantMessages[i])
		}
		fields := entry.ContextMap()
		if fields["workflow_id"] != claimedWorkflowID || fields["job_id"] != claimedJobID {
			t.Fatalf("log entry %d identity fields = %v, want workflow %q job %q", i, fields, claimedWorkflowID, claimedJobID)
		}
	}
	if tc.wantPublishes != 1 {
		return
	}
	fields := logged[len(logged)-1].ContextMap()
	if fields["event_key"] != "job:"+claimedJobID {
		t.Fatalf("publish log event_key = %v, want %q", fields["event_key"], "job:"+claimedJobID)
	}
	if fields["workflow_generation"] != tc.wantGeneration {
		t.Fatalf("publish log workflow_generation = %v, want %d", fields["workflow_generation"], tc.wantGeneration)
	}
}
